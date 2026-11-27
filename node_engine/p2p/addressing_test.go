package p2p

import (
	"encoding/json"
	"go_node_engine/internal/store"
	"go_node_engine/model"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// appSLA is one service "web" in app <app>.test, with the given visibility.
func appSLA(app, visibility string) []byte {
	return []byte(`{"applications":[{"application_name":"` + app + `","application_namespace":"test","microservices":[{
		"microservice_name":"web","microservice_namespace":"prod","virtualization":"container","code":"nginx",
		"visibility":` + visibility + `}]}]}`)
}

// foreignService is how another node advertises one instance of a service.
func foreignService(node, job, rr, instanceIP string, createdAt int64, visibility model.Visibility) RegistryEntry {
	return RegistryEntry{
		JobName: job, NodeUUID: node, CreatedAt: createdAt, Visibility: visibility,
		Instances: []InstanceEntry{{InstanceNumber: 0, Status: "RUNNING", ServiceIP: []ServiceIPEntry{
			{Type: "RR", Address: rr}, {Type: "InstanceNumber", Address: instanceIP},
		}}},
	}
}

func deployed(t *testing.T, c *Controller, sla []byte) DeployResult {
	t.Helper()
	res := c.DeploySLA(sla, false)[0]
	if res.Status != "SCHEDULED" {
		t.Fatalf("deploy: %+v", res)
	}
	return res
}

func localRecord(t *testing.T, job string) store.Record {
	t.Helper()
	records, _ := store.Load()
	for _, rec := range records {
		if rec.JobName == job {
			return rec
		}
	}
	t.Fatalf("no local record for %s", job)
	return store.Record{}
}

func TestAppGroupsFollowSharingInBothDirectionsAndThroughOtherApps(t *testing.T) {
	groups := newAppGroups()
	groups.linkJob("a.ns.x.y", model.Visibility{Outbound: model.VisibilityRule{Scope: model.ScopeShared, Apps: []string{"b.ns"}}})
	groups.linkJob("c.ns.x.y", model.Visibility{Inbound: model.VisibilityRule{Scope: model.ScopeShared, Apps: []string{"b.ns"}}})
	groups.linkJob("d.ns.x.y", model.Visibility{})

	if !groups.same("a.ns", "b.ns") || !groups.same("b.ns", "a.ns") {
		t.Error("a rule declared on one side must connect the two apps")
	}
	if !groups.same("a.ns", "c.ns") {
		t.Error("a and c both share with b, so each must be unique with respect to the other")
	}
	if groups.same("a.ns", "d.ns") {
		t.Error("an app nobody shares with ended up in a group")
	}
	if got := groups.members("b.ns"); !slices.Equal(got, []string{"a.ns", "b.ns", "c.ns"}) {
		t.Errorf("members = %v", got)
	}
}

// Two apps that cannot see each other may use the same service address; two that share
// may not, whichever of them declares it.
func TestServiceAddressIsUniquePerGroupNotPerNetwork(t *testing.T) {
	c, _, _ := newSingleNodeMesh(t)
	one := deployed(t, c, appSLA("one", `{}`))
	two := deployed(t, c, appSLA("two", `{}`))
	if one.RRIP != two.RRIP {
		t.Errorf("unrelated apps got %s and %s; the address should be reused", one.RRIP, two.RRIP)
	}
	three := deployed(t, c, appSLA("three", `{"outbound":{"scope":"shared","apps":["one.test"]}}`))
	if three.RRIP == one.RRIP {
		t.Errorf("an app sharing with another got the same address %s", three.RRIP)
	}
	// "four" shares with "three", which shares with "one": all three are one group.
	four := deployed(t, c, appSLA("four", `{"inbound":{"scope":"shared","apps":["three.test"]}}`))
	if four.RRIP == one.RRIP || four.RRIP == three.RRIP {
		t.Errorf("an app reaching a group through another app got %s, in use in that group", four.RRIP)
	}
}

// An address a service of the group holds on another node is known from the registry
// and avoided, even though this node never handed it out.
func TestAllocationAvoidsAddressesTheGroupUsesElsewhere(t *testing.T) {
	c, nm, _ := newSingleNodeMesh(t)
	first := netip.MustParsePrefix(c.ipam.ServiceBlock("one.test")).Addr().Next().String()
	nm.foreign = []RegistryEntry{
		foreignService("peer", "one.test.db.prod", first, "10.20.200.1", 1, model.Visibility{}),
		foreignService("peer", "far.test.db.prod", netip.MustParseAddr(first).Next().String(), "10.20.200.2", 1, model.Visibility{}),
	}
	if got := deployed(t, c, appSLA("one", `{}`)).RRIP; got != netip.MustParseAddr(first).Next().String() {
		t.Errorf("got %s; want the first address free in the app, the one after %s", got, first)
	}
}

// Two services that can see each other and hold the same address: the one created
// later moves, bumps its address epoch and advertises the new address.
func TestServiceCreatedLaterGivesUpAContestedAddress(t *testing.T) {
	c, nm, _ := newSingleNodeMesh(t)
	res := deployed(t, c, appSLA("one", `{}`))
	const job = "one.test.web.prod"

	// An unrelated app holding the same address is no clash at all.
	nm.foreign = []RegistryEntry{foreignService("peer", "far.test.db.prod", res.RRIP, "10.20.200.1", 1, model.Visibility{})}
	c.reconcileAddresses()
	if got := localRecord(t, job); got.RRip != res.RRIP || got.RREpoch != 0 {
		t.Fatalf("moved to %s (epoch %d) for a service it cannot see", got.RRip, got.RREpoch)
	}

	// A service of the same app, created after ours: it has to move, we stay.
	later := localRecord(t, job).CreatedAt + 100
	nm.foreign = []RegistryEntry{foreignService("peer", "one.test.db.prod", res.RRIP, "10.20.200.1", later, model.Visibility{})}
	c.reconcileAddresses()
	if got := localRecord(t, job); got.RRip != res.RRIP {
		t.Fatalf("the service created first moved to %s", got.RRip)
	}

	// Created before ours: we move.
	nm.foreign = []RegistryEntry{foreignService("peer", "one.test.db.prod", res.RRIP, "10.20.200.1", 1, model.Visibility{})}
	c.reconcileAddresses()
	moved := localRecord(t, job)
	if moved.RRip == res.RRIP || moved.RREpoch != 1 {
		t.Fatalf("after the clash: address %s, epoch %d; want a new address and epoch 1", moved.RRip, moved.RREpoch)
	}
	nm.mu.Lock()
	advertised := nm.entries[job]
	nm.mu.Unlock()
	if serviceIP(advertised.Instances[0], "RR") != moved.RRip || advertised.RREpoch != 1 {
		t.Errorf("advertised %+v; want the new address with epoch 1", advertised)
	}
	if c.ipam.holds(res.RRIP) {
		t.Error("the address given up is still allocated here")
	}
	for _, cust := range LoadCustody() {
		if cust.Job.JobName == job && cust.Job.RRIP != moved.RRip {
			t.Errorf("custody still carries %s", cust.Job.RRIP)
		}
	}
}

// Only the node hosting the service's lowest instance picks the new address; a node
// hosting another instance waits for it and then adopts it.
func TestOtherHostsAdoptTheNewServiceAddress(t *testing.T) {
	c, nm, _ := newSingleNodeMesh(t)
	res := deployed(t, c, appSLA("one", `{}`))
	const job = "one.test.web.prod"
	records, _ := store.Load()
	rec := records[0]
	rec.Service.Instance = 1 // we host instance 1; "aaa" hosts instance 0
	_ = store.Remove(job, 0)
	_ = store.Upsert(rec)
	c.advertiseJob(job)

	elsewhere := foreignService("aaa", job, res.RRIP, "10.20.200.9", rec.CreatedAt, model.Visibility{})
	rival := foreignService("peer", "one.test.db.prod", res.RRIP, "10.20.200.1", 1, model.Visibility{})
	nm.foreign = []RegistryEntry{elsewhere, rival}
	c.reconcileAddresses()
	if got := localRecord(t, job); got.RRip != res.RRIP {
		t.Fatalf("a node not hosting the lowest instance picked a new address: %s", got.RRip)
	}

	elsewhere.RREpoch = 1
	elsewhere.Instances[0].ServiceIP[0].Address = "10.30.99.9"
	nm.foreign = []RegistryEntry{elsewhere, rival}
	c.reconcileAddresses()
	if got := localRecord(t, job); got.RRip != "10.30.99.9" || got.RREpoch != 1 {
		t.Fatalf("did not adopt the new address: %s, epoch %d", got.RRip, got.RREpoch)
	}
}

// An instance address is unique network-wide: any other holder created earlier, in
// whatever app, makes ours move.
func TestInstanceCreatedLaterGivesUpAContestedInstanceAddress(t *testing.T) {
	c, nm, _ := newSingleNodeMesh(t)
	deployed(t, c, appSLA("one", `{}`))
	const job = "one.test.web.prod"
	before := localRecord(t, job)

	nm.foreign = []RegistryEntry{foreignService("peer", "far.test.db.prod", "10.30.1.1", before.InstanceIP, 1, model.Visibility{})}
	c.reconcileAddresses()
	after := localRecord(t, job)
	if after.InstanceIP == before.InstanceIP {
		t.Fatal("kept an instance address an older instance holds elsewhere")
	}
	nm.mu.Lock()
	advertised := serviceIP(nm.entries[job].Instances[0], "InstanceNumber")
	nm.mu.Unlock()
	if advertised != after.InstanceIP {
		t.Errorf("advertised %s; want %s", advertised, after.InstanceIP)
	}
}

// Two nodes on the same block: the one with the higher UUID moves, announces its new
// block, and keeps what it already handed out.
func TestNodeWithHigherUUIDLeavesAContestedBlock(t *testing.T) {
	c, nm, _ := newSingleNodeMesh(t) // this node is "self"
	deployed(t, c, appSLA("one", `{}`))
	instanceIP := localRecord(t, "one.test.web.prod").InstanceIP
	mine := c.ipam.Claims()

	claim := func(node string, claims BlockClaims) RegistryEntry {
		data, _ := json.Marshal(claims)
		return RegistryEntry{JobName: BlocksJobName, NodeUUID: node, Meta: string(data)}
	}

	// A node with a higher UUID on our blocks: it is the one that moves.
	nm.foreign = []RegistryEntry{claim("zzz", mine)}
	c.reconcileAddresses()
	if got := c.ipam.Claims(); got.Global != mine.Global || got.Service["one.test"] != mine.Service["one.test"] {
		t.Fatalf("moved for a node with a higher UUID: %+v", got)
	}

	// A lower one on our global block, and on our service block for an app we cannot see.
	next := blockIn(netip.MustParsePrefix(DefaultGlobalIPRange), blockIndex("self")+1).String()
	nm.foreign = []RegistryEntry{
		claim("aaa", BlockClaims{Global: mine.Global, Service: map[string]string{"far.test": mine.Service["one.test"]}}),
		claim("bbb", BlockClaims{Global: next}),
	}
	c.reconcileAddresses()
	moved := c.ipam.Claims()
	if moved.Global == mine.Global || moved.Global == next {
		t.Fatalf("global block %s; want one neither aaa nor bbb claims", moved.Global)
	}
	if moved.Service["one.test"] != mine.Service["one.test"] {
		t.Error("left a service block over an app outside our group")
	}
	if localRecord(t, "one.test.web.prod").InstanceIP != instanceIP {
		t.Error("an address already handed out changed with the block")
	}
	nm.mu.Lock()
	announced := nm.entries[BlocksJobName].Meta
	nm.mu.Unlock()
	var got BlockClaims
	if json.Unmarshal([]byte(announced), &got) != nil || got.Global != moved.Global {
		t.Errorf("announced %q; want the new global block %s", announced, moved.Global)
	}

	// The same service block for our own app is a clash.
	nm.foreign = []RegistryEntry{claim("aaa", BlockClaims{Service: map[string]string{"one.test": mine.Service["one.test"]}})}
	c.reconcileAddresses()
	if c.ipam.Claims().Service["one.test"] == mine.Service["one.test"] {
		t.Error("stayed on a service block a lower node claims for the same app")
	}
}

// An allocation file written before blocks could move is a bare list of addresses.
func TestIPAMReadsTheOldAllocationFile(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ipam, err := NewIPAM("self", "7", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ipam.path, []byte(`["10.30.7.1","10.30.7.2"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	ipam, _ = NewIPAM("self", "7", "")
	if got, _ := ipam.AllocService("one.test", nil, nil); got != "10.30.7.3" {
		t.Errorf("got %s; want 10.30.7.3, after the two addresses of the old file", got)
	}
	if filepath.Base(ipam.path) != "ipam.json" {
		t.Errorf("unexpected allocation file %s", ipam.path)
	}
}

// A deployment that would put two running services holding one address into the same
// group is refused as a whole: nothing in it is created, and nothing running is touched.
func TestDeploymentLinkingClashingGroupsIsRefused(t *testing.T) {
	c, _, running := newSingleNodeMesh(t)
	one := deployed(t, c, appSLA("one", `{}`))
	two := deployed(t, c, appSLA("two", `{}`))
	if one.RRIP != two.RRIP {
		t.Fatalf("setup: unrelated apps should share an address, got %s and %s", one.RRIP, two.RRIP)
	}
	before := len(*running)

	// "three" shares with both, which would make "one" and "two" one group.
	res := c.DeploySLA(appSLA("three", `{"outbound":{"scope":"shared","apps":["one.test","two.test"]}}`), false)[0]
	if res.Status != "ERROR" || !strings.Contains(res.Detail, one.RRIP) ||
		!strings.Contains(res.Detail, "one.test.web.prod") || !strings.Contains(res.Detail, "two.test.web.prod") {
		t.Fatalf("got %+v; want an error naming both services and the address", res)
	}
	if len(*running) != before {
		t.Error("a refused deployment started something")
	}
	if got := localRecord(t, "one.test.web.prod").RRip; got != one.RRIP {
		t.Errorf("a running service was given a new address: %s", got)
	}

	// Sharing with only one of them links nothing that clashes.
	deployed(t, c, appSLA("four", `{"outbound":{"scope":"shared","apps":["one.test"]}}`))
}

// An address requested in the SLA is refused when a service the new one could not be
// told apart from already holds it, and accepted when the holder is out of sight.
func TestRequestedAddressInUseInTheGroupIsRefused(t *testing.T) {
	c, _, _ := newSingleNodeMesh(t)
	one := deployed(t, c, appSLA("one", `{}`))
	requesting := func(app, visibility string) DeployResult {
		return c.DeploySLA([]byte(`{"applications":[{"application_name":"`+app+`","application_namespace":"test","microservices":[{
			"microservice_name":"db","microservice_namespace":"prod","virtualization":"container","code":"nginx",
			"visibility":`+visibility+`,"addresses":{"rr_ip":"`+one.RRIP+`"}}]}]}`), false)[0]
	}
	if res := requesting("one", `{}`); res.Status != "ERROR" {
		t.Errorf("a second service of the app took the first one's address: %+v", res)
	}
	if res := requesting("two", `{"inbound":{"scope":"shared","apps":["one.test"]}}`); res.Status != "ERROR" {
		t.Errorf("a service sharing with the app took its address: %+v", res)
	}
	if res := requesting("far", `{}`); res.Status != "SCHEDULED" || res.RRIP != one.RRIP {
		t.Errorf("an unrelated app was refused an address it cannot clash on: %+v", res)
	}
}
