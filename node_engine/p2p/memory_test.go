package p2p

import (
	"go_node_engine/config"
	"go_node_engine/model"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// fakeMemory makes the machine report made-up memory figures: 64 GB in total, of which
// 16 GB are available. The rest is in use or held as buffers and cache.
func fakeMemory(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("made-up memory figures are read from /proc on Linux only")
	}
	proc := t.TempDir()
	meminfo := "MemTotal: 67108864 kB\nMemFree: 4194304 kB\nMemAvailable: 16777216 kB\n" +
		"Buffers: 1048576 kB\nCached: 10485760 kB\n"
	if err := os.WriteFile(filepath.Join(proc, "meminfo"), []byte(meminfo), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOST_PROC", proc)
}

// A node reports the machine's memory as its total and what is available as free.
func TestCapacityReportsTotalAndAvailableMemory(t *testing.T) {
	fakeMemory(t)
	c := &Controller{NodeUUID: "self"}

	got := c.localCapacity(nil)
	if got.MemoryMB != 65536 || got.FreeMemMB != 16384 || got.MemoryUsedPct != 75 {
		t.Errorf("memory = %d MB, %.0f MB free, %.2f%% used; want 65536, 16384, 75", got.MemoryMB, got.FreeMemMB, got.MemoryUsedPct)
	}
}

// What is in use is taken off once: a service that fits into the available memory is
// accepted.
func TestBidOffersAllAvailableMemory(t *testing.T) {
	fakeMemory(t)
	node := model.GetNodeInfo()
	technology := node.Technology
	node.Technology = []config.RuntimeType{model.CONTAINER_RUNTIME}
	t.Cleanup(func() { node.Technology = technology })
	c := &Controller{NodeUUID: "self"}

	resp := c.evaluateBid(BidRequest{Runtime: string(model.CONTAINER_RUNTIME), Memory: 12000})
	if !resp.Ok || resp.FreeMem != 16384 {
		t.Errorf("bid = %t with %.0f MB free; want accepted with 16384 (%s)", resp.Ok, resp.FreeMem, resp.Reason)
	}
}

// The first filter goes by the machine's memory, so the capabilities do not change with
// the load.
func TestCapabilitiesCarryTotalMemory(t *testing.T) {
	fakeMemory(t)

	if got := localCapabilities().MemoryMB; got != 65536 {
		t.Errorf("capabilities memory = %d MB; want 65536", got)
	}
}
