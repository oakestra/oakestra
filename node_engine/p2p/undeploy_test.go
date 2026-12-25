package p2p

import (
	"crypto/tls"
	"errors"
	"go_node_engine/config"
	"go_node_engine/internal/store"
	"go_node_engine/model"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/mux"
)

// hostPeer stands for the control API of the member that hosts an instance.
type hostPeer struct {
	mu     sync.Mutex
	status int // what it answers to the undeploy of an instance
	// custodyDropped lists the custody records it was told to drop
	custodyDropped []string
	stopRequests   int
	server         *httptest.Server
}

func (p *hostPeer) answers(status int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.status = status
}

func (p *hostPeer) dropped() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.custodyDropped)
}

// newRemoteInstance deploys the test service and moves its instance to another member,
// "host", leaving this node as a custodian of it. It returns the service's RR ServiceIP.
func newRemoteInstance(t *testing.T) (*Controller, *registryNetManager, *hostPeer, string) {
	t.Helper()
	c, nm, _ := newSingleNodeMesh(t)
	old := credsDirPath
	credsDirPath = t.TempDir()
	t.Cleanup(func() { credsDirPath = old })
	rrIP := c.DeploySLA([]byte(scalingSLA), false)[0].RRIP

	peer := &hostPeer{status: http.StatusOK}
	router := mux.NewRouter()
	router.HandleFunc("/ctrl/services/{job}/{instance}", func(w http.ResponseWriter, r *http.Request) {
		// without it the host drops custody everywhere itself
		if r.Header.Get(headerForwarded) != "self" {
			t.Errorf("an undeploy passed on without %s", headerForwarded)
		}
		peer.mu.Lock()
		defer peer.mu.Unlock()
		peer.stopRequests++
		w.WriteHeader(peer.status)
	}).Methods("DELETE")
	router.HandleFunc("/ctrl/custody/{job}/{instance}", func(_ http.ResponseWriter, r *http.Request) {
		peer.mu.Lock()
		defer peer.mu.Unlock()
		peer.custodyDropped = append(peer.custodyDropped, mux.Vars(r)["job"]+"."+mux.Vars(r)["instance"])
	}).Methods("DELETE")
	peer.server = httptest.NewServer(router)
	t.Cleanup(peer.server.Close)
	_, port, err := net.SplitHostPort(peer.server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c.ControlPort, _ = strconv.Atoi(port)

	records, _ := store.Load()
	_ = store.Remove(records[0].Service.Sname, 0)
	rec := LoadCustody()[0]
	rec.HostUUID = "host"
	if err := SaveCustody(rec); err != nil {
		t.Fatal(err)
	}
	nm.mu.Lock()
	entry := nm.entries[scalingJob]
	entry.NodeUUID = "host"
	delete(nm.entries, scalingJob)
	nm.foreign = []RegistryEntry{entry}
	nm.others = []MemberInfo{{UUID: "host", Addr: "127.0.0.1:7946"}}
	nm.mu.Unlock()
	return c, nm, peer, rrIP
}

// expectKept fails unless the instance is still known as it was before the attempt.
func expectKept(t *testing.T, c *Controller, peer *hostPeer, rrIP string) {
	t.Helper()
	if !HoldsCustody(scalingJob, 0) {
		t.Error("custody was dropped, so the removal cannot be tried again")
	}
	if got := peer.dropped(); len(got) != 0 {
		t.Errorf("other members were told to drop custody: %v", got)
	}
	if !c.ipam.holds(rrIP) {
		t.Error("the RR ServiceIP was released")
	}
}

func TestUndeployKeepsCustodyWhenTheHostDoesNotConfirm(t *testing.T) {
	for name, fail := range map[string]func(*registryNetManager, *hostPeer){
		"the host answers with an error": func(_ *registryNetManager, p *hostPeer) { p.answers(http.StatusInternalServerError) },
		"the host does not answer":       func(_ *registryNetManager, p *hostPeer) { p.server.Close() },
		// its registry entries are gone, only the custody record still names it
		"the host has dropped out of the network": func(nm *registryNetManager, _ *hostPeer) {
			nm.mu.Lock()
			defer nm.mu.Unlock()
			nm.foreign, nm.others = nil, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, nm, peer, rrIP := newRemoteInstance(t)
			fail(nm, peer)
			if err := c.Undeploy(scalingJob, 0); err == nil {
				t.Error("the removal was reported as done")
			}
			expectKept(t, c, peer, rrIP)
		})
	}
}

func TestUndeployDropsCustodyOnceTheHostIsDone(t *testing.T) {
	for name, setUp := range map[string]func(*testing.T, *registryNetManager, *hostPeer){
		"the host stops the instance": func(*testing.T, *registryNetManager, *hostPeer) {},
		"the host does not have it":   func(_ *testing.T, _ *registryNetManager, p *hostPeer) { p.answers(http.StatusNotFound) },
		"the host is revoked": func(t *testing.T, nm *registryNetManager, p *hostPeer) {
			p.server.Close()
			nm.mu.Lock()
			nm.others = nil
			nm.mu.Unlock()
			if err := SaveCreds(Creds{GossipKey: "key", Revoked: map[string]string{"host": testFingerprint(1)}}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, nm, peer, rrIP := newRemoteInstance(t)
			setUp(t, nm, peer)
			if err := c.Undeploy(scalingJob, 0); err != nil {
				t.Fatal(err)
			}
			if HoldsCustody(scalingJob, 0) {
				t.Error("custody is still held")
			}
			if c.ipam.holds(rrIP) {
				t.Error("the RR ServiceIP is still allocated")
			}
		})
	}
}

// The node asked to remove an instance may hold no custody of it. It learns from the
// custodians where the instance is.
func TestUndeployAsksTheCustodiansForTheHost(t *testing.T) {
	c, nm, peer, _ := newRemoteInstance(t)
	rec := LoadCustody()[0]
	DeleteCustody(scalingJob, 0)
	// Members share the control port, so the custodian listens on an address of its own.
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.2", strconv.Itoa(c.ControlPort)))
	if err != nil {
		t.Skip("no second loopback address:", err)
	}
	peer.server.Close()
	custodian := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/ctrl/details" {
				writeJSON(w, []serviceDetail{{JobName: scalingJob, RRIP: rec.Job.RRIP,
					Placements: map[int]placement{0: {Host: "gone", Generation: rec.Generation}}}})
			}
		})}}
	custodian.Start()
	t.Cleanup(custodian.Close)
	nm.mu.Lock()
	nm.foreign, nm.others = nil, []MemberInfo{{UUID: "custodian", Addr: "127.0.0.2:7946"}}
	nm.mu.Unlock()

	if err := c.removeService(scalingJob); !errors.Is(err, ErrHostUnconfirmed) {
		t.Fatalf("removal of a service whose host is away: %v", err)
	}
}

func TestAPIReportsAnUnconfirmedRemoval(t *testing.T) {
	c, _, peer, rrIP := newRemoteInstance(t)
	peer.answers(http.StatusInternalServerError)
	router := mux.NewRouter()
	c.apiRoutes(router)
	for _, path := range []string{
		"/api/service/" + scalingJob,
		"/api/service/" + scalingJob + "/instance/0",
		"/api/application/app.ns",
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, path, nil))
		if w.Code != http.StatusBadGateway {
			t.Errorf("DELETE %s: status %d %s", path, w.Code, w.Body)
		}
	}
	if res := c.Scale(scalingJob, 0); res.Error == "" || len(res.Removed) != 0 || res.Replicas != 1 {
		t.Errorf("scale to 0: %+v", res)
	}
	expectKept(t, c, peer, rrIP)
}

// A member passing an undeploy on only has the copy stopped: custody is dropped by the
// member that asks, once every host has confirmed.
func TestForwardedUndeployStopsTheCopyOnly(t *testing.T) {
	c, nm, _ := newSingleNodeMesh(t)
	c.DeploySLA([]byte(scalingSLA), false)
	router := mux.NewRouter()
	router.HandleFunc("/ctrl/services/{job}/{instance}", c.hostUndeployHandler).Methods("DELETE")
	send := func() int {
		r := httptest.NewRequest(http.MethodDelete, "/ctrl/services/"+scalingJob+"/0", nil)
		r.Header.Set(headerForwarded, "other")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w.Code
	}
	if code := send(); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if records, _ := store.Load(); len(records) != 0 || len(nm.instances(scalingJob)) != 0 {
		t.Error("the copy is still there")
	}
	if !HoldsCustody(scalingJob, 0) {
		t.Error("custody was dropped by the host")
	}
	if code := send(); code != http.StatusNotFound {
		t.Errorf("an instance not hosted here: status %d", code)
	}
}

// A custodian that does not answer may be the only one that knows where the instance
// is, so nothing is dropped on its silence.
func TestUndeployWaitsForTheCustodiansWhenNothingNamesTheHost(t *testing.T) {
	c, nm, peer, _ := newRemoteInstance(t)
	DeleteCustody(scalingJob, 0)
	peer.server.Close()
	nm.mu.Lock()
	nm.foreign, nm.others = nil, []MemberInfo{{UUID: "custodian", Addr: "127.0.0.1:7946"}}
	nm.mu.Unlock()

	if err := c.Undeploy(scalingJob, 0); !errors.Is(err, ErrHostUnconfirmed) {
		t.Errorf("removal of an instance: %v", err)
	}
	if err := c.removeService(scalingJob); !errors.Is(err, ErrHostUnconfirmed) {
		t.Errorf("removal of the service: %v", err)
	}
}

// Two members were given the same instance at the same generation, and the one that loses
// was switched off while it still held its copy: it would start it again on its return.
func TestUndeployWaitsForTheLoserOfAPlacement(t *testing.T) {
	c, nm, peer, rrIP := newRemoteInstance(t)
	rec := LoadCustody()[0]
	rec.HostUUID = "loser" // loses the tie against "host", which advertises
	if err := SaveCustody(rec); err != nil {
		t.Fatal(err)
	}

	if err := c.Undeploy(scalingJob, 0); !errors.Is(err, ErrHostUnconfirmed) {
		t.Fatalf("removal while the loser is away: %v", err)
	}
	expectKept(t, c, peer, rrIP)
	if peer.stopRequests != 0 {
		t.Error("the winner was asked to stop its copy")
	}
	if entries, _ := c.nm.Services(); len(entries) != 1 || entries[0].NodeUUID != "host" {
		t.Errorf("the winner's copy is no longer listed: %v", entries)
	}

	nm.mu.Lock()
	nm.others = append(nm.others, MemberInfo{UUID: "loser", Addr: "127.0.0.1:7946"})
	nm.mu.Unlock()
	if err := c.Undeploy(scalingJob, 0); err != nil {
		t.Fatalf("removal once the loser is back: %v", err)
	}
	if HoldsCustody(scalingJob, 0) {
		t.Error("custody was kept")
	}
}

// The loser's side of it: on its return it yields, and after the removal it starts nothing.
func TestReturningLoserYieldsAndStartsNothing(t *testing.T) {
	c, nm, peer, _ := newRemoteInstance(t)
	rrIP := LoadCustody()[0].Job.RRIP
	// the copy this node, "self", still has from before it was switched off
	lost := store.Record{JobName: scalingJob, DesiredState: store.DesiredRunning}
	lost.Service.Sname = scalingJob
	if err := store.Upsert(lost); err != nil {
		t.Fatal(err)
	}

	c.ReconcileP2P()
	if records, _ := store.Load(); len(records) != 0 {
		t.Fatalf("the loser kept its copy: %v", records)
	}
	if err := c.Undeploy(scalingJob, 0); err != nil {
		t.Fatal(err)
	}
	if peer.stopRequests != 1 || c.ipam.holds(rrIP) {
		t.Error("the winner's copy was not removed")
	}
	nm.mu.Lock()
	nm.foreign = nil
	nm.mu.Unlock()
	c.ReconcileP2P()
	if _, ok := nm.entries[scalingJob]; ok {
		t.Error("the removed instance was started again")
	}
}

// A member that joins after a revocation knows about it.
func TestJoinerLearnsWhoIsRevoked(t *testing.T) {
	c, nm, _, _ := newRemoteInstance(t)
	nm.mu.Lock()
	nm.foreign, nm.others = nil, nil
	nm.mu.Unlock()

	// the member that admits the joiner; "host" is revoked before it joins
	cert, pin, err := EnsureIdentity("admitter")
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveCreds(Creds{GossipKey: "key", Roster: map[string]string{"host": testFingerprint(1)}}); err != nil {
		t.Fatal(err)
	}
	if err := Revoke("host"); err != nil {
		t.Fatal(err)
	}
	token, err := MintToken(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(enrollHandler(50104))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	// from here on the stored credentials are the joiner's
	if _, err := Join("self", config.PendingEnroll{Join: server.Listener.Addr().String(), Token: token, CaHash: pin}); err != nil {
		t.Fatal(err)
	}

	if err := c.Undeploy(scalingJob, 0); err != nil {
		t.Fatal(err)
	}
}

// splitService gives a service an instance on a member that is gone, number 0, and one
// running here.
func splitService(t *testing.T, c *Controller, job string, addon *AddonInfo) {
	t.Helper()
	def := DeployableService{JobName: job, Addon: addon}
	if err := SaveCustody(CustodyRecord{Job: def, HostUUID: "gone"}); err != nil {
		t.Fatal(err)
	}
	def.Service.Instance = 1
	if err := SaveCustody(CustodyRecord{Job: def, HostUUID: c.NodeUUID}); err != nil {
		t.Fatal(err)
	}
	err := store.Upsert(store.Record{JobName: job, DesiredState: store.DesiredRunning,
		Service: model.Service{Sname: job, Instance: 1}})
	if err != nil {
		t.Fatal(err)
	}
	c.advertiseJob(job)
}

// An instance on a node that is gone, which only another custodian knows of, still has the
// service's address.
func TestUndeployKeepsTheAddressForAnInstanceAnotherCustodianKnows(t *testing.T) {
	c, nm, _ := newSingleNodeMesh(t)
	useTempCreds(t)
	rrIP := c.DeploySLA([]byte(scalingSLA), false)[0].RRIP

	var released []string
	custodian := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ctrl/details" {
			writeJSON(w, []serviceDetail{{JobName: scalingJob, Placements: map[int]placement{1: {Host: "gone"}}}})
		} else if rr := r.URL.Query().Get("free_rr"); rr != "" {
			released = append(released, rr)
		}
	}))
	t.Cleanup(custodian.Close)
	_, port, err := net.SplitHostPort(custodian.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c.ControlPort, _ = strconv.Atoi(port)
	nm.mu.Lock()
	nm.others = []MemberInfo{{UUID: "custodian", Addr: "127.0.0.1:7946"}}
	nm.mu.Unlock()

	if err := c.Undeploy(scalingJob, 0); err != nil {
		t.Fatal(err)
	}
	if !c.ipam.holds(rrIP) || len(released) != 0 {
		t.Errorf("the address was released, here: %v, elsewhere: %v", !c.ipam.holds(rrIP), released)
	}
}

// What can be removed is removed, although something else cannot be confirmed.
func TestRemovalGoesOnPastAnInstanceThatCannotBeConfirmed(t *testing.T) {
	addon := &AddonInfo{Name: "eng"}
	for name, removal := range map[string]struct {
		jobs  []string
		addon *AddonInfo
		path  string
	}{
		"service":     {[]string{scalingJob}, nil, "/api/service/" + scalingJob},
		"application": {[]string{"app.ns.web.ns", "app.ns.db.ns"}, nil, "/api/application/app.ns"},
		"addon": {[]string{addonAppID("eng") + ".one.addon", addonAppID("eng") + ".two.addon"}, addon,
			"/api/v1/addons/eng"},
	} {
		t.Run(name, func(t *testing.T) {
			c, _, _ := newSingleNodeMesh(t)
			useTempCreds(t)
			for _, job := range removal.jobs {
				splitService(t, c, job, removal.addon)
			}
			router := mux.NewRouter()
			c.apiRoutes(router)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, removal.path, nil))
			if w.Code != http.StatusBadGateway {
				t.Errorf("status %d %s", w.Code, w.Body)
			}
			if records, _ := store.Load(); len(records) != 0 {
				t.Errorf("still running here: %+v", records)
			}
			for _, job := range removal.jobs {
				if !HoldsCustody(job, 0) || HoldsCustody(job, 1) {
					t.Errorf("%s: custody of 0 %v, of 1 %v", job, HoldsCustody(job, 0), HoldsCustody(job, 1))
				}
			}
		})
	}
}

// A service that is not listed, because its host is away, still belongs to its application.
func TestApplicationRemovalIncludesUnlistedServices(t *testing.T) {
	c, _, _ := newSingleNodeMesh(t)
	useTempCreds(t)
	splitService(t, c, scalingJob, nil)
	if err := SaveCustody(CustodyRecord{Job: DeployableService{JobName: "app.ns.db.ns"}, HostUUID: "gone"}); err != nil {
		t.Fatal(err)
	}
	router := mux.NewRouter()
	c.apiRoutes(router)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/application/app.ns", nil))
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "app.ns.db.ns") {
		t.Errorf("status %d %s", w.Code, w.Body)
	}
}

// No host is asked to stop anything when another one is known to be out of reach.
func TestUndeployAsksNobodyWhenAHostIsMissing(t *testing.T) {
	c, nm, peer, rrIP := newRemoteInstance(t)
	nm.mu.Lock()
	second := nm.foreign[0]
	second.NodeUUID = "second" // advertised, but not a member
	nm.foreign = append(nm.foreign, second)
	nm.mu.Unlock()
	if err := c.Undeploy(scalingJob, 0); !errors.Is(err, ErrHostUnconfirmed) {
		t.Fatal(err)
	}
	peer.mu.Lock()
	asked := peer.stopRequests
	peer.mu.Unlock()
	if asked != 0 {
		t.Error("the other host was told to stop its copy")
	}
	expectKept(t, c, peer, rrIP)
}

// A revoked node that is still a member is asked: it may have been enrolled again, which
// this member has not heard of.
func TestUndeployAsksARevokedNodeThatIsStillAMember(t *testing.T) {
	c, _, peer, rrIP := newRemoteInstance(t)
	if err := SaveCreds(Creds{GossipKey: "key", Revoked: map[string]string{"host": testFingerprint(1)}}); err != nil {
		t.Fatal(err)
	}
	peer.answers(http.StatusInternalServerError)
	if err := c.Undeploy(scalingJob, 0); !errors.Is(err, ErrHostUnconfirmed) {
		t.Fatal(err)
	}
	expectKept(t, c, peer, rrIP)
}

// Custody records can lag behind: whichever order they arrive in, the placement with the
// higher generation counts.
func TestMergedPlacementsFollowTheGeneration(t *testing.T) {
	old := serviceDetail{Placements: map[int]placement{0: {"z-old", 1}}}
	moved := serviceDetail{Placements: map[int]placement{0: {"a-new", 2}}}
	for _, got := range []serviceDetail{old.merge(moved), moved.merge(old)} {
		if p := got.Placements[0]; p.Host != "a-new" {
			t.Errorf("merged to %+v", p)
		}
	}
}

// An instance that only waits to be placed has no host: a silent member does not keep it.
func TestUndeployOfAParkedInstanceDoesNotWaitForSilentMembers(t *testing.T) {
	c, nm, _ := newSingleNodeMesh(t)
	useTempCreds(t)
	nm.others = []MemberInfo{{UUID: "silent", Addr: "127.0.0.1:7946"}}
	c.ControlPort = 1 // nothing listens there
	if err := SaveCustody(CustodyRecord{Job: DeployableService{JobName: scalingJob}, Pending: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.Undeploy(scalingJob, 0); err != nil {
		t.Fatal(err)
	}
}
