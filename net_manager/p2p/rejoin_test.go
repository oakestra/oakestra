package p2p

import (
	"net"
	"testing"
	"time"
)

func waitForMembers(t *testing.T, m *Membership, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if m.NumMembers() >= want {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%s sees %d members; want %d", m.cfg.NodeUUID, m.NumMembers(), want)
}

// TestNodeWithoutSeedsStaysAlone pins down what strands the node that created the
// network. The members it enrolled hold its address as a seed; it holds none of theirs,
// because nothing ever gave it one. Seeds are dialled only while starting up, so once
// the other members have reaped it as dead — they keep gossiping to a dead node's
// address for GossipToTheDeadTime and never again after that, which is why a quick
// restart gets away with it and a reboot does not — no side has anything left to dial.
// The node comes up as a mesh of one and the others carry on without it.
func TestNodeWithoutSeedsStaysAlone(t *testing.T) {
	key := DeriveGossipKey("stranded-network")

	mB, err := StartMembership(MembershipConfig{
		NodeUUID: "nodeB", BindAddr: "127.0.0.1", GossipPort: 57421, SecretKey: key,
	}, NewRegistry())
	if err != nil {
		t.Fatalf("start B: %v", err)
	}
	defer func() { _ = mB.Shutdown() }()
	mC, err := StartMembership(MembershipConfig{
		NodeUUID: "nodeC", BindAddr: "127.0.0.1", GossipPort: 57422, SecretKey: key,
		Seeds: []string{"127.0.0.1:57421"},
	}, NewRegistry())
	if err != nil {
		t.Fatalf("start C: %v", err)
	}
	defer func() { _ = mC.Shutdown() }()
	waitForMembers(t, mB, 2)

	// A comes up holding the same PSK and no seed: mutually reachable, same network,
	// still alone — gossip only ever reaches an address somebody dialled.
	mA, err := StartMembership(MembershipConfig{
		NodeUUID: "nodeA", BindAddr: "127.0.0.1", GossipPort: 57423, SecretKey: key,
	}, NewRegistry())
	if err != nil {
		t.Fatalf("start A: %v", err)
	}
	defer func() { _ = mA.Shutdown() }()

	time.Sleep(2 * time.Second)
	if mA.NumMembers() != 1 {
		t.Fatalf("A sees %d members; want 1 — the test no longer reproduces the partition", mA.NumMembers())
	}
	if mB.NumMembers() != 2 {
		t.Fatalf("B sees %d members; want 2 (A is in a mesh of its own)", mB.NumMembers())
	}

	// One address to dial is all it takes to merge the two halves.
	mA.JoinLater([]string{"127.0.0.1:57421"})
	waitForMembers(t, mA, 3)
	waitForMembers(t, mC, 3)
}

// TestRememberedSeedsReJoinAfterRestart is the fix: the node restarts holding the
// endpoints of the peers that were live, and dials them on the way up.
func TestRememberedSeedsReJoinAfterRestart(t *testing.T) {
	key := DeriveGossipKey("remembered-network")

	mA, err := StartMembership(MembershipConfig{
		NodeUUID: "nodeA", BindAddr: "127.0.0.1", GossipPort: 57441, SecretKey: key,
	}, NewRegistry())
	if err != nil {
		t.Fatalf("start A: %v", err)
	}
	mB, err := StartMembership(MembershipConfig{
		NodeUUID: "nodeB", BindAddr: "127.0.0.1", GossipPort: 57442, SecretKey: key,
		Seeds: []string{"127.0.0.1:57441"},
	}, NewRegistry())
	if err != nil {
		t.Fatalf("start B: %v", err)
	}
	defer func() { _ = mB.Shutdown() }()
	mC, err := StartMembership(MembershipConfig{
		NodeUUID: "nodeC", BindAddr: "127.0.0.1", GossipPort: 57443, SecretKey: key,
		Seeds: []string{"127.0.0.1:57441"},
	}, NewRegistry())
	if err != nil {
		t.Fatalf("start C: %v", err)
	}
	defer func() { _ = mC.Shutdown() }()
	waitForMembers(t, mA, 3)

	// The addresses the seed refresh stores: every other live member's gossip endpoint.
	learned := make([]string, 0, 2)
	for _, m := range mA.Members() {
		if m.UUID != "nodeA" {
			learned = append(learned, m.Addr)
		}
	}
	if len(learned) != 2 {
		t.Fatalf("A learned %v; want both peers", learned)
	}

	_ = mA.Shutdown()
	restarted, err := StartMembership(MembershipConfig{
		NodeUUID: "nodeA", BindAddr: "127.0.0.1", GossipPort: 57441, SecretKey: key,
		Seeds: learned,
	}, NewRegistry())
	if err != nil {
		t.Fatalf("restart A: %v", err)
	}
	defer func() { _ = restarted.Shutdown() }()

	waitForMembers(t, restarted, 3)
	waitForMembers(t, mB, 3)
}

// TestAdvertisePublishesTheGivenAddress guards the other half: a peer that publishes the
// address its hostname resolves to publishes 127.0.1.1 on a Debian/Ubuntu host, which no
// other node can use.
func TestAdvertisePublishesTheGivenAddress(t *testing.T) {
	d := &mDNSDiscovery{}
	if err := d.Advertise("nodeA", 50104, []net.IP{net.ParseIP("10.21.0.7")}); err != nil {
		t.Fatalf("advertise: %v", err)
	}
	defer func() { _ = d.Close() }()

	if d.svc == nil {
		t.Fatal("no service record published")
	}
	for _, ip := range d.svc.IPs {
		if ip.IsLoopback() {
			t.Errorf("advertised a loopback address %s: peers dialling it reach themselves", ip)
		}
	}
	if len(d.svc.IPs) != 1 || !d.svc.IPs[0].Equal(net.ParseIP("10.21.0.7")) {
		t.Errorf("advertised %v; want only 10.21.0.7", d.svc.IPs)
	}
}

// Errors memberlist logs before a packet is authenticated must not turn the gossip port
// into a way to fill the disk.
func TestGossipLogIsRateLimited(t *testing.T) {
	w := &mlLogWriter{}
	now := time.Now()
	admitted := 0
	for i := 0; i < 1000; i++ {
		if _, ok := w.admit(now); ok {
			admitted++
		}
	}
	if admitted != mlLogBurst {
		t.Fatalf("admitted %d lines in one interval; want %d", admitted, mlLogBurst)
	}
	suppressed, ok := w.admit(now.Add(mlLogInterval + time.Second))
	if !ok || suppressed != 1000-mlLogBurst {
		t.Fatalf("next interval: ok=%v suppressed=%d; want a line and %d dropped", ok, suppressed, 1000-mlLogBurst)
	}
}
