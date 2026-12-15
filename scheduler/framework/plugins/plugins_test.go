package plugins

import (
	"context"
	"errors"
	"math/rand/v2"
	"scheduler/calculate/schedulers/placement"
	"scheduler/framework"
	"slices"
	"testing"
)

func res(virt []string, mem, cpu float64) framework.Resources {
	return framework.Resources{BaseResources: placement.BaseResources{
		ID: "r", Virtualization: virt, AvailableMem: mem, AvailableCPU: cpu,
	}}
}

func runFilter(p framework.FilterPlugin, job, c framework.Resources) *framework.Status {
	return p.Filter(context.Background(), framework.NewCycleState(), &job, &c)
}

func TestFilters(t *testing.T) {
	docker := []string{"docker"}
	gpuJob := res(docker, 1, 1)
	gpuJob.Vgpus, gpuJob.Vram = 1, 4000
	bigGPU := res(docker, 1, 1)
	bigGPU.Vgpus, bigGPU.Vram, bigGPU.GpuVramFree = 1, 8000, []float64{8000}
	smallGPU := res(docker, 1, 1)
	smallGPU.Vgpus, smallGPU.Vram, smallGPU.GpuVramFree = 1, 2000, []float64{2000}
	nfsJob := res(docker, 1, 1)
	nfsJob.Volumes = []framework.VolumeSpec{{VolumeID: "plain"}, {VolumeID: "v", CSIDriver: "nfs"}}
	withNFS := res(docker, 1, 1)
	withNFS.CSIDrivers = []string{"rbd", "nfs"}

	ok := placement.NegativeSchedulingStatus(-1)
	tests := []struct {
		name   string
		plugin framework.FilterPlugin
		job, c framework.Resources
		want   placement.NegativeSchedulingStatus
	}{
		{"virt match", VirtualizationMatch{}, res(docker, 0, 0), res([]string{"unikernel", "docker"}, 0, 0), ok},
		{"virt mismatch", VirtualizationMatch{}, res([]string{"unikernel"}, 0, 0), res(docker, 0, 0),
			placement.NoActiveClusterWithCapacity},
		{"job without virt", VirtualizationMatch{}, res(nil, 0, 0), res(docker, 0, 0),
			placement.NoActiveClusterWithCapacity},
		{"cpu mem exact fit", CPUMemFit{}, res(nil, 100, 2), res(nil, 100, 2), ok},
		{"too little memory", CPUMemFit{}, res(nil, 101, 2), res(nil, 100, 2), placement.NoActiveClusterWithCapacity},
		{"too few vcpus", CPUMemFit{}, res(nil, 100, 3), res(nil, 100, 2), placement.NoActiveClusterWithCapacity},
		{"no volumes", CSIDriverFit{}, res(docker, 1, 1), res(docker, 1, 1), ok},
		{"driver present", CSIDriverFit{}, nfsJob, withNFS, ok},
		{"driver missing", CSIDriverFit{}, nfsJob, res(docker, 1, 1), placement.NoActiveClusterWithCapacity},
		{"no GPU needed", GPUFit{}, res(docker, 1, 1), res(docker, 1, 1), ok},
		{"enough VRAM", GPUFit{}, gpuJob, bigGPU, ok},
		{"too little VRAM", GPUFit{}, gpuJob, smallGPU, placement.NoGpuCapacity},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := runFilter(tt.plugin, tt.job, tt.c)
			switch {
			case tt.want == ok && st != nil:
				t.Errorf("rejected: %v", st)
			case tt.want != ok && st == nil:
				t.Errorf("passed, want %v", tt.want)
			case tt.want != ok && st.Reason != tt.want:
				t.Errorf("reason = %v, want %v", st.Reason, tt.want)
			}
		})
	}
}

func score(t *testing.T, p framework.ScorePlugin, c framework.Resources) float64 {
	t.Helper()
	s, err := p.Score(context.Background(), framework.NewCycleState(), &framework.Resources{}, &c)
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	return s
}

func TestCPUMemSum(t *testing.T) {
	c := res(nil, 1800.5, 0)
	c.CPUPercent = 12.25
	if got, want := score(t, CPUMemSum{}, c), (100.0-12.25)+1800.5; got != want {
		t.Errorf("Score = %v, want %v", got, want)
	}
}

func TestCPUHeadroom(t *testing.T) {
	for cpu, want := range map[float64]float64{0: 100, 25.5: 74.5, 100: 0, 250: 0, -10: 100} {
		c := res(nil, 0, 0)
		c.CPUPercent = cpu
		if got := score(t, CPUHeadroom{}, c); got != want {
			t.Errorf("cpu_percent %v: Score = %v, want %v", cpu, got, want)
		}
	}
}

func TestFreeMemory(t *testing.T) {
	scores := []float64{
		score(t, FreeMemory{}, res(nil, 500, 0)),
		score(t, FreeMemory{}, res(nil, 2000, 0)),
		score(t, FreeMemory{}, res(nil, -5, 0)),
	}
	FreeMemory{}.NormalizeScores(scores)
	if want := []float64{25, 100, 0}; !slices.Equal(scores, want) {
		t.Errorf("normalised = %v, want %v", scores, want)
	}

	zeros := []float64{0, 0}
	FreeMemory{}.NormalizeScores(zeros)
	if !slices.Equal(zeros, []float64{0, 0}) {
		t.Errorf("all-zero normalised = %v, want zeros", zeros)
	}
	FreeMemory{}.NormalizeScores(nil)
}

func TestRandom(t *testing.T) {
	for range 100 {
		if s := score(t, Random{}, res(nil, 0, 0)); s < 0 || s >= 1 {
			t.Fatalf("Score = %v, want [0, 1)", s)
		}
	}
}

// TestFailureReason_IndependentOfFilterOrder schedules random jobs that fit
// nowhere with the cpumemfit filters in every order, and checks the reason
// against the rule the schedulers used before the framework existed.
func TestFailureReason_IndependentOfFilterOrder(t *testing.T) {
	filters := []framework.FilterPlugin{VirtualizationMatch{}, CPUMemFit{}, CSIDriverFit{}, GPUFit{}}
	var frameworks []*framework.Framework
	for _, order := range permutations(filters) {
		fw, err := framework.New(framework.Profile{
			Filters: order,
			Scorers: []framework.WeightedScorer{{Plugin: CPUMemSum{}, Weight: 1}},
		})
		if err != nil {
			t.Fatal(err)
		}
		frameworks = append(frameworks, fw)
	}

	rng := rand.New(rand.NewPCG(1, 2))
	var checked, gpuReasons int
	for range 3000 {
		job := randomResources(rng)
		candidates := make([]framework.Resources, 1+rng.IntN(4))
		for i := range candidates {
			candidates[i] = randomResources(rng)
		}

		want := placement.NoCapacityStatus(job.BaseResources, candidates, func(c framework.Resources) bool {
			return placement.MeetsNonGPURequirements(job.BaseResources, c.BaseResources) &&
				runFilter(CSIDriverFit{}, job, c) == nil
		})
		for i, fw := range frameworks {
			_, err := fw.Calculate(job, candidates)
			var se placement.SchedulingError
			if !errors.As(err, &se) {
				break // something fits, nothing to compare
			}
			if i == 0 {
				checked++
				if se.NegativeSchedulingStatus == placement.NoGpuCapacity {
					gpuReasons++
				}
			}
			if se.NegativeSchedulingStatus != want {
				t.Fatalf("order %d: status %v, want %v\njob %+v\ncandidates %+v",
					i, se.NegativeSchedulingStatus, want, job, candidates)
			}
		}
	}
	if checked < 300 || gpuReasons < 30 {
		t.Errorf("generator too weak: %d failures, %d of them NoGpuCapacity", checked, gpuReasons)
	}
}

func randomResources(rng *rand.Rand) framework.Resources {
	virts := [][]string{nil, {"docker"}, {"unikernel"}, {"docker", "unikernel"}}
	r := framework.Resources{BaseResources: placement.BaseResources{
		ID:             "r",
		Virtualization: virts[rng.IntN(len(virts))],
		AvailableMem:   float64(rng.IntN(4) * 1000),
		AvailableCPU:   float64(rng.IntN(4)),
		CPUPercent:     float64(rng.IntN(5) * 25),
		Vgpus:          rng.IntN(3),
		Vram:           float64(rng.IntN(3) * 4000),
	}}
	if rng.IntN(2) == 0 {
		r.GpuVramFree = []float64{float64(rng.IntN(3) * 4000)}
	}
	if rng.IntN(3) == 0 {
		r.CSIDrivers = []string{"nfs"}
	}
	if rng.IntN(3) == 0 {
		r.Volumes = []framework.VolumeSpec{{VolumeID: "v", CSIDriver: "nfs"}}
	}
	return r
}

func permutations[T any](s []T) [][]T {
	if len(s) <= 1 {
		return [][]T{slices.Clone(s)}
	}
	var out [][]T
	for i := range s {
		rest := slices.Concat(s[:i:i], s[i+1:])
		for _, p := range permutations(rest) {
			out = append(out, append([]T{s[i]}, p...))
		}
	}
	return out
}
