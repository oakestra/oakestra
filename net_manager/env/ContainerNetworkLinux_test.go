package env

import (
	"NetManager/network"
	"NetManager/resolver"
	"errors"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

// Run in a disposable network namespace, never against the host firewall:
// unshare --user --map-root-user --net env OAKESTRA_NETNS_TEST=1 go test ./env -run TestLinuxContainerAttachment
func TestLinuxContainerAttachment(t *testing.T) {
	if os.Getenv("OAKESTRA_NETNS_TEST") != "1" {
		t.Skip("requires an isolated Linux network namespace; see test command")
	}
	env := &Environment{
		config: Configuration{
			HostBridgeName:       "oak-test-br",
			HostBridgeIP:         "10.19.1.1",
			HostBridgeMask:       "/26",
			HostBridgeIPv6:       "fc00::1",
			HostBridgeIPv6Prefix: "/120",
		},
		mtusize:          1450,
		deployedServices: make(map[string]service),
	}
	env.resolver = resolver.New(env)
	if err := env.CreateHostBridge(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(env.Destroy)
	for _, bin := range []string{"iptables", "ip6tables"} {
		runFirewall(t, bin, "-t", "nat", "-N", "OAKESTRA")
		t.Cleanup(func() { runFirewall(t, bin, "-t", "nat", "-X", "OAKESTRA") })
	}

	// Build the resources tracked by a legacy assignment, then destroy the
	// container namespace before calling DEL.
	ns := newTestNamespace(t)
	t.Cleanup(func() {
		if ns.IsOpen() {
			_ = ns.Close()
		}
	})
	const name = "tenant.app.group.service"
	const ports = "80:8080/tcp;90:9090/udp"
	veth, err := env.createVethsPairAndAttachToBridge(name, env.mtusize)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := netlink.LinkByName(veth.PeerName)
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetNsFd(peer, int(ns)); err != nil {
		t.Fatal(err)
	}
	if err := env.setVethFirewallRules(veth.Name); err != nil {
		t.Fatal(err)
	}
	addr, addr6 := net.ParseIP("10.19.1.2"), net.ParseIP("fc00::2")
	for _, ip := range []net.IP{addr, addr6} {
		if err := network.ManageContainerPorts(ip, ports, network.OpenPorts); err != nil {
			t.Fatal(err)
		}
	}
	env.deployedServices[name+".1"] = service{ip: addr, ipv6: addr6, sname: name, portmapping: ports, veth: veth}
	t.Cleanup(func() { _ = env.DetachContainer(name, 1) })

	if err := ns.Close(); err != nil {
		t.Fatal(err)
	}
	var notFound netlink.LinkNotFoundError
	deadline := time.Now().Add(time.Second)
	for {
		_, err := netlink.LinkByName(veth.Name)
		if errors.As(err, &notFound) {
			break
		}
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("expected the veth to be gone before DEL, got %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for range 2 {
		if err := env.DetachContainer(name, 1); err != nil {
			t.Fatal(err)
		}
	}
	for _, bin := range []string{"iptables", "ip6tables"} {
		if rules := runFirewall(t, bin, "-t", "nat", "-S", "OAKESTRA"); strings.Contains(rules, "-A OAKESTRA") {
			t.Fatalf("%s left stale port mappings: %s", bin, rules)
		}
	}
	if rules := runFirewall(t, "iptables", "-S", "FORWARD"); strings.Contains(rules, veth.Name) {
		t.Fatalf("detached veth left stale forwarding rules: %s", rules)
	}
	if env.IsServiceDeployed(name) || len(env.addrCache) != 1 || len(env.addrCachev6) != 1 {
		t.Fatal("detach did not clear the assignment and recycle both addresses exactly once")
	}
}

func newTestNamespace(t *testing.T) netns.NsHandle {
	t.Helper()
	runtime.LockOSThread()
	original, err := netns.Get()
	if err != nil {
		runtime.UnlockOSThread()
		t.Fatal(err)
	}
	defer func() {
		if err := original.Close(); err != nil {
			t.Errorf("close original network namespace: %v", err)
		}
	}()
	ns, err := netns.New()
	if err != nil {
		runtime.UnlockOSThread()
		t.Fatal(err)
	}
	if err := netns.Set(original); err != nil {
		_ = ns.Close()
		// If restoring failed, don't return this thread to the Go scheduler.
		t.Fatal(err)
	}
	runtime.UnlockOSThread()
	return ns
}

func runFirewall(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v: %s", name, args, err, out)
	}
	return string(out)
}
