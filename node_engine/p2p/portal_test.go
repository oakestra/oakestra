package p2p

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
)

const testInstallation = "inst-1"

// fakePortal is a portal and its identity provider in one test server: it registers a
// network against a one-time code, publishes the provider's keys, and accepts the
// gateway's connection.
type fakePortal struct {
	*httptest.Server
	key *ecdsa.PrivateKey
	// refuse makes /connect answer 503, as an overloaded or half-broken portal would.
	refuse      atomic.Bool
	connections chan *websocket.Conn
	gateways    chan string // node id of each member that connected
}

func newFakePortal(t *testing.T) *fakePortal {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p := &fakePortal{key: key, connections: make(chan *websocket.Conn, 8), gateways: make(chan string, 8)}
	router := http.NewServeMux()
	router.HandleFunc("/p2p/v1/register", func(w http.ResponseWriter, r *http.Request) {
		var req portalRegistration
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Code != "one-time" || req.InstallationID != testInstallation {
			http.Error(w, "unknown registration code", http.StatusForbidden)
			return
		}
		writeJSON(w, portalRegistered{LinkSecret: "link-secret", Issuer: p.URL, JWKSURI: p.URL + "/jwks"})
	})
	router.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		b64 := func(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
		writeJSON(w, map[string]any{"keys": []map[string]string{{
			"kty": "EC", "kid": "k1", "use": "sig", "crv": "P-256",
			"x": b64(key.X.FillBytes(make([]byte, 32))), "y": b64(key.Y.FillBytes(make([]byte, 32))),
		}}})
	})
	router.HandleFunc("/p2p/v1/connect", func(w http.ResponseWriter, r *http.Request) {
		if p.refuse.Load() {
			http.Error(w, "try later", http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("Authorization") != "Bearer link-secret" || r.Header.Get("X-Oakestra-Installation") != testInstallation {
			http.Error(w, "unknown network", http.StatusUnauthorized)
			return
		}
		upgrader := websocket.Upgrader{Subprotocols: []string{portalSubprotocol}}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		p.gateways <- r.Header.Get("X-Oakestra-Node")
		p.connections <- conn
	})
	p.Server = httptest.NewServer(router)
	t.Cleanup(p.Close)
	return p
}

// token signs a user token the way the identity provider would; change tweaks it.
func (p *fakePortal) token(t *testing.T, roles []string, change func(jwt.MapClaims)) string {
	t.Helper()
	claims := jwt.MapClaims{
		"iss": p.URL, "aud": testInstallation, "sub": "alice", "roles": roles,
		"exp": time.Now().Add(10 * time.Minute).Unix(),
	}
	if change != nil {
		change(claims)
	}
	token := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	token.Header["kid"] = "k1"
	signed, err := token.SignedString(p.key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// fastPortalTiming shortens the link's timing for the duration of a test.
func fastPortalTiming(t *testing.T) {
	t.Helper()
	old := []time.Duration{portalTick, portalFirstDialJitter, portalBackoffBase, portalGiveUpAfter, portalUnreachableFor, portalSteadyAfter}
	portalTick, portalFirstDialJitter, portalBackoffBase = 20*time.Millisecond, 0, 5*time.Millisecond
	portalGiveUpAfter, portalUnreachableFor, portalSteadyAfter = 150*time.Millisecond, time.Hour, time.Hour
	t.Cleanup(func() {
		portalTick, portalFirstDialJitter, portalBackoffBase, portalGiveUpAfter, portalUnreachableFor, portalSteadyAfter =
			old[0], old[1], old[2], old[3], old[4], old[5]
	})
}

// meshNetManager is a NetManager whose membership the test controls.
type meshNetManager struct {
	mu      sync.Mutex
	members []string
	addr    string                   // the gossip endpoint every member announces
	addrs   map[string]string        // members that announce another one
	entries map[string]RegistryEntry // by job name + node
}

func (nm *meshNetManager) setMembers(uuids ...string) {
	nm.mu.Lock()
	nm.members = uuids
	nm.mu.Unlock()
}

func (nm *meshNetManager) put(e RegistryEntry) {
	nm.mu.Lock()
	nm.entries[e.JobName+"|"+e.NodeUUID] = e
	nm.mu.Unlock()
}

func (nm *meshNetManager) notice(node string) (portalNotice, bool) {
	nm.mu.Lock()
	defer nm.mu.Unlock()
	e, ok := nm.entries[PortalJobName+"|"+node]
	var notice portalNotice
	_ = json.Unmarshal([]byte(e.Meta), &notice)
	return notice, ok
}

// newPortalNode is the node "self" in a network with the given members, already linked
// to the portal. peerPort is where the other members' control API is expected.
func newPortalNode(t *testing.T, portal *fakePortal, peerPort int, members ...string) (*Controller, *meshNetManager) {
	t.Helper()
	setTestNode(t)
	useTempCreds(t)
	fastPortalTiming(t)
	if _, err := Genesis("self", ""); err != nil {
		t.Fatal(err)
	}
	nm := &meshNetManager{members: members, addr: "127.0.0.1:7946", entries: map[string]RegistryEntry{}}
	router := mux.NewRouter()
	router.HandleFunc("/p2p/members", func(w http.ResponseWriter, _ *http.Request) {
		nm.mu.Lock()
		defer nm.mu.Unlock()
		out := make([]MemberInfo, 0, len(nm.members))
		for _, uuid := range nm.members {
			addr := nm.addr
			if own, ok := nm.addrs[uuid]; ok {
				addr = own
			}
			out = append(out, MemberInfo{UUID: uuid, Addr: addr})
		}
		writeJSON(w, out)
	})
	router.HandleFunc("/p2p/services", func(w http.ResponseWriter, _ *http.Request) {
		nm.mu.Lock()
		defer nm.mu.Unlock()
		out := make([]RegistryEntry, 0, len(nm.entries))
		for _, e := range nm.entries {
			out = append(out, e)
		}
		writeJSON(w, out)
	})
	router.HandleFunc("/p2p/service", func(w http.ResponseWriter, r *http.Request) {
		var entry RegistryEntry
		_ = json.NewDecoder(r.Body).Decode(&entry)
		nm.put(entry)
	}).Methods("POST")
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	c := &Controller{
		NodeUUID: "self", ControlPort: peerPort, scheme: "http",
		peers:       &http.Client{Timeout: time.Second},
		nm:          &NMClient{http: http.DefaultClient, base: srv.URL},
		maintenance: map[string]int64{},
	}
	if portal != nil {
		if _, err := LinkPortal("self", portal.URL, testInstallation, "one-time", "", false); err != nil {
			t.Fatal(err)
		}
	}
	return c, nm
}

func runPortalLoop(t *testing.T, c *Controller) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.portalLoop(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func nextConnection(t *testing.T, portal *fakePortal) (*websocket.Conn, string) {
	t.Helper()
	select {
	case conn := <-portal.connections:
		t.Cleanup(func() { _ = conn.Close() })
		return conn, <-portal.gateways
	case <-time.After(3 * time.Second):
		t.Fatal("no node connected to the portal")
		return nil, ""
	}
}

func TestLinkPortalNeedsAValidRegistrationCode(t *testing.T) {
	portal := newFakePortal(t)
	useTempCreds(t)
	if _, err := Genesis("self", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := LinkPortal("self", portal.URL, testInstallation, "wrong", "", false); err == nil {
		t.Fatal("a registration with a wrong code was accepted")
	}
	if portalState().active() {
		t.Fatal("a refused registration left a link behind")
	}
	link, err := LinkPortal("self", portal.URL, testInstallation, "one-time", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if link.LinkSecret != "link-secret" || link.Issuer != portal.URL || link.audience() != testInstallation || !portalState().active() {
		t.Errorf("stored link: %+v", link)
	}
	if err := UnlinkPortal(); err != nil || portalState().active() {
		t.Errorf("unlink: %v, still active: %v", err, portalState().active())
	}
}

// A relayed request is answered only for a user the identity provider vouches for, in
// this installation, with a role that allows it.
func TestRelayedRequestNeedsAValidUserToken(t *testing.T) {
	portal := newFakePortal(t)
	c, _ := newPortalNode(t, portal, 1, "self")
	verifier := newTokenVerifier(portalState())
	reader := []string{RoleInfrastructureProvider}

	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	forged := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"iss": portal.URL, "aud": testInstallation, "sub": "mallory", "roles": []string{RoleAdmin}, "exp": time.Now().Add(time.Hour).Unix(),
	})
	forged.Header["kid"] = "k1"
	forgedToken, _ := forged.SignedString(other)

	// "Signed" with the provider's public key as if it were a shared secret.
	publicDER, _ := x509.MarshalPKIXPublicKey(&portal.key.PublicKey)
	confused := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"iss": portal.URL, "aud": testInstallation, "sub": "mallory", "roles": []string{RoleAdmin}, "exp": time.Now().Add(time.Hour).Unix(),
	})
	confused.Header["kid"] = "k1"
	confusedToken, _ := confused.SignedString(publicDER)

	for name, tc := range map[string]struct {
		method, path, token string
		want                int
	}{
		"reader reads":               {"GET", "/api/clusters", portal.token(t, reader, nil), 200},
		"no token":                   {"GET", "/api/clusters", "", 401},
		"another installation":       {"GET", "/api/clusters", portal.token(t, reader, func(c jwt.MapClaims) { c["aud"] = "inst-2" }), 401},
		"another issuer":             {"GET", "/api/clusters", portal.token(t, reader, func(c jwt.MapClaims) { c["iss"] = "https://elsewhere" }), 401},
		"expired":                    {"GET", "/api/clusters", portal.token(t, reader, func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Hour).Unix() }), 401},
		"no expiry":                  {"GET", "/api/clusters", portal.token(t, reader, func(c jwt.MapClaims) { delete(c, "exp") }), 401},
		"signed by someone else":     {"GET", "/api/clusters", forgedToken, 401},
		"public key as shared key":   {"GET", "/api/clusters", confusedToken, 401},
		"no role":                    {"GET", "/api/clusters", portal.token(t, nil, nil), 403},
		"reader may not change":      {"DELETE", "/api/service/a.b.c.d", portal.token(t, reader, nil), 403},
		"provider may change":        {"DELETE", "/api/service/a.b.c.d", portal.token(t, []string{RoleApplicationProvider}, nil), 404},
		"outside the relayed API":    {"GET", "/ctrl/portal/config", portal.token(t, []string{RoleAdmin}, nil), 404},
		"unknown path under the API": {"GET", "/api/nothing", portal.token(t, reader, nil), 404},
	} {
		got := c.answerPortal(verifier, portalMessage{Type: "request", ID: "1", Method: tc.method, Path: tc.path, Token: tc.token})
		if got.Status != tc.want || got.ID != "1" || got.Type != "response" {
			t.Errorf("%s: status %d (%s); want %d", name, got.Status, got.Body, tc.want)
		}
	}
}

// The whole path: the gateway connects out, introduces itself, and answers a request
// the portal sends down the connection, for the whole network.
func TestGatewayAnswersRequestsOverItsConnection(t *testing.T) {
	portal := newFakePortal(t)
	c, nm := newPortalNode(t, portal, 1, "self")
	nm.put(RegistryEntry{JobName: "app.ns.web.ns", NodeUUID: "self", Instances: []InstanceEntry{{InstanceNumber: 0, Status: "RUNNING"}}})
	runPortalLoop(t, c)

	conn, gateway := nextConnection(t, portal)
	var hello portalMessage
	if err := conn.ReadJSON(&hello); err != nil || hello.Type != "hello" || hello.NodeID != "self" ||
		hello.InstallationID != testInstallation || hello.Protocol != PortalProtocol || gateway != "self" ||
		!slices.Equal(hello.Features, []string{PortalFeatureAddonAssets, PortalFeatureInvites}) {
		t.Fatalf("hello: %+v (%v)", hello, err)
	}
	waitFor(t, "the node to report itself connected", func() bool { return c.PortalStatus().Connected })

	request := portalMessage{Type: "request", ID: "r1", Method: "GET", Path: "/api/services", Token: portal.token(t, []string{RoleAdmin}, nil)}
	if err := conn.WriteJSON(request); err != nil {
		t.Fatal(err)
	}
	var response portalMessage
	if err := conn.ReadJSON(&response); err != nil || response.ID != "r1" || response.Status != 200 {
		t.Fatalf("response: %+v (%v)", response, err)
	}
	var services []apiService
	if json.Unmarshal(response.Body, &services) != nil || len(services) != 1 || services[0].MicroserviceID != "app.ns.web.ns" {
		t.Errorf("body: %s", response.Body)
	}

	// The portal asking the gateway to go away is obeyed, and it comes back.
	_ = conn.WriteJSON(portalMessage{Type: "retire"})
	nextConnection(t, portal)
}

// Only the member first in line connects. When it disappears from the membership the
// next one takes its place, and when it comes back the stand-in hangs up.
func TestNextMemberTakesOverWhenTheGatewayDisappears(t *testing.T) {
	portal := newFakePortal(t)
	c, nm := newPortalNode(t, portal, 1, "aaa", "self", "zzz")
	runPortalLoop(t, c)

	if got := c.portalGateway(); got != "aaa" {
		t.Fatalf("gateway = %q; want aaa, the lowest UUID", got)
	}
	select {
	case <-portal.connections:
		t.Fatal("a member that is not the gateway connected to the portal")
	case <-time.After(150 * time.Millisecond):
	}

	nm.setMembers("self", "zzz") // aaa is gone
	conn, gateway := nextConnection(t, portal)
	if gateway != "self" {
		t.Fatalf("%s took over; want self", gateway)
	}
	waitFor(t, "the node to report itself gateway", func() bool { s := c.PortalStatus(); return s.IsGateway && s.Connected })

	nm.setMembers("aaa", "self", "zzz") // aaa is back
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			break // the stand-in hung up
		}
	}
	waitFor(t, "the stand-in to step back", func() bool { s := c.PortalStatus(); return !s.IsGateway && !s.Connected })
}

// A gateway that cannot reach the portal says so and steps aside, so a member whose
// uplink works takes over; a member that reported the same is passed over.
func TestGatewayThatCannotReachThePortalStepsAside(t *testing.T) {
	portal := newFakePortal(t)
	portal.refuse.Store(true)
	c, nm := newPortalNode(t, portal, 1, "self", "zzz")
	runPortalLoop(t, c)

	waitFor(t, "the gateway to step aside", func() bool { return c.portalGateway() == "zzz" })
	waitFor(t, "the node to announce it", func() bool {
		notice, ok := nm.notice("self")
		return ok && notice.UnreachableUntil > time.Now().Unix()
	})
	if status := c.PortalStatus(); status.IsGateway || status.UnreachableUntil == 0 || status.LastError == "" {
		t.Errorf("status after stepping aside: %+v", status)
	}

	// zzz could not reach it either: nobody is left, and nobody hammers the portal.
	data, _ := json.Marshal(portalNotice{UnreachableUntil: time.Now().Add(time.Hour).Unix()})
	nm.put(RegistryEntry{JobName: PortalJobName, NodeUUID: "zzz", Meta: string(data)})
	if got := c.portalGateway(); got != "" {
		t.Errorf("gateway = %q; want none while every member has stepped aside", got)
	}
}

// A member going down on purpose is not made gateway.
func TestMemberInMaintenanceIsNotMadeGateway(t *testing.T) {
	c, _ := newPortalNode(t, nil, 1, "aaa", "self")
	if got := c.portalGateway(); got != "aaa" {
		t.Fatalf("gateway = %q; want aaa", got)
	}
	c.maintenance["aaa"] = time.Now().Add(time.Hour).Unix()
	if got := c.portalGateway(); got != "self" {
		t.Errorf("gateway = %q; want self while aaa is in maintenance", got)
	}
}

// A member that was not there when the network was linked (or unlinked) learns of it
// from the gossip and fetches the link from a member that has it.
func TestMemberPicksUpTheLinkFromAnotherMember(t *testing.T) {
	link := PortalLink{URL: "https://portal.example", InstallationID: testInstallation, LinkSecret: "s", Issuer: "i", JWKSURI: "https://portal.example/jwks", LinkedAt: 1000}
	var served atomic.Value
	served.Store(link)
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ctrl/portal/config" {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, served.Load())
	}))
	t.Cleanup(peer.Close)
	port := peer.Listener.Addr().(interface{ String() string }).String()
	port = port[strings.LastIndex(port, ":")+1:]
	var peerPort int
	_ = json.Unmarshal([]byte(port), &peerPort)

	c, nm := newPortalNode(t, nil, peerPort, "self", "peer")
	announce := func(linkedAt int64) {
		data, _ := json.Marshal(portalNotice{LinkedAt: linkedAt})
		nm.put(RegistryEntry{JobName: PortalJobName, NodeUUID: "peer", Meta: string(data)})
	}

	announce(1000)
	c.syncPortalLink()
	if got := portalState(); got != link {
		t.Fatalf("link after sync: %+v; want the peer's", got)
	}
	if notice, ok := nm.notice("self"); !ok || notice.LinkedAt != 1000 {
		t.Errorf("this node did not announce the link it now holds: %+v", notice)
	}

	// The network is unlinked on the peer: that spreads the same way.
	served.Store(PortalLink{Unlinked: true, LinkedAt: 2000})
	announce(2000)
	c.syncPortalLink()
	if portalState().active() {
		t.Error("the link is still active after it was removed on another member")
	}
}

// A node that joins a linked network gets the link at enrollment.
func TestEnrollmentHandsTheLinkToTheJoiner(t *testing.T) {
	var er enrollResponse
	link := PortalLink{URL: "https://portal.example", InstallationID: testInstallation, LinkedAt: 5}
	data, _ := json.Marshal(enrollResponse{GossipKey: "k", Portal: &link})
	if err := json.Unmarshal(data, &er); err != nil || er.Portal == nil || *er.Portal != link {
		t.Fatalf("enrollment response does not carry the link: %s", data)
	}
}
