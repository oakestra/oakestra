package env

import (
	"NetManager/model"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

// Run in a disposable network namespace, never against the host firewall:
// unshare --user --map-root-user --net env OAKESTRA_NETNS_TEST=1 go test ./env -run TestLinuxContainerAttachment
func TestLinuxContainerAttachment(t *testing.T) {
	if os.Getenv("OAKESTRA_NETNS_TEST") != "1" {
		t.Skip("requires an isolated Linux network namespace; see test command")
	}
	env := testContainerEnvironment(nil)
	env.config.HostBridgeName = "oak-test-br"
	env.mtusize = 1450
	env.containerNetwork = linuxContainerNetwork{env: env}
	if err := env.CreateHostBridge(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(env.Destroy)
	for _, bin := range []string{"iptables", "ip6tables"} {
		runFirewall(t, bin, "-t", "nat", "-N", "OAKESTRA")
		t.Cleanup(func() { runFirewall(t, bin, "-t", "nat", "-X", "OAKESTRA") })
	}

	// Keep the namespace alive with an FD, then close it before DEL to
	// exercise the real kernel's cleanup of the namespace and veth pair.
	ns := newTestNamespace(t)
	t.Cleanup(func() {
		if ns.IsOpen() {
			_ = ns.Close()
		}
	})
	req := testAttachRequest()
	req.Key.IfName = "eth7"
	req.NetNSPath = fmt.Sprintf("/proc/self/fd/%d", ns)
	result, err := env.Attach(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Detach(model.DetachRequest{Key: req.Key}) })
	host, err := netlink.LinkByName(result.HostInterface.Name)
	if err != nil {
		t.Fatal(err)
	}
	bridge, err := netlink.LinkByName(env.config.HostBridgeName)
	if err != nil || host.Attrs().MasterIndex != bridge.Attrs().Index {
		t.Fatalf("host veth is not attached to the overlay bridge: %v", err)
	}
	assertNamespaceNetwork(t, ns, result)
	for _, bin := range []string{"iptables", "ip6tables"} {
		if rules := runFirewall(t, bin, "-t", "nat", "-S", "OAKESTRA"); !strings.Contains(rules, "--dport 80") || !strings.Contains(rules, "--dport 90") {
			t.Fatalf("%s missing port mappings: %s", bin, rules)
		}
	}

	if err := ns.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := env.Detach(model.DetachRequest{Key: req.Key}); err != nil {
			t.Fatal(err)
		}
	}
	var notFound netlink.LinkNotFoundError
	if _, err := netlink.LinkByName(result.HostInterface.Name); !errors.As(err, &notFound) {
		t.Fatalf("expected host veth to be gone, got %v", err)
	}
	for _, bin := range []string{"iptables", "ip6tables"} {
		if rules := runFirewall(t, bin, "-t", "nat", "-S", "OAKESTRA"); strings.Contains(rules, "-A OAKESTRA") {
			t.Fatalf("%s left stale port mappings: %s", bin, rules)
		}
	}
	if rules := runFirewall(t, "iptables", "-S", "FORWARD"); strings.Contains(rules, result.HostInterface.Name) {
		t.Fatalf("detached veth left stale forwarding rules: %s", rules)
	}
	assertCleanAttachment(t, env, req)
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

func assertNamespaceNetwork(t *testing.T, ns netns.NsHandle, result model.AttachResult) {
	t.Helper()
	handle, err := netlink.NewHandleAt(ns, unix.NETLINK_ROUTE)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	link, err := handle.LinkByName("eth7")
	if err != nil || link.Attrs().HardwareAddr.String() != result.ContainerInterface.MAC {
		t.Fatalf("expected requested interface with reported MAC: %v", err)
	}
	addresses, err := handle.AddrList(link, netlink.FAMILY_ALL)
	if err != nil {
		t.Fatal(err)
	}
	for _, assigned := range result.Addresses {
		found := false
		for _, actual := range addresses {
			if actual.IPNet.String() == assigned.Address.String() && actual.Flags&unix.IFA_F_TENTATIVE == 0 {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing usable address %s: %v", assigned.Address, addresses)
		}
	}
	for _, route := range result.Routes {
		family := netlink.FAMILY_V4
		if route.Gateway.Is6() {
			family = netlink.FAMILY_V6
		}
		routes, err := handle.RouteList(link, family)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, actual := range routes {
			if (actual.Dst == nil || actual.Dst.String() == route.Destination.String()) && actual.Gw.String() == route.Gateway.String() {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing default route via %s: %v", route.Gateway, routes)
		}
	}
}

func runFirewall(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v: %s", name, args, err, out)
	}
	return string(out)
}
