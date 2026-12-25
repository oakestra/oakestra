package p2p

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// fastUsageTiming makes an interval of 60 seconds take 60 milliseconds.
func fastUsageTiming(t *testing.T) {
	t.Helper()
	second, limit := usageSecond, usageMaxMessage
	usageSecond = time.Millisecond
	t.Cleanup(func() { usageSecond, usageMaxMessage = second, limit })
}

// capacityPeer answers for another member and counts the rounds that reach it.
func capacityPeer(t *testing.T, capacity Capacity) (port int, asked *atomic.Int32) {
	t.Helper()
	asked = &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		writeJSON(w, capacity)
	}))
	t.Cleanup(srv.Close)
	_, p, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, _ = strconv.Atoi(p)
	return port, asked
}

// connectUsage runs the gateway and returns its connection, past the hello message.
func connectUsage(t *testing.T, portal *fakePortal) (*websocket.Conn, portalMessage) {
	t.Helper()
	conn, _ := nextConnection(t, portal)
	var hello portalMessage
	if err := conn.ReadJSON(&hello); err != nil || hello.Type != "hello" {
		t.Fatalf("hello: %+v (%v)", hello, err)
	}
	return conn, hello
}

func subscribe(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	if err := conn.WriteJSON(portalMessage{Type: "usage_subscribe"}); err != nil {
		t.Fatal(err)
	}
}

func readUsage(t *testing.T, conn *websocket.Conn) (portalMessage, []usageNode) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var msg portalMessage
	if err := conn.ReadJSON(&msg); err != nil || msg.Type != "usage" {
		t.Fatalf("usage: %+v (%v)", msg, err)
	}
	nodes := make([]usageNode, len(msg.Nodes))
	for i, raw := range msg.Nodes {
		if err := json.Unmarshal(raw, &nodes[i]); err != nil {
			t.Fatal(err)
		}
	}
	return msg, nodes
}

// expectSilence fails if anything arrives for a while. The connection cannot be read
// afterwards.
func expectSilence(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	var msg portalMessage
	if err := conn.ReadJSON(&msg); err == nil {
		t.Errorf("sent without being asked: %+v", msg)
	}
}

func TestUsageIsSentOnlyWhenThePortalAsks(t *testing.T) {
	portal := newFakePortal(t)
	port, asked := capacityPeer(t, Capacity{Vcpus: 4, CpuPct: 20})
	c, _ := newPortalNode(t, portal, port, "self", "zzz")
	fastUsageTiming(t)
	runPortalLoop(t, c)

	conn, hello := connectUsage(t, portal)
	if !slices.Contains(hello.Features, PortalFeatureUsage) {
		t.Errorf("features: %v", hello.Features)
	}
	expectSilence(t, conn)
	if asked.Load() != 0 {
		t.Error("the members were asked without a subscription")
	}
}

func TestSubscribedPortalReceivesTheFiguresOfEveryInterval(t *testing.T) {
	portal := newFakePortal(t)
	port, _ := capacityPeer(t, Capacity{Vcpus: 4, CpuPct: 20, MemoryMB: 8000, MemoryUsedPct: 25})
	c, nm := newPortalNode(t, portal, port, "self", "zzz")
	c.Conf.P2P.AggregationIntervalSec = 60
	fastUsageTiming(t)
	runPortalLoop(t, c)
	conn, _ := connectUsage(t, portal)

	subscribe(t, conn)
	first, _ := readUsage(t, conn)
	second, nodes := readUsage(t, conn)
	if first.Seconds < 1 || first.Seconds > 60 || second.Seconds != 60 || second.Time < first.Time || first.Time == 0 {
		t.Errorf("first %d/%d, second %d/%d", first.Time, first.Seconds, second.Time, second.Seconds)
	}
	if len(nodes) != 2 || nodes[0].NodeID != "self" || nodes[1].NodeID != "zzz" {
		t.Fatalf("nodes: %+v", nodes)
	}
	other := nodes[1]
	if other.CPUPercent == nil || *other.CPUPercent != 20 || *other.MemoryMB != 8000 || *other.MemoryPercent != 25 || other.GPUPercent != nil || other.CPUCores != 4 || other.GPUCores != 0 {
		t.Errorf("figures: %s", second.Nodes[1])
	}

	// a member that is gone is left out, not reported with zeros
	nm.setMembers("self")
	readUsage(t, conn)
	if _, nodes := readUsage(t, conn); len(nodes) != 1 {
		t.Errorf("nodes: %+v", nodes)
	}
}

func TestSubscribingAgainDoesNotStartASecondSender(t *testing.T) {
	portal := newFakePortal(t)
	c, _ := newPortalNode(t, portal, 1, "self")
	c.Conf.P2P.AggregationIntervalSec = 1
	fastUsageTiming(t)
	usageSecond = time.Second // the time of a message is in seconds
	runPortalLoop(t, c)
	conn, _ := connectUsage(t, portal)

	for range 3 {
		subscribe(t, conn)
	}
	first, _ := readUsage(t, conn)
	if second, _ := readUsage(t, conn); second.Time <= first.Time {
		t.Errorf("two messages for the interval ending at %d", first.Time)
	}
}

func TestTheIntervalIsTheNodesOwn(t *testing.T) {
	for configured, want := range map[int]int{0: 15, 40: 40} {
		t.Run(strconv.Itoa(configured), func(t *testing.T) {
			portal := newFakePortal(t)
			c, _ := newPortalNode(t, portal, 1, "self")
			c.Conf.P2P.AggregationIntervalSec = configured
			fastUsageTiming(t)
			usageSecond = 10 * time.Millisecond
			runPortalLoop(t, c)
			conn, _ := connectUsage(t, portal)

			// an earlier portal names an interval of its own
			if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"usage_subscribe","interval":3600}`)); err != nil {
				t.Fatal(err)
			}
			readUsage(t, conn)
			if msg, _ := readUsage(t, conn); msg.Seconds != want {
				t.Errorf("covered %d, want %d", msg.Seconds, want)
			}
		})
	}
}

func TestUsageSubscriptionEndsWithTheConnection(t *testing.T) {
	portal := newFakePortal(t)
	c, _ := newPortalNode(t, portal, 1, "self")
	fastUsageTiming(t)
	runPortalLoop(t, c)
	conn, _ := connectUsage(t, portal)
	subscribe(t, conn)
	readUsage(t, conn)
	_ = conn.WriteJSON(portalMessage{Type: "retire"})

	next, _ := connectUsage(t, portal)
	expectSilence(t, next)
}

func TestSwitchingUsageOffSpreadsAndSurvivesRelinking(t *testing.T) {
	portal := newFakePortal(t)
	c, nm := newPortalNode(t, portal, 1, "self")
	fastUsageTiming(t)
	runPortalLoop(t, c)
	connectUsage(t, portal)
	before := portalState().LinkedAt

	if err := SetPortalUsage(false); err != nil {
		t.Fatal(err)
	}
	conn, hello := connectUsage(t, portal)
	if slices.Contains(hello.Features, PortalFeatureUsage) {
		t.Errorf("features: %v", hello.Features)
	}
	subscribe(t, conn)
	expectSilence(t, conn)
	if !c.PortalStatus().UsageOff || portalState().LinkedAt <= before {
		t.Errorf("status %+v, state dated %d after %d", c.PortalStatus(), portalState().LinkedAt, before)
	}
	// the other members learn of the change from the newer date
	waitFor(t, "the change to be announced", func() bool {
		notice, ok := nm.notice("self")
		return ok && notice.LinkedAt == portalState().LinkedAt && notice.NoUsage
	})

	if err := UnlinkPortal(); err != nil {
		t.Fatal(err)
	}
	if err := SetPortalUsage(true); err == nil {
		t.Error("switched without a link")
	}
	if _, err := LinkPortal("self", portal.URL, testInstallation, "one-time", "", false); err != nil {
		t.Fatal(err)
	}
	if !portalState().NoUsage {
		t.Error("linking again switched the usage figures on")
	}
}

func TestPortalUsageRoute(t *testing.T) {
	portal := newFakePortal(t)
	c, _ := newPortalNode(t, portal, 1, "self")
	post := func(body string) int {
		w := httptest.NewRecorder()
		c.portalUsageHandler(w, httptest.NewRequest(http.MethodPost, "/ctrl/portal/usage", strings.NewReader(body)))
		return w.Code
	}
	if code := post(`{"on":false}`); code != http.StatusOK || !portalState().NoUsage {
		t.Errorf("off: %d", code)
	}
	if code := post(`{"on":true}`); code != http.StatusOK || portalState().NoUsage {
		t.Errorf("on: %d", code)
	}
}

func TestUsageNodesLeaveOutWhatIsUnknown(t *testing.T) {
	number := func(v float64) *float64 { return &v }
	rows := []MemberCapacity{
		{NodeUUID: "n1", Capacity: &Capacity{Vcpus: 8, CpuPct: 21.6666, MemoryMB: 1000, MemoryUsedPct: 0, Vgpus: 1, Usage: []InstanceUsage{
			{ServiceID: "web", InstanceNumber: 1, CpuPercent: number(0.456)},
			{ServiceID: "web", CpuPercent: number(0)},
			{ServiceID: "db"},
		}}},
		{NodeUUID: "silent", Error: "timeout"},
		// reports nothing about itself, and as full
		{NodeUUID: "n0", Capacity: &Capacity{CpuPct: 100, MemoryUsedPct: 100}},
	}
	data, err := json.Marshal(usageNodes(rows))
	if err != nil {
		t.Fatal(err)
	}
	// 0 was measured, what is left out was not
	want := `[{"node_id":"n0"},` +
		`{"node_id":"n1","cpu_percent":21.67,"cpu_cores":8,"memory_mb":1000,"memory_percent":0,"gpu_percent":0,"gpu_cores":1,"instances":[` +
		`{"service_id":"db","instance_number":0},` +
		`{"service_id":"web","instance_number":0,"cpu_percent":0},` +
		`{"service_id":"web","instance_number":1,"cpu_percent":0.46}]}]`
	if string(data) != want {
		t.Errorf("got  %s\nwant %s", data, want)
	}
}

func TestLargeUsageIsSplitByNode(t *testing.T) {
	old := usageMaxMessage
	t.Cleanup(func() { usageMaxMessage = old })
	usageMaxMessage = 600
	instances := func(n int) []InstanceUsage {
		out := make([]InstanceUsage, n)
		for i := range out {
			out[i] = InstanceUsage{ServiceID: "app.ns.web.ns", InstanceNumber: i}
		}
		return out
	}
	var nodes []usageNode
	for i := range 5 {
		nodes = append(nodes, usageNode{NodeID: "node-" + strconv.Itoa(i), CPUCores: 64, GPUCores: 8, Instances: instances(3)})
	}
	nodes = append(nodes, usageNode{NodeID: "crowded", CPUCores: 64, GPUCores: 8, Instances: instances(40)})

	messages := usageMessages(1200, 60, nodes)
	if len(messages) < 3 {
		t.Fatalf("%d messages", len(messages))
	}
	seen := map[string]int{}
	for _, msg := range messages {
		data, _ := json.Marshal(msg)
		if len(data) > usageMaxMessage || msg.Time != 1200 || msg.Seconds != 60 {
			t.Errorf("%d bytes: %s", len(data), data)
		}
		for _, raw := range msg.Nodes {
			var node usageNode
			_ = json.Unmarshal(raw, &node)
			seen[node.NodeID]++
			if node.CPUCores != 64 || node.GPUCores != 8 {
				t.Errorf("cores: %s", raw)
			}
			if node.NodeID == "crowded" && node.Instances != nil {
				t.Error("a node too large for a message kept its instances")
			}
		}
	}
	if len(seen) != 6 || seen["node-0"] != 1 || seen["crowded"] != 1 {
		t.Errorf("nodes: %v", seen)
	}
}

func TestUsageIntervalsAreAlignedToTheClock(t *testing.T) {
	for _, at := range []int64{120, 121, 179} {
		if got := nextBoundary(time.Unix(at, 1), time.Minute).Unix(); got != 180 {
			t.Errorf("after %d: %d", at, got)
		}
	}
}

// Closing the connection does not wait for the interval that is running.
func TestALongIntervalDoesNotHoldUpTheReconnect(t *testing.T) {
	portal := newFakePortal(t)
	port, asked := capacityPeer(t, Capacity{})
	c, _ := newPortalNode(t, portal, port, "self", "zzz")
	c.Conf.P2P.AggregationIntervalSec = 3600
	fastUsageTiming(t)
	usageSecond = time.Second
	runPortalLoop(t, c)
	conn, _ := connectUsage(t, portal)

	subscribe(t, conn)
	_ = conn.WriteJSON(portalMessage{Type: "retire"})
	connectUsage(t, portal)
	if got := asked.Load(); got != 0 {
		t.Errorf("%d rounds before the end of the interval", got)
	}
}

// contractNode is the node of the message as portals were told to expect it.
const contractNode = `"cpu_percent":23.5,"cpu_cores":8,"memory_mb":32768,"memory_percent":37.5,"gpu_percent":61.5,"gpu_cores":1,` +
	`"instances":[{"service_id":"shop.prod.web.prod","instance_number":0,"cpu_percent":4.2,"memory_bytes":268435456,` +
	`"network_in_bytes":982114713,"network_out_bytes":137937205,"network_since":1798100000000}]}`

// The whole way, for another member's instances and for the gateway's own: from the
// capacity answer to the message on the connection, by its names on the wire.
func TestUsageMessageOfMembersAndGateway(t *testing.T) {
	var capacity Capacity
	if err := json.Unmarshal([]byte(`{"vcpus":8,"cpu_pct":23.5,"memory_mb":32768,"memory_used_pct":37.5,"vgpus":1,"gpu_pct":61.5,
		"usage":[{"service_id":"shop.prod.web.prod","instance_number":0,"cpu_percent":4.2,"memory_bytes":268435456,
		"network_in_bytes":982114713,"network_out_bytes":137937205,"network_since":1798100000000}]}`), &capacity); err != nil {
		t.Fatal(err)
	}
	portal := newFakePortal(t)
	port, _ := capacityPeer(t, capacity)
	c, _ := newPortalNode(t, portal, port, "self", "zzz")
	c.usage.figures = []InstanceUsage{{ServiceID: "shop.prod.db.prod", InstanceNumber: 1}}
	c.Conf.P2P.AggregationIntervalSec = 60
	fastUsageTiming(t)
	runPortalLoop(t, c)
	conn, _ := connectUsage(t, portal)

	subscribe(t, conn)
	msg, nodes := readUsage(t, conn)
	if len(nodes) != 2 {
		t.Fatalf("nodes: %+v", nodes)
	}
	if want := `{"node_id":"zzz",` + contractNode; string(msg.Nodes[1]) != want {
		t.Errorf("got  %s\nwant %s", msg.Nodes[1], want)
	}
	// the gateway's own instance, of which nothing is known but that it is there
	if own := string(msg.Nodes[0]); !strings.Contains(own, `"instances":[{"service_id":"shop.prod.db.prod","instance_number":1}]`) {
		t.Errorf("own: %s", own)
	}
}

// linkedNode is this node holding the given link, next to a member "peer" that holds and
// announces another one.
func linkedNode(t *testing.T, mine, theirs PortalLink) *Controller {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, theirs) }))
	t.Cleanup(srv.Close)
	_, p, _ := net.SplitHostPort(srv.Listener.Addr().String())
	port, _ := strconv.Atoi(p)
	c, nm := newPortalNode(t, nil, port, "self", "peer")
	storeLink(t, mine)
	data, _ := json.Marshal(portalNotice{LinkedAt: theirs.LinkedAt, NoUsage: theirs.NoUsage})
	nm.put(RegistryEntry{JobName: PortalJobName, NodeUUID: "peer", Meta: string(data)})
	return c
}

func storeLink(t *testing.T, link PortalLink) {
	t.Helper()
	if _, err := UpdateCreds(func(creds *Creds) error { creds.Portal = &link; return nil }); err != nil {
		t.Fatal(err)
	}
}

func testLink(age time.Duration, noUsage bool) PortalLink {
	return PortalLink{
		URL: "https://portal.example.org", InstallationID: testInstallation, LinkSecret: "s",
		Issuer: "https://portal.example.org", JWKSURI: "https://portal.example.org/jwks",
		LinkedAt: time.Now().Add(-age).Unix(), NoUsage: noUsage,
	}
}

// An earlier version copies the link without the setting, but with its date.
func TestSettingAnEarlierVersionDroppedIsTakenOverAgain(t *testing.T) {
	off := testLink(time.Minute, true)
	dropped := off
	dropped.NoUsage = false
	c := linkedNode(t, dropped, off)
	c.syncPortalLink()
	if got := portalState(); !got.NoUsage || got.LinkedAt != off.LinkedAt {
		t.Errorf("after the upgrade: %+v", got)
	}

	// an earlier version drops it from a removal too
	removed := PortalLink{Unlinked: true, LinkedAt: off.LinkedAt, NoUsage: true}
	dropped = removed
	dropped.NoUsage = false
	c = linkedNode(t, dropped, removed)
	c.syncPortalLink()
	if got := portalState(); got != removed {
		t.Errorf("a removal after the upgrade: %+v", got)
	}

	// and not the other way round
	dropped = off
	dropped.NoUsage = false
	c = linkedNode(t, off, dropped)
	c.syncPortalLink()
	if !portalState().NoUsage {
		t.Error("a member without the setting switched it on again")
	}
}

// Said again where it is off already, "off" reaches the members that lack it.
func TestSwitchingOffAgainSpreadsAgain(t *testing.T) {
	off := testLink(time.Minute, true)
	linkedNode(t, off, off)
	if err := SetPortalUsage(false); err != nil {
		t.Fatal(err)
	}
	if got := portalState(); !got.NoUsage || got.LinkedAt <= off.LinkedAt {
		t.Errorf("dated %d, was %d", got.LinkedAt, off.LinkedAt)
	}
}

func TestSwitchingDoesNotBringAnOldLinkBack(t *testing.T) {
	removed := PortalLink{Unlinked: true, LinkedAt: time.Now().Add(-time.Second).Unix()}
	c := linkedNode(t, testLink(time.Hour, false), removed)
	w := httptest.NewRecorder()
	c.portalUsageHandler(w, httptest.NewRequest(http.MethodPost, "/ctrl/portal/usage", strings.NewReader(`{"on":false}`)))
	if w.Code != http.StatusConflict || portalState().active() {
		t.Errorf("status %d, linked %v", w.Code, portalState().active())
	}
}

// A change made while the link was being fetched is not written over.
func TestFetchedLinkDoesNotReplaceANewerOne(t *testing.T) {
	theirs := testLink(time.Minute, false)
	var meanwhile atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := SetPortalUsage(false); err == nil {
			meanwhile.Store(true)
		}
		writeJSON(w, theirs)
	}))
	t.Cleanup(srv.Close)
	_, p, _ := net.SplitHostPort(srv.Listener.Addr().String())
	port, _ := strconv.Atoi(p)
	c, nm := newPortalNode(t, nil, port, "self", "peer")
	storeLink(t, testLink(time.Hour, false))
	data, _ := json.Marshal(portalNotice{LinkedAt: theirs.LinkedAt})
	nm.put(RegistryEntry{JobName: PortalJobName, NodeUUID: "peer", Meta: string(data)})
	c.syncPortalLink()
	if !meanwhile.Load() || !portalState().NoUsage {
		t.Errorf("the switch made during the fetch is lost: %+v", portalState())
	}
}

// A state dated by a clock that was a day ahead is replaced by one the others follow.
func TestUnlinkAfterAClockThatWasAhead(t *testing.T) {
	for name, change := range map[string]func() error{
		"unlink": UnlinkPortal,
		"switch": func() error { return SetPortalUsage(false) },
	} {
		t.Run(name, func(t *testing.T) {
			ahead := testLink(-24*time.Hour, false)
			linkedNode(t, ahead, ahead)
			if err := change(); err != nil {
				t.Fatal(err)
			}
			if got := portalState().LinkedAt; got > time.Now().Add(portalMaxClockSkew).Unix() {
				t.Errorf("dated %s ahead", time.Until(time.Unix(got, 0)).Round(time.Minute))
			}
		})
	}
}

// A clock that is set back does not stretch the wait for the end of an interval, and the
// wait runs on the clock that cannot be set.
func TestAClockSetBackDoesNotStopTheFigures(t *testing.T) {
	now := time.Now()
	beforeTheJump := nextBoundary(now.Add(time.Hour), time.Minute)
	boundary, end := intervalEnd(now, beforeTheJump, time.Minute)
	if wait := end.Sub(now); wait > time.Minute || boundary.Sub(now) > time.Minute {
		t.Errorf("the interval ends in %s", wait)
	}
	if end == end.Round(0) {
		t.Error("the end is a time of the wall clock")
	}
	// a timer that ran early does not report the same interval twice
	next := nextBoundary(now, time.Minute)
	if boundary, _ := intervalEnd(now, next, time.Minute); !boundary.Equal(next.Add(time.Minute)) {
		t.Errorf("reported as %s again", boundary)
	}
}
