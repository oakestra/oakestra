package plugins

import (
	"context"
	"math/rand/v2"
	"scheduler/framework"
	"slices"
)

// CPUMemSum scores a candidate by free CPU percentage plus free memory in MB,
// the ranking cpumemfit has always used. Memory dominates on any realistic
// node, and the result is not on the 0-100 scale the other scorers use, so it
// has to be the only scorer of a profile.
type CPUMemSum struct{}

func (CPUMemSum) Name() string     { return "CPUMemSum" }
func (CPUMemSum) Fields() []string { return []string{"cpu_percent", "memory"} }

// UnboundedScore implements framework.UnboundedScorer.
func (CPUMemSum) UnboundedScore() {}

func (CPUMemSum) Score(
	_ context.Context, _ *framework.CycleState, _ *framework.Job, c *framework.Candidate,
) (float64, error) {
	// Keep this exact expression: placements must match the original sort
	// bit for bit, including ties.
	return (100.0 - c.CPUPercent) + c.AvailableMem, nil
}

// CPUHeadroom scores a candidate by its idle CPU percentage, 0 to 100.
type CPUHeadroom struct{}

func (CPUHeadroom) Name() string     { return "CPUHeadroom" }
func (CPUHeadroom) Fields() []string { return []string{"cpu_percent"} }

func (CPUHeadroom) Score(
	_ context.Context, _ *framework.CycleState, _ *framework.Job, c *framework.Candidate,
) (float64, error) {
	// Multi-core usage can be reported above 100, and a stale report can be
	// negative. Clamp so one bad report cannot outweigh the other scorers.
	return min(max(100.0-c.CPUPercent, 0), 100), nil
}

// FreeMemory scores a candidate by its free memory relative to the candidate
// with the most, 0 to 100.
type FreeMemory struct{}

func (FreeMemory) Name() string     { return "FreeMemory" }
func (FreeMemory) Fields() []string { return []string{"memory"} }

func (FreeMemory) Score(
	_ context.Context, _ *framework.CycleState, _ *framework.Job, c *framework.Candidate,
) (float64, error) {
	return max(c.AvailableMem, 0), nil
}

func (FreeMemory) NormalizeScores(scores []float64) {
	if len(scores) == 0 {
		return
	}
	best := slices.Max(scores)
	for i := range scores {
		if best > 0 {
			scores[i] = scores[i] / best * 100
		} else {
			scores[i] = 0
		}
	}
}

// Random gives every candidate a uniformly random score, which makes the
// framework pick uniformly among the candidates that passed the filters.
type Random struct{}

func (Random) Name() string     { return "Random" }
func (Random) Fields() []string { return nil }

func (Random) Score(
	_ context.Context, _ *framework.CycleState, _ *framework.Job, _ *framework.Candidate,
) (float64, error) {
	return rand.Float64(), nil
}
