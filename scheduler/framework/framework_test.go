package framework

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"scheduler/calculate/schedulers/placement"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
)

// fakeFilter rejects every candidate whose ID is in reject.
type fakeFilter struct {
	name   string
	fields []string
	reason placement.NegativeSchedulingStatus
	reject map[string]bool
	calls  *atomic.Int64
}

func (f fakeFilter) Name() string     { return f.name }
func (f fakeFilter) Fields() []string { return f.fields }

func (f fakeFilter) Filter(_ context.Context, _ *CycleState, _ *Job, c *Candidate) *Status {
	if f.calls != nil {
		f.calls.Add(1)
	}
	if f.reject[c.ID()] {
		return NewStatus(f.reason, "%s rejects %s", f.name, c.ID())
	}
	return nil
}

// fakeScorer scores a candidate by score(c), or fails with err.
type fakeScorer struct {
	name   string
	fields []string
	score  func(c *Candidate) float64
	err    error
}

func (s fakeScorer) Name() string     { return s.name }
func (s fakeScorer) Fields() []string { return s.fields }

func (s fakeScorer) Score(_ context.Context, _ *CycleState, _ *Job, c *Candidate) (float64, error) {
	if s.err != nil {
		return 0, s.err
	}
	return s.score(c), nil
}

// normalizingScorer scales its scores so that they sum to 1.
type normalizingScorer struct{ fakeScorer }

func (normalizingScorer) NormalizeScores(scores []float64) {
	var sum float64
	for _, s := range scores {
		sum += s
	}
	for i := range scores {
		scores[i] /= sum
	}
}

type fakePreFilter struct {
	name   string
	status *Status
}

func (p fakePreFilter) Name() string     { return p.name }
func (p fakePreFilter) Fields() []string { return nil }

func (p fakePreFilter) PreFilter(_ context.Context, s *CycleState, job *Job) *Status {
	s.Write("fakePreFilter/job", job.ID())
	return p.status
}

// stateFilter rejects a candidate unless the pre-filter stored the job ID.
type stateFilter struct{}

func (stateFilter) Name() string     { return "stateFilter" }
func (stateFilter) Fields() []string { return nil }

func (stateFilter) Filter(_ context.Context, s *CycleState, job *Job, _ *Candidate) *Status {
	if v, ok := s.Read("fakePreFilter/job"); !ok || v != job.ID() {
		return NewStatus(placement.NoNodeFound, "pre-filter state missing")
	}
	return nil
}

// mutatingFilter tries to change every candidate it sees. It leaves memory
// alone so the scorer still ranks the candidates as given.
type mutatingFilter struct{}

func (mutatingFilter) Name() string     { return "mutatingFilter" }
func (mutatingFilter) Fields() []string { return nil }

func (mutatingFilter) Filter(_ context.Context, _ *CycleState, _ *Job, c *Candidate) *Status {
	c.CPUPercent = -1
	c.CSIDrivers = nil
	c.BaseResources.ID = "changed"
	return nil
}

func byMemory() fakeScorer {
	return fakeScorer{name: "byMemory", score: func(c *Candidate) float64 { return c.AvailableMem }}
}

// unboundedScorer is byMemory without the score limit.
type unboundedScorer struct{ fakeScorer }

func (unboundedScorer) UnboundedScore() {}

func cand(id string, mem float64) Candidate {
	return Candidate{BaseResources: placement.BaseResources{ID: id, AvailableMem: mem}}
}

func ids(set ...string) map[string]bool {
	m := make(map[string]bool, len(set))
	for _, s := range set {
		m[s] = true
	}
	return m
}

func mustNew(t *testing.T, p Profile) *Framework {
	t.Helper()
	fw, err := New(p)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return fw
}

func status(t *testing.T, err error) placement.NegativeSchedulingStatus {
	t.Helper()
	var se placement.SchedulingError
	if !errors.As(err, &se) {
		t.Fatalf("expected a SchedulingError, got %v", err)
	}
	return se.NegativeSchedulingStatus
}

func TestNew_Validation(t *testing.T) {
	a := fakeFilter{name: "a"}
	s := byMemory()
	tests := []struct {
		name    string
		profile Profile
		wantErr bool
	}{
		{"valid", Profile{Filters: []FilterPlugin{a}, Scorers: []WeightedScorer{{s, 1}}}, false},
		{"filters are optional", Profile{Scorers: []WeightedScorer{{s, 0.5}}}, false},
		{"no scorer", Profile{Filters: []FilterPlugin{a}}, true},
		{"duplicate filter", Profile{Filters: []FilterPlugin{a, a}, Scorers: []WeightedScorer{{s, 1}}}, true},
		{"duplicate scorer", Profile{Scorers: []WeightedScorer{{s, 1}, {s, 2}}}, true},
		{
			"duplicate pre-filter",
			Profile{PreFilters: []PreFilterPlugin{fakePreFilter{name: "p"}, fakePreFilter{name: "p"}},
				Scorers: []WeightedScorer{{s, 1}}},
			true,
		},
		{
			"same name in different extension points",
			Profile{Filters: []FilterPlugin{fakeFilter{name: "byMemory"}}, Scorers: []WeightedScorer{{s, 1}}},
			false,
		},
		{"zero weight", Profile{Scorers: []WeightedScorer{{s, 0}}}, true},
		{"negative weight", Profile{Scorers: []WeightedScorer{{s, -1}}}, true},
		{"NaN weight", Profile{Scorers: []WeightedScorer{{s, math.NaN()}}}, true},
		{"infinite weight", Profile{Scorers: []WeightedScorer{{s, math.Inf(1)}}}, true},
		{"unbounded scorer alone", Profile{Scorers: []WeightedScorer{{unboundedScorer{s}, 1}}}, false},
		{
			"unbounded scorer with another",
			Profile{Scorers: []WeightedScorer{{fakeScorer{name: "other"}, 1}, {unboundedScorer{s}, 1}}},
			true,
		},
		{"nil filter", Profile{Filters: []FilterPlugin{nil}, Scorers: []WeightedScorer{{s, 1}}}, true},
		{"nil scorer", Profile{Scorers: []WeightedScorer{{nil, 1}}}, true},
		{"empty name", Profile{Filters: []FilterPlugin{fakeFilter{}}, Scorers: []WeightedScorer{{s, 1}}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(tt.profile)
			if (err != nil) != tt.wantErr {
				t.Errorf("New() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestFields_SortedUnionWithID(t *testing.T) {
	fw := mustNew(t, Profile{
		PreFilters: []PreFilterPlugin{fakePreFilter{name: "p"}},
		Filters: []FilterPlugin{
			fakeFilter{name: "a", fields: []string{"vcpus", "memory"}},
			fakeFilter{name: "b", fields: []string{"memory", "virtualization"}},
		},
		Scorers: []WeightedScorer{{fakeScorer{name: "s", fields: []string{"cpu_percent", "_id"}}, 1}},
	})
	want := []string{"_id", "cpu_percent", "memory", "vcpus", "virtualization"}
	if got := fw.Fields(); !slices.Equal(got, want) {
		t.Errorf("Fields() = %v, want %v", got, want)
	}

	// Callers must not be able to change the framework's list.
	fw.Fields()[0] = "mutated"
	if got := fw.Fields(); !slices.Equal(got, want) {
		t.Errorf("Fields() after caller mutation = %v, want %v", got, want)
	}
}

func TestCalculate_NoCandidates(t *testing.T) {
	fw := mustNew(t, Profile{
		PreFilters: []PreFilterPlugin{fakePreFilter{name: "p", status: NewStatus(placement.NoNodeFound, "")}},
		Scorers:    []WeightedScorer{{byMemory(), 1}},
	})
	_, err := fw.Calculate(Job{}, nil)
	if got := status(t, err); got != placement.TargetClusterNotActive {
		t.Errorf("status = %v, want TargetClusterNotActive", got)
	}
}

func TestCalculate_PreFilterRejects(t *testing.T) {
	fw := mustNew(t, Profile{
		PreFilters: []PreFilterPlugin{fakePreFilter{name: "p", status: NewStatus(placement.NoNodeFound, "no")}},
		Scorers:    []WeightedScorer{{byMemory(), 1}},
	})
	_, err := fw.Calculate(Job{}, []Candidate{cand("c1", 1)})
	if got := status(t, err); got != placement.NoNodeFound {
		t.Errorf("status = %v, want NoNodeFound", got)
	}
}

func TestCalculate_CycleStateReachesFilters(t *testing.T) {
	fw := mustNew(t, Profile{
		PreFilters: []PreFilterPlugin{fakePreFilter{name: "p"}},
		Filters:    []FilterPlugin{stateFilter{}},
		Scorers:    []WeightedScorer{{byMemory(), 1}},
	})
	job := Job{BaseResources: placement.BaseResources{ID: "job"}}
	if _, err := fw.Calculate(job, []Candidate{cand("c1", 1)}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCalculate_StopsAtFirstRejection(t *testing.T) {
	var second atomic.Int64
	fw := mustNew(t, Profile{
		Filters: []FilterPlugin{
			fakeFilter{name: "first", reason: placement.NoActiveClusterWithCapacity, reject: ids("c1")},
			fakeFilter{name: "second", calls: &second},
		},
		Scorers: []WeightedScorer{{byMemory(), 1}},
	})
	got, err := fw.Calculate(Job{}, []Candidate{cand("c1", 100), cand("c2", 1)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.ID() != "c2" {
		t.Errorf("chose %s, want c2", got.ID())
	}
	if n := second.Load(); n != 1 {
		t.Errorf("second filter ran %d times, want 1", n)
	}
}

func TestCalculate_ReturnsOriginalCandidateUnchanged(t *testing.T) {
	fw := mustNew(t, Profile{
		Filters: []FilterPlugin{mutatingFilter{}},
		Scorers: []WeightedScorer{{byMemory(), 1}},
	})
	c1 := Candidate{
		BaseResources: placement.BaseResources{ID: "c1", AvailableMem: 10, Virtualization: []string{"docker"}},
		Constraints:   []Constraints{{placement.GenericConstraints{Type: "direct", Cluster: "x"}}},
		CSIDrivers:    []string{"nfs"},
		Volumes:       []VolumeSpec{{VolumeID: "v"}},
	}
	candidates := []Candidate{c1, cand("c2", 5)}
	before := slices.Clone(candidates)

	got, err := fw.Calculate(Job{}, candidates)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(got, c1) {
		t.Errorf("Calculate() = %+v, want %+v", got, c1)
	}
	if !reflect.DeepEqual(candidates, before) {
		t.Errorf("candidates changed: %+v, want %+v", candidates, before)
	}
}

func TestCalculate_WeightedScores(t *testing.T) {
	// c1 has more memory, c2 more CPU. The weights decide.
	c1 := Candidate{BaseResources: placement.BaseResources{ID: "c1", AvailableMem: 10, AvailableCPU: 1}}
	c2 := Candidate{BaseResources: placement.BaseResources{ID: "c2", AvailableMem: 1, AvailableCPU: 4}}
	byCPU := fakeScorer{name: "byCPU", score: func(c *Candidate) float64 { return c.AvailableCPU }}

	tests := []struct {
		memWeight, cpuWeight float64
		want                 string
	}{
		{1, 1, "c1"}, // 11 vs 5
		{1, 4, "c2"}, // 14 vs 17
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%v/%v", tt.memWeight, tt.cpuWeight), func(t *testing.T) {
			fw := mustNew(t, Profile{Scorers: []WeightedScorer{{byMemory(), tt.memWeight}, {byCPU, tt.cpuWeight}}})
			got, err := fw.Calculate(Job{}, []Candidate{c1, c2})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.ID() != tt.want {
				t.Errorf("chose %s, want %s", got.ID(), tt.want)
			}
		})
	}
}

func TestCalculate_NormalizesBeforeWeighting(t *testing.T) {
	// Raw memory would make c1 win by far. Normalised to a share of the
	// total it is worth at most 1, so the CPU scorer decides.
	c1 := Candidate{BaseResources: placement.BaseResources{ID: "c1", AvailableMem: 1000, AvailableCPU: 1}}
	c2 := Candidate{BaseResources: placement.BaseResources{ID: "c2", AvailableMem: 10, AvailableCPU: 3}}
	byCPU := fakeScorer{name: "byCPU", score: func(c *Candidate) float64 { return c.AvailableCPU }}

	fw := mustNew(t, Profile{Scorers: []WeightedScorer{{normalizingScorer{byMemory()}, 1}, {byCPU, 1}}})
	got, err := fw.Calculate(Job{}, []Candidate{c1, c2})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.ID() != "c2" {
		t.Errorf("chose %s, want c2", got.ID())
	}
}

func TestCalculate_ScoreErrorIsNotASchedulingError(t *testing.T) {
	for _, scoreErr := range []error{
		errors.New("boom"),
		placement.SchedulingError{NegativeSchedulingStatus: placement.NoNodeFound},
	} {
		t.Run(scoreErr.Error(), func(t *testing.T) {
			fw := mustNew(t, Profile{Scorers: []WeightedScorer{{fakeScorer{name: "broken", err: scoreErr}, 1}}})
			_, err := fw.Calculate(Job{}, []Candidate{cand("c1", 1)})
			if err == nil {
				t.Fatal("expected an error")
			}
			var se placement.SchedulingError
			if errors.As(err, &se) {
				t.Errorf("score error surfaced as SchedulingError: %v", err)
			}
		})
	}
}

func TestCalculate_ScoreRange(t *testing.T) {
	tests := []struct {
		name    string
		scorer  ScorePlugin
		mem     float64
		wantErr bool
	}{
		{"lower bound", byMemory(), 0, false},
		{"upper bound", byMemory(), 100, false},
		{"below", byMemory(), -0.5, true},
		{"above", byMemory(), 100.5, true},
		{"NaN", byMemory(), math.NaN(), true},
		{"raw score above, normalised within", normalizingScorer{byMemory()}, 5000, false},
		{"unbounded", unboundedScorer{byMemory()}, 5000, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fw := mustNew(t, Profile{Scorers: []WeightedScorer{{tt.scorer, 1}}})
			_, err := fw.Calculate(Job{}, []Candidate{cand("c1", tt.mem)})
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
			var se placement.SchedulingError
			if errors.As(err, &se) {
				t.Errorf("range violation surfaced as SchedulingError: %v", err)
			}
		})
	}
}

func TestSummarize(t *testing.T) {
	fw := mustNew(t, Profile{
		Filters: []FilterPlugin{fakeFilter{name: "a"}, fakeFilter{name: "b"}, fakeFilter{name: "c"}},
		Scorers: []WeightedScorer{{byMemory(), 1}},
	})
	got := fw.summarize([]rejection{{filter: 2}, {filter: 0}, {filter: 2}})
	if want := "0/3 candidates fit (rejected by a: 1, c: 2)"; got != want {
		t.Errorf("summarize = %q, want %q", got, want)
	}
}

// TestCalculate_TiesMatchSortFunc checks the tie-breaking contract: among
// equal totals, the framework picks what slices.SortFunc on the candidates
// themselves would leave last. Lengths above 12 take pdqsort's non-insertion
// path, where equal elements move around.
func TestCalculate_TiesMatchSortFunc(t *testing.T) {
	fw := mustNew(t, Profile{Scorers: []WeightedScorer{{byMemory(), 1}}})
	for n := 1; n <= 80; n++ {
		candidates := make([]Candidate, n)
		for i := range candidates {
			// Few distinct values so most candidates tie with others.
			candidates[i] = cand(strconv.Itoa(i), float64((i*7)%3))
		}
		want := slices.Clone(candidates)
		slices.SortFunc(want, func(a, b Candidate) int { return cmp.Compare(a.AvailableMem, b.AvailableMem) })

		got, err := fw.Calculate(Job{}, candidates)
		if err != nil {
			t.Fatalf("n=%d: unexpected error: %v", n, err)
		}
		if got.ID() != want[n-1].ID() {
			t.Errorf("n=%d: chose %s, want %s", n, got.ID(), want[n-1].ID())
		}
	}
}

func TestFailureReason(t *testing.T) {
	generic := placement.NoActiveClusterWithCapacity
	gpu := func(reject ...string) fakeFilter {
		return fakeFilter{name: "gpu", reason: placement.NoGpuCapacity, reject: ids(reject...)}
	}
	mem := func(reject ...string) fakeFilter {
		return fakeFilter{name: "mem", reason: generic, reject: ids(reject...)}
	}
	node := func(reject ...string) fakeFilter {
		return fakeFilter{name: "node", reason: placement.NoNodeFound, reject: ids(reject...)}
	}

	tests := []struct {
		name    string
		filters []FilterPlugin
		want    placement.NegativeSchedulingStatus
	}{
		{"only generic rejections", []FilterPlugin{mem("c1", "c2", "c3"), gpu()}, generic},
		{"one candidate fails only on GPUs", []FilterPlugin{mem("c1", "c3"), gpu("c1", "c2", "c3")}, placement.NoGpuCapacity},
		{"every GPU miss also misses memory", []FilterPlugin{mem("c1", "c2", "c3"), gpu("c1", "c2", "c3")}, generic},
		{"two specific filters on each candidate", []FilterPlugin{node("c1", "c2", "c3"), gpu("c1", "c2", "c3")}, generic},
		{"majority wins", []FilterPlugin{node("c1"), gpu("c2", "c3")}, placement.NoGpuCapacity},
		// NoNodeFound (5) sorts before NoGpuCapacity (6).
		{"tie goes to the lowest status", []FilterPlugin{node("c1"), gpu("c2"), mem("c3")}, placement.NoNodeFound},
	}
	candidates := []Candidate{cand("c1", 1), cand("c2", 1), cand("c3", 1)}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, order := range permutations(tt.filters) {
				fw := mustNew(t, Profile{Filters: order, Scorers: []WeightedScorer{{byMemory(), 1}}})
				_, err := fw.Calculate(Job{}, candidates)
				if got := status(t, err); got != tt.want {
					t.Errorf("order %v: status = %v, want %v", names(order), got, tt.want)
				}
			}
		})
	}
}

func names(filters []FilterPlugin) []string {
	out := make([]string, len(filters))
	for i, f := range filters {
		out[i] = f.Name()
	}
	return out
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

// TestCalculate_Concurrent runs many cycles on one Framework at once. Run it
// with -race to catch shared state between cycles.
func TestCalculate_Concurrent(t *testing.T) {
	fw := mustNew(t, Profile{
		PreFilters: []PreFilterPlugin{fakePreFilter{name: "p"}},
		Filters: []FilterPlugin{
			stateFilter{},
			fakeFilter{name: "mem", reason: placement.NoActiveClusterWithCapacity, reject: ids("c0")},
		},
		Scorers: []WeightedScorer{{normalizingScorer{byMemory()}, 1}},
	})
	candidates := []Candidate{cand("c0", 100), cand("c1", 1), cand("c2", 50), cand("c3", 3)}

	var wg sync.WaitGroup
	for g := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			job := Job{BaseResources: placement.BaseResources{ID: strconv.Itoa(g)}}
			for range 50 {
				got, err := fw.Calculate(job, candidates)
				if err != nil {
					t.Errorf("unexpected error: %v", err)
					return
				}
				if got.ID() != "c2" {
					t.Errorf("chose %s, want c2", got.ID())
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestCycleState(t *testing.T) {
	s := NewCycleState()
	if _, ok := s.Read("k"); ok {
		t.Error("empty state returned a value")
	}
	s.Write("k", 42)
	if v, ok := s.Read("k"); !ok || v != 42 {
		t.Errorf("Read(k) = %v, %v, want 42, true", v, ok)
	}
}
