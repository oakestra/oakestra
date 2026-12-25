// Package netusage reads how much an instance has received and sent over the overlay
// network, from the counters Linux keeps for the interface in its network namespace.
package netusage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/prometheus/procfs"
)

// Traffic is what a network namespace has received and sent since it was set up.
type Traffic struct {
	// In is what the instance received and Out what it sent, in bytes as Linux
	// counts them on the interface.
	In, Out uint64
	// Since is when the process started, in unix milliseconds. Another value means that
	// the totals started again from zero. It does not change if the interface is made anew
	// while the process runs, which NetManager does not do.
	Since int64
}

// overlayInterface is the prefix of the end of the veth pair that NetManager moves into the
// namespace of an instance. Its other interfaces are not counted: lo carries nothing from
// outside, and a VM's bridge and tap carry the same bytes a second time.
const overlayInterface = "veth01"

// hostPid is a process in the host's network namespace.
const hostPid = 1

// OfProcess returns the traffic of the instance the process belongs to. It fails for a
// process in the host's namespace, whose interfaces carry everybody's traffic, and for one
// without a connection to the overlay.
func OfProcess(pid int) (Traffic, error) {
	fs, err := procfs.NewDefaultFS()
	if err != nil {
		return Traffic{}, err
	}
	proc, err := fs.Proc(pid)
	if err != nil {
		return Traffic{}, err
	}
	host, err := fs.Proc(hostPid)
	if err != nil {
		return Traffic{}, err
	}
	own, err := namespace(proc)
	if err != nil {
		return Traffic{}, err
	}
	hosts, err := namespace(host)
	if err != nil {
		return Traffic{}, err
	}
	if own == hosts {
		return Traffic{}, errors.New("the process is in the host's network namespace")
	}

	interfaces, err := proc.NetDev()
	if err != nil {
		return Traffic{}, err
	}
	var traffic Traffic
	found := false
	for name, counters := range interfaces {
		if strings.HasPrefix(name, overlayInterface) {
			traffic.In += counters.RxBytes
			traffic.Out += counters.TxBytes
			found = true
		}
	}
	if !found {
		return Traffic{}, fmt.Errorf("process %d has no interface of the overlay", pid)
	}
	traffic.Since, err = startedAt(proc)
	return traffic, err
}

// OfCgroup returns the traffic of the instance whose processes are in the cgroup in dir:
// that of the one which has run the longest, the instance's first. Others may have left
// its namespace.
func OfCgroup(dir string) (Traffic, error) {
	data, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		return Traffic{}, err
	}
	fs, err := procfs.NewDefaultFS()
	if err != nil {
		return Traffic{}, err
	}
	first, oldest := 0, uint64(0)
	for _, field := range strings.Fields(string(data)) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			return Traffic{}, err
		}
		proc, err := fs.Proc(pid)
		if err != nil {
			continue
		}
		stat, err := proc.Stat()
		if err == nil && (first == 0 || stat.Starttime < oldest) {
			first, oldest = pid, stat.Starttime
		}
	}
	if first == 0 {
		return Traffic{}, errors.New("no process in " + dir)
	}
	return OfProcess(first)
}

func namespace(proc procfs.Proc) (uint32, error) {
	namespaces, err := proc.Namespaces()
	if err != nil {
		return 0, err
	}
	net, ok := namespaces["net"]
	if !ok {
		return 0, fmt.Errorf("no network namespace for process %d", proc.PID)
	}
	return net.Inode, nil
}

type start struct {
	ticks  uint64
	millis int64
}

var (
	startsMu sync.Mutex
	// starts keeps when a process started as first worked out: the kernel's boot time, which
	// it is worked out from, moves when the clock is corrected.
	starts = map[int]start{}
)

func startedAt(proc procfs.Proc) (int64, error) {
	stat, err := proc.Stat()
	if err != nil {
		return 0, err
	}
	startsMu.Lock()
	defer startsMu.Unlock()
	if known, ok := starts[proc.PID]; ok && known.ticks == stat.Starttime {
		return known.millis, nil
	}
	seconds, err := stat.StartTime()
	if err != nil {
		return 0, err
	}
	millis := int64(seconds * 1000)
	starts[proc.PID] = start{ticks: stat.Starttime, millis: millis}
	return millis, nil
}
