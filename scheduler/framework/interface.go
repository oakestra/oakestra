// Package framework runs a scheduling cycle as a chain of plugins, in the
// style of the Kubernetes scheduling framework: pre-filters look at the job,
// filters drop candidates that cannot run it, and scorers rank the rest.
//
// Plugins see the job and candidates through pointers so that large structs
// are not copied once per plugin and candidate. They must treat both as read
// only and keep no per-job state on themselves: one Framework serves many
// scheduling cycles at the same time. Per-job state belongs in CycleState.
package framework

import (
	"context"
	"fmt"
	"scheduler/calculate/schedulers/placement"
	"sync"
)

// Plugin is the part every plugin shares, whatever extension points it
// implements.
type Plugin interface {
	// Name identifies the plugin in profiles and logs.
	Name() string
	// Fields lists the Resource Abstractor fields the plugin reads from a
	// candidate. The framework asks the abstractor for the union of them.
	Fields() []string
}

// PreFilterPlugin checks the job once per cycle, before any candidate is
// looked at. A rejection fails the whole cycle with its reason.
type PreFilterPlugin interface {
	Plugin
	PreFilter(ctx context.Context, s *CycleState, job *Job) *Status
}

// FilterPlugin decides whether a single candidate can run the job. It returns
// nil when the candidate passes.
type FilterPlugin interface {
	Plugin
	Filter(ctx context.Context, s *CycleState, job *Job, c *Candidate) *Status
}

// MinScore and MaxScore bound what a ScorePlugin may return, after
// normalisation if it has any. Without a common range, weights would not mean
// the same thing for every plugin.
const (
	MinScore = 0.0
	MaxScore = 100.0
)

// ScorePlugin ranks a candidate that passed every filter. Higher is better.
// Scores outside MinScore to MaxScore are treated like an error.
// An error aborts the cycle and is not reported as a scheduling failure,
// since it means the scheduler is broken rather than the cluster full.
type ScorePlugin interface {
	Plugin
	Score(ctx context.Context, s *CycleState, job *Job, c *Candidate) (float64, error)
}

// ScoreNormalizer is implemented by a ScorePlugin whose raw scores need
// rescaling against the other candidates, for example relative to the best
// one. The framework calls it once per cycle with that plugin's scores, in
// candidate order, before weights are applied. It rescales in place.
type ScoreNormalizer interface {
	NormalizeScores(scores []float64)
}

// UnboundedScorer marks a ScorePlugin whose scores are not limited to MinScore
// to MaxScore. New only accepts one as the sole scorer of a profile, because
// its scores cannot be weighed against others.
type UnboundedScorer interface {
	ScorePlugin
	UnboundedScore()
}

// Status is a plugin's reason for rejecting a job or candidate.
type Status struct {
	// Reason is what the manager is told if no candidate is left.
	Reason placement.NegativeSchedulingStatus
	// Message explains the rejection in debug logs. It never reaches the
	// manager.
	Message string
}

// NewStatus builds a Status with a formatted message.
func NewStatus(reason placement.NegativeSchedulingStatus, format string, args ...any) *Status {
	return &Status{Reason: reason, Message: fmt.Sprintf(format, args...)}
}

func (s *Status) String() string {
	return fmt.Sprintf("%s: %s", placement.NegativeSchedulingStatusName[s.Reason], s.Message)
}

// CycleState carries data between plugins within one scheduling cycle, for
// example a value a pre-filter computes once and a filter reads per candidate.
// A new one is created for every Calculate call.
type CycleState struct {
	mu   sync.RWMutex
	data map[string]any
}

// NewCycleState returns an empty CycleState.
func NewCycleState() *CycleState {
	return &CycleState{data: make(map[string]any)}
}

// Read returns the value stored under key.
func (s *CycleState) Read(key string) (any, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.data[key]
	return v, ok
}

// Write stores value under key. Plugins should prefix keys with their name so
// they cannot collide.
func (s *CycleState) Write(key string, value any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = value
}
