package p2p

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go_node_engine/util/iotools"

	"github.com/gorilla/mux"
)

// otherMember is a second member of the mesh, which can drop out and come back.
type otherMember struct {
	uuid string
	nm   *registryNetManager
	// started counts the instances it hosts besides the first
	started int
	// asked counts the requests made to its control API
	asked atomic.Int32
}

func knows(c *Controller, uuid string) bool {
	_, known := c.known.get(uuid)
	return known
}

// newTwoNodeMesh returns a mesh of this node and "away", which hosts one instance, as
// recorded by a first refresh.
func newTwoNodeMesh(t *testing.T) (*Controller, *otherMember) {
	t.Helper()
	c, nm, _ := newSingleNodeMesh(t)
	old := credsDirPath
	credsDirPath = t.TempDir()
	t.Cleanup(func() { credsDirPath = old })

	away := &otherMember{uuid: "away", nm: nm}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		away.asked.Add(1)
		if r.URL.Path == "/ctrl/capacity" {
			writeJSON(w, Capacity{Hostname: "edge-2", Arch: "arm64", Vcpus: 8, MemoryMB: 4096, FreeMemMB: 1024})
		}
	}))
	t.Cleanup(server.Close)
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c.ControlPort, _ = strconv.Atoi(port)
	away.join()
	c.refreshKnownMembers()
	return c, away
}

func (o *otherMember) entry() RegistryEntry {
	entry := RegistryEntry{JobName: scalingJob, NodeUUID: o.uuid}
	for i := range 1 + o.started {
		entry.Instances = append(entry.Instances, InstanceEntry{InstanceNumber: i, Status: StatusRunning})
	}
	return entry
}

func (o *otherMember) join() {
	o.nm.mu.Lock()
	defer o.nm.mu.Unlock()
	o.nm.others = []MemberInfo{{UUID: o.uuid, Addr: "127.0.0.1:7946"}}
	o.nm.foreign = []RegistryEntry{o.entry()}
}

// leave takes the member out of the mesh, as the NetManager reports it.
func (o *otherMember) leave(c *Controller) {
	lost := []RegistryEntry{o.entry()}
	o.nm.mu.Lock()
	o.nm.others, o.nm.foreign = nil, nil
	o.nm.mu.Unlock()
	// the failover the report starts is not what is tested here: it returns at once
	// for a node in a maintenance window
	c.maintMu.Lock()
	c.maintenance = map[string]int64{o.uuid: time.Now().Add(time.Hour).Unix()}
	c.maintMu.Unlock()
	noted := awaitDeparture(c, o.uuid)
	reportDeparture(c, o.uuid, lost)
	noted()
}

// awaitDeparture returns a function that waits until the departure of a member, reported
// after this call, has been noted and stored.
func awaitDeparture(c *Controller, uuid string) func() {
	// a time of long ago shows it
	const longAgo = 1
	c.known.mu.Lock()
	m, known := c.known.members[uuid]
	if known {
		m.LastSeen = longAgo
		c.known.members[uuid] = m
	}
	c.known.mu.Unlock()
	return func() {
		for deadline := time.Now().Add(5 * time.Second); known; time.Sleep(time.Millisecond) {
			if m, _ := c.known.get(uuid); m.LastSeen != longAgo {
				break
			}
			if time.Now().After(deadline) {
				panic("the departure of " + uuid + " was not noted")
			}
		}
		// held until it is stored too
		c.known.update.Lock()
		defer c.known.update.Unlock()
	}
}

func reportDeparture(c *Controller, uuid string, lost []RegistryEntry) {
	body, _ := json.Marshal(nodeEventPayload{NodeUUID: uuid, Lost: lost})
	c.nodeLeaveHandler(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/ctrl/nodeleave", bytes.NewReader(body)))
}

func listNetwork(t *testing.T, c *Controller) apiCluster {
	t.Helper()
	router := mux.NewRouter()
	c.apiRoutes(router)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/clusters", nil))
	var clusters []apiCluster
	if err := json.Unmarshal(w.Body.Bytes(), &clusters); err != nil || len(clusters) != 1 {
		t.Fatalf("%v: %s", err, w.Body)
	}
	return clusters[0]
}

func awayNodes(cluster apiCluster) []apiNode {
	var found []apiNode
	for _, n := range cluster.Nodes {
		if n.NodeID == "away" {
			found = append(found, n)
		}
	}
	return found
}

// afterRestart is the controller of the same node after its daemon started again.
func afterRestart(c *Controller) *Controller {
	return &Controller{
		NodeUUID: c.NodeUUID, ipam: c.ipam, peers: c.peers, scheme: c.scheme,
		nm: c.nm, ControlPort: c.ControlPort, statuses: map[instanceKey]instanceStatus{},
	}
}

func TestAbsentMemberStaysListed(t *testing.T) {
	c, away := newTwoNodeMesh(t)
	present := listNetwork(t, c) // which also records the host names
	away.leave(c)

	for name, ctrl := range map[string]*Controller{"at once": c, "after a restart": afterRestart(c)} {
		t.Run(name, func(t *testing.T) {
			cluster := listNetwork(t, ctrl)
			nodes := awayNodes(cluster)
			if len(nodes) != 1 {
				t.Fatalf("listed %d times", len(nodes))
			}
			n := nodes[0]
			if n.Status != NodeUnreachable || n.LastSeen == 0 || !strings.Contains(n.Error, "since") {
				t.Errorf("listed as %+v", n)
			}
			if n.Hostname != "edge-2" || n.Architecture != "arm64" || n.Address != "127.0.0.1" || len(n.Instances) != 1 {
				t.Errorf("what was last seen is missing: %+v", n)
			}
			if cluster.ActiveNodes != present.ActiveNodes-1 || cluster.TotalCpuCores != present.TotalCpuCores-8 {
				t.Errorf("totals count an absent node: %d nodes, %d cores", cluster.ActiveNodes, cluster.TotalCpuCores)
			}
		})
	}

	away.join()
	c.maintMu.Lock()
	c.maintenance = nil
	c.maintMu.Unlock()
	nodes := awayNodes(listNetwork(t, c))
	if len(nodes) != 1 || nodes[0].Status != NodeActive || nodes[0].LastSeen != 0 || nodes[0].Error != "" {
		t.Errorf("back again, listed as %+v", nodes)
	}
}

func TestAbsentMemberListsOnlyWhatIsNowhereElse(t *testing.T) {
	listed := func(t *testing.T, c *Controller) int {
		total := 0
		for _, n := range listNetwork(t, c).Nodes {
			total += len(n.Instances)
		}
		return total
	}
	t.Run("running elsewhere", func(t *testing.T) {
		c, away := newTwoNodeMesh(t)
		away.leave(c)
		moved := away.entry()
		moved.NodeUUID = "self"
		away.nm.mu.Lock()
		away.nm.entries[scalingJob] = moved
		away.nm.mu.Unlock()
		if n := awayNodes(listNetwork(t, c))[0]; len(n.Instances) != 0 || listed(t, c) != 1 {
			t.Errorf("%d listed, on the absent node %+v", listed(t, c), n.Instances)
		}
	})
	t.Run("waiting to be placed", func(t *testing.T) {
		c, away := newTwoNodeMesh(t)
		away.leave(c)
		_ = SaveCustody(CustodyRecord{Job: DeployableService{JobName: scalingJob}, Pending: true})
		if got := listed(t, c); got != 0 {
			t.Errorf("%d listed", got)
		}
	})
	t.Run("removed", func(t *testing.T) {
		c, away := newTwoNodeMesh(t)
		away.leave(c)
		if err := c.Undeploy(scalingJob, 0); err != nil {
			t.Fatal(err)
		}
		if got := listed(t, c); got != 0 {
			t.Errorf("%d listed", got)
		}
	})
	t.Run("removed by another member", func(t *testing.T) {
		c, away := newTwoNodeMesh(t)
		away.leave(c)
		r := mux.SetURLVars(httptest.NewRequest(http.MethodDelete, "/", nil), map[string]string{"job": scalingJob, "instance": "0"})
		c.custodyDeleteHandler(httptest.NewRecorder(), r)
		if got := listed(t, c); got != 0 {
			t.Errorf("%d listed", got)
		}
	})
	t.Run("two absent members had it", func(t *testing.T) {
		c, away := newTwoNodeMesh(t)
		away.leave(c)
		second := &otherMember{uuid: "second", nm: away.nm}
		second.join()
		c.refreshKnownMembers()
		second.leave(c)
		if got := listed(t, c); got != 1 {
			t.Errorf("%d listed", got)
		}
	})
}

func TestRevocationRemovesAnAbsentMember(t *testing.T) {
	enrolled := func(t *testing.T) (*Controller, *otherMember) {
		c, away := newTwoNodeMesh(t)
		// "away" is not in the roster: another member admitted it
		if err := SaveCreds(Creds{GossipKey: "key", Roster: map[string]string{"self": testFingerprint(1)}}); err != nil {
			t.Fatal(err)
		}
		away.leave(c)
		return c, away
	}
	gone := func(t *testing.T, c *Controller) {
		t.Helper()
		if nodes := awayNodes(listNetwork(t, c)); len(nodes) != 0 {
			t.Errorf("still listed: %+v", nodes)
		}
		dir, _ := iotools.CreateOakestraStateDir()
		if data, _ := os.ReadFile(filepath.Join(dir, knownFileName)); strings.Contains(string(data), `"away"`) {
			t.Errorf("still stored: %s", data)
		}
		// even if the revocation were no longer in the credentials
		_ = SaveCreds(Creds{GossipKey: "key"})
		if nodes := awayNodes(listNetwork(t, afterRestart(c))); len(nodes) != 0 {
			t.Errorf("back after a restart: %+v", nodes)
		}
	}
	t.Run("revoked here", func(t *testing.T) {
		c, _ := enrolled(t)
		if err := c.RevokeAndRotate("away"); err != nil {
			t.Fatal(err)
		}
		gone(t, c)
	})
	t.Run("revoked on another member", func(t *testing.T) {
		c, _ := enrolled(t)
		body := `{"gossip_key":"next","revoked":{"away":""}}`
		w := httptest.NewRecorder()
		c.rotateHandler(w, httptest.NewRequest(http.MethodPost, "/ctrl/rotate", strings.NewReader(body)))
		if w.Code != http.StatusOK {
			t.Fatal(w.Code, w.Body)
		}
		gone(t, c)
	})
	t.Run("unknown node", func(t *testing.T) {
		c, _ := enrolled(t)
		if err := c.RevokeAndRotate("stranger"); err == nil {
			t.Error("a node nobody has seen was revoked")
		}
	})
}

// What a node hosted when it left counts, not what the last refresh saw.
func TestAbsentMemberListsWhatItHostedWhenItLeft(t *testing.T) {
	c, away := newTwoNodeMesh(t)
	away.started = 1
	away.leave(c)
	if n := awayNodes(listNetwork(t, c))[0]; len(n.Instances) != 2 {
		t.Errorf("listed with %+v", n.Instances)
	}
}

// A member that joins is recorded when it is reported, not only at the next refresh.
func TestJoiningMemberIsRecorded(t *testing.T) {
	c, away := newTwoNodeMesh(t)
	second := &otherMember{uuid: "second", nm: away.nm}
	second.join()
	c.nodeJoinHandler(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/ctrl/nodejoin", nil))
	dir, _ := iotools.CreateOakestraStateDir()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		data, _ := os.ReadFile(filepath.Join(dir, knownFileName))
		if strings.Contains(string(data), `"second"`) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("not recorded: %s", data)
		}
	}
}

// Revoking a node outside the roster revokes the certificate it announced.
func TestRevocationOutsideTheRosterKeepsTheFingerprint(t *testing.T) {
	c, away := newTwoNodeMesh(t)
	if err := SaveCreds(Creds{GossipKey: "key", Roster: map[string]string{"self": testFingerprint(1)}}); err != nil {
		t.Fatal(err)
	}
	away.nm.mu.Lock()
	away.nm.foreign = append(away.nm.foreign, RegistryEntry{JobName: RosterJobName, NodeUUID: "away", Meta: testFingerprint(2)})
	away.nm.mu.Unlock()
	c.refreshKnownMembers()
	away.leave(c)
	if err := c.RevokeAndRotate("away"); err != nil {
		t.Fatal(err)
	}
	if creds, _ := LoadCreds(); creds.Revoked["away"] != testFingerprint(2) {
		t.Errorf("revoked as %q", creds.Revoked["away"])
	}
}

// from builds a request made with the given client certificate.
func from(certificate, path, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.TLS = nil
	if certificate != "" {
		r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{Raw: []byte(certificate)}}}
	}
	return r
}

func TestLeavingIsForgotten(t *testing.T) {
	c, away := newTwoNodeMesh(t)
	if err := SaveCreds(Creds{GossipKey: "key", Roster: map[string]string{
		"away": Fingerprint([]byte("away")), "third": Fingerprint([]byte("third")),
	}}); err != nil {
		t.Fatal(err)
	}
	forget := func(certificate string) int {
		w := httptest.NewRecorder()
		c.forgetHandler(w, from(certificate, "/ctrl/forget", `{"node_uuid":"away"}`))
		return w.Code
	}
	for _, certificate := range []string{"", "third", "stranger"} {
		if code := forget(certificate); code != http.StatusForbidden {
			t.Errorf("accepted from %q: %d", certificate, code)
		}
	}
	if !knows(c, "away") {
		t.Fatal("forgotten on somebody else's word")
	}

	if code := forget("away"); code != http.StatusOK {
		t.Fatal(code)
	}
	c.refreshKnownMembers() // it is still a member for a moment
	away.leave(c)
	for _, ctrl := range []*Controller{c, afterRestart(c)} {
		if nodes := awayNodes(listNetwork(t, ctrl)); len(nodes) != 0 {
			t.Errorf("still listed: %+v", nodes)
		}
	}
}

// A node that only announces its certificate, because another member admitted it, is
// recognised by that.
func TestLeavingIsRecognisedByTheAnnouncedCertificate(t *testing.T) {
	c, away := newTwoNodeMesh(t)
	away.nm.mu.Lock()
	away.nm.foreign = append(away.nm.foreign,
		RegistryEntry{JobName: RosterJobName, NodeUUID: "away", Meta: Fingerprint([]byte("away"))})
	away.nm.mu.Unlock()
	w := httptest.NewRecorder()
	c.forgetHandler(w, from("away", "/ctrl/forget", `{"node_uuid":"away"}`))
	if w.Code != http.StatusOK || knows(c, "away") {
		t.Errorf("status %d", w.Code)
	}
}

func TestOnlyTheNodeItselfAnnouncesItsLeaving(t *testing.T) {
	c, away := newTwoNodeMesh(t)
	if err := SaveCreds(Creds{GossipKey: "key", Roster: map[string]string{"self": Fingerprint([]byte("self"))}}); err != nil {
		t.Fatal(err)
	}
	before := away.asked.Load()
	w := httptest.NewRecorder()
	c.leaveHandler(w, from("away", "/ctrl/leave", ""))
	if w.Code != http.StatusForbidden || away.asked.Load() != before {
		t.Errorf("another member made this node announce it: %d", w.Code)
	}
	w = httptest.NewRecorder()
	c.leaveHandler(w, from("self", "/ctrl/leave", ""))
	if w.Code != http.StatusOK || away.asked.Load() != before+1 {
		t.Errorf("status %d, %d requests", w.Code, away.asked.Load()-before)
	}
}

func TestAbsentMemberIsNoMember(t *testing.T) {
	c, away := newTwoNodeMesh(t)
	away.leave(c)
	before := away.asked.Load()

	if res := c.DeploySLA([]byte(scalingSLA), false)[0]; res.Host != "self" {
		t.Errorf("placed on %q", res.Host)
	}
	c.reReplicateCustody()
	for _, row := range c.sweepCapacity(t.Context(), nil, nil) {
		if row.NodeUUID == "away" {
			t.Error("asked for its capacity")
		}
	}
	if gateway := c.portalGateway(); gateway != "self" {
		t.Errorf("gateway %q", gateway)
	}
	if away.asked.Load() != before {
		t.Error("the absent node was contacted")
	}
}

func TestKnownMembersFile(t *testing.T) {
	path := func() string {
		dir, _ := iotools.CreateOakestraStateDir()
		return filepath.Join(dir, knownFileName)
	}
	t.Run("damaged", func(t *testing.T) {
		c, _ := newTwoNodeMesh(t)
		_ = os.WriteFile(path(), []byte(`{"version":1,"members":[`), 0o600)
		next := afterRestart(c)
		next.refreshKnownMembers()
		if !knows(next, "away") {
			t.Error("no new list was started")
		}
	})
	t.Run("from a newer version", func(t *testing.T) {
		c, _ := newTwoNodeMesh(t)
		newer := `{"version":2,"members":"in another shape"}`
		_ = os.WriteFile(path(), []byte(newer), 0o600)
		next := afterRestart(c)
		next.refreshKnownMembers()
		if data, _ := os.ReadFile(path()); string(data) != newer {
			t.Errorf("overwritten with %s", data)
		}
		if !knows(next, "away") {
			t.Error("the members here are not recorded")
		}
	})
	t.Run("written only on a change", func(t *testing.T) {
		c, _ := newTwoNodeMesh(t)
		if err := os.Remove(path()); err != nil {
			t.Fatal("nothing was written:", err)
		}
		c.refreshKnownMembers()
		c.refreshKnownMembers()
		if _, err := os.Stat(path()); err == nil {
			t.Error("written again without a change")
		}
	})
	t.Run("bounded", func(t *testing.T) {
		c, _ := newTwoNodeMesh(t)
		list := knownList{Version: knownVersion}
		for i := range maxKnownMembers + 5 {
			list.Members = append(list.Members, knownMember{UUID: "n" + strconv.Itoa(i), LastSeen: int64(i + 1)})
		}
		data, _ := json.Marshal(list)
		_ = os.WriteFile(path(), data, 0o600)
		next := afterRestart(c)
		next.refreshKnownMembers()
		if got := len(next.known.snapshot()); got != maxKnownMembers {
			t.Errorf("%d members kept", got)
		}
		if knows(next, "n0") || !knows(next, "away") {
			t.Error("the longest absent did not go first")
		}
	})
}

// A node can say that it is leaving and then stay: it is a member like any other, and
// is kept track of again once the grace for stopping it has passed.
func TestLeavingNodeThatStaysIsRecordedAgain(t *testing.T) {
	c, away := newTwoNodeMesh(t)
	c.known.forget("away")
	c.refreshKnownMembers() // still within the grace
	if knows(c, "away") {
		t.Fatal("recorded at once")
	}
	if nodes := awayNodes(listNetwork(t, c)); len(nodes) != 1 || nodes[0].Status == NodeUnreachable {
		t.Errorf("listed while it is here as %+v", nodes)
	}

	c.known.mu.Lock()
	c.known.leaving["away"] = time.Now().Add(-ForgetGrace - time.Second)
	c.known.mu.Unlock()
	c.refreshKnownMembers()
	away.leave(c)
	nodes := awayNodes(listNetwork(t, c))
	if len(nodes) != 1 || nodes[0].Status != NodeUnreachable {
		t.Errorf("after it stayed and then dropped out: %+v", nodes)
	}
}

// The word is not sent when there are members and none of them takes it.
func TestLeavingFailsWhenNoMemberHears(t *testing.T) {
	c, away := newTwoNodeMesh(t)
	if err := SaveCreds(Creds{GossipKey: "key", Roster: map[string]string{"self": Fingerprint([]byte("self"))}}); err != nil {
		t.Fatal(err)
	}
	leave := func() int {
		w := httptest.NewRecorder()
		c.leaveHandler(w, from("self", "/ctrl/leave", ""))
		return w.Code
	}
	c.ControlPort = 1 // nothing listens there
	if code := leave(); code != http.StatusBadGateway {
		t.Errorf("nobody was told: status %d", code)
	}
	away.leave(c)
	if code := leave(); code != http.StatusOK {
		t.Errorf("a node on its own: status %d", code)
	}
}

// The NetManager reports a departure while it holds the membership lock, which a refresh
// needs: the answer must not wait for the refresh.
func TestDepartureIsAnsweredAtOnce(t *testing.T) {
	c, away := newTwoNodeMesh(t)
	c.maintenance = map[string]int64{away.uuid: time.Now().Add(time.Hour).Unix()}
	noted := awaitDeparture(c, away.uuid)
	c.known.update.Lock() // as a refresh holds it
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		reportDeparture(c, away.uuid, nil)
	}()
	select {
	case <-answered:
	case <-time.After(2 * time.Second):
		t.Error("the answer waited for the refresh")
	}
	c.known.update.Unlock()
	<-answered
	noted()
}

// Any member can announce its own certificate under the name of an absent one.
func TestAnAbsentMemberCannotBeSpokenFor(t *testing.T) {
	c, away := newTwoNodeMesh(t)
	announce := func(certificate string) {
		away.nm.mu.Lock()
		defer away.nm.mu.Unlock()
		away.nm.foreign = []RegistryEntry{{JobName: RosterJobName, NodeUUID: "away", Meta: Fingerprint([]byte(certificate))}}
	}
	announce("away")
	c.refreshKnownMembers()
	away.leave(c)
	announce("intruder")
	c.refreshKnownMembers()
	w := httptest.NewRecorder()
	c.forgetHandler(w, from("intruder", "/ctrl/forget", `{"node_uuid":"away"}`))
	if w.Code != http.StatusForbidden || !knows(c, "away") {
		t.Errorf("forgotten on an intruder's word: %d", w.Code)
	}
}

// A member that announces the certificate of another, and is then revoked, does not
// take that certificate with it.
func TestRevocationSparesAnotherNodesCertificate(t *testing.T) {
	shared := testFingerprint(2)
	for name, setUp := range map[string]func(*testing.T, *Controller, *otherMember){
		"rostered": func(t *testing.T, _ *Controller, _ *otherMember) {
			if err := SaveCreds(Creds{GossipKey: "key", Roster: map[string]string{"victim": shared}}); err != nil {
				t.Fatal(err)
			}
		},
		"announced": func(_ *testing.T, _ *Controller, away *otherMember) {
			away.nm.mu.Lock()
			defer away.nm.mu.Unlock()
			away.nm.foreign = append(away.nm.foreign, RegistryEntry{JobName: RosterJobName, NodeUUID: "victim", Meta: shared})
		},
		"known and absent": func(_ *testing.T, c *Controller, _ *otherMember) {
			c.known.seen(time.Now(), "victim", "", "", "", nil)
			c.known.noteFingerprint("victim", shared)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, away := newTwoNodeMesh(t)
			setUp(t, c, away)
			if _, ok := LoadCreds(); !ok {
				if err := SaveCreds(Creds{GossipKey: "key"}); err != nil {
					t.Fatal(err)
				}
			}
			c.known.noteFingerprint("away", shared)
			if err := c.RevokeAndRotate("away"); err != nil {
				t.Fatal(err)
			}
			creds, _ := LoadCreds()
			if fp, revoked := creds.Revoked["away"]; !revoked || fp != "" {
				t.Errorf("revoked %v as %q", revoked, fp)
			}
		})
	}
}

// A node revoked without a certificate is a member again once a rotation's roster holds it.
func TestEnrollingAgainClearsARevocationWithoutCertificate(t *testing.T) {
	c, _ := newTwoNodeMesh(t)
	if err := SaveCreds(Creds{GossipKey: "key", Revoked: map[string]string{"away": ""}}); err != nil {
		t.Fatal(err)
	}
	if err := c.applyRotation(rotateRequest{GossipKey: "next", Roster: map[string]string{"away": testFingerprint(3)}}); err != nil {
		t.Fatal(err)
	}
	if creds, _ := LoadCreds(); len(creds.Revoked) != 0 {
		t.Errorf("still revoked: %v", creds.Revoked)
	}
	// a rotation without a roster says nothing about who is a member
	if err := SaveCreds(Creds{GossipKey: "key", Roster: map[string]string{"away": testFingerprint(3)}}); err != nil {
		t.Fatal(err)
	}
	if err := c.applyRotation(rotateRequest{GossipKey: "next", Revoked: map[string]string{"away": ""}}); err != nil {
		t.Fatal(err)
	}
	if creds, _ := LoadCreds(); len(creds.Revoked) != 1 {
		t.Errorf("the revocation was undone: %v", creds.Revoked)
	}
}

// The host names come with the answers to a listing; the refresh asks nobody, so a silent
// member does not hold it up.
func TestHostNameIsKeptFromAListing(t *testing.T) {
	c, away := newTwoNodeMesh(t)
	if away.asked.Load() != 0 {
		t.Error("the refresh asked a member")
	}
	listNetwork(t, c)
	away.leave(c)
	n := awayNodes(listNetwork(t, afterRestart(c)))
	if len(n) != 1 || n[0].Hostname != "edge-2" || n[0].Architecture != "arm64" {
		t.Errorf("listed as %+v", n)
	}
}

// The answer to a leave says how many of the members were told.
func TestLeavingSaysHowManyWereTold(t *testing.T) {
	c, away := newTwoNodeMesh(t)
	if err := SaveCreds(Creds{GossipKey: "key", Roster: map[string]string{"self": Fingerprint([]byte("self"))}}); err != nil {
		t.Fatal(err)
	}
	away.nm.mu.Lock()
	away.nm.others = append(away.nm.others, MemberInfo{UUID: "silent", Addr: "127.0.0.2:7946"})
	away.nm.mu.Unlock()
	w := httptest.NewRecorder()
	c.leaveHandler(w, from("self", "/ctrl/leave", ""))
	var report LeaveReport
	if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil || report != (LeaveReport{Told: 1, Members: 2}) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}
