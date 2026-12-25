package p2p

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
)

// P2PClusterID is the id of the one cluster a p2p network presents itself as.
const P2PClusterID = "p2p"

// Node states reported in apiNode.Status.
const (
	NodeActive      = "active"
	NodeMaintenance = "maintenance" // going down on purpose; its services are not rescheduled
	NodeUnreachable = "unreachable" // a member by gossip, but it did not answer this node
)

// apiCluster is the p2p network in the shape the root reports a cluster in, so clients
// written for a root orchestrator can read it, plus the nodes it is made of.
//
// The totals are sums and averages over the nodes that answered. A node that did not
// is listed with status "unreachable" and counts towards neither.
type apiCluster struct {
	ID          string `json:"_id"`
	ClusterName string `json:"cluster_name"`
	// Mode tells a client this is not a cluster orchestrator: there is no cluster
	// manager behind it, and Nodes is filled in.
	Mode        string `json:"mode"`
	Active      bool   `json:"active"`
	ActiveNodes int    `json:"active_nodes"`
	// CpuPercent is the mean CPU usage of the answering nodes, weighted by their cores.
	CpuPercent    float64 `json:"cpu_percent"`
	TotalCpuCores int     `json:"total_cpu_cores"`
	// MemoryInMB is the memory still free across the network, as on a root.
	MemoryInMB int `json:"memory_in_mb"`
	// MemoryPercent is the share of the network's total memory in use.
	MemoryPercent float64 `json:"memory_percent"`
	TotalGpuCores int     `json:"total_gpu_cores"`
	GpuPercent    float64 `json:"gpu_percent"`
	// Virtualization and CSIDrivers list what at least one node offers.
	Virtualization []string `json:"virtualization"`
	CSIDrivers     []string `json:"csi_drivers"`
	// LastModified is when this answer was put together, in unix seconds.
	LastModified int64 `json:"last_modified_timestamp"`
	// Nodes are the members of the network, ordered by id. Only a p2p network has them.
	Nodes []apiNode `json:"nodes"`
}

// apiNode is one member of the p2p network.
type apiNode struct {
	// NodeID is the node's UUID. Instances carry the same value as worker_id.
	NodeID string `json:"node_id"`
	// Address is the node's IP address in the network.
	Address string `json:"address"`
	Status  string `json:"status"`
	// Hostname and Architecture are "" when the node is unreachable or runs a version
	// that does not report them.
	Hostname     string `json:"hostname"`
	Architecture string `json:"architecture"`
	// Self marks the node that answered this request.
	Self bool `json:"self"`
	// Error says why an unreachable node's figures are missing.
	Error string `json:"error,omitempty"`

	// The figures below are reported by the node itself and are zero when it is unreachable.
	Virtualization []string `json:"virtualization"`
	CSIDrivers     []string `json:"csi_drivers"`
	CpuCores       int      `json:"cpu_cores"`
	CpuPercent     float64  `json:"cpu_percent"`
	MemoryMB       int      `json:"memory_mb"`
	MemoryPercent  float64  `json:"memory_percent"`
	FreeMemoryMB   int      `json:"free_memory_mb"`
	GpuCores       int      `json:"gpu_cores"`
	GpuPercent     float64  `json:"gpu_percent"`
	// VramMB is the node's GPU memory in total; 0 when its GPUs share the host's memory.
	VramMB float64 `json:"vram_mb"`

	// Instances are the service instances the node hosts, from the gossiped registry,
	// so they are listed for an unreachable node too.
	Instances []apiNodeInstance `json:"instances"`
	// AddressBlock is the block of the global range the node takes instance addresses from.
	AddressBlock string `json:"address_block,omitempty"`
}

// apiNodeInstance is one service instance hosted by a node. ServiceID is the id the
// service endpoints use (the full job name).
type apiNodeInstance struct {
	ServiceID      string `json:"service_id"`
	InstanceNumber int    `json:"instance_number"`
	Status         string `json:"status"`
	// What the instance uses, as InstanceUsage has it; left out when it is not known.
	CpuPercent  *float64 `json:"cpu_percent,omitempty"`
	MemoryBytes *uint64  `json:"memory_bytes,omitempty"`

	NetworkInBytes  *uint64 `json:"network_in_bytes,omitempty"`
	NetworkOutBytes *uint64 `json:"network_out_bytes,omitempty"`
	NetworkSince    *int64  `json:"network_since,omitempty"`
}

// apiClustersHandler serves GET /api/clusters: a list holding the one cluster a p2p
// network is.
func (c *Controller) apiClustersHandler(w http.ResponseWriter, r *http.Request) {
	entries, _ := c.nm.Services()
	hosted := map[string][]apiNodeInstance{}
	blocks := map[string]string{}
	for _, e := range entries {
		if e.JobName == BlocksJobName {
			var claims BlockClaims
			if json.Unmarshal([]byte(e.Meta), &claims) == nil {
				blocks[e.NodeUUID] = claims.Global
			}
			continue
		}
		if strings.HasPrefix(e.JobName, "__") {
			continue
		}
		for _, inst := range e.Instances {
			hosted[e.NodeUUID] = append(hosted[e.NodeUUID], apiNodeInstance{
				ServiceID: e.JobName, InstanceNumber: inst.InstanceNumber, Status: inst.Status,
			})
		}
	}

	cluster := apiCluster{
		ID: P2PClusterID, ClusterName: P2PClusterID, Mode: "p2p", Active: true,
		Virtualization: []string{}, CSIDrivers: []string{},
		LastModified: time.Now().Unix(),
	}
	var totalMemory, usedCpu, usedGpu float64
	for _, row := range c.sweepCapacity(r.Context(), nil, url.Values{}) {
		node := apiNode{
			NodeID: row.NodeUUID, Address: MemberInfo{Addr: row.Addr}.IP(), Self: row.NodeUUID == c.NodeUUID,
			Status: NodeActive, Error: row.Error,
			Virtualization: []string{}, CSIDrivers: []string{},
			Instances: hosted[row.NodeUUID], AddressBlock: blocks[row.NodeUUID],
		}
		if node.Instances == nil {
			node.Instances = []apiNodeInstance{}
		}
		sort.Slice(node.Instances, func(i, j int) bool {
			a, b := node.Instances[i], node.Instances[j]
			return a.ServiceID < b.ServiceID || (a.ServiceID == b.ServiceID && a.InstanceNumber < b.InstanceNumber)
		})
		switch capacity := row.Capacity; {
		case capacity == nil:
			node.Status = NodeUnreachable
		default:
			if c.inMaintenance(row.NodeUUID) {
				node.Status = NodeMaintenance
			}
			node.Virtualization = append(node.Virtualization, capacity.Runtimes...)
			node.CSIDrivers = append(node.CSIDrivers, capacity.CSIDrivers...)
			node.addUsage(capacity.Usage)
			node.CpuCores, node.CpuPercent = capacity.Vcpus, capacity.CpuPct
			node.MemoryMB, node.MemoryPercent = capacity.MemoryMB, capacity.MemoryUsedPct
			node.FreeMemoryMB = int(capacity.FreeMemMB)
			node.GpuCores, node.GpuPercent = capacity.Vgpus, capacity.GpuPct
			node.Hostname, node.Architecture, node.VramMB = capacity.Hostname, capacity.Arch, capacity.VramMB

			cluster.ActiveNodes++
			cluster.TotalCpuCores += node.CpuCores
			cluster.TotalGpuCores += node.GpuCores
			cluster.MemoryInMB += node.FreeMemoryMB
			totalMemory += float64(node.MemoryMB)
			usedCpu += node.CpuPercent * float64(node.CpuCores)
			usedGpu += node.GpuPercent * float64(node.GpuCores)
			for _, v := range node.Virtualization {
				if !slices.Contains(cluster.Virtualization, v) {
					cluster.Virtualization = append(cluster.Virtualization, v)
				}
			}
			for _, d := range node.CSIDrivers {
				if !slices.Contains(cluster.CSIDrivers, d) {
					cluster.CSIDrivers = append(cluster.CSIDrivers, d)
				}
			}
		}
		cluster.Nodes = append(cluster.Nodes, node)
	}
	sort.Slice(cluster.Nodes, func(i, j int) bool { return cluster.Nodes[i].NodeID < cluster.Nodes[j].NodeID })
	sort.Strings(cluster.Virtualization)
	sort.Strings(cluster.CSIDrivers)
	if cluster.TotalCpuCores > 0 {
		cluster.CpuPercent = usedCpu / float64(cluster.TotalCpuCores)
	}
	if cluster.TotalGpuCores > 0 {
		cluster.GpuPercent = usedGpu / float64(cluster.TotalGpuCores)
	}
	if totalMemory > 0 {
		cluster.MemoryPercent = 100 * (1 - float64(cluster.MemoryInMB)/totalMemory)
	}
	writeJSON(w, []apiCluster{cluster})
}
