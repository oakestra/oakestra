package p2p

import (
	"go_node_engine/model"
	"slices"
	"sync"
	"time"
)

// usageEvery is how often a node reads what its instances use. It keeps the last figures,
// so asking for them costs nothing and the CPU share covers the same span for everybody.
const usageEvery = 5 * time.Second

// InstanceUsage is what one instance uses, as its host measured it. A figure the host
// could not measure is left out; 0 is a measured zero.
type InstanceUsage struct {
	ServiceID      string `json:"service_id"`
	InstanceNumber int    `json:"instance_number"`
	// CpuPercent is the share of the whole machine's CPU time since the reading before.
	CpuPercent  *float64 `json:"cpu_percent,omitempty"`
	MemoryBytes *uint64  `json:"memory_bytes,omitempty"`
}

// usageSampler turns the runtimes' running counts into the figures of the last cycle.
type usageSampler struct {
	mu      sync.Mutex
	at      time.Time
	last    map[instanceKey]model.Usage
	figures []InstanceUsage
}

// add takes the readings made at now on a machine with that many CPUs. What is not read
// any more is forgotten.
func (s *usageSampler) add(readings []model.Usage, now time.Time, cpus int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	elapsed := now.Sub(s.at)
	last := make(map[instanceKey]model.Usage, len(readings))
	s.figures = make([]InstanceUsage, 0, len(readings))
	for _, reading := range readings {
		key := instanceKey{reading.Sname, reading.Instance}
		figure := InstanceUsage{ServiceID: reading.Sname, InstanceNumber: reading.Instance, MemoryBytes: reading.MemoryBytes}
		before, seen := s.last[key]
		if seen && before.Incarnation == reading.Incarnation && before.CPUTime != nil && reading.CPUTime != nil &&
			*reading.CPUTime >= *before.CPUTime && elapsed > 0 && cpus > 0 {
			percent := 100 * float64(*reading.CPUTime-*before.CPUTime) / float64(elapsed) / float64(cpus)
			figure.CpuPercent = &percent
		}
		last[key] = reading
		s.figures = append(s.figures, figure)
	}
	s.at, s.last = now, last
}

// current returns the figures of the last reading.
func (s *usageSampler) current() []InstanceUsage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.figures)
}

// SampleUsage reads what the hosted instances use, for as long as the daemon runs.
func (c *Controller) SampleUsage() {
	cpus := model.GetNodeInfo().CpuCores
	for {
		c.usage.add(c.UsageFn(), time.Now(), cpus)
		time.Sleep(usageEvery)
	}
}

// addUsage puts the figures a node reported on the instances listed for it.
func (n *apiNode) addUsage(figures []InstanceUsage) {
	for i := range n.Instances {
		inst := &n.Instances[i]
		for _, f := range figures {
			if f.ServiceID == inst.ServiceID && f.InstanceNumber == inst.InstanceNumber {
				inst.CpuPercent, inst.MemoryBytes = f.CpuPercent, f.MemoryBytes
			}
		}
	}
}
