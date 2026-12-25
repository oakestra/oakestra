package p2p

import (
	"cmp"
	"context"
	"encoding/json"
	"go_node_engine/logger"
	"math"
	"net/url"
	"slices"
	"time"
)

// A linked portal can ask the gateway for usage figures, to keep a history of them: once
// per connection it sends usage_subscribe, and from then on the gateway reads its members
// and sends one usage message per aggregation interval until the connection ends. The
// interval is the node's setting, not the portal's. Nothing is sent without being asked
// for, the operator can switch it off (`NodeEngine portal usage off`), and nothing is
// stored or sent again: what was missed is missing.
//
// The message is documented for portal authors in P2P_PORTAL.md.

const (
	// PortalFeatureUsage is announced in the hello message by a node that answers
	// usage_subscribe.
	PortalFeatureUsage = "usage"
	// defaultAggregationIntervalSec is used when the config leaves the interval unset.
	// It is the default AGGREGATION_INTERVAL of a cluster manager.
	defaultAggregationIntervalSec = 15
	// usageEnvelope is the room a message needs besides its nodes.
	usageEnvelope = 128
)

// Variables so tests can shorten them.
var (
	// usageSecond is what the seconds of an interval are counted in.
	usageSecond = time.Second
	// usageMaxMessage bounds one usage message.
	usageMaxMessage = portalMaxMessage
)

// aggregationIntervalSec is how many seconds lie between two usage messages.
func (c *Controller) aggregationIntervalSec() int {
	if c.Conf.P2P.AggregationIntervalSec > 0 {
		return c.Conf.P2P.AggregationIntervalSec
	}
	return defaultAggregationIntervalSec
}

// usageNode holds the figures of one member as read at the end of an interval. A figure
// that is left out is unknown; 0 was measured. Instances are as their host reports them
// (InstanceUsage). The cores are what a portal weights the shares by.
type usageNode struct {
	NodeID        string          `json:"node_id"`
	CPUPercent    *float64        `json:"cpu_percent,omitempty"`
	CPUCores      int             `json:"cpu_cores,omitempty"`
	MemoryMB      *int            `json:"memory_mb,omitempty"`
	MemoryPercent *float64        `json:"memory_percent,omitempty"`
	GPUPercent    *float64        `json:"gpu_percent,omitempty"`
	GPUCores      int             `json:"gpu_cores,omitempty"`
	Instances     []InstanceUsage `json:"instances,omitempty"`
}

// twoDecimals is the precision shares are sent with.
func twoDecimals(v float64) *float64 {
	v = math.Round(v*100) / 100
	return &v
}

// usageNodes returns the figures of the members that answered, ordered by node and
// instance.
func usageNodes(rows []MemberCapacity) []usageNode {
	nodes := make([]usageNode, 0, len(rows))
	for _, row := range rows {
		capacity := row.Capacity
		if capacity == nil {
			continue
		}
		node := usageNode{NodeID: row.NodeUUID, Instances: slices.Clone(capacity.Usage)}
		if capacity.Vcpus > 0 {
			node.CPUPercent, node.CPUCores = twoDecimals(capacity.CpuPct), capacity.Vcpus
		}
		// a node that cannot read its memory reports none, and as full
		if capacity.MemoryMB > 0 {
			node.MemoryMB, node.MemoryPercent = &capacity.MemoryMB, twoDecimals(capacity.MemoryUsedPct)
		}
		if capacity.Vgpus > 0 {
			node.GPUPercent, node.GPUCores = twoDecimals(capacity.GpuPct), capacity.Vgpus
		}
		for i, instance := range node.Instances {
			if instance.CpuPercent != nil {
				node.Instances[i].CpuPercent = twoDecimals(*instance.CpuPercent)
			}
		}
		slices.SortFunc(node.Instances, func(a, b InstanceUsage) int {
			return cmp.Or(cmp.Compare(a.ServiceID, b.ServiceID), cmp.Compare(a.InstanceNumber, b.InstanceNumber))
		})
		nodes = append(nodes, node)
	}
	slices.SortFunc(nodes, func(a, b usageNode) int { return cmp.Compare(a.NodeID, b.NodeID) })
	return nodes
}

// usageMessages puts the nodes into as few messages as the size limit allows. All of
// them carry the same time: a portal keys what it stores on the time and the node.
func usageMessages(at int64, seconds int, nodes []usageNode) []portalMessage {
	var messages []portalMessage
	var batch []json.RawMessage
	size := usageEnvelope
	flush := func() {
		if len(batch) > 0 {
			messages = append(messages, portalMessage{Type: "usage", Time: at, Seconds: seconds, Nodes: batch})
		}
		batch, size = nil, usageEnvelope
	}
	for _, node := range nodes {
		data, err := json.Marshal(node)
		if err == nil && len(data)+usageEnvelope > usageMaxMessage {
			logger.ErrorLogger("p2p portal: the instances of %s do not fit one usage message and are left out", node.NodeID)
			node.Instances = nil
			data, err = json.Marshal(node)
		}
		if err != nil {
			logger.ErrorLogger("p2p portal: usage of %s: %v", node.NodeID, err)
			continue
		}
		if size+len(data)+1 > usageMaxMessage {
			flush()
		}
		batch, size = append(batch, data), size+len(data)+1
	}
	flush()
	return messages
}

// nextBoundary is the first multiple of the interval, on the wall clock, after t. Every
// gateway arrives at the same ones.
func nextBoundary(t time.Time, interval time.Duration) time.Time {
	return time.Unix(0, (t.UnixNano()/int64(interval)+1)*int64(interval))
}

// intervalEnd says where the interval running at now ends: the boundary on the wall clock
// it is reported with, and the time to wait for. The wait is counted from now, so a clock
// that is set back does not stretch it.
func intervalEnd(now, previous time.Time, interval time.Duration) (boundary, end time.Time) {
	boundary = nextBoundary(now, interval)
	// a timer can run a moment before the boundary it was set for
	if boundary.Equal(previous) {
		boundary = boundary.Add(interval)
	}
	return boundary, now.Add(boundary.Sub(now))
}

// sleepUntil waits for t, and reports whether the context is still alive then.
func sleepUntil(ctx context.Context, t time.Time) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(time.Until(t)):
		return true
	}
}

// sendUsage sends the network's figures at the end of every interval until the context
// ends. The first interval is the rest of the one that is running.
func (c *Controller) sendUsage(ctx context.Context, interval time.Duration, send func(portalMessage) error) {
	subscribed := time.Now()
	var boundary, end time.Time
	for {
		boundary, end = intervalEnd(time.Now(), boundary, interval)
		if !sleepUntil(ctx, end) {
			return
		}
		// less than the interval only in the first one, which was joined while running
		seconds := int(min(end.Sub(subscribed), interval).Round(usageSecond) / usageSecond)
		if seconds < 1 {
			continue
		}
		nodes := usageNodes(c.sweepCapacity(ctx, nil, url.Values{}))
		for _, msg := range usageMessages(boundary.Unix(), seconds, nodes) {
			if send(msg) != nil {
				return
			}
		}
	}
}
