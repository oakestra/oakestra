// Package random implements a scheduling algorithm that picks a qualifying
// placement candidate at random.
package random

import (
	"context"
	"encoding/json"
	"scheduler/calculate/schedulers/placement"
	"scheduler/framework"
	"scheduler/framework/plugins"
	"scheduler/logger"
)

// Constraints holds the placement directives embedded in a job descriptor.
type Constraints struct {
	placement.GenericConstraints
}

// Resources serves as both the job descriptor (J) and the placement candidate (C)
// in Algorithm[Resources, Resources]. The two roles share one type because the
// ResourceAbstractor returns candidates with the same JSON schema as the incoming
// job payload — they were a single type before the Algorithm interface was
// generalised to two type parameters.
type Resources struct {
	placement.BaseResources
	Constraints []Constraints `json:"constraints"`
}

// ID returns the candidate or job identifier.
func (r Resources) ID() string { return r.BaseResources.ID }

// ResourceConstraints returns the scheduling constraints used to query the
// resource abstractor.
func (r Resources) ResourceConstraints() map[string]string {
	constraints := make(map[string]string)
	for _, c := range r.Constraints {
		logger.DebugLogger("Constraint: %+v", c)
		if c.Type == "direct" {
			constraints["cluster_name"] = c.Cluster
			constraints["node_name"] = c.Node
		}
	}
	return constraints
}

func (r *Resources) UnmarshalJSON(data []byte) error {
	type Alias Resources
	aux := &struct {
		Virtualization any `json:"virtualization"`
		*Alias
	}{
		Alias: (*Alias)(r),
	}

	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}

	virt, err := placement.NormalizeVirtualization(aux.Virtualization)
	if err != nil {
		return err
	}
	r.BaseResources.Virtualization = virt

	return nil
}

// profile is the plugin set behind Scheduler. Random jobs carry no volumes,
// so there is no CSIDriverFit.
func profile() framework.Profile {
	return framework.Profile{
		Filters: []framework.FilterPlugin{
			plugins.VirtualizationMatch{},
			plugins.CPUMemFit{},
			plugins.GPUFit{},
		},
		Scorers: []framework.WeightedScorer{
			{Plugin: plugins.Random{}, Weight: 1},
		},
	}
}

var defaultFramework = framework.MustNew(profile())

// toFramework converts r for the framework. Constraints are left out because
// they only shape the Resource Abstractor query, which has already run.
func (r Resources) toFramework() framework.Resources {
	return framework.Resources{BaseResources: r.BaseResources}
}

// Scheduler picks a qualifying placement candidate at random.
// It implements placement.Algorithm[Resources, Resources].
type Scheduler struct{}

func (Scheduler) JobData() Resources { return Resources{} }

func (Scheduler) Calculate(job Resources, candidates []Resources) (Resources, error) {
	converted := make([]framework.Resources, len(candidates))
	for i, c := range candidates {
		converted[i] = c.toFramework()
	}
	i, err := defaultFramework.Select(context.Background(), job.toFramework(), converted)
	if err != nil {
		return Resources{}, err
	}
	return candidates[i], nil
}

// Fields returns the Resource Abstractor fields the profile reads.
func (Scheduler) Fields() []string { return defaultFramework.Fields() }
