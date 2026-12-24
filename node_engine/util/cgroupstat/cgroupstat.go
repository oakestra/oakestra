// Package cgroupstat reads what the kernel accounts to a cgroup.
package cgroupstat

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Value reads a cgroup file that holds one number, such as memory.current.
func Value(file string) (uint64, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
}

// CPUTimeV2 returns the CPU time the cgroup v2 in dir has used.
func CPUTimeV2(dir string) (time.Duration, error) {
	data, err := os.ReadFile(filepath.Join(dir, "cpu.stat"))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, "usage_usec "); ok {
			usec, err := strconv.ParseInt(value, 10, 64)
			return time.Duration(usec) * time.Microsecond, err
		}
	}
	return 0, errors.New("no usage_usec in cpu.stat of " + dir)
}

// Incarnation identifies the cgroup in dir: one that was removed and created again has
// another value.
func Incarnation(dir string) (uint64, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return 0, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, errors.New("no inode for " + dir)
	}
	return stat.Ino, nil
}
