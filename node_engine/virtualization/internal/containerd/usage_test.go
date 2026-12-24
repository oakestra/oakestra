package containerd

import (
	"go_node_engine/util/taskid"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"
)

func writeCgroup(t *testing.T, base, id string, files map[string]string) {
	t.Helper()
	dir := filepath.Join(base, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestContainerUsage(t *testing.T) {
	taskID := taskid.Generate("app.ns.web.ns", 2)
	id := convertTaskIdToContainerId(taskID)
	for name, files := range map[string]struct{ v1Memory, v1CPU, v2 map[string]string }{
		"cgroup v2": {v2: map[string]string{"cpu.stat": "usage_usec 1500000\nuser_usec 1\n", "memory.current": "4096\n"}},
		"cgroup v1": {
			v1Memory: map[string]string{"memory.usage_in_bytes": "4096\n"},
			v1CPU:    map[string]string{"cpuacct.usage": "1500000000\n"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			bases := cgroupBases{v1Memory: t.TempDir(), v1CPU: t.TempDir(), v2: t.TempDir()}
			for base, content := range map[string]map[string]string{bases.v1Memory: files.v1Memory, bases.v1CPU: files.v1CPU, bases.v2: files.v2} {
				if content != nil {
					writeCgroup(t, base, id, content)
				}
			}

			// the second container has no cgroup
			got := containerUsage([]string{taskID, taskid.Generate("app.ns.db.ns", 0)}, bases)
			if len(got) != 1 || got[0].Sname != "app.ns.web.ns" || got[0].Instance != 2 || got[0].Incarnation == 0 {
				t.Fatalf("usage = %+v; want the one container with a cgroup", got)
			}
			if got[0].CPUTime == nil || *got[0].CPUTime != 1500*time.Millisecond {
				t.Errorf("cpu time = %v; want 1.5s", got[0].CPUTime)
			}
			if got[0].MemoryBytes == nil || *got[0].MemoryBytes != 4096 {
				t.Errorf("memory = %v; want 4096", got[0].MemoryBytes)
			}
		})
	}
}

// The same on a real cgroup v2, where the process of a container uses memory and CPU
// time. Needs the right to create cgroups.
func TestContainerUsageOnCgroupV2(t *testing.T) {
	taskID := taskid.Generate("usage-test-"+strconv.Itoa(os.Getpid()), 0)
	cgroup := filepath.Join(CGROUPV2_BASE_MEM, convertTaskIdToContainerId(taskID))
	if _, err := os.Stat(CGROUPV2_BASE_MEM); os.IsNotExist(err) {
		// removed last, so that the test leaves no cgroup behind
		t.Cleanup(func() { _ = os.Remove(CGROUPV2_BASE_MEM) })
	}
	if err := os.MkdirAll(cgroup, 0o755); err != nil {
		t.Skipf("cannot create a cgroup: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(cgroup) })
	if _, err := os.Stat(filepath.Join(cgroup, "memory.current")); err != nil {
		t.Skipf("no memory controller in the cgroup: %v", err)
	}

	process := exec.Command("sh", "-c", `echo $$ > "$0/cgroup.procs" && exec sh -c 'while :; do :; done'`, cgroup)
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = process.Process.Kill()
		_ = process.Wait()
	})
	time.Sleep(500 * time.Millisecond)

	got := containerUsage([]string{taskID}, defaultCgroupBases)
	if len(got) != 1 || got[0].CPUTime == nil || *got[0].CPUTime == 0 || got[0].MemoryBytes == nil || *got[0].MemoryBytes == 0 {
		t.Fatalf("usage = %+v; want CPU time and memory", got)
	}
}

// Reading the usage asks containerd nothing, so a container without a running task is
// not removed by it: there is no client to ask here.
func TestUsageOnlyReads(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("cgroups are Linux only")
	}
	taskID := taskid.Generate("app.ns.web.ns", 0)
	ended := make(chan bool)
	r := &ContainerRuntime{channelLock: &sync.RWMutex{}, killQueue: map[string]*chan bool{taskID: &ended}}

	if got := r.Usage(); len(got) != 0 {
		t.Errorf("usage = %+v; want none without a cgroup", got)
	}
	if len(r.killQueue) != 1 {
		t.Error("the container is not tracked any more")
	}
	// the runtime of a node where containerd cannot be reached
	if got := (&ContainerRuntime{}).Usage(); got != nil {
		t.Errorf("usage without containerd = %+v", got)
	}
}
