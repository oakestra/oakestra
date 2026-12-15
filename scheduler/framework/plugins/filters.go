// Package plugins holds the built-in scheduling framework plugins. The filters
// wrap the checks in package placement so that the plugin and non-plugin
// paths cannot drift apart.
package plugins

import (
	"context"
	"scheduler/calculate/schedulers/placement"
	"scheduler/framework"
	"slices"
)

// VirtualizationMatch rejects candidates that do not offer the job's runtime.
// A job without a runtime matches nothing.
type VirtualizationMatch struct{}

func (VirtualizationMatch) Name() string     { return "VirtualizationMatch" }
func (VirtualizationMatch) Fields() []string { return []string{"virtualization"} }

func (VirtualizationMatch) Filter(
	_ context.Context, _ *framework.CycleState, job *framework.Job, c *framework.Candidate,
) *framework.Status {
	if placement.MeetsVirtualizationRequirements(job.BaseResources, c.BaseResources) {
		return nil
	}
	return framework.NewStatus(placement.NoActiveClusterWithCapacity,
		"job runtime %v not in %v", job.Virtualization, c.Virtualization)
}

// CPUMemFit rejects candidates with fewer vCPUs or less memory than the job
// asks for.
type CPUMemFit struct{}

func (CPUMemFit) Name() string     { return "CPUMemFit" }
func (CPUMemFit) Fields() []string { return []string{"memory", "vcpus"} }

func (CPUMemFit) Filter(
	_ context.Context, _ *framework.CycleState, job *framework.Job, c *framework.Candidate,
) *framework.Status {
	if placement.MeetsCPUMemRequirements(job.BaseResources, c.BaseResources) {
		return nil
	}
	return framework.NewStatus(placement.NoActiveClusterWithCapacity,
		"needs %v vCPUs and %v MB, has %v and %v",
		job.AvailableCPU, job.AvailableMem, c.AvailableCPU, c.AvailableMem)
}

// CSIDriverFit rejects candidates that lack a CSI driver one of the job's
// volumes needs.
type CSIDriverFit struct{}

func (CSIDriverFit) Name() string     { return "CSIDriverFit" }
func (CSIDriverFit) Fields() []string { return []string{"csi_drivers"} }

func (CSIDriverFit) Filter(
	_ context.Context, _ *framework.CycleState, job *framework.Job, c *framework.Candidate,
) *framework.Status {
	for _, vol := range job.Volumes {
		if vol.CSIDriver == "" {
			continue
		}
		if !slices.Contains(c.CSIDrivers, vol.CSIDriver) {
			return framework.NewStatus(placement.NoActiveClusterWithCapacity,
				"missing CSI driver %s (available: %v)", vol.CSIDriver, c.CSIDrivers)
		}
	}
	return nil
}

// GPUFit rejects candidates without enough GPUs with enough free VRAM. Its
// reason is NoGpuCapacity, so a job that fails on GPUs alone is reported as
// such.
type GPUFit struct{}

func (GPUFit) Name() string { return "GPUFit" }
func (GPUFit) Fields() []string {
	return []string{"gpu_vram_free", "vgpus", "vram"}
}

func (GPUFit) Filter(
	_ context.Context, _ *framework.CycleState, job *framework.Job, c *framework.Candidate,
) *framework.Status {
	if placement.MeetsGPURequirements(job.BaseResources, c.BaseResources) {
		return nil
	}
	return framework.NewStatus(placement.NoGpuCapacity,
		"needs %d GPUs with %v MB free each, has %v (%d GPUs, %v MB installed)",
		placement.RequiredGPUs(job.BaseResources), job.Vram, c.GpuVramFree, c.Vgpus, c.Vram)
}
