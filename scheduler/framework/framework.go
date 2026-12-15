package framework

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"scheduler/calculate/schedulers/placement"
	"scheduler/logger"
	"slices"
	"strings"
)

// WeightedScorer pairs a score plugin with the weight its scores are
// multiplied by before they are summed.
type WeightedScorer struct {
	Plugin ScorePlugin
	Weight float64
}

// Profile lists the plugins that make up one scheduling algorithm. Filters
// run in the given order, but the order affects neither which candidates
// pass nor the reported failure reason, only how soon a candidate is dropped.
type Profile struct {
	PreFilters []PreFilterPlugin
	Filters    []FilterPlugin
	Scorers    []WeightedScorer
}

// Framework runs a Profile. It implements
// placement.Algorithm[Resources, Resources] and is safe for concurrent use as
// long as its plugins are.
type Framework struct {
	preFilters []PreFilterPlugin
	filters    []FilterPlugin
	scorers    []WeightedScorer
	fields     []string
}

var _ placement.Algorithm[Resources, Resources] = (*Framework)(nil)

// New validates p and builds a Framework from it. A plugin may appear in more
// than one extension point, but a name may appear only once within each.
func New(p Profile) (*Framework, error) {
	if len(p.Scorers) == 0 {
		return nil, errors.New("framework: profile has no score plugin")
	}

	var all []Plugin
	if err := checkPlugins("pre-filter", p.PreFilters, &all); err != nil {
		return nil, err
	}
	if err := checkPlugins("filter", p.Filters, &all); err != nil {
		return nil, err
	}
	scorePlugins := make([]ScorePlugin, len(p.Scorers))
	for i, s := range p.Scorers {
		scorePlugins[i] = s.Plugin
	}
	if err := checkPlugins("score", scorePlugins, &all); err != nil {
		return nil, err
	}
	for _, s := range p.Scorers {
		// The negated comparison also rejects NaN.
		if !(s.Weight > 0) || math.IsInf(s.Weight, 1) {
			return nil, fmt.Errorf("framework: score plugin %s has weight %v, want a finite positive number",
				s.Plugin.Name(), s.Weight)
		}
		if _, ok := s.Plugin.(UnboundedScorer); ok && len(p.Scorers) > 1 {
			return nil, fmt.Errorf("framework: score plugin %s is unbounded and cannot be combined with other scorers",
				s.Plugin.Name())
		}
	}

	fields := []string{"_id"}
	for _, pl := range all {
		fields = append(fields, pl.Fields()...)
	}
	slices.Sort(fields)

	return &Framework{
		preFilters: slices.Clone(p.PreFilters),
		filters:    slices.Clone(p.Filters),
		scorers:    slices.Clone(p.Scorers),
		fields:     slices.Compact(fields),
	}, nil
}

// MustNew is New for profiles fixed at compile time, where an error is a
// programming mistake. It panics instead of returning it.
func MustNew(p Profile) *Framework {
	f, err := New(p)
	if err != nil {
		panic(err)
	}
	return f
}

func checkPlugins[P Plugin](point string, plugins []P, all *[]Plugin) error {
	seen := make(map[string]struct{}, len(plugins))
	for _, pl := range plugins {
		// Calling Name below would panic, and a nil plugin is always a
		// profile mistake, so report it as one.
		if any(pl) == nil {
			return fmt.Errorf("framework: nil %s plugin", point)
		}
		name := pl.Name()
		if name == "" {
			return fmt.Errorf("framework: %s plugin %T has no name", point, pl)
		}
		if _, dup := seen[name]; dup {
			return fmt.Errorf("framework: %s plugin %s listed twice", point, name)
		}
		seen[name] = struct{}{}
		*all = append(*all, pl)
	}
	return nil
}

// Fields returns the sorted Resource Abstractor fields the profile's plugins
// read, plus _id, which is needed to report the chosen candidate.
func (f *Framework) Fields() []string { return slices.Clone(f.fields) }

// JobData returns an empty job to decode the incoming request into.
func (f *Framework) JobData() Resources { return Resources{} }

// Calculate returns the best candidate for job, unchanged. When nothing fits
// it returns a placement.SchedulingError; any other error means a plugin
// failed.
func (f *Framework) Calculate(job Job, candidates []Candidate) (Candidate, error) {
	i, err := f.Select(context.Background(), job, candidates)
	if err != nil {
		return Candidate{}, err
	}
	return candidates[i], nil
}

// Select runs one scheduling cycle and returns the index of the chosen
// candidate. Callers that schedule a type of their own convert it to
// Resources and use the index to return their original value.
func (f *Framework) Select(ctx context.Context, job Job, candidates []Candidate) (int, error) {
	if len(candidates) == 0 {
		return -1, placement.SchedulingError{NegativeSchedulingStatus: placement.TargetClusterNotActive}
	}

	state := NewCycleState()
	for _, pl := range f.preFilters {
		if st := pl.PreFilter(ctx, state, &job); st != nil {
			logger.DebugLogger("Job %s rejected by %s: %v", job.ID(), pl.Name(), st)
			return -1, placement.SchedulingError{NegativeSchedulingStatus: st.Reason}
		}
	}

	// Plugins get pointers into this shallow copy, so a plugin that assigns to
	// a field still cannot change the caller's candidates.
	work := slices.Clone(candidates)
	feasible := make([]int, 0, len(work))
	rejections := make([]rejection, len(work))
	for i := range work {
		if r, ok := f.runFilters(ctx, state, &job, &work[i], 0); ok {
			rejections[i] = r
		} else {
			feasible = append(feasible, i)
		}
	}
	if len(feasible) == 0 {
		reason := f.failureReason(ctx, state, &job, work, rejections)
		logger.InfoLogger("Job %s: %s, reporting %s",
			job.ID(), f.summarize(rejections), placement.NegativeSchedulingStatusName[reason])
		return -1, placement.SchedulingError{NegativeSchedulingStatus: reason}
	}

	totals := make([]float64, len(feasible))
	scores := make([]float64, len(feasible))
	for _, ws := range f.scorers {
		for j, i := range feasible {
			s, err := ws.Plugin.Score(ctx, state, &job, &work[i])
			if err != nil {
				return -1, scoreError(ws.Plugin.Name(), err)
			}
			scores[j] = s
		}
		if n, ok := ws.Plugin.(ScoreNormalizer); ok {
			n.NormalizeScores(scores)
		}
		if _, ok := ws.Plugin.(UnboundedScorer); !ok {
			for j, s := range scores {
				// Negated so that NaN fails too.
				if !(s >= MinScore && s <= MaxScore) {
					return -1, fmt.Errorf("score plugin %s: score %v for candidate %s is outside %v to %v",
						ws.Plugin.Name(), s, work[feasible[j]].ID(), MinScore, MaxScore)
				}
			}
		}
		for j := range totals {
			totals[j] += ws.Weight * scores[j]
		}
	}

	// Ties are broken by where pdqsort leaves equal elements, which depends
	// only on the input length and the comparison results. Sorting with the
	// same comparison as the original cpumemfit and taking the last element
	// therefore picks the same candidate among equals. A max scan would pick
	// the first or last of them instead and change placements.
	ranked := make([]scored, len(feasible))
	for j, i := range feasible {
		ranked[j] = scored{total: totals[j], index: i}
	}
	slices.SortFunc(ranked, func(a, b scored) int { return cmp.Compare(a.total, b.total) })
	return ranked[len(ranked)-1].index, nil
}

type scored struct {
	total float64
	index int
}

type rejection struct {
	filter int
	status *Status
}

// runFilters runs the filters from index start on and stops at the first
// rejection, which it returns with ok set.
func (f *Framework) runFilters(ctx context.Context, state *CycleState, job *Job, c *Candidate, start int) (rejection, bool) {
	for k := start; k < len(f.filters); k++ {
		pl := f.filters[k]
		if st := pl.Filter(ctx, state, job, c); st != nil {
			logger.DebugLogger("Candidate %s rejected by %s: %v", c.ID(), pl.Name(), st)
			return rejection{filter: k, status: st}, true
		}
	}
	return rejection{}, false
}

// summarize describes a cycle in which nothing fit, for example
// "0/5 candidates fit (rejected by CPUMemFit: 3, GPUFit: 2)". Each candidate
// counts once, for the first filter that rejected it.
func (f *Framework) summarize(rejections []rejection) string {
	counts := make([]int, len(f.filters))
	for _, r := range rejections {
		counts[r.filter]++
	}
	var parts []string
	for k, n := range counts {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%s: %d", f.filters[k].Name(), n))
		}
	}
	return fmt.Sprintf("0/%d candidates fit (rejected by %s)", len(rejections), strings.Join(parts, ", "))
}

// failureReason picks the status to report when every candidate was rejected.
// A candidate that only one filter rejects tells the user exactly what to
// change, so that filter's reason is reported if it is more specific than the
// generic one. To keep the answer independent of filter order, every filter
// is run on every candidate here, not just up to the first rejection. When
// candidates point at different specific reasons, the one most of them share
// wins, ties going to the lowest status value.
func (f *Framework) failureReason(
	ctx context.Context, state *CycleState, job *Job, work []Candidate, rejections []rejection,
) placement.NegativeSchedulingStatus {
	counts := make(map[placement.NegativeSchedulingStatus]int)
	for i := range work {
		first := rejections[i]
		if first.status.Reason == placement.NoActiveClusterWithCapacity {
			continue
		}
		// Filters before the first rejection already passed this candidate.
		if _, again := f.runFilters(ctx, state, job, &work[i], first.filter+1); again {
			continue
		}
		counts[first.status.Reason]++
	}

	best, bestCount := placement.NoActiveClusterWithCapacity, 0
	for reason, n := range counts {
		if n > bestCount || (n == bestCount && reason < best) {
			best, bestCount = reason, n
		}
	}
	return best
}

func scoreError(plugin string, err error) error {
	var se placement.SchedulingError
	if errors.As(err, &se) {
		// Flatten it: PerformSchedulingRequest would otherwise report a broken
		// scorer to the manager as a full cluster.
		return fmt.Errorf("score plugin %s: %v", plugin, err)
	}
	return fmt.Errorf("score plugin %s: %w", plugin, err)
}
