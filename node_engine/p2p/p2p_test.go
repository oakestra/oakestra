package p2p

import (
	"net/netip"
	"testing"
)

const testSLA = `{
  "sla_version": "v2.0",
  "applications": [{
    "application_name": "myapp",
    "application_namespace": "prod",
    "microservices": [
      {
        "microservice_name": "web",
        "microservice_namespace": "prod",
        "virtualization": "container",
        "code": "docker.io/library/nginx:latest",
        "memory": 100,
        "vcpus": 1,
        "port": "80",
        "addresses": {"rr_ip": "10.30.30.30"}
      },
      {
        "microservice_name": "worker",
        "microservice_namespace": "prod",
        "virtualization": "container",
        "code": "docker.io/library/busybox",
        "memory": 50,
        "vcpus": 1,
        "one_shot": true
      }
    ]
  }]
}`

func TestExpandSLA(t *testing.T) {
	services, err := ExpandSLA([]byte(testSLA))
	if err != nil {
		t.Fatalf("ExpandSLA: %v", err)
	}
	if len(services) != 2 {
		t.Fatalf("got %d services; want 2", len(services))
	}
	web := services[0]
	if web.JobName != "myapp.prod.web.prod" {
		t.Errorf("job name = %s; want myapp.prod.web.prod (4-part)", web.JobName)
	}
	if web.RRIP != "10.30.30.30" {
		t.Errorf("rr_ip from SLA not honoured: %s", web.RRIP)
	}
	if web.Service.Runtime != "docker" {
		t.Errorf("virtualization 'container' should map to runtime 'docker'; got %s", web.Service.Runtime)
	}
	if web.Service.Image != "docker.io/library/nginx:latest" || web.Service.Memory != 100 {
		t.Errorf("service fields not mapped: %+v", web.Service)
	}
	if !services[1].Service.OneShot {
		t.Error("one_shot not carried over")
	}
}

func TestExpandSLARejectsInvalid(t *testing.T) {
	if _, err := ExpandSLA([]byte(`{"applications":[]}`)); err == nil {
		t.Error("empty SLA must be rejected")
	}
	if _, err := ExpandSLA([]byte(`not json`)); err == nil {
		t.Error("non-JSON must be rejected")
	}
}

func TestHRWDeterministicAndConsistent(t *testing.T) {
	members := []string{"node-a", "node-b", "node-c", "node-d", "node-e"}
	order1 := HRWOrder("myapp.prod.web.prod", members)
	order2 := HRWOrder("myapp.prod.web.prod", []string{"node-e", "node-c", "node-a", "node-d", "node-b"})
	for i := range order1 {
		if order1[i] != order2[i] {
			t.Fatalf("HRW order depends on input order: %v vs %v — must be deterministic", order1, order2)
		}
	}
	// Different jobs should (generally) get different custodian orders.
	other := HRWOrder("other.ns.svc.ns", members)
	same := true
	for i := range order1 {
		if order1[i] != other[i] {
			same = false
			break
		}
	}
	if same {
		t.Log("warning: two jobs share identical HRW order (possible but unlikely)")
	}
}

func TestCustodiansIncludeHost(t *testing.T) {
	members := []string{"node-a", "node-b", "node-c", "node-d"}
	got := Custodians("job.x.y.z", members, 3, "node-c")
	if len(got) != 3 {
		t.Fatalf("got %d custodians; want 3", len(got))
	}
	if got[0] != "node-c" {
		t.Errorf("host must be first custodian: %v", got)
	}
	seen := map[string]bool{}
	for _, u := range got {
		if seen[u] {
			t.Errorf("duplicate custodian: %v", got)
		}
		seen[u] = true
	}
}

func TestPrimaryLiveCustodianExcludesDead(t *testing.T) {
	members := []string{"node-a", "node-b", "node-c"}
	primary := PrimaryLiveCustodian("job.x.y.z", members, "node-b")
	if primary == "node-b" || primary == "" {
		t.Fatalf("primary custodian must be live and != dead node; got %q", primary)
	}
	// All live nodes must agree (determinism): recompute from a permuted list.
	again := PrimaryLiveCustodian("job.x.y.z", []string{"node-c", "node-a", "node-b"}, "node-b")
	if primary != again {
		t.Fatalf("nodes disagree on the rescheduler: %s vs %s", primary, again)
	}
}

func TestIPAMBlockOwnershipAndAllocation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ipam, err := NewIPAM("node-uuid-1", "", "")
	if err != nil {
		t.Fatal(err)
	}
	a, err := ipam.AllocService("app.ns", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := ipam.AllocService("app.ns", nil, nil)
	if a == b {
		t.Fatalf("duplicate allocation: %s", a)
	}
	block := BlockFor("node-uuid-1")
	want := "10.30."
	if a[:len(want)] != want {
		t.Errorf("allocation %s outside 10.30.0.0/16", a)
	}
	_ = block
	ipam.Free("app.ns", a)
	c, _ := ipam.AllocService("app.ns", nil, nil)
	if c != a {
		t.Errorf("freed IP %s not reused (got %s)", a, c)
	}
}

func TestIPAMConfiguredBlock(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ipam, err := NewIPAM("whatever", "10.30.42.0/24", "")
	if err != nil {
		t.Fatal(err)
	}
	ip, _ := ipam.AllocService("app.ns", nil, nil)
	if ip != "10.30.42.1" {
		t.Errorf("configured block ignored: got %s; want 10.30.42.1", ip)
	}
}

// Instance addresses come from the node's block of the global range, service addresses
// from its block of the service range; the two never overlap.
func TestIPAMKeepsInstanceAddressesInTheGlobalRange(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ipam, err := NewIPAM("node-uuid-1", "", "")
	if err != nil {
		t.Fatal(err)
	}
	global := netip.MustParsePrefix(DefaultGlobalIPRange)
	block := netip.MustParsePrefix(ipam.GlobalBlock())
	if block.Bits() != 24 || !global.Contains(block.Addr()) {
		t.Fatalf("global block %s is not a /24 inside %s", block, global)
	}
	instance, err := ipam.AllocGlobal(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !block.Contains(netip.MustParseAddr(instance)) {
		t.Errorf("instance address %s outside the node's global block %s", instance, block)
	}
	service, _ := ipam.AllocService("app.ns", nil, nil)
	if !netip.MustParsePrefix(ServiceIPRange).Contains(netip.MustParseAddr(service)) {
		t.Errorf("service address %s outside %s", service, ServiceIPRange)
	}

	custom, err := NewIPAM("node-uuid-1", "", "172.20.0.0/22")
	if err != nil {
		t.Fatal(err)
	}
	if !netip.MustParsePrefix("172.20.0.0/22").Contains(netip.MustParsePrefix(custom.GlobalBlock()).Addr()) {
		t.Errorf("global block %s ignores the configured range", custom.GlobalBlock())
	}
	if _, err := NewIPAM("node-uuid-1", "", "nonsense"); err == nil {
		t.Error("an invalid global range was accepted")
	}
}

func TestBlockInCoversTheRangeAndWraps(t *testing.T) {
	r := netip.MustParsePrefix("10.20.0.0/14")
	for index, want := range map[uint32]string{0: "10.20.0.0/24", 255: "10.20.255.0/24", 256: "10.21.0.0/24", 1023: "10.23.255.0/24", 1024: "10.20.0.0/24"} {
		if got := blockIn(r, index).String(); got != want {
			t.Errorf("block %d = %s; want %s", index, got, want)
		}
	}
	if got := blockIn(netip.MustParsePrefix("10.9.9.128/25"), 7).String(); got != "10.9.9.128/25" {
		t.Errorf("a range smaller than a /24 must be one block; got %s", got)
	}
}
