package calculate

import (
	"scheduler/calculate/schedulers/cpumemfit"
	"scheduler/calculate/schedulers/placement"
	"scheduler/calculate/schedulers/random"
	"slices"
	"testing"
)

func TestInterestedResources_CPUMemFitUsesPluginFields(t *testing.T) {
	want := []string{"_id", "cpu_percent", "csi_drivers", "gpu_vram_free", "memory", "vcpus", "vgpus", "virtualization", "vram"}
	if got := interestedResources(cpumemfit.Scheduler{}); !slices.Equal(got, want) {
		t.Errorf("interestedResources = %v, want %v", got, want)
	}
}

func TestInterestedResources_RandomUsesPluginFields(t *testing.T) {
	want := []string{"_id", "gpu_vram_free", "memory", "vcpus", "vgpus", "virtualization", "vram"}
	if got := interestedResources(random.Scheduler{}); !slices.Equal(got, want) {
		t.Errorf("interestedResources = %v, want %v", got, want)
	}
}

// handWritten is an algorithm that does not declare its fields.
type handWritten struct{}

type handWrittenResources struct {
	Name   string  `json:"_id"`
	Memory float64 `json:"memory"`
}

func (r handWrittenResources) ID() string                             { return r.Name }
func (r handWrittenResources) ResourceConstraints() map[string]string { return nil }

func (handWritten) JobData() handWrittenResources { return handWrittenResources{} }

func (handWritten) Calculate(_ handWrittenResources, c []handWrittenResources) (handWrittenResources, error) {
	if len(c) == 0 {
		return handWrittenResources{}, placement.SchedulingError{}
	}
	return c[0], nil
}

func TestInterestedResources_FallsBackToReflection(t *testing.T) {
	want := []string{"_id", "memory"}
	if got := interestedResources[handWrittenResources, handWrittenResources](handWritten{}); !slices.Equal(got, want) {
		t.Errorf("interestedResources = %v, want %v", got, want)
	}
}
