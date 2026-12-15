# Scheduler

The scheduler is the scheduling component of the Oakestra control plane.
It accepts deployment job requests in the form of SLAs and returns the appropriate
scheduling candidate (cluster or worker) on which the service should be scheduled.
If no appropriate candidate could be found a `NegativeSchedulingResult` is returned.

Placement rules are plugins (filters and scorers) that are combined into an algorithm, see
[Implementing new Scheduler behaviour](#implementing-new-scheduler-behaviour). If plugins don't
fit, an algorithm can also implement the interfaces in `calculate/schedulers/placement` directly.

## Taxonomy

- **Job**: Describes the resource requirements of a workload. Decoded from the incoming SLA payload.
- **Candidate**: Represents a cluster or worker node with available resources. Fetched from the ResourceAbstractor.
- **BaseResources**: A shared struct embedded by concrete `Job`/`Candidate` types that carries the common fields (`_id`, `virtualization`, `memory`, `vcpus`, `cpu_percent`, `vgpus`, `vram`, `gpu_vram_free`).
- **Algorithm**: A generic interface parameterised on `Job` and `Candidate` types that runs the placement logic.
- **Plugin**: A small unit of placement logic (pre-filter, filter or score) in `framework/`.
- **Profile**: The list of plugins, with score weights, that makes up one algorithm. `framework.Framework` runs a profile and implements `Algorithm`.

## Architecture

![fig](fig/scheduler-arch.drawio.svg)

1. The API module receives deployment job requests.
2. These jobs are enqueued with asynq and stored in Redis.
3. To find placement candidates, a request is sent to the ResourceAbstractor.
4. The `Calculate` function is applied to the job and the list of candidates. The fields requested
   from the ResourceAbstractor come from the algorithm's `Fields()`.
5. `Calculate` is implemented by the active `Algorithm` (currently `cpumemfit.Scheduler`, a plugin profile).
6. The chosen candidate is reported to the Manager so the job can be dispatched.

## Interfacing with the Scheduler

The scheduler exposes an API endpoint at `[API_PORT]:/api/calculate/deploy`.
`API_PORT` must be set in the docker-compose file and the port must be exposed.

The scheduler sends the result back to `[MANAGER_URL]:[MANAGER_PORT]/api/result/deploy`.
`MANAGER_URL` and `MANAGER_PORT` must be set as environment variables.

## Implementing new Scheduler behaviour

There are two ways to add placement behaviour:

1. **Plugins (recommended).** Write small filter and score plugins, or reuse the built-in ones,
   and combine them in a `framework.Profile`. The framework in `framework/` runs the cycle,
   picks the failure reason and builds the Resource Abstractor query for you.
2. **Implementing `placement.Algorithm` directly.** Use this if the framework does not fit, for
   example because the algorithm needs its own `Job` and `Candidate` types. See
   [Implementing an algorithm directly](#implementing-an-algorithm-directly).

### Scheduling cycle

A `framework.Framework` runs one cycle per job, in this order:

1. **PreFilter** (`PreFilterPlugin`): looks at the job once. A rejection fails the whole cycle.
2. **Filter** (`FilterPlugin`): runs per candidate. A candidate that any filter rejects is dropped.
3. **Score** (`ScorePlugin`): runs for every candidate that passed all filters. Higher is better.
   A score plugin may also implement `ScoreNormalizer.NormalizeScores`, which the framework calls
   once per cycle with that plugin's scores (in candidate order) to rescale them in place, for
   example relative to the best candidate. Normalisation runs before the weight is applied.
   The final score must be between 0 and 100, anything else aborts the cycle like a score error.
   A plugin that cannot keep to that range implements `UnboundedScorer` and has to be the only
   scorer in its profile.
4. The weighted scores of all scorers are summed and the candidate with the highest total wins.
   Which of several tied candidates wins is not defined.

If there are no candidates, the cycle returns `TargetClusterNotActive`. A pre-filter or filter
rejection returns a `Status` with a `placement.NegativeSchedulingStatus` reason. A score plugin
that returns an error aborts the cycle with that error. It is not reported to the manager as a
scheduling failure, because it means the scheduler is broken, not that the cluster is full.

Plugins receive pointers to the job and candidate. They must treat them as read only and keep no
per-job state on themselves, since one `Framework` serves many cycles concurrently. State that
plugins share within a cycle (for example a value a pre-filter computes once) goes into the
`CycleState` passed to every call, ideally under a key prefixed with the plugin name.

### Built-in plugins

All live in `framework/plugins`. The jobs and candidates they see are `framework.Resources`, which
extends `placement.BaseResources` with `constraints`, `csi_drivers` and `volumes`.

| Plugin | Type | Reads | Rejection reason / score | Used by |
|---|---|---|---|---|
| `VirtualizationMatch` | Filter | `virtualization` | `NoActiveClusterWithCapacity` if the job's runtime is not offered | `cpumemfit`, `random` |
| `CPUMemFit` | Filter | `memory`, `vcpus` | `NoActiveClusterWithCapacity` if vCPUs or memory are too low | `cpumemfit`, `random` |
| `CSIDriverFit` | Filter | `csi_drivers` | `NoActiveClusterWithCapacity` if a volume's CSI driver is missing | `cpumemfit` |
| `GPUFit` | Filter | `gpu_vram_free`, `vgpus`, `vram` | `NoGpuCapacity` if there are not enough GPUs with enough free VRAM (see [GPU requirements](#gpu-requirements)) | `cpumemfit`, `random` |
| `CPUMemSum` | Score | `cpu_percent`, `memory` | `(100 - cpu_percent) + free memory in MB`. Not on the 0-100 scale, memory dominates | `cpumemfit` |
| `Random` | Score | none | uniform random in [0, 1) | `random` |
| `CPUHeadroom` | Score | `cpu_percent` | idle CPU, clamped to 0-100 | nothing yet |
| `FreeMemory` | Score | `memory` | free memory normalised to 0-100 against the best candidate | nothing yet |

`CPUHeadroom` and `FreeMemory` are available for new profiles but no scheduler uses them yet.
`CPUMemSum` is not on the 0-100 scale (it is an `UnboundedScorer`), so `framework.New` rejects a
profile that combines it with another scorer.
Combine `CPUHeadroom` and `FreeMemory` with each other, using weights, instead.

### Writing a plugin

A plugin implements `Plugin` (`Name` and `Fields`) plus one or more extension point interfaces from
`framework/interface.go`. `Fields` lists the Resource Abstractor fields the plugin reads from a
candidate, using their JSON names. A filter returns `nil` to accept a candidate, or a `Status` to
reject it. Example of a filter that skips candidates that are already busy:

```go
package plugins

import (
	"context"
	"scheduler/calculate/schedulers/placement"
	"scheduler/framework"
)

// CPULoadBelow rejects candidates whose CPU usage is at or above Max percent.
type CPULoadBelow struct{ Max float64 }

func (CPULoadBelow) Name() string     { return "CPULoadBelow" }
func (CPULoadBelow) Fields() []string { return []string{"cpu_percent"} }

func (p CPULoadBelow) Filter(
	_ context.Context, _ *framework.CycleState, _ *framework.Job, c *framework.Candidate,
) *framework.Status {
	if c.CPUPercent < p.Max {
		return nil
	}
	return framework.NewStatus(placement.NoActiveClusterWithCapacity,
		"cpu at %.0f%%, limit %.0f%%", c.CPUPercent, p.Max)
}
```

Add every new plugin to the `pluginsUnderTest` list in `framework/plugins/fields_test.go`. The test there
fails if a plugin reads a candidate field it does not list in `Fields`.

`Status.Message` only appears in debug logs. `Status.Reason` is what the manager can be told, so
pick the most specific one that applies. Use `framework.NewStatus` to build a `Status`.

### Assembling a profile

A `framework.Profile` lists the pre-filters, filters and weighted scorers of one algorithm.
`framework.New` validates it (at least one scorer, no nil or unnamed plugins, no duplicate name
within an extension point, finite positive weights, an unbounded scorer only on its own) and returns a `*framework.Framework`, which
implements `placement.Algorithm[framework.Resources, framework.Resources]`.

```go
fw, err := framework.New(framework.Profile{
	Filters: []framework.FilterPlugin{
		plugins.VirtualizationMatch{},
		plugins.CPUMemFit{},
		plugins.GPUFit{},
		plugins.CPULoadBelow{Max: 90},
	},
	Scorers: []framework.WeightedScorer{
		{Plugin: plugins.CPUHeadroom{}, Weight: 1},
		{Plugin: plugins.FreeMemory{}, Weight: 2},
	},
})
```

Profiles are currently defined in Go. `cpumemfit` and `random` each wrap one in a `Scheduler` type
(see `profile()` in their packages), which keeps `cmd/tasks.go` unaware of the framework. To
activate a profile, wrap it the same way, or use the `*Framework` directly, and set it as
`activeScheduler` in `cmd/tasks.go`:

```go
var activeScheduler = cpumemfit.Scheduler{}
```

`random.Scheduler` shows how to use a framework with its own job and candidate types: it converts
them to `framework.Resources`, calls `Framework.Select`, which returns the index of the chosen
candidate, and returns its original value.

### Failure reason

When every candidate is rejected, the reason reported to the manager is chosen as follows:

- A reason other than the generic `NoActiveClusterWithCapacity` is only counted for a candidate
  if exactly one filter rejects it, since then that reason tells the user what to change.
  To make this independent of filter order, all filters are run on every candidate for this.
- The specific reason shared by most candidates wins, ties going to the lowest status value.
- If no candidate has a specific reason, `NoActiveClusterWithCapacity` is reported.

The scheduler also logs a summary at info level, for example
`Job x: 0/5 candidates fit (rejected by CPUMemFit: 3, GPUFit: 2), reporting NoGpuCapacity`. Each
candidate counts once there, for the first filter that rejected it.

So one candidate that fits apart from its GPUs is enough to report `NoGpuCapacity`, even if others
also lack memory. If every candidate lacks something besides GPUs, the generic reason is reported.
Pre-filter rejections are reported as they are.

### Resource Abstractor query

`Framework.Fields()` returns the sorted union of `Fields()` over all plugins, plus `_id`.
`PerformSchedulingRequest` sends it as the `resources` parameter of the Resource Abstractor request.
The abstractor always returns its canonical fields (`CANONICAL_RESOURCES` in
`resource-abstractor/db/candidates_db.py`) and adds the requested ones. List every field a plugin
reads: one that is neither canonical nor requested arrives as a zero value. The query filter still comes from the job's `ResourceConstraints()`.

Algorithms that implement `Fields() []string` themselves are treated the same way. For
hand-written algorithms that do not, `getInterestedResources` falls back to reflection and asks
for every `json`-tagged field of the candidate type (including embedded structs).

### Implementing an algorithm directly

An algorithm can also implement `Job`, `Candidate`, and `Algorithm[J, C]` from
`calculate/schedulers/placement`, without the framework.

Create a struct that embeds `placement.BaseResources` to inherit the common fields:

```go
type Resources struct {
    placement.BaseResources
    Constraints []Constraints `json:"constraints"`
    // ... algorithm-specific fields
}

// ID returns the candidate or job identifier.
func (r Resources) ID() string { return r.BaseResources.ID }

// ResourceConstraints maps constraint names to values used to query the
// ResourceAbstractor (required by the Job interface).
func (r Resources) ResourceConstraints() map[string]string { ... }
```

Unless the algorithm implements `Fields()`, the struct must use `json` struct tags so that
`getInterestedResources` can build the field-projection list sent to the ResourceAbstractor.

If the `virtualization` field may arrive as a bare string rather than a `[]string`,
implement a custom `UnmarshalJSON` and call `placement.NormalizeVirtualization`.

```go
type Algorithm[J Job, C Candidate] interface {
    JobData() J                                  // returns an empty job used to decode the request payload
    Calculate(job J, candidates []C) (C, error)  // returns the best candidate, or a SchedulingError
}
```

- `JobData()` returns a zero-value `J` used as the unmarshal target for the incoming payload.
- `Calculate` receives the decoded job and the list of active candidates. Return a
  `placement.SchedulingError` with the appropriate `NegativeSchedulingStatus` when
  no suitable candidate exists. `placement.NoCapacityStatus` is a helper that picks between
  `NoGpuCapacity` and `NoActiveClusterWithCapacity` for hand-written algorithms. Plugin-based
  algorithms do not need it, the framework does this itself.
- Activate the algorithm by setting `activeScheduler` in `cmd/tasks.go`.

### Existing algorithms

| Package | Type | Behaviour |
|---|---|---|
| `calculate/schedulers/cpumemfit` | `Scheduler` | Plugin profile. Filters on virtualization type, CPU and memory, CSI driver availability and GPUs, then picks the candidate with the highest `CPUMemSum` score (most free CPU and memory). |
| `calculate/schedulers/random` | `Scheduler` | Plugin profile. Same filters except CSI drivers, then picks a qualifying candidate at random. |

## GPU requirements

`vgpus` and `vram` mean different things depending on the side. On a job they are what the
SLA asks for: a number of GPUs and the free VRAM in MiB that each of them needs. On a
candidate they are what is installed. Candidates also carry `gpu_vram_free`, the free VRAM
per GPU as reported by `nvidia-smi`.

`MeetsGPURequirements` sorts the candidate's `gpu_vram_free` and checks that its `vgpus`-th
best GPU still has at least `vram` free. Some details:

- Only `docker` jobs are checked. For `crosvm`, `vgpus` is the number of virtio-gpu devices,
  which don't need a dedicated GPU, and unikernels don't use it at all.
- A job that sets `vram` but not `vgpus` asks for one GPU.
- Older NodeEngines and cluster managers don't send `gpu_vram_free`. For those we fall back
  to `vram / vgpus` per GPU and assume all of it is free, which is how they were scheduled
  before.

At the root, a cluster's `gpu_vram_free` is the element-wise max of its workers' sorted lists
(`aggregate_workers` in the cluster manager). Because `vram` is per GPU, the check above is
exact on that summary: the n-th entry is big enough only if some single worker has n GPUs that
fit. With a total instead, the root would add up GPUs from different workers. One worker at
`[8000]` and another at `[4000, 4000]` give `[8000, 4000]`, which would pass 2 GPUs with
12000 MiB in total although neither worker can run it.

The `GPUFit` plugin wraps this check. A hand-written algorithm can call `MeetsGPURequirements`
itself and use `placement.NoCapacityStatus` to pick the error when nothing fits. It returns
`NoGpuCapacity` if the GPUs were the only problem and `NoActiveClusterWithCapacity` otherwise.
