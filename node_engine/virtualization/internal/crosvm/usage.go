package crosvm

import (
	"go_node_engine/model"
	"go_node_engine/util/cgroupstat"
	"go_node_engine/util/netusage"
	"go_node_engine/util/taskid"
	virtrt "go_node_engine/virtualization/internal/runtime"
	"path/filepath"
)

var _ virtrt.UsageMonitoring = (*Runtime)(nil)

// Usage reads what the instances have used, from their cgroups.
func (r *Runtime) Usage() []model.Usage {
	// a deployment holds the lock for long; rather than wait, this reading is left out
	if r.error != nil || !r.lock.TryRLock() {
		return nil
	}
	defer r.lock.RUnlock()

	usages := make([]model.Usage, 0, len(r.instances))
	for id, inst := range r.instances {
		dir := inst.CgroupPath()
		incarnation, err := cgroupstat.Incarnation(dir)
		if err != nil {
			// still starting or stopped
			continue
		}
		usage := model.Usage{
			Sname: taskid.ExtractServiceName(id), Instance: taskid.ExtractInstanceNumber(id), Incarnation: incarnation,
		}
		if cpu, err := cgroupstat.CPUTimeV2(dir); err == nil {
			usage.CPUTime = &cpu
		}
		if memory, err := cgroupstat.Value(filepath.Join(dir, "memory.current")); err == nil {
			usage.MemoryBytes = &memory
		}
		if traffic, err := netusage.OfCgroup(dir); err == nil {
			usage.Traffic = &traffic
		}
		usages = append(usages, usage)
	}
	return usages
}
