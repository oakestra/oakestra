package netusage

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
)

func run(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Skipf("cannot set up the namespace: %s %s: %v %s", name, strings.Join(args, " "), err, out)
	}
}

// instance starts a process in a network namespace of its own, joined to this one by a
// veth pair like an instance of the overlay.
func instance(t *testing.T) int {
	t.Helper()
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Skip("needs root on Linux")
	}
	process := exec.Command("unshare", "-n", "sleep", "30")
	if err := process.Start(); err != nil {
		t.Skipf("cannot create a namespace: %v", err)
	}
	t.Cleanup(func() {
		_ = process.Process.Kill()
		_ = process.Wait()
	})
	time.Sleep(300 * time.Millisecond)
	pid := strconv.Itoa(process.Process.Pid)

	link := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "veth00test"}, PeerName: "veth01test"}
	if err := netlink.LinkAdd(link); err != nil {
		t.Skipf("cannot create a veth pair: %v", err)
	}
	t.Cleanup(func() { _ = netlink.LinkDel(link) })
	peer, err := netlink.LinkByName(link.PeerName)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := netlink.ParseAddr("10.213.7.1/24")
	if err != nil {
		t.Fatal(err)
	}
	addr.Broadcast = net.ParseIP("10.213.7.255")
	for _, err := range []error{
		netlink.LinkSetNsPid(peer, process.Process.Pid), netlink.AddrAdd(link, addr), netlink.LinkSetUp(link),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	run(t, "nsenter", "-t", pid, "-n", "ip", "addr", "add", "10.213.7.2/24", "dev", "veth01test")
	run(t, "nsenter", "-t", pid, "-n", "ip", "link", "set", "veth01test", "up")
	return process.Process.Pid
}

// "in" is what the instance receives, the other way round from the end of the pair on the
// host.
func TestDirectionIsThatOfTheInstance(t *testing.T) {
	pid := instance(t)
	before, err := OfProcess(pid)
	if err != nil {
		t.Fatal(err)
	}

	// broadcast, which nothing answers: the bytes only go towards the instance
	conn, err := net.Dial("udp4", "10.213.7.255:9")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	for range 100 {
		if _, err := conn.Write(make([]byte, 1000)); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(300 * time.Millisecond)

	after, err := OfProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	in, out := after.In-before.In, after.Out-before.Out
	// 100 frames of 1000 bytes and their headers
	if in < 100*1042 || in > 100*1042+4096 || out > 4096 {
		t.Errorf("in = %d, out = %d; want about %d received and next to nothing sent", in, out, 100*1042)
	}
	if after.Since != before.Since || time.Since(time.UnixMilli(after.Since)).Abs() > time.Minute {
		t.Errorf("since = %d then %d; want the start of the process, unchanged", before.Since, after.Since)
	}
}

// Of the processes of a cgroup, the instance's first one says which namespace is its own.
func TestCgroupGivesTheTrafficOfItsFirstProcess(t *testing.T) {
	pid := instance(t)
	later := exec.Command("sleep", "30")
	if err := later.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = later.Process.Kill()
		_ = later.Wait()
	})
	dir := t.TempDir()
	procs := strconv.Itoa(later.Process.Pid) + "\n" + strconv.Itoa(pid) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte(procs), 0o600); err != nil {
		t.Fatal(err)
	}

	want, err := OfProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	got, err := OfCgroup(dir)
	if err != nil || got.Since != want.Since {
		t.Errorf("traffic = %+v, %v; want that of process %d, %+v", got, err, pid, want)
	}
}

// Neither the host's counters nor those of a namespace without the overlay are anybody's.
func TestNoTrafficWithoutAnOwnConnection(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Skip("needs root on Linux")
	}
	if got, err := OfProcess(hostPid); err == nil {
		t.Errorf("traffic of the host = %+v; want none", got)
	}
	process := exec.Command("unshare", "-n", "sleep", "30")
	if err := process.Start(); err != nil {
		t.Skipf("cannot create a namespace: %v", err)
	}
	t.Cleanup(func() {
		_ = process.Process.Kill()
		_ = process.Wait()
	})
	time.Sleep(300 * time.Millisecond)
	// where no namespace may be created unshare ends, and a process that is gone says nothing
	own, err := os.Readlink("/proc/self/ns/net")
	if other, linkErr := os.Readlink("/proc/" + strconv.Itoa(process.Process.Pid) + "/ns/net"); err != nil || linkErr != nil || other == own {
		t.Skip("cannot create a namespace")
	}
	if got, err := OfProcess(process.Process.Pid); err == nil {
		t.Errorf("traffic without an overlay interface = %+v; want none", got)
	}
}
