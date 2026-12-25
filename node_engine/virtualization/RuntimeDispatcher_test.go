package virtualization

import (
	"go_node_engine/model"
	virtrt "go_node_engine/virtualization/internal/runtime"
	"testing"
	"time"
)

type countingRuntime struct{ virtrt.Runtime }

func (countingRuntime) Usage() []model.Usage                                      { return []model.Usage{{Sname: "s"}} }
func (countingRuntime) ResourceMonitoring(time.Duration, func([]model.Resources)) {}

// Starting a runtime removes the containers it finds, so reading the usage starts none.
func TestUsageReadsOnlyStartedRuntimes(t *testing.T) {
	started := 0
	for _, name := range []string{"first", "second"} {
		virtrt.Register(name, func(virtrt.RuntimeInfo) virtrt.Runtime {
			started++
			return countingRuntime{}
		})
	}
	manager, err := NewRuntimeManager()
	if err != nil {
		t.Skipf("no runtime directories: %v", err)
	}

	if got := manager.Usage(); got != nil || started != 0 {
		t.Fatalf("usage = %v with %d runtimes started; want none", got, started)
	}
	manager.GetRuntime("first")
	manager.GetRuntime("first")
	if got := manager.Usage(); len(got) != 1 || started != 1 {
		t.Errorf("usage = %v with %d runtimes started; want one reading of one runtime", got, started)
	} else if got[0].At.IsZero() {
		t.Error("the reading has no time")
	}
}
