package p2p

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// newInvitingNode is the node "self" in a linked network, announcing addr as its members
// do. Without others it is the only member.
func newInvitingNode(t *testing.T, addr string, others ...string) (*Controller, *fakePortal) {
	t.Helper()
	portal := newFakePortal(t)
	c, nm := newPortalNode(t, portal, 1, append([]string{"self"}, others...)...)
	nm.addr = addr
	return c, portal
}

func decodeInvitation(t *testing.T, status int, body []byte) Invitation {
	t.Helper()
	if status != http.StatusCreated {
		t.Fatalf("status %d: %s", status, body)
	}
	var invitation Invitation
	if err := json.Unmarshal(body, &invitation); err != nil {
		t.Fatal(err)
	}
	return invitation
}

// invite makes the request the CLI on this node would make.
func invite(c *Controller, ctx context.Context, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/invites", strings.NewReader(body))
	if own, _, err := EnsureIdentity(c.NodeUUID); err == nil {
		leaf, _ := x509.ParseCertificate(own.Certificate[0])
		r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}}
	}
	c.portalRouter().ServeHTTP(w, r.WithContext(ctx))
	return w
}

func TestInviteDefaultsAndLimits(t *testing.T) {
	c, _ := newInvitingNode(t, "192.0.2.7:50104")
	tests := map[string]struct {
		body   string
		status int
		count  int
		ttl    time.Duration
	}{
		"no body":        {"", 201, 1, time.Hour},
		"empty object":   {"{}", 201, 1, time.Hour},
		"count only":     {`{"count":10}`, 201, 10, time.Hour},
		"shortest":       {`{"ttl_seconds":300}`, 201, 1, 5 * time.Minute},
		"longest":        {`{"ttl_seconds":604800}`, 201, 1, 7 * 24 * time.Hour},
		"no tokens":      {`{"count":0}`, 400, 0, 0},
		"too many":       {`{"count":11}`, 400, 0, 0},
		"negative count": {`{"count":-1}`, 400, 0, 0},
		"fraction":       {`{"count":1.5}`, 400, 0, 0},
		"too short":      {`{"ttl_seconds":299}`, 400, 0, 0},
		"no lifetime":    {`{"ttl_seconds":0}`, 400, 0, 0},
		"too long":       {`{"ttl_seconds":604801}`, 400, 0, 0},
		"overflowing":    {`{"ttl_seconds":18446744074}`, 400, 0, 0},
		"unknown field":  {`{"tokens":1}`, 400, 0, 0},
		"not an object":  {`[1]`, 400, 0, 0},
		"trailing data":  {`{} {}`, 400, 0, 0},
		"not JSON":       {`count=1`, 400, 0, 0},
		"too large":      {`{"count":1` + strings.Repeat(" ", 2*maxInviteBody) + `}`, 400, 0, 0},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			before := time.Now().Add(tc.ttl).Unix()
			got := invite(c, context.Background(), tc.body)
			if got.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", got.Code, tc.status, got.Body)
			}
			if tc.status != 201 {
				return
			}
			invitation := decodeInvitation(t, got.Code, got.Body.Bytes())
			if len(invitation.Tokens) != tc.count {
				t.Errorf("%d tokens, want %d", len(invitation.Tokens), tc.count)
			}
			if at := invitation.ExpiresAt.Unix(); at < before || at > time.Now().Add(tc.ttl).Unix() {
				t.Errorf("expires_at %s, want in %s", invitation.ExpiresAt, tc.ttl)
			}
			if got.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("Cache-Control %q", got.Header().Get("Cache-Control"))
			}
		})
	}
}

func TestInviteNamesTheAnnouncedAddress(t *testing.T) {
	tests := map[string]struct {
		announced string
		enroll    int
		want      string // empty: refused
	}{
		"IPv4":            {"203.0.113.9:50104", 0, "203.0.113.9:50106"},
		"IPv6":            {"[2001:db8::7]:50104", 0, "[2001:db8::7]:50106"},
		"configured port": {"192.0.2.7:50104", 6000, "192.0.2.7:6000"},
		"loopback":        {"127.0.0.1:50104", 0, ""},
		"unspecified":     {"0.0.0.0:50104", 0, ""},
		"none":            {"", 0, ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c, _ := newInvitingNode(t, tc.announced)
			c.Conf.P2P.EnrollPort = tc.enroll
			got := invite(c, context.Background(), "")
			if tc.want == "" {
				if got.Code != http.StatusServiceUnavailable || len(loadTokens()) != 0 {
					t.Fatalf("status %d with %d tokens stored; want 503 and none", got.Code, len(loadTokens()))
				}
				return
			}
			invitation := decodeInvitation(t, got.Code, got.Body.Bytes())
			_, fingerprint, _ := EnsureIdentity("self")
			if invitation.Address != tc.want || invitation.CaHash != fingerprint {
				t.Errorf("got %s %s, want %s %s", invitation.Address, invitation.CaHash, tc.want, fingerprint)
			}
		})
	}
}

func TestInviteNeedsAnEnrolledNode(t *testing.T) {
	c, portal := newInvitingNode(t, "192.0.2.7:50104")
	verifier := newTokenVerifier(portalState())
	useTempCreds(t)
	got := c.answerPortal(verifier, portalMessage{Type: "request", ID: "1", Method: "POST",
		Path: "/api/v1/invites", Token: portal.token(t, []string{RoleAdmin}, nil)})
	if got.Status != http.StatusConflict {
		t.Fatalf("status %d: %s", got.Status, got.Body)
	}
	if _, err := os.Stat(credsDirPath + "/node.key"); !os.IsNotExist(err) {
		t.Fatalf("an identity was created: %v", err)
	}
}

func TestInviteNeedsTheAdminRole(t *testing.T) {
	c, portal := newInvitingNode(t, "192.0.2.7:50104")
	tests := map[string]struct {
		roles  []string
		status int
	}{
		"admin":                   {[]string{RoleAdmin}, 201},
		"application provider":    {[]string{RoleApplicationProvider}, 403},
		"organization admin":      {[]string{RoleOrganizationAdmin}, 403},
		"infrastructure provider": {[]string{RoleInfrastructureProvider}, 403},
		"no role":                 {nil, 403},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			before := len(loadTokens())
			got := relayed(t, c, portal, tc.roles, "POST", "/api/v1/invites", "")
			if got.Status != tc.status {
				t.Fatalf("status %d, want %d: %s", got.Status, tc.status, got.Body)
			}
			if tc.status == 201 {
				decodeInvitation(t, got.Status, got.Body)
			} else if len(loadTokens()) != before {
				t.Fatal("a refused request minted a token")
			}
		})
	}

	// the addon path authorizes as a read whatever the method
	var mu sync.Mutex
	var sent []portalMessage
	c.streamPortal(context.Background(), newTokenVerifier(portalState()), portalMessage{
		Type: "request", ID: "1", Method: "POST", Path: "/api/v1/invites",
		Token: portal.token(t, []string{RoleInfrastructureProvider}, nil),
	}, func(m portalMessage) error { mu.Lock(); defer mu.Unlock(); sent = append(sent, m); return nil })
	if len(sent) == 0 || sent[0].Status != http.StatusForbidden {
		t.Errorf("through the addon relay: %+v", sent)
	}
}

func TestAddonCannotInvite(t *testing.T) {
	c, _ := newInvitingNode(t, "192.0.2.7:50104")
	for _, path := range []string{
		"/api/v1/invites", "/api/v1/invites/", "/api//v1/invites",
		"/api/service/../v1/invites", "/api/application/../v1/invites", "/addon-assets/../api/v1/invites",
	} {
		w := httptest.NewRecorder()
		c.addonAPI("openai-api").ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		if w.Code == http.StatusCreated || strings.Contains(w.Body.String(), "tokens") {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	// the handler refuses an addon on its own, whatever the socket lets through
	got := invite(c, context.WithValue(context.Background(), addonCallerKey{}, "openai-api"), "")
	if got.Code != http.StatusForbidden {
		t.Errorf("handler: %d %s", got.Code, got.Body)
	}
	if len(loadTokens()) != 0 {
		t.Fatal("an addon minted a token")
	}
}

func TestOpenTokensAreCapped(t *testing.T) {
	c, _ := newInvitingNode(t, "192.0.2.7:50104")
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			invite(c, context.Background(), `{"count":10}`)
		}()
	}
	wg.Wait()
	if n := len(loadTokens()); n != maxOpenTokens {
		t.Fatalf("%d tokens stored, want %d", n, maxOpenTokens)
	}
	got := invite(c, context.Background(), "")
	if got.Code != http.StatusConflict || !strings.Contains(got.Body.String(), "100") {
		t.Fatalf("at the cap: %d %s", got.Code, got.Body)
	}

	// a used token and an expired one make room again
	list := loadTokens()
	list[0].Used = true
	list[1].Expiry = time.Now().Add(-time.Minute).Unix()
	if err := saveTokens(list); err != nil {
		t.Fatal(err)
	}
	if n := len(loadTokens()); n != maxOpenTokens-1 {
		t.Fatalf("%d tokens stored after saving; the expired one should be gone", n)
	}
	if got := invite(c, context.Background(), `{"count":3}`); got.Code != http.StatusConflict {
		t.Fatalf("one more than fits: %d", got.Code)
	}
	if got := invite(c, context.Background(), `{"count":2}`); got.Code != http.StatusCreated {
		t.Fatalf("what fits: %d %s", got.Code, got.Body)
	}
	// the CLI is not held to the cap
	if _, err := MintToken(time.Hour); err != nil {
		t.Fatalf("the CLI's mint: %v", err)
	}
}

// `oak p2p invite` calls addp2p once per token: what it leaves open must not lock the
// API out. Files written before the API mark have no such field either.
func TestTokensOfTheCLIDoNotCountAgainstTheAPI(t *testing.T) {
	c, _ := newInvitingNode(t, "192.0.2.7:50104")
	for range maxOpenTokens + 5 {
		if _, err := MintToken(time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if got := invite(c, context.Background(), `{"count":10}`); got.Code != http.StatusCreated {
		t.Fatalf("status %d: %s", got.Code, got.Body)
	}
}

func TestInvitedTokenAdmitsExactlyOneNode(t *testing.T) {
	c, _ := newInvitingNode(t, "192.0.2.7:50104")
	got := invite(c, context.Background(), "")
	token := decodeInvitation(t, got.Code, got.Body.Bytes()).Tokens[0]

	if first, second := join(token, "first").Code, join(token, "second").Code; first != http.StatusOK || second != http.StatusForbidden {
		t.Fatalf("first %d, second %d", first, second)
	}
}

// The logger writes to the process's own output, so the request is made in a child
// whose output can be read whole.
func TestInviteLogsNoToken(t *testing.T) {
	if os.Getenv("INVITE_LOG_CHILD") != "" {
		c, portal := newInvitingNode(t, "192.0.2.7:50104")
		got := relayed(t, c, portal, []string{RoleAdmin}, "POST", "/api/v1/invites", `{"count":3}`)
		for _, token := range decodeInvitation(t, got.Status, got.Body).Tokens {
			_, _ = os.Stderr.WriteString("minted " + token + "\n")
		}
		return
	}
	child := exec.Command(os.Args[0], "-test.run=^TestInviteLogsNoToken$")
	child.Env = append(os.Environ(), "INVITE_LOG_CHILD=1")
	output, err := child.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	var tokens, logged []string
	for _, line := range strings.Split(string(output), "\n") {
		if token, minted := strings.CutPrefix(line, "minted "); minted {
			tokens = append(tokens, token)
		} else {
			logged = append(logged, line)
		}
	}
	all := strings.Join(logged, "\n")
	if len(tokens) != 3 || !strings.Contains(all, "alice asked for 3 join token(s)") {
		t.Fatalf("%d tokens, log:\n%s", len(tokens), all)
	}
	if slices.ContainsFunc(tokens, func(token string) bool {
		id, secret, _ := strings.Cut(token, ".")
		return strings.Contains(all, id+".") || strings.Contains(all, secret)
	}) {
		t.Fatalf("a token was logged:\n%s", all)
	}
}

// join presents a token to this node's enrollment endpoint.
func join(token, uuid string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(enrollRequest{Token: token, NodeUUID: uuid, Fingerprint: "sha256:" + strings.Repeat("a", 64)})
	w := httptest.NewRecorder()
	enrollHandler(50104)(w, httptest.NewRequest(http.MethodPost, "https://192.0.2.7:50106/enroll", bytes.NewReader(body)))
	return w
}

func TestInviteNamesItsOwnAddressAmongSeveralMembers(t *testing.T) {
	c, nm := newPortalNode(t, newFakePortal(t), 1, "other", "self", "third")
	nm.mu.Lock()
	nm.addr = "192.0.2.99:50104"
	nm.addrs = map[string]string{"self": "192.0.2.7:50104"}
	nm.mu.Unlock()
	got := invite(c, context.Background(), "")
	if address := decodeInvitation(t, got.Code, got.Body.Bytes()).Address; address != "192.0.2.7:50106" {
		t.Fatalf("address %s", address)
	}
}

// memberClient is a client with the identity of another node, which is made a member.
func memberClient(t *testing.T, uuid string) *http.Client {
	t.Helper()
	own := credsDirPath
	credsDirPath = t.TempDir()
	cert, fingerprint, err := EnsureIdentity(uuid)
	credsDirPath = own
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateCreds(func(creds *Creds) error { creds.Roster[uuid] = fingerprint; return nil }); err != nil {
		t.Fatal(err)
	}
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		Certificates: []tls.Certificate{cert}, InsecureSkipVerify: true,
	}}}
}

// serveControlAPI serves the API over TLS as the control port does.
func serveControlAPI(t *testing.T, c *Controller) string {
	t.Helper()
	config, err := newRosterVerifier(c.nm).serverTLSConfig(c.NodeUUID)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(c.portalRouter())
	server.TLS = config
	server.StartTLS()
	t.Cleanup(server.Close)
	return server.URL
}

// postInvites returns the answer's status and whether an earlier connection carried it.
func postInvites(t *testing.T, client *http.Client, url string) (status int, body string, reused bool) {
	t.Helper()
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
	})
	request, _ := http.NewRequestWithContext(ctx, http.MethodPost, url+"/api/v1/invites", nil)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	data, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(data), reused
}

func TestInviteTrustsOnlyThisNodesCertificate(t *testing.T) {
	c, _ := newInvitingNode(t, "192.0.2.7:50104")
	url := serveControlAPI(t, c)

	status, body, _ := postInvites(t, memberClient(t, "other"), url)
	if status != http.StatusForbidden || strings.Contains(body, "tokens\"") || len(loadTokens()) != 0 {
		t.Fatalf("another member: %d %s", status, body)
	}
	cli, _ := NewMemberHTTPClient("self", nil, 10*time.Second)
	if status, body, _ = postInvites(t, cli, url); status != http.StatusCreated {
		t.Fatalf("this node's CLI: %d %s", status, body)
	}
	// without any certificate, as over plain HTTP
	w := httptest.NewRecorder()
	c.portalRouter().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/invites", nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("no certificate: %d %s", w.Code, w.Body)
	}
}

// A revoked member gets no token on a connection it opened before.
func TestRevokedMemberCannotInviteOnAnOpenConnection(t *testing.T) {
	c, _ := newInvitingNode(t, "192.0.2.7:50104", "other")
	url := serveControlAPI(t, c)
	member := memberClient(t, "other")
	postInvites(t, member, url)
	if err := c.RevokeAndRotate("other"); err != nil {
		t.Fatal(err)
	}
	status, body, reused := postInvites(t, member, url)
	if !reused {
		t.Fatal("the connection was not kept: the test shows nothing")
	}
	if status != http.StatusForbidden || len(loadTokens()) != 0 {
		t.Fatalf("status %d: %s", status, body)
	}
}

// A token from the API that a member holds when it is revoked must not bring it back,
// whether this node revokes it or is told.
func TestRevocationDropsOpenAPITokens(t *testing.T) {
	revocations := map[string]func(c *Controller) error{
		"revoking node": func(c *Controller) error { return c.RevokeAndRotate("other") },
		"receiving node": func(c *Controller) error {
			creds, _ := LoadCreds()
			fingerprint := creds.Roster["other"]
			delete(creds.Roster, "other")
			body, _ := json.Marshal(rotateRequest{GossipKey: "new-key", Roster: creds.Roster,
				Revoked: map[string]string{"other": fingerprint}})
			w := httptest.NewRecorder()
			c.rotateHandler(w, httptest.NewRequest(http.MethodPost, "/ctrl/rotate", bytes.NewReader(body)))
			if w.Code != http.StatusOK {
				return errors.New(w.Body.String())
			}
			return nil
		},
	}
	for name, revoke := range revocations {
		t.Run(name, func(t *testing.T) {
			c, _ := newInvitingNode(t, "192.0.2.7:50104", "other")
			memberClient(t, "other")
			got := invite(c, context.Background(), `{"count":2}`)
			held := decodeInvitation(t, got.Code, got.Body.Bytes()).Tokens
			if first := join(held[0], "before"); first.Code != http.StatusOK {
				t.Fatalf("before the revocation: %d %s", first.Code, first.Body)
			}
			cli, err := MintToken(time.Hour)
			if err != nil {
				t.Fatal(err)
			}

			if err := revoke(c); err != nil {
				t.Fatal(err)
			}

			if back := join(held[1], "other"); back.Code != http.StatusForbidden {
				t.Fatalf("the revoked member: %d %s", back.Code, back.Body)
			}
			if again := join(held[0], "other"); !strings.Contains(again.Body.String(), "already used") {
				t.Errorf("a used token is kept: %s", again.Body)
			}
			if other := join(cli, "new"); other.Code != http.StatusOK {
				t.Errorf("a token of addp2p: %d %s", other.Code, other.Body)
			}
		})
	}
}

// A fault of the node is not the caller's business, and its text names files.
func TestTokenStoreFailures(t *testing.T) {
	tests := map[string]string{
		"lock file cannot be opened": "tokens.lock",
		"tokens cannot be saved":     "tokens.json",
	}
	for name, file := range tests {
		t.Run(name, func(t *testing.T) {
			c, _ := newInvitingNode(t, "192.0.2.7:50104")
			token, err := MintToken(time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			// a directory in the file's place can be neither opened nor replaced, even by root
			path := filepath.Join(credsDirPath, file)
			_ = os.Remove(path)
			if err := os.MkdirAll(filepath.Join(path, "x"), 0o700); err != nil {
				t.Fatal(err)
			}

			got := invite(c, context.Background(), "")
			if got.Code != http.StatusInternalServerError || strings.Contains(got.Body.String(), credsDirPath) {
				t.Errorf("invites: %d %s", got.Code, got.Body)
			}
			// with tokens.json gone the token is unknown, so only the lock case reaches the store
			if file != "tokens.lock" {
				return
			}
			joined := join(token, "new")
			if joined.Code != http.StatusServiceUnavailable || strings.Contains(joined.Body.String(), credsDirPath) {
				t.Errorf("enroll: %d %s", joined.Code, joined.Body)
			}
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
			if after := join(token, "new"); after.Code != http.StatusOK {
				t.Errorf("the token was spent: %d %s", after.Code, after.Body)
			}
		})
	}
}
