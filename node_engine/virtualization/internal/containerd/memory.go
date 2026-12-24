package containerd

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// cgroupV2MemoryUsage returns the memory, in bytes, of the container's cgroup below base.
// cgroup v2 reports it in memory.current, which gopsutil does not read.
func cgroupV2MemoryUsage(containerID string, base string) (uint64, error) {
	data, err := os.ReadFile(filepath.Join(base, containerID, "memory.current"))
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
}
