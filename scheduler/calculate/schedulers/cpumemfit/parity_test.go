package cpumemfit

import (
	"cmp"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

	"scheduler/calculate/schedulers/placement"
)

// The oracle* functions are the cpumemfit scheduler as it was before it was built
// from plugins. They don't call the helpers in package placement, because the
// plugins use those too and a bug there would go unnoticed.

const parityCases = 30000

var paritySeed = [2]uint64{0x0AEE57A, 0xC0FFEE}

func oracleCalculate(job Resources, candidates []Resources) (Resources, error) {
	if len(candidates) == 0 {
		return Resources{}, placement.SchedulingError{NegativeSchedulingStatus: placement.TargetClusterNotActive}
	}
	filtered := oracleFilter(job, candidates)
	if len(filtered) == 0 {
		status := placement.NoActiveClusterWithCapacity
		if oracleRequiredGPUs(job.BaseResources) > 0 {
			for _, c := range candidates {
				if oracleMeetsAllButGPU(job, c) {
					status = placement.NoGpuCapacity
					break
				}
			}
		}
		return Resources{}, placement.SchedulingError{NegativeSchedulingStatus: status}
	}
	// SortFunc is unstable above 12 elements, so which of several tied
	// candidates wins depends on using the same sort.
	slices.SortFunc(filtered, oracleCmpMemCPU)
	return filtered[len(filtered)-1], nil
}

func oracleFilter(job Resources, candidates []Resources) []Resources {
	filtered := make([]Resources, 0, len(candidates))
	for _, c := range candidates {
		if oracleMeetsAllButGPU(job, c) && oracleMeetsGPU(job.BaseResources, c.BaseResources) {
			filtered = append(filtered, c)
		}
	}
	return filtered
}

func oracleMeetsAllButGPU(job, c Resources) bool {
	return oracleMeetsNonGPU(job.BaseResources, c.BaseResources) && oracleHasCSI(job, c)
}

func oracleMeetsNonGPU(job, c placement.BaseResources) bool {
	if len(job.Virtualization) == 0 {
		return false
	}
	return slices.Contains(c.Virtualization, job.Virtualization[0]) &&
		c.AvailableCPU >= job.AvailableCPU &&
		c.AvailableMem >= job.AvailableMem
}

func oracleHasCSI(job, c Resources) bool {
	for _, vol := range job.Volumes {
		if vol.CSIDriver == "" {
			continue
		}
		if !slices.Contains(c.CSIDrivers, vol.CSIDriver) {
			return false
		}
	}
	return true
}

func oracleRequiredGPUs(job placement.BaseResources) int {
	if len(job.Virtualization) == 0 || job.Virtualization[0] != "docker" {
		return 0
	}
	if job.Vgpus <= 0 && job.Vram > 0 {
		return 1
	}
	return max(job.Vgpus, 0)
}

func oracleMeetsGPU(job, c placement.BaseResources) bool {
	n := oracleRequiredGPUs(job)
	if n == 0 {
		return true
	}
	free := oracleFreeVram(c)
	return len(free) >= n && free[n-1] >= job.Vram
}

func oracleFreeVram(c placement.BaseResources) []float64 {
	if len(c.GpuVramFree) == 0 {
		if c.Vgpus <= 0 {
			return nil
		}
		per := c.Vram / float64(c.Vgpus)
		free := make([]float64, c.Vgpus)
		for i := range free {
			free[i] = per
		}
		return free
	}
	free := slices.Clone(c.GpuVramFree)
	slices.SortFunc(free, func(a, b float64) int { return cmp.Compare(b, a) })
	return free
}

func oracleCmpMemCPU(a, b Resources) int {
	scoreA := (100.0 - a.CPUPercent) + a.AvailableMem
	scoreB := (100.0 - b.CPUPercent) + b.AvailableMem
	return cmp.Compare(scoreA, scoreB)
}

func pick[T any](r *rand.Rand, xs ...T) T { return xs[r.IntN(len(xs))] }

var parityVirts = [][]string{
	nil,
	{"docker"},
	{"unikernel"},
	{"crosvm"},
	{"docker", "unikernel"},
	{"unikernel", "docker"},
	{"docker", "unikernel", "crosvm"},
}

var parityDrivers = []string{"", "nfs", "rbd", "ceph"}

// genCase builds one job and candidate list. Few distinct mem/cpu values keep
// score ties frequent, and the list length spans 0..40 so both the insertion
// sort (<=12) and pdqsort paths are hit.
func genCase(r *rand.Rand) (Resources, []Resources) {
	// Mem pool size controls how tied the scores are; mode 0 is almost all ties.
	memPool := []float64{100, 200, 300, 400}[:1+r.IntN(4)]
	pctPool := []float64{0, 12.5, 25.25, 50, 87.5}[:1+r.IntN(5)]

	job := Resources{}
	job.BaseResources.ID = "job"
	switch r.IntN(20) {
	case 0:
		job.Virtualization = nil
	case 1:
		job.Virtualization = []string{}
	default:
		job.Virtualization = slices.Clone(parityVirts[1+r.IntN(len(parityVirts)-1)])
	}
	job.AvailableMem = pick(r, 50.0, 100, 200, 300)
	job.AvailableCPU = pick(r, 0.5, 1.0, 2, 4)
	job.CPUPercent = pick(r, 0.0, 10.5)
	if r.IntN(2) == 0 && len(job.Virtualization) > 0 && job.Virtualization[0] == "docker" || r.IntN(8) == 0 {
		switch r.IntN(4) {
		case 0:
			job.Vgpus = 1 + r.IntN(3)
		case 1:
			job.Vram = pick(r, 4.0, 8, 16, 24)
		case 2:
			job.Vgpus = 1 + r.IntN(3)
			job.Vram = pick(r, 4.0, 8, 16, 24)
		case 3:
			job.Vgpus = pick(r, -1, 0)
			job.Vram = pick(r, 0.0, 8)
		}
	}
	for i, n := 0, r.IntN(3); i < n; i++ {
		job.Volumes = append(job.Volumes, VolumeSpec{
			VolumeID:  fmt.Sprintf("v%d", i),
			CSIDriver: parityDrivers[r.IntN(len(parityDrivers))],
			MountPath: "/data",
		})
	}

	var n int
	switch r.IntN(10) {
	case 0:
		n = 0
	case 1, 2:
		n = 13 + r.IntN(28)
	default:
		n = 1 + r.IntN(40)
	}
	cands := make([]Resources, n)
	for i := range cands {
		c := &cands[i]
		c.BaseResources.ID = fmt.Sprintf("c%d", i)
		if r.IntN(10) < 7 {
			// Mostly capable candidates so that successes dominate.
			c.Virtualization = slices.Clone(parityVirts[1+r.IntN(len(parityVirts)-1)])
		} else {
			c.Virtualization = slices.Clone(parityVirts[r.IntN(len(parityVirts))])
		}
		c.AvailableMem = pick(r, memPool...) + pick(r, 0.0, 0, 0, 100)
		c.AvailableCPU = pick(r, 1.0, 2, 4, 8)
		c.CPUPercent = pick(r, pctPool...)
		switch r.IntN(3) {
		case 0:
			// Unsorted per-GPU free VRAM.
			for k, m := 0, r.IntN(5); k < m; k++ {
				c.GpuVramFree = append(c.GpuVramFree, pick(r, 0.0, 4, 8, 16, 24))
			}
			c.Vgpus = len(c.GpuVramFree) + r.IntN(2)
			c.Vram = pick(r, 0.0, 16, 48)
		case 1:
			// Older node engines only report the installed totals.
			c.Vgpus = r.IntN(5)
			c.Vram = pick(r, 0.0, 8, 16, 32, 64)
		}
		if r.IntN(3) > 0 {
			for k, m := 0, r.IntN(4); k < m; k++ {
				c.CSIDrivers = append(c.CSIDrivers, parityDrivers[r.IntN(len(parityDrivers))])
			}
		}
		if r.IntN(6) == 0 {
			c.Constraints = []Constraints{{GenericConstraints: placement.GenericConstraints{Type: "direct", Node: c.BaseResources.ID}}}
		}
		if r.IntN(6) == 0 {
			c.Volumes = []VolumeSpec{{VolumeID: "x", CSIDriver: "nfs", Config: map[string]string{"k": "v"}}}
		}
	}
	return job, cands
}

func cloneResources(rs []Resources) []Resources {
	out := slices.Clone(rs)
	for i := range out {
		out[i].Virtualization = slices.Clone(rs[i].Virtualization)
		out[i].GpuVramFree = slices.Clone(rs[i].GpuVramFree)
		out[i].Constraints = slices.Clone(rs[i].Constraints)
		out[i].CSIDrivers = slices.Clone(rs[i].CSIDrivers)
		out[i].Volumes = slices.Clone(rs[i].Volumes)
	}
	return out
}

func statusOf(err error) (placement.NegativeSchedulingStatus, bool) {
	var se placement.SchedulingError
	if errors.As(err, &se) {
		return se.NegativeSchedulingStatus, true
	}
	return 0, false
}

func TestParityCalculateMatchesOracle(t *testing.T) {
	r := rand.New(rand.NewPCG(paritySeed[0], paritySeed[1]))
	outcomes := map[string]int{}

	for i := 0; i < parityCases; i++ {
		job, cands := genCase(r)
		fail := func(format string, args ...any) {
			t.Helper()
			t.Fatalf("seed=%v case=%d: %s\njob=%+v\ncandidates=%+v", paritySeed, i, fmt.Sprintf(format, args...), job, cands)
		}

		wantRes, wantErr := oracleCalculate(job, cloneResources(cands))
		input := cloneResources(cands)
		gotRes, gotErr := Scheduler{}.Calculate(job, input)

		if !reflect.DeepEqual(input, cands) {
			fail("Calculate mutated the candidates:\n after=%+v", input)
		}
		if (wantErr == nil) != (gotErr == nil) {
			fail("error mismatch: want=%v got=%v", wantErr, gotErr)
		}
		if wantErr != nil {
			ws, _ := statusOf(wantErr)
			gs, ok := statusOf(gotErr)
			if !ok || ws != gs {
				fail("status mismatch: want=%d got=%v (%v)", ws, gotErr, ok)
			}
			if !reflect.DeepEqual(gotRes, Resources{}) {
				fail("expected zero Resources on error, got %+v", gotRes)
			}
			outcomes[placement.NegativeSchedulingStatusName[ws]]++
			continue
		}
		if !reflect.DeepEqual(wantRes, gotRes) {
			fail("chosen candidate mismatch:\n want=%+v\n got=%+v", wantRes, gotRes)
		}
		outcomes["success"]++
	}

	t.Logf("outcomes over %d cases: %v", parityCases, outcomes)
	for _, k := range []string{"success", "NoGpuCapacity", "NoActiveClusterWithCapacity", "TargetClusterNotActive"} {
		if outcomes[k]*100 < parityCases {
			t.Errorf("outcome %q occurred %d times (<1%% of %d): generator no longer exercises it", k, outcomes[k], parityCases)
		}
	}
}
