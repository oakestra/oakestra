package model

import "time"

// Usage is what a runtime has counted for one instance up to now. A figure that could
// not be read is nil.
type Usage struct {
	Sname    string
	Instance int
	// At is when it was read. Each runtime is read on its own, so that one which answers
	// late does not change the time span of another's figures.
	At time.Time
	// Incarnation tells one run of the instance from the next, which counts from zero.
	Incarnation uint64
	// CPUTime is the CPU time the instance has used, summed over all CPUs.
	CPUTime     *time.Duration
	MemoryBytes *uint64
}
