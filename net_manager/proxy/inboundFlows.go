package proxy

import (
	"NetManager/clock"
	"net/netip"
	"sync"
)

// inboundFlow identifies one UDP exchange another service started with a local
// one: the local namespace address and port it reached, and the instance
// address and port it came from.
type inboundFlow struct {
	local, remote         netip.Addr
	localPort, remotePort uint16
}

const (
	inboundShards = 64
	// inboundFlowTimeout is how long after a caller's last datagram its answers
	// are still let through.
	inboundFlowTimeout = 180
	// maxInboundFlowsPerShard bounds the memory a flood of spoofed callers can
	// pin. Past it new callers go unrecorded until old ones expire, which costs
	// them only the answers their visibility would not have allowed anyway.
	maxInboundFlowsPerShard = 4096
)

// inboundFlows records, per UDP exchange, when its caller was last heard from.
// It is consulted only when an outgoing flow is first routed, never per
// outgoing packet; the ingoing path pays one map access per datagram from a
// caller.
type inboundFlows struct {
	shards [inboundShards]struct {
		sync.Mutex
		lastSeen map[inboundFlow]int64
	}
}

func newInboundFlows() *inboundFlows {
	flows := &inboundFlows{}
	for i := range flows.shards {
		flows.shards[i].lastSeen = make(map[inboundFlow]int64)
	}
	return flows
}

// note records a datagram from an admitted caller.
func (f *inboundFlows) note(flow inboundFlow) {
	now := clock.Unix()
	shard := &f.shards[flow.remotePort%inboundShards]
	shard.Lock()
	if _, known := shard.lastSeen[flow]; known || len(shard.lastSeen) < maxInboundFlowsPerShard {
		shard.lastSeen[flow] = now
	}
	shard.Unlock()
}

// renew reports whether flow belongs to a caller admitted recently, and if so
// records that it was just heard from again. This is the ingoing path's check
// for every datagram after an exchange's first.
func (f *inboundFlows) renew(flow inboundFlow) bool {
	now := clock.Unix()
	shard := &f.shards[flow.remotePort%inboundShards]
	shard.Lock()
	last, known := shard.lastSeen[flow]
	fresh := known && now-last <= inboundFlowTimeout
	if fresh && last != now {
		shard.lastSeen[flow] = now
	}
	shard.Unlock()
	return fresh
}

func (f *inboundFlows) seen(flow inboundFlow) bool {
	shard := &f.shards[flow.remotePort%inboundShards]
	shard.Lock()
	last, known := shard.lastSeen[flow]
	shard.Unlock()
	return known && clock.Unix()-last <= inboundFlowTimeout
}

func (f *inboundFlows) evictExpired() {
	now := clock.Unix()
	for i := range f.shards {
		shard := &f.shards[i]
		shard.Lock()
		for flow, last := range shard.lastSeen {
			if now-last > inboundFlowTimeout {
				delete(shard.lastSeen, flow)
			}
		}
		shard.Unlock()
	}
}
