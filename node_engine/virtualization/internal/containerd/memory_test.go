package containerd

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The memory of a container is what the kernel accounts to its cgroup. This needs
// cgroup v2 with the memory controller and the right to create cgroups, and is skipped
// otherwise.
func TestContainerMemoryUsageOnCgroupV2(t *testing.T) {
	id := "memory-test-" + strconv.Itoa(os.Getpid())
	cgroup := filepath.Join(CGROUPV2_BASE_MEM, id)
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

	// The process joins the cgroup before it becomes "sleep", so its memory is counted there.
	process := exec.Command("sh", "-c", `echo $$ > "$0/cgroup.procs" && exec sleep 30`, cgroup)
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = process.Process.Kill()
		_ = process.Wait()
	})
	time.Sleep(500 * time.Millisecond)

	data, err := os.ReadFile(filepath.Join(cgroup, "memory.current"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := strconv.ParseFloat(strings.TrimSpace(string(data)), 64)
	if err != nil || want == 0 {
		t.Fatalf("memory.current = %q", data)
	}

	got, err := (&ContainerRuntime{}).getContainerMemoryUsage(id, process.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	// the usage of an idle process barely moves between the two readings
	if got < want/2 || got > want*2 {
		t.Errorf("memory usage = %f; want about %.0f bytes", got, want)
	}
}

// Every source reports the usage in bytes.
func TestContainerMemoryUsageIsInBytes(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("gopsutil reads cgroups on Linux only")
	}
	write := func(t *testing.T, base string, files map[string]string) {
		t.Helper()
		dir := filepath.Join(base, "id")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, test := range map[string]struct {
		v1, v2 map[string]string
	}{
		"cgroup v1": {v1: map[string]string{"memory.stat": "rss 4096\n", "memory.usage_in_bytes": "52428800\n"}},
		"cgroup v2": {v2: map[string]string{"memory.stat": "anon 4096\n", "memory.current": "52428800\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			baseV1, baseV2 := t.TempDir(), t.TempDir()
			write(t, baseV1, test.v1)
			write(t, baseV2, test.v2)

			got, err := containerMemoryUsage("id", os.Getpid(), baseV1, baseV2)
			if err != nil {
				t.Fatal(err)
			}
			if got != 52428800 {
				t.Errorf("memory usage = %f; want 52428800 bytes", got)
			}
		})
	}
}
