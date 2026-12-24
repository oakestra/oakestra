package unikernel

import (
	"go_node_engine/model"
	"go_node_engine/util/netusage"
	virtrt "go_node_engine/virtualization/internal/runtime"
	"time"

	"github.com/shirou/gopsutil/process"
)

var _ virtrt.UsageMonitoring = (*UnikernelRuntime)(nil)

// Usage reads what the unikernels have used, from their qemu processes.
func (r *UnikernelRuntime) Usage() []model.Usage {
	// removing a unikernel holds the lock for seconds; rather than wait, this reading is left out
	if !r.channelLock.TryRLock() {
		return nil
	}
	domains := make([]qemuDomain, 0, len(r.qemuDomains))
	for _, domain := range r.qemuDomains {
		domains = append(domains, *domain)
	}
	r.channelLock.RUnlock()

	usages := make([]model.Usage, 0, len(domains))
	for _, domain := range domains {
		usage := model.Usage{Sname: domain.Sname, Instance: domain.Instance, Incarnation: uint64(domain.qemuProcess.Pid)}
		if traffic, err := netusage.OfProcess(domain.qemuProcess.Pid); err == nil {
			usage.Traffic = &traffic
		}
		if readProcess(int32(domain.qemuProcess.Pid), &usage) || usage.Traffic != nil {
			usages = append(usages, usage)
		}
	}
	return usages
}

// readProcess adds the CPU time and resident memory of a process to usage, and reports
// whether it could read either.
func readProcess(pid int32, usage *model.Usage) bool {
	proc, err := process.NewProcess(pid)
	if err != nil {
		return false
	}
	if times, err := proc.Times(); err == nil {
		cpu := time.Duration((times.User + times.System) * float64(time.Second))
		usage.CPUTime = &cpu
	}
	if memory, err := proc.MemoryInfo(); err == nil {
		usage.MemoryBytes = &memory.RSS
	}
	return usage.CPUTime != nil || usage.MemoryBytes != nil
}
