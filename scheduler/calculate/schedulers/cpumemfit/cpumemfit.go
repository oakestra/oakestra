// Package cpumemfit implements a best-fit scheduling algorithm that places
// jobs on the candidate with the most available CPU headroom and memory.
package cpumemfit

import (
	"scheduler/framework"
	"scheduler/framework/plugins"
)

// The resource types live in package framework because the plugins need them
// and cannot import this package.
type (
	Resources   = framework.Resources
	Constraints = framework.Constraints
	VolumeSpec  = framework.VolumeSpec
)

// profile is the plugin set behind Scheduler.
func profile() framework.Profile {
	return framework.Profile{
		Filters: []framework.FilterPlugin{
			plugins.VirtualizationMatch{},
			plugins.CPUMemFit{},
			plugins.CSIDriverFit{},
			plugins.GPUFit{},
		},
		Scorers: []framework.WeightedScorer{
			{Plugin: plugins.CPUMemSum{}, Weight: 1},
		},
	}
}

var defaultFramework = framework.MustNew(profile())

// Scheduler picks the candidate with the most available CPU headroom and memory.
// It implements placement.Algorithm[Resources, Resources]. The zero value is
// ready to use.
type Scheduler struct{}

func (Scheduler) JobData() Resources { return Resources{} }

func (Scheduler) Calculate(job Resources, candidates []Resources) (Resources, error) {
	return defaultFramework.Calculate(job, candidates)
}

// Fields returns the Resource Abstractor fields the profile reads.
func (Scheduler) Fields() []string { return defaultFramework.Fields() }
