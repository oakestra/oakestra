package proxy

import (
	"NetManager/TableEntryCache"
	"NetManager/resolver"
	"NetManager/scope"
	"net/netip"
	"testing"
	"time"

	"github.com/google/gopacket/layers"
)

// tcpSegment builds a TCP segment with the given flags set, as the opening SYN
// of a connection and the segments that follow it are told apart by them.
func tcpSegment(t testing.TB, srcIP, dstIP string, srcPort, dstPort int, syn, ack bool) []byte {
	t.Helper()
	ip := &layers.IPv4{
		Version: 4, IHL: 5, TTL: 64, Protocol: layers.IPProtocolTCP,
		SrcIP: mustAddr(srcIP).AsSlice(), DstIP: mustAddr(dstIP).AsSlice(),
	}
	tcp := &layers.TCP{SrcPort: layers.TCPPort(srcPort), DstPort: layers.TCPPort(dstPort), SYN: syn, ACK: ack}
	if err := tcp.SetNetworkLayerForChecksum(ip); err != nil {
		t.Fatal(err)
	}
	return serialize(t, ip, tcp)
}

// visibilityFixture is a client on node A and a server on node B in two
// different apps, with the given visibility on each.
func visibilityFixture(client, server scope.Visibility) (nodeA, nodeB *Datapath) {
	clientEntry := tableEntry("clientapp", nodeAIP, clientNsIP, clientNsIPv6, clientVIP, clientVIPv6, clientInstIP, clientInstIPv6)
	clientEntry.Appname, clientEntry.Visibility = "appone", client
	serverEntry := tableEntry("serverapp", nodeBIP, serverNsIP, serverNsIPv6, serverVIP, serverVIPv6, serverInstIP, serverInstIPv6)
	serverEntry.Appname, serverEntry.Visibility = "apptwo", server
	entries := []TableEntryCache.TableEntry{clientEntry, serverEntry}
	return fakeDatapathOn(nodeAIP, newFakeEnv(entries...)), fakeDatapathOn(nodeBIP, newFakeEnv(entries...))
}

func sharedWith(app string) scope.Rule {
	return scope.Rule{Level: scope.Shared, Apps: []string{app}}
}

func TestServicesOfDifferentAppsAreIsolatedByDefault(t *testing.T) {
	nodeA, _ := visibilityFixture(scope.Visibility{}, scope.Visibility{})
	for name, packet := range map[string][]byte{
		"TCP SYN to the service address":  tcpSegment(t, clientNsIP, serverVIP, 4000, 80, true, false),
		"TCP SYN to the instance address": tcpSegment(t, clientNsIP, serverInstIP, 4000, 80, true, false),
		"UDP to the service address":      buildUDPv4(t, clientNsIP, serverVIP, 4000, 53, []byte("x")),
	} {
		if action := nodeA.Handle(Outgoing, packet); action.Kind != ActionDrop {
			t.Errorf("%s crossed into another app", name)
		}
	}
}

func TestSharedScopeOnBothEndsOpensTheWay(t *testing.T) {
	nodeA, _ := visibilityFixture(
		scope.Visibility{Outbound: sharedWith("apptwo.ns")},
		scope.Visibility{Inbound: sharedWith("appone.ns")},
	)
	if action := nodeA.Handle(Outgoing, tcpSegment(t, clientNsIP, serverVIP, 4000, 80, true, false)); action.Kind != ActionForward {
		t.Fatal("a connection both ends allow was refused")
	}

	// One end alone is not enough.
	nodeA, _ = visibilityFixture(scope.Visibility{Outbound: sharedWith("apptwo.ns")}, scope.Visibility{})
	if action := nodeA.Handle(Outgoing, tcpSegment(t, clientNsIP, serverVIP, 4000, 80, true, false)); action.Kind != ActionDrop {
		t.Fatal("a connection the callee does not allow went through")
	}
}

// The server may be called by the client's app but may not call into it. It
// must still be able to answer, and still not be able to open a connection.
func TestCalleeAnswersWhereItMayNotCall(t *testing.T) {
	client := scope.Visibility{Outbound: sharedWith("apptwo.ns")}
	server := scope.Visibility{Inbound: sharedWith("appone.ns")}

	t.Run("TCP", func(t *testing.T) {
		_, nodeB := visibilityFixture(client, server)
		if action := nodeB.Handle(Outgoing, tcpSegment(t, serverNsIP, clientInstIP, 80, 4000, true, false)); action.Kind != ActionDrop {
			t.Fatal("the server opened a connection into the client's app")
		}
		if action := nodeB.Handle(Outgoing, tcpSegment(t, serverNsIP, clientInstIP, 80, 4001, true, true)); action.Kind != ActionForward {
			t.Fatal("the server's SYN-ACK was refused")
		}
		if action := nodeB.Handle(Outgoing, tcpSegment(t, serverNsIP, clientVIP, 80, 4002, false, true)); action.Kind != ActionDrop {
			t.Fatal("a non-opening segment reached a shared service address outside the server's reach")
		}
	})

	t.Run("UDP", func(t *testing.T) {
		nodeA, nodeB := visibilityFixture(client, server)
		answer := func() ActionKind {
			return nodeB.Handle(Outgoing, buildUDPv4(t, serverNsIP, clientInstIP, 53, 4000, []byte("a"))).Kind
		}
		if answer() != ActionDrop {
			t.Fatal("the server sent a datagram nobody asked for into the client's app")
		}

		request := nodeA.Handle(Outgoing, buildUDPv4(t, clientNsIP, serverVIP, 4000, 53, []byte("q")))
		if request.Kind != ActionForward {
			t.Fatal("the client's request was refused")
		}
		if delivered := nodeB.Handle(Ingoing, request.Packet); delivered.Kind != ActionDeliver {
			t.Fatal("the request was not delivered to the server")
		}
		if answer() != ActionForward {
			t.Fatal("the server's answer to a request it received was refused")
		}
		// A different client port is a different exchange.
		if nodeB.Handle(Outgoing, buildUDPv4(t, serverNsIP, clientInstIP, 53, 4999, []byte("a"))).Kind != ActionDrop {
			t.Fatal("the server reached a client port that never called it")
		}

		// The answer flow outlives the caller's record for as long as it is in use.
		nodeB.proxycache.inbound = newInboundFlows()
		nodeB.environment.(*FakeEnv).replaceJob(t, "clientapp.ns.svc.ns", nodeB.environment.(*FakeEnv).table.SearchByJobName("clientapp.ns.svc.ns")...)
		if answer() != ActionForward {
			t.Fatal("an answer flow in use was cut off by a table refresh")
		}
	})
}

// A Service IP only means something to a service: a packet from the host, or
// from anything else that is not a local service, is not routed.
func TestOnlyLocalServicesReachServiceIPs(t *testing.T) {
	nodeA, _ := visibilityFixture(scope.Visibility{}, scope.Visibility{Inbound: scope.Rule{Level: scope.Platform}})
	if action := nodeA.Handle(Outgoing, tcpSegment(t, nodeAIP, serverVIP, 4000, 80, true, false)); action.Kind != ActionDrop {
		t.Fatal("a packet from the host was routed to a Service IP")
	}
	if action := nodeA.Handle(Outgoing, tcpSegment(t, clientNsIP, serverVIP, 4000, 80, true, false)); action.Kind != ActionForward {
		t.Fatal("a platform-wide service was not reachable from another app")
	}
}

// Instance addresses live in a range of their own; the proxy translates
// packets addressed there exactly like the ones addressed to a service.
func TestGlobalRangeIsTranslated(t *testing.T) {
	const serverGlobalInst = "10.20.4.7"
	client := tableEntry("clientapp", nodeAIP, clientNsIP, clientNsIPv6, clientVIP, clientVIPv6, clientInstIP, clientInstIPv6)
	server := tableEntry("serverapp", nodeBIP, serverNsIP, serverNsIPv6, serverVIP, serverVIPv6, serverGlobalInst, serverInstIPv6)
	nodeA := fakeDatapathOn(nodeAIP, newFakeEnv(client, server))

	packet := func() []byte { return tcpSegment(t, clientNsIP, serverGlobalInst, 4000, 80, true, false) }
	if action := nodeA.Handle(Outgoing, packet()); action.Kind != ActionDrop {
		t.Fatal("an address outside every proxy range was translated")
	}
	nodeA.GlobalIPv4Prefix = netip.MustParsePrefix(DefaultGlobalSubnetwork)
	action := nodeA.Handle(Outgoing, packet())
	if action.Kind != ActionForward || action.Dst.Addr() != mustAddr(nodeBIP) {
		t.Fatalf("a packet to an instance address in the global range was not forwarded to its node: %+v", action)
	}
}

// arriving builds what node A's proxy would send for a client packet: sourced
// from the client's instance address, addressed to the server's namespace
// address. Building it by hand stands in for a node whose proxy does not
// enforce anything.
func arriving(t *testing.T, udp, syn bool) []byte {
	t.Helper()
	if udp {
		return buildUDPv4(t, clientInstIP, serverNsIP, 4000, 53, []byte("q"))
	}
	return tcpSegment(t, clientInstIP, serverNsIP, 4000, 80, syn, !syn)
}

// The receiving node checks the caller itself instead of trusting that the
// sending node did.
func TestReceivingNodeRefusesCallersTheCalleeDoesNotAdmit(t *testing.T) {
	_, closed := visibilityFixture(scope.Visibility{}, scope.Visibility{})
	if closed.Handle(Ingoing, arriving(t, false, true)).Kind != ActionDrop {
		t.Error("a TCP connection from another app was delivered")
	}
	if closed.Handle(Ingoing, arriving(t, true, false)).Kind != ActionDrop {
		t.Error("a UDP datagram from another app was delivered")
	}
	// A segment that opens nothing is not checked: it can only belong to a
	// connection whose SYN was admitted.
	if closed.Handle(Ingoing, arriving(t, false, false)).Kind != ActionDeliver {
		t.Error("a non-opening TCP segment was held back")
	}

	_, open := visibilityFixture(scope.Visibility{Outbound: sharedWith("apptwo.ns")}, scope.Visibility{Inbound: sharedWith("appone.ns")})
	if open.Handle(Ingoing, arriving(t, false, true)).Kind != ActionDeliver {
		t.Error("a TCP connection the callee admits was refused")
	}
	if open.Handle(Ingoing, arriving(t, true, false)).Kind != ActionDeliver {
		t.Error("a UDP datagram the callee admits was refused")
	}
}

// A UDP caller is checked once; while it keeps sending, its datagrams are
// delivered without asking again.
func TestAdmittedUDPCallerIsRemembered(t *testing.T) {
	_, nodeB := visibilityFixture(scope.Visibility{Outbound: sharedWith("apptwo.ns")}, scope.Visibility{Inbound: sharedWith("appone.ns")})
	env := nodeB.environment.(*FakeEnv)
	for range 3 {
		if nodeB.Handle(Ingoing, arriving(t, true, false)).Kind != ActionDeliver {
			t.Fatal("datagram refused")
		}
	}
	if env.admissions != 1 {
		t.Errorf("the caller was checked %d times for one exchange; want 1", env.admissions)
	}
}

// admittingLater answers AdmitCaller with a lookup in flight until release is
// closed, and admits the caller afterwards.
type admittingLater struct {
	*FakeEnv
	release chan struct{}
}

func (e *admittingLater) AdmitCaller(caller, local netip.Addr) resolver.Admission {
	select {
	case <-e.release:
		return resolver.Admission{Allowed: true}
	default:
		return resolver.Admission{Resolving: e.release}
	}
}

// The first packet of a caller the node does not know yet waits for the lookup
// instead of being dropped, which for TCP would cost a one second SYN retry.
func TestPacketFromUnknownCallerWaitsForTheLookup(t *testing.T) {
	env := &admittingLater{FakeEnv: newFakeEnv(), release: make(chan struct{})}
	sink := &recordingSink{}
	nodeB := NewDatapath(env, mustAddr(nodeBIP), fixtureIPv4Prefix, fixtureIPv6Prefix, sink)

	if nodeB.Handle(Ingoing, arriving(t, false, true)).Kind != ActionDrop {
		t.Fatal("a packet from a caller still being looked up was delivered")
	}
	close(env.release)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if actions := sink.drain(); len(actions) == 1 {
			if actions[0].Kind != ActionDeliver {
				t.Fatalf("replayed packet: %+v; want it delivered", actions[0])
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the held packet was never replayed")
}
