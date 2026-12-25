package containerd

import (
	"go_node_engine/model"
	"go_node_engine/util/cgroupstat"
	"go_node_engine/util/netusage"
	"go_node_engine/util/taskid"
	virtrt "go_node_engine/virtualization/internal/runtime"
	"maps"
	"path/filepath"
	"slices"
	"time"
)

// CGROUPV1_BASE_CPU is the base cpu accounting path for cgroup v1
const CGROUPV1_BASE_CPU = "/sys/fs/cgroup/cpuacct/" + NAMESPACE

// cgroupBases are the directories the containers' cgroups are in.
type cgroupBases struct {
	v1Memory, v1CPU, v2 string
}

var defaultCgroupBases = cgroupBases{v1Memory: CGROUPV1_BASE_MEM, v1CPU: CGROUPV1_BASE_CPU, v2: CGROUPV2_BASE_MEM}

var _ virtrt.UsageMonitoring = (*ContainerRuntime)(nil)

// Usage reads what the containers this runtime deployed have used. Unlike
// ResourceMonitoring it only reads: it asks containerd nothing and removes nothing.
func (r *ContainerRuntime) Usage() []model.Usage {
	// without a connection to containerd there is nothing to read
	if r.channelLock == nil {
		return nil
	}
	r.channelLock.RLock()
	taskIDs := slices.Collect(maps.Keys(r.killQueue))
	r.channelLock.RUnlock()
	return containerUsage(taskIDs, defaultCgroupBases)
}

// containerUsage reads the cgroups of the containers. One without a cgroup, because it is
// still being created or its runtime keeps it elsewhere, is left out.
func containerUsage(taskIDs []string, bases cgroupBases) []model.Usage {
	usages := make([]model.Usage, 0, len(taskIDs))
	for _, taskID := range taskIDs {
		id := convertTaskIdToContainerId(taskID)
		usage := model.Usage{Sname: taskid.ExtractServiceName(taskID), Instance: taskid.ExtractInstanceNumber(taskID)}
		processes := filepath.Join(bases.v2, id)
		if incarnation, err := cgroupstat.Incarnation(filepath.Join(bases.v2, id)); err == nil {
			usage.Incarnation = incarnation
			if cpu, err := cgroupstat.CPUTimeV2(filepath.Join(bases.v2, id)); err == nil {
				usage.CPUTime = &cpu
			}
			if memory, err := cgroupV2MemoryUsage(id, bases.v2); err == nil {
				usage.MemoryBytes = &memory
			}
		} else {
			processes = filepath.Join(bases.v1Memory, id)
			if incarnation, err := cgroupstat.Incarnation(filepath.Join(bases.v1CPU, id)); err == nil {
				usage.Incarnation = incarnation
				if nanos, err := cgroupstat.Value(filepath.Join(bases.v1CPU, id, "cpuacct.usage")); err == nil {
					cpu := time.Duration(nanos)
					usage.CPUTime = &cpu
				}
			}
			if memory, err := cgroupstat.Value(filepath.Join(bases.v1Memory, id, "memory.usage_in_bytes")); err == nil {
				usage.MemoryBytes = &memory
			}
		}
		if traffic, err := netusage.OfCgroup(processes); err == nil {
			usage.Traffic = &traffic
		}
		if usage.CPUTime != nil || usage.MemoryBytes != nil || usage.Traffic != nil {
			usages = append(usages, usage)
		}
	}
	return usages
}
