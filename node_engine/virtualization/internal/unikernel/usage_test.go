package unikernel

import (
	"os"
	"runtime"
	"sync"
	"testing"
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
