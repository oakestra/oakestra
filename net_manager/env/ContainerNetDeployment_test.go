package env

import (
	"NetManager/model"
	"NetManager/network"
	"NetManager/resolver"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"testing"
)

var errInjected = errors.New("injected network failure")

type fakeContainerNetwork struct {
	calls     []string
	failures  map[string]bool
	vethAdded bool
	path      string
	ifName    string
}

func (f *fakeContainerNetwork) record(call string) error {
	f.calls = append(f.calls, call)
	if f.failures[call] {
		return errInjected
	}
	return nil
}

func (f *fakeContainerNetwork) createVeth(string) (model.AttachedInterface, string, error) {
	err := f.record("create-veth")
	if err != nil && !f.vethAdded {
		return model.AttachedInterface{}, "", err
	}
	return model.AttachedInterface{Name: "host-veth", MAC: "02:00:00:00:00:01"}, "peer-veth", err
}

func (f *fakeContainerNetwork) configurePeer(path, _, name string, _ []model.AssignedAddress, _ []model.AttachmentRoute) (model.AttachedInterface, error) {
	f.path = path
	f.ifName = name
	return model.AttachedInterface{Name: name, MAC: "02:00:00:00:00:02"}, f.record("configure-peer")
}

func (f *fakeContainerNetwork) deleteVeth(name string) error {
	return f.record("delete-" + name)
}

func (f *fakeContainerNetwork) forwardRule(in, out string, op network.PortOperation) error {
	return f.record(fmt.Sprintf("%s %s>%s", op, in, out))
}

func (f *fakeContainerNetwork) portRule(address netip.Addr, mapping model.PortMapping, op network.PortOperation) error {
	return f.record(fmt.Sprintf("%s %s", op, netip.AddrPortFrom(address, uint16(mapping.HostPort))))
}

func testContainerEnvironment(ops containerNetwork) *Environment {
	env := &Environment{
		config: Configuration{
			HostBridgeName:       "bridge",
			HostBridgeIP:         "10.19.1.1",
			HostBridgeMask:       "/26",
			HostBridgeIPv6:       "fc00::1",
			HostBridgeIPv6Prefix: "/120",
		},
		nextContainerIP:   net.ParseIP("10.19.1.2"),
		nextContainerIPv6: net.ParseIP("fc00::2"),
		totNextAddr:       1,
		totNextAddrv6:     1,

		containerAttachments: make(map[model.AttachmentKey]*containerAttachment),
		containerServices:    make(map[model.AttachmentKey]model.ServiceRef),
		containerNetwork:     ops,
	}
	env.resolver = resolver.New(env)
	return env
}

func testAttachRequest() model.AttachRequest {
	return model.AttachRequest{
		Key:       model.AttachmentKey{NetworkName: "test", ContainerID: "container-1", IfName: "eth0"},
		NetNSPath: "/run/netns/test",
		Service:   model.ServiceRef{Name: "tenant.app.group.service", InstanceNumber: 1},
		PortMappings: []model.PortMapping{
			{HostPort: 80, ContainerPort: 8080, Protocol: "tcp"},
			{HostPort: 90, ContainerPort: 9090, Protocol: "udp"},
		},
	}
}

func TestContainerAttachDetach(t *testing.T) {
	ops := &fakeContainerNetwork{}
	env := testContainerEnvironment(ops)
	req := testAttachRequest()
	result, err := env.Attach(req)
	if err != nil {
		t.Fatal(err)
	}
	if result.HostInterface.Name != "host-veth" || result.ContainerInterface.Name != "eth0" || ops.path != req.NetNSPath {
		t.Fatalf("unexpected attachment interfaces: %+v, namespace: %s", result, ops.path)
	}
	wantAddresses := []model.AssignedAddress{
		{Address: netip.MustParsePrefix("10.19.1.2/26"), Gateway: netip.MustParseAddr("10.19.1.1")},
		{Address: netip.MustParsePrefix("fc00::2/120"), Gateway: netip.MustParseAddr("fc00::1")},
	}
	wantRoutes := []model.AttachmentRoute{
		{Destination: netip.MustParsePrefix("0.0.0.0/0"), Gateway: wantAddresses[0].Gateway},
		{Destination: netip.MustParsePrefix("::/0"), Gateway: wantAddresses[1].Gateway},
	}
	if !slices.Equal(result.Addresses, wantAddresses) || !slices.Equal(result.Routes, wantRoutes) {
		t.Fatalf("unexpected addresses or routes: %+v", result)
	}
	if !env.IsServiceDeployed(req.Service.Name) {
		t.Fatal("attached service is missing from resolver bookkeeping")
	}
	if _, err := env.Attach(req); err == nil {
		t.Fatal("repeated attach overwrote the original attachment")
	}
	wrongKey := req.Key
	wrongKey.IfName = "eth1"
	ops.calls = nil
	if err := env.Detach(model.DetachRequest{Key: wrongKey}); err != nil || len(ops.calls) != 0 {
		t.Fatalf("detach for another interface touched this attachment: %v, %v", err, ops.calls)
	}
	del := model.DetachRequest{Key: req.Key}
	if err := env.Detach(del); err != nil {
		t.Fatal(err)
	}
	want := []string{"-D [fc00::2]:90", "-D [fc00::2]:80", "-D 10.19.1.2:90", "-D 10.19.1.2:80", "-D bridge>host-veth", "-D host-veth>bridge", "delete-host-veth"}
	if err := env.Detach(del); err != nil || !slices.Equal(ops.calls, want) {
		t.Fatalf("detach calls: %v, want %v; error: %v", ops.calls, want, err)
	}
	assertCleanAttachment(t, env, req)
}

func TestContainerAttachRollback(t *testing.T) {
	for _, tc := range []struct {
		failure string
		partial bool
		undo    []string
	}{
		{failure: "create-veth"},
		{failure: "create-veth", partial: true, undo: []string{"delete-host-veth"}},
		{failure: "configure-peer", undo: []string{"delete-host-veth"}},
		{failure: "-A bridge>host-veth", undo: []string{"-D host-veth>bridge", "delete-host-veth"}},
		{failure: "-A [fc00::2]:90", undo: []string{"-D [fc00::2]:80", "-D 10.19.1.2:90", "-D 10.19.1.2:80", "-D bridge>host-veth", "-D host-veth>bridge", "delete-host-veth"}},
	} {
		t.Run(fmt.Sprintf("%s/partial=%t", tc.failure, tc.partial), func(t *testing.T) {
			ops := &fakeContainerNetwork{failures: map[string]bool{tc.failure: true}, vethAdded: tc.partial}
			env, req := testContainerEnvironment(ops), testAttachRequest()
			if _, err := env.Attach(req); !errors.Is(err, errInjected) {
				t.Fatalf("Attach error = %v, want injected failure", err)
			}
			failedAt := slices.Index(ops.calls, tc.failure)
			if failedAt < 0 || !slices.Equal(ops.calls[failedAt+1:], tc.undo) {
				t.Fatalf("ops = %v, want rollback %v after %s", ops.calls, tc.undo, tc.failure)
			}
			assertCleanAttachment(t, env, req)
		})
	}
}

func TestContainerFailedRollbackRetainsCleanupState(t *testing.T) {
	ops := &fakeContainerNetwork{failures: map[string]bool{"-A [fc00::2]:90": true, "-D 10.19.1.2:80": true}}
	env, req := testContainerEnvironment(ops), testAttachRequest()
	if _, err := env.Attach(req); !errors.Is(err, errInjected) || !slices.Contains(ops.calls, "delete-host-veth") {
		t.Fatalf("want rollback to continue after rule cleanup failure: %v; operations: %v", err, ops.calls)
	}
	if len(env.containerAttachments) != 1 || len(env.addrCache)+len(env.addrCachev6) != 0 {
		t.Fatal("failed rollback forgot its record or released an address prematurely")
	}
	del := model.DetachRequest{Key: req.Key}
	if err := env.Detach(del); !errors.Is(err, errInjected) {
		t.Fatalf("want error while cleanup still fails, got %v", err)
	}
	delete(ops.failures, "-D 10.19.1.2:80")
	ops.calls = nil
	if err := env.Detach(del); err != nil || !slices.Equal(ops.calls, []string{"-D 10.19.1.2:80"}) {
		t.Fatalf("expected only unfinished rule cleanup, got %v: %v", ops.calls, err)
	}
	assertCleanAttachment(t, env, req)
}

func TestContainerDetachRetriesCleanup(t *testing.T) {
	ops := &fakeContainerNetwork{failures: map[string]bool{"-D 10.19.1.2:80": true}}
	env, req := testContainerEnvironment(ops), testAttachRequest()
	if _, err := env.Attach(req); err != nil {
		t.Fatal(err)
	}
	del := model.DetachRequest{Key: req.Key}
	if err := env.Detach(del); !errors.Is(err, errInjected) {
		t.Fatalf("expected a teardown error, got %v", err)
	}
	if !env.IsServiceDeployed(req.Service.Name) || len(env.addrCache)+len(env.addrCachev6) != 0 {
		t.Fatal("failed teardown forgot the assignment or released its addresses")
	}
	if _, err := env.Attach(req); err == nil {
		t.Fatal("attach overwrote a record that still needs cleanup")
	}
	delete(ops.failures, "-D 10.19.1.2:80")
	ops.calls = nil
	for range 2 {
		if err := env.Detach(del); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(ops.calls, []string{"-D 10.19.1.2:80"}) {
		t.Fatalf("retry repeated a completed cleanup step: %v", ops.calls)
	}
	assertCleanAttachment(t, env, req)
}

func TestContainerExhaustedIPv6ReleasesIPv4(t *testing.T) {
	ops := &fakeContainerNetwork{}
	env, req := testContainerEnvironment(ops), testAttachRequest()
	env.totNextAddrv6 = 255
	if _, err := env.Attach(req); err == nil || len(ops.calls) != 0 {
		t.Fatalf("want IP allocation failure without link changes, got %v: %v", ops.calls, err)
	}
	if len(env.addrCache) != 1 || len(env.addrCachev6) != 0 || len(env.containerAttachments) != 0 {
		t.Fatal("rollback did not release only the successfully reserved IPv4 address")
	}
}

func TestLegacyContainerAttachDetach(t *testing.T) {
	ops := &fakeContainerNetwork{}
	env := testContainerEnvironment(ops)
	ipv4, ipv6, err := env.AttachLegacy(123, "tenant.app.group.service", 1, "80:8080/udp")
	if err != nil {
		t.Fatal(err)
	}
	if ipv4.String() != "10.19.1.2" || ipv6.String() != "fc00::2" {
		t.Fatalf("unexpected legacy addresses: %v / %v", ipv4, ipv6)
	}
	if ops.ifName != "peer-veth" || ops.path != "/proc/123/ns/net" {
		t.Fatalf("legacy path or peer name changed: %s, %s", ops.path, ops.ifName)
	}
	for range 2 {
		if err := env.DetachLegacy("tenant.app.group.service", 1); err != nil {
			t.Fatal(err)
		}
	}
	assertCleanAttachment(t, env, testAttachRequest())
}

func assertCleanAttachment(t *testing.T, env *Environment, req model.AttachRequest) {
	t.Helper()
	if env.IsServiceDeployed(req.Service.Name) || len(env.containerAttachments) != 0 {
		t.Fatal("attachment or local service record leaked")
	}
	if len(env.addrCache) != 1 || len(env.addrCachev6) != 1 || env.addrCache[0].String() != "10.19.1.2" || env.addrCachev6[0].String() != "fc00::2" {
		t.Fatalf("incorrect recycled addresses: %v / %v", env.addrCache, env.addrCachev6)
	}
}
