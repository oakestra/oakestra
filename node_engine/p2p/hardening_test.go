package p2p

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestJobNamesThatCouldLeaveADirectoryAreRefused(t *testing.T) {
	for _, name := range []string{"", "a.b.c.d/../../etc/x", "a.b..d", "a.b.c.d\x00", "a b.c.d.e", "../x", "a.b.c.%2e%2e"} {
		if validJobName(name) {
			t.Errorf("job name %q is accepted", name)
		}
	}
	for _, name := range []string{"app.ns.web.prod", "my-app.ns_1.web.prod", RosterJobName} {
		if !validJobName(name) {
			t.Errorf("job name %q is refused", name)
		}
	}

	sla := `{"applications":[{"application_name":"app","application_namespace":"ns","microservices":[
	  {"microservice_name":"x/../../../../etc/foo","microservice_namespace":"ns","code":"img","virtualization":"container"}]}]}`
	if _, err := ExpandSLA([]byte(sla)); err == nil || !strings.Contains(err.Error(), "invalid name") {
		t.Errorf("ExpandSLA accepted a microservice name with a path in it: %v", err)
	}
}

func TestCustodyRecordsStayInTheirDirectory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	rec := CustodyRecord{Job: DeployableService{JobName: "a.b.c.d/../../../escaped"}}
	if err := SaveCustody(rec); err == nil {
		t.Fatal("a custody record whose job name holds a path was saved")
	}

	c := &Controller{}
	body, _ := json.Marshal(rec)
	w := httptest.NewRecorder()
	c.custodyHandler(w, httptest.NewRequest(http.MethodPost, "/ctrl/custody", bytes.NewReader(body)))
	if w.Code != http.StatusBadRequest {
		t.Errorf("custody handler answered %d to a job name with a path in it; want 400", w.Code)
	}

	w = httptest.NewRecorder()
	c.logsHandler(w, httptest.NewRequest(http.MethodGet, "/ctrl/logs?job=..%2F..%2Fetc%2Fpasswd", nil))
	if w.Code != http.StatusBadRequest {
		t.Errorf("logs handler answered %d to a job name with a path in it; want 400", w.Code)
	}
}

// enroll posts a join request to the enrollment handler.
func enroll(t *testing.T, token, uuid, fingerprint string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(enrollRequest{Token: token, NodeUUID: uuid, Fingerprint: fingerprint})
	w := httptest.NewRecorder()
	enrollHandler(50104)(w, httptest.NewRequest(http.MethodPost, "https://10.0.0.1:50106/enroll", bytes.NewReader(body)))
	return w
}

func testFingerprint(seed byte) string {
	return "sha256:" + strings.Repeat(fmt.Sprintf("%02x", seed), 32)
}

func TestEnrollmentChecksWhatTheJoinerPresents(t *testing.T) {
	useTempCreds(t)
	if _, err := Genesis("node-a", ""); err != nil {
		t.Fatal(err)
	}
	token, _ := MintToken(time.Hour)

	// malformed identities are refused without using the token up
	for name, req := range map[string][2]string{
		"short fingerprint": {"node-b", "sha256:abc"},
		"no fingerprint":    {"node-b", ""},
		"uuid with a path":  {"../node-b", testFingerprint(1)},
	} {
		if w := enroll(t, token, req[0], req[1]); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d; want 400", name, w.Code)
		}
	}

	// neither is an attempt to take a member's place
	if w := enroll(t, token, "node-a", testFingerprint(2)); w.Code != http.StatusForbidden {
		t.Errorf("join under a member's UUID with another certificate: status %d; want 403", w.Code)
	}
	if creds, _ := LoadCreds(); creds.Roster["node-a"] == testFingerprint(2) {
		t.Fatal("a token holder replaced a member's fingerprint")
	}

	if w := enroll(t, token, "node-b", testFingerprint(3)); w.Code != http.StatusOK {
		t.Fatalf("valid join refused: %d %s", w.Code, w.Body)
	}
	if creds, _ := LoadCreds(); creds.Roster["node-b"] != testFingerprint(3) {
		t.Error("the joiner is not in the roster")
	}
	if w := enroll(t, token, "node-c", testFingerprint(4)); w.Code != http.StatusForbidden {
		t.Errorf("token accepted a second time: status %d", w.Code)
	}
}

func TestATokenAdmitsOneOfTwoSimultaneousJoiners(t *testing.T) {
	useTempCreds(t)
	if _, err := Genesis("node-a", ""); err != nil {
		t.Fatal(err)
	}
	token, _ := MintToken(time.Hour)

	var admitted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if enroll(t, token, fmt.Sprintf("joiner-%d", i), testFingerprint(byte(i+1))).Code == http.StatusOK {
				admitted.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if admitted.Load() != 1 {
		t.Fatalf("%d joiners were admitted with one token; want 1", admitted.Load())
	}
	if creds, _ := LoadCreds(); len(creds.Roster) != 2 {
		t.Errorf("roster holds %d nodes; want the first node and one joiner", len(creds.Roster))
	}
}

func TestARevokedNodeIsNotTrustedByItsOwnAnnouncement(t *testing.T) {
	useTempCreds(t)
	if _, err := Genesis("node-a", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateCreds(func(c *Creds) error { c.Roster["node-b"] = testFingerprint(9); return nil }); err != nil {
		t.Fatal(err)
	}
	// node-b's own announcement, as it stays in the gossiped registry
	nm := fakeNetManager(t, nil, []RegistryEntry{{JobName: RosterJobName, NodeUUID: "node-b", Meta: testFingerprint(9)}})
	rv := newRosterVerifier(nm)
	if !rv.trusted()[testFingerprint(9)] {
		t.Fatal("a member's fingerprint is not trusted")
	}

	if err := Revoke("node-b"); err != nil {
		t.Fatal(err)
	}
	// at once: the verifier does not sit out its cache
	if rv.trusted()[testFingerprint(9)] {
		t.Fatal("a revoked node is still trusted through the fingerprint it gossips")
	}
}

func TestOnlyAnAdminMayDeployWhatOwnsTheNode(t *testing.T) {
	sla := func(extra string) []byte {
		return []byte(`{"applications":[{"application_name":"app","application_namespace":"ns","microservices":[
		  {"microservice_name":"web","microservice_namespace":"ns","code":"img","virtualization":"container"` + extra + `}]}]}`)
	}
	as := func(roles ...string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/application", nil)
		if roles == nil {
			return r // the CLI on a member node
		}
		return r.WithContext(context.WithValue(r.Context(), portalUserKey{}, PortalUser{Name: "u", Roles: roles}))
	}
	privileged := sla(`,"privileged":true`)
	hostpath := sla(`,"volumes":[{"volume_id":"v","csi_driver":"` + HostpathCSIDriver + `","mount_path":"/host","config":{"host_path":"/"}}]`)

	for name, tc := range map[string]struct {
		req     *http.Request
		sla     []byte
		allowed bool
	}{
		"provider, plain service":   {as(RoleApplicationProvider), sla(""), true},
		"provider, privileged":      {as(RoleApplicationProvider), privileged, false},
		"provider, host directory":  {as(RoleApplicationProvider), hostpath, false},
		"admin, privileged":         {as(RoleAdmin), privileged, true},
		"admin, host directory":     {as(RoleAdmin), hostpath, true},
		"cli on a node, privileged": {as(), privileged, true},
	} {
		if err := mayDeploy(tc.req, tc.sla); (err == nil) != tc.allowed {
			t.Errorf("%s: allowed = %v (%v); want %v", name, err == nil, err, tc.allowed)
		}
	}
}

func TestPortalOverPlainHTTPNeedsToBeAskedFor(t *testing.T) {
	for address, want := range map[string]bool{
		"https://portal.example":   true,
		"http://127.0.0.1:8080":    true,
		"http://localhost:8080":    true,
		"http://portal.example":    false,
		"http://192.168.1.10:8080": false,
		"ftp://portal.example":     false,
	} {
		_, err := PortalLink{URL: address}.endpoint("/p2p/v1/register", false)
		if (err == nil) != want {
			t.Errorf("%s: accepted = %v (%v); want %v", address, err == nil, err, want)
		}
	}
	if _, err := (PortalLink{URL: "http://portal.example", Insecure: true}).endpoint("/x", false); err != nil {
		t.Errorf("an insecure link refuses plain http: %v", err)
	}
	link := PortalLink{URL: "https://portal.example", JWKSURI: "http://keys.example/jwks"}
	if err := link.acceptable(); err == nil {
		t.Error("a link whose keys are read over plain http was accepted")
	}
}

func TestCredsAreReplacedInOnePiece(t *testing.T) {
	useTempCreds(t)
	if _, err := Genesis("node-a", ""); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var torn atomic.Int32
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if _, ok := LoadCreds(); !ok {
					torn.Add(1)
				}
			}
		}
	}()
	for i := 0; i < 200; i++ {
		if _, err := UpdateCreds(func(c *Creds) error { c.Seeds = append(c.Seeds, "10.0.0.1:50104"); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	if torn.Load() != 0 {
		t.Errorf("the credentials could not be read %d times while they were being written", torn.Load())
	}
	if left, _ := filepath.Glob(filepath.Join(credsDirPath, ".creds.json.*")); len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}
	if info, err := os.Stat(filepath.Join(credsDirPath, "creds.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("creds.json mode: %v, %v; want 0600", info.Mode().Perm(), err)
	}
}
