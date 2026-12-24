package unikernel

import (
	"go_node_engine/model"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestUnikernelUsageIsThatOfItsProcess(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	self, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	r := &UnikernelRuntime{channelLock: &sync.RWMutex{}, qemuDomains: map[string]*qemuDomain{
		"app.ns.vm.ns.instance.1": {Sname: "app.ns.vm.ns", Instance: 1, qemuProcess: self},
	}}

	got := r.Usage()
	if len(got) != 1 || got[0].Instance != 1 || got[0].CPUTime == nil || got[0].MemoryBytes == nil || *got[0].MemoryBytes == 0 {
		t.Errorf("usage = %+v; want the CPU time and memory of this process", got)
	}
}

// Removing a unikernel holds the lock for seconds. The reading is left out then, rather than
// keeping the other runtimes' readings waiting.
func TestUnikernelUsageDoesNotWaitForARemoval(t *testing.T) {
	r := &UnikernelRuntime{channelLock: &sync.RWMutex{}}
	r.channelLock.Lock()
	defer r.channelLock.Unlock()

	read := make(chan []model.Usage, 1)
	go func() { read <- r.Usage() }()

	select {
	case got := <-read:
		if len(got) != 0 {
			t.Errorf("usage = %+v; want none", got)
		}
	case <-time.After(time.Second):
		t.Error("reading the usage waits for the lock")
	}
}
