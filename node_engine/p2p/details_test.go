package p2p

import (
	"encoding/json"
	"fmt"
	"go_node_engine/model"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

const detailedJob = "shop.prod.web.prod"

// detailedSLA is an SLA with settings worth reporting back, one of them (custom_key)
// unknown to the node.
func detailedSLA(memory int) string {
	return `{"sla_version":"v2.0","applications":[{"application_name":"shop","application_namespace":"prod",
	"application_desc":"Demo shop","microservices":[{"microservice_name":"web","microservice_namespace":"prod",
	"virtualization":"container","code":"docker.io/library/nginx:1.27","cmd":["nginx","-g","daemon off;"],
	"environment":["API_KEY=secret"],"port":"8080:80/tcp","memory":` + strconv.Itoa(memory) + `,"vcpus":1,
	"custom_key":{"kept":true}}]}]}`
}

// shownService is what a client reads of a service.
type shownService struct {
	apiService
	Entry map[string]json.RawMessage `json:"sla"`
}

func listServices(t *testing.T, body []byte) map[string]shownService {
	t.Helper()
	var list []shownService
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("%v in %s", err, body)
	}
	out := map[string]shownService{}
	for _, s := range list {
		out[s.MicroserviceID] = s
	}
	return out
}

// relayed makes a request the way the portal relays it for a user with the given roles.
func relayed(t *testing.T, c *Controller, portal *fakePortal, roles []string, method, path, body string) portalMessage {
	t.Helper()
	return c.answerPortal(newTokenVerifier(portalState()), portalMessage{
		Type: "request", ID: "1", Method: method, Path: path, Body: []byte(body), Token: portal.token(t, roles, nil),
	})
}

func linkedSingleNodeMesh(t *testing.T) (*Controller, *registryNetManager, *fakePortal) {
	t.Helper()
	portal := newFakePortal(t)
	c, nm, _ := newSingleNodeMesh(t)
	useTempCreds(t)
	if _, err := Genesis("self", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := LinkPortal("self", portal.URL, testInstallation, "one-time", "", false); err != nil {
		t.Fatal(err)
	}
	return c, nm, portal
}

// A service is reported with what it was deployed with, by whom and when, on all three
// endpoints; its environment only to callers who may change what runs.
func TestServicesReportWhatTheyWereDeployedWith(t *testing.T) {
	c, _, portal := linkedSingleNodeMesh(t)
	provider, reader := []string{RoleApplicationProvider}, []string{RoleInfrastructureProvider}

	if got := relayed(t, c, portal, provider, "POST", "/api/application", detailedSLA(10)); got.Status != 200 {
		t.Fatalf("deploy: %d %s", got.Status, got.Body)
	}

	for _, path := range []string{"/api/services", "/api/services/shop.prod"} {
		got := relayed(t, c, portal, provider, "GET", path, "")
		svc, listed := listServices(t, got.Body)[detailedJob]
		if !listed {
			t.Fatalf("%s: service missing in %s", path, got.Body)
		}
		if svc.Status != "RUNNING" || svc.StatusDetail != "" || svc.ApplicationDesc != "Demo shop" || svc.CreatedBy != "alice" || svc.CreatedAt == 0 {
			t.Errorf("%s: %+v", path, svc.apiService)
		}
		for key, want := range map[string]string{
			"microservice_name": `"web"`, "code": `"docker.io/library/nginx:1.27"`, "cmd": `["nginx","-g","daemon off;"]`,
			"environment": `["API_KEY=secret"]`, "port": `"8080:80/tcp"`, "memory": `10`, "custom_key": `{"kept":true}`,
			"addresses": `{"rr_ip":"` + svc.RRip + `"}`,
		} {
			if string(svc.Entry[key]) != want {
				t.Errorf("%s: sla.%s = %s; want %s", path, key, svc.Entry[key], want)
			}
		}
		if svc.RRip == "" {
			t.Errorf("%s: no address", path)
		}
	}

	var one shownService
	got := relayed(t, c, portal, reader, "GET", "/api/service/"+detailedJob, "")
	if err := json.Unmarshal(got.Body, &one); err != nil {
		t.Fatalf("%v in %s", err, got.Body)
	}
	if _, shown := one.Entry["environment"]; shown || string(one.Entry["code"]) != `"docker.io/library/nginx:1.27"` {
		t.Errorf("a read-only user must get the sla without its environment: %s", got.Body)
	}
	got = relayed(t, c, portal, reader, "GET", "/api/services", "")
	if strings.Contains(string(got.Body), "API_KEY") {
		t.Errorf("the environment reached a read-only user: %s", got.Body)
	}

	// The CLI on the node is not a portal user: it sees everything.
	if rec := call(t, c, http.MethodGet, "/api/service/"+detailedJob); !strings.Contains(rec.Body.String(), "API_KEY=secret") {
		t.Errorf("the local CLI must see the environment: %s", rec.Body)
	}
	if apps := c.buildApplications(); len(apps) != 1 || apps[0].ApplicationDesc != "Demo shop" {
		t.Errorf("applications: %+v", apps)
	}
}

// A deployment made on the node itself is recorded as made by the CLI.
func TestLocalDeploymentIsCreatedByTheCLI(t *testing.T) {
	c, _, _ := newSingleNodeMesh(t)
	c.DeploySLA([]byte(detailedSLA(10)), false)
	services := c.buildServices(true)
	if len(services) != 1 || services[0].CreatedBy != CreatedByCLI || len(services[0].SLA) == 0 {
		t.Errorf("services: %+v", services)
	}
}

// A service no node has room for is still listed, as PENDING with the reason, and
// deleting it removes it.
func TestParkedServiceIsListedAndCanBeDeleted(t *testing.T) {
	c, _, _ := newSingleNodeMesh(t)
	res := c.DeploySLA([]byte(detailedSLA(hugeMemory)), false)[0]
	if res.Status != "PENDING" {
		t.Fatalf("deploy: %+v", res)
	}

	svc, listed := listServices(t, call(t, c, http.MethodGet, "/api/services").Body.Bytes())[detailedJob]
	if !listed {
		t.Fatal("the parked service is not listed")
	}
	if svc.Status != "PENDING" || len(svc.InstanceList) != 0 || svc.InstanceList == nil ||
		!strings.Contains(svc.StatusDetail, "memory") || svc.RRip != res.RRIP || string(svc.Entry["code"]) == "" {
		t.Errorf("parked service: %+v", svc)
	}
	if apps := c.buildApplications(); len(apps) != 1 {
		t.Errorf("the application of a parked service must exist: %+v", apps)
	}

	if rec := call(t, c, http.MethodDelete, "/api/service/"+detailedJob); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if left := c.buildServices(true); len(left) != 0 {
		t.Errorf("services left: %+v", left)
	}
	if c.ipam.holds(res.RRIP) {
		t.Errorf("the address %s of the deleted service was not released", res.RRIP)
	}
}

// A node that holds no record of a service still describes it, from what the other
// members hold: a service hosted elsewhere, and one parked elsewhere, which it can
// also delete.
func TestDetailsComeFromTheOtherMembers(t *testing.T) {
	c, nm, _ := newSingleNodeMesh(t)
	const parkedJob = "shop.prod.db.prod"
	var mu sync.Mutex
	dropped := []string{}
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/ctrl/details":
			writeJSON(w, []serviceDetail{
				{JobName: detailedJob, Spec: json.RawMessage(`{"code":"img:1","environment":["A=1"]}`), AppDesc: "Demo shop", CreatedAt: 42, CreatedBy: "ada", RRIP: "10.30.9.1"},
				{JobName: parkedJob, Spec: json.RawMessage(`{"code":"db:1"}`), CreatedAt: 43, CreatedBy: "ada", RRIP: "10.30.9.2",
					Pending: []int{0}, PendingDetail: "node other: needs 64 vcpus", PendingGen: 2},
			})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/ctrl/custody/"):
			mu.Lock()
			dropped = append(dropped, r.URL.Path+"?"+r.URL.RawQuery)
			mu.Unlock()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(peer.Close)
	peerURL, _ := url.Parse(peer.URL)
	c.ControlPort, _ = strconv.Atoi(peerURL.Port())
	nm.mu.Lock()
	nm.others = []MemberInfo{{UUID: "other", Addr: "127.0.0.1:7946"}}
	nm.foreign = []RegistryEntry{{JobName: detailedJob, NodeUUID: "other", Instances: []InstanceEntry{{
		InstanceNumber: 0, Status: "FAILED", ServiceIP: []ServiceIPEntry{{Type: "RR", Address: "10.30.9.1"}},
	}}}}
	nm.mu.Unlock()

	services := listServices(t, call(t, c, http.MethodGet, "/api/services").Body.Bytes())
	hosted, parked := services[detailedJob], services[parkedJob]
	if hosted.CreatedBy != "ada" || hosted.CreatedAt != 42 || hosted.ApplicationDesc != "Demo shop" ||
		string(hosted.Entry["code"]) != `"img:1"` || string(hosted.Entry["addresses"]) != `{"rr_ip":"10.30.9.1"}` {
		t.Errorf("service hosted elsewhere: %+v", hosted)
	}
	if hosted.Status != "FAILED" || !strings.Contains(hosted.StatusDetail, "other") {
		t.Errorf("a failed service must say where it failed: %+v", hosted.apiService)
	}
	if parked.Status != "PENDING" || !strings.Contains(parked.StatusDetail, "needs 64 vcpus") || parked.RRip != "10.30.9.2" {
		t.Errorf("service parked elsewhere: %+v", parked)
	}

	if rec := call(t, c, http.MethodDelete, "/api/service/"+parkedJob); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	mu.Lock()
	defer mu.Unlock()
	want := fmt.Sprintf("/ctrl/custody/%s/0?free_rr=10.30.9.2", parkedJob)
	if len(dropped) != 1 || dropped[0] != want {
		t.Errorf("the other member was told to drop %v; want [%s]", dropped, want)
	}
}

// Merging what several records say about a service gives the same result in any order.
func TestDetailsMergeIsOrderIndependent(t *testing.T) {
	a := serviceDetail{JobName: "j", CreatedAt: 9, RRIP: "10.30.1.1", RREpoch: 0, Pending: []int{1}, PendingDetail: "old", PendingGen: 1}
	b := serviceDetail{JobName: "j", Spec: json.RawMessage(`{}`), CreatedAt: 5, CreatedBy: "ada", RRIP: "10.30.2.2", RREpoch: 1, Pending: []int{0}, PendingDetail: "new", PendingGen: 2}
	ab, ba := a.merge(b), b.merge(a)
	left, _ := json.Marshal(ab)
	right, _ := json.Marshal(ba)
	if string(left) != string(right) {
		t.Fatalf("merge depends on order:\n%s\n%s", left, right)
	}
	if ab.CreatedAt != 5 || ab.RRIP != "10.30.2.2" || ab.PendingDetail != "new" || len(ab.Pending) != 2 || ab.CreatedBy != "ada" {
		t.Errorf("merged: %+v", ab)
	}
}

// When an instance fails or exits, what the runtime says reaches the API whole: on the
// instance, and on the service that takes its status from it. It is gone once the
// instance runs.
func TestRuntimeErrorOfAFailedInstanceIsReported(t *testing.T) {
	c, nm, _ := newSingleNodeMesh(t)
	c.DeploySLA([]byte(detailedSLA(10)), false)
	reason := "Container failed to start: " + strings.Repeat("failed to resolve reference docker.io/library/nope:1: not found; ", 12)

	c.ReportStatus(model.Service{Sname: detailedJob, Instance: 0, Status: model.SERVICE_FAILED, StatusDetail: reason})
	if got := nm.instances(detailedJob); len(got) != 1 || got[0].StatusDetail != reason {
		t.Fatalf("registry: %+v", got)
	}
	svc := c.buildServices(true)[0]
	if svc.Status != "FAILED" || svc.StatusDetail != "instance 0 on node self: "+reason || svc.InstanceList[0].StatusDetail != reason {
		t.Errorf("failed service: %+v", svc)
	}

	c.ReportStatus(model.Service{Sname: detailedJob, Instance: 0, Status: model.SERVICE_FAILED, StatusDetail: strings.Repeat("é", maxStatusDetail)})
	if got := nm.instances(detailedJob)[0].StatusDetail; len(got) > maxStatusDetail+3 || !strings.HasSuffix(got, "…") || !utf8.ValidString(got) {
		t.Errorf("a runaway explanation must be cut to a valid, bounded string; got %d bytes", len(got))
	}

	c.ReportStatus(model.Service{Sname: detailedJob, Instance: 0, Status: model.SERVICE_DEAD, StatusDetail: "Container exited with code 137"})
	svc = c.buildServices(true)[0]
	if svc.Status != "DEAD" || svc.StatusDetail != "instance 0 on node self: Container exited with code 137" {
		t.Errorf("exited service: %+v", svc)
	}

	c.ReportStatus(model.Service{Sname: detailedJob, Instance: 0, Status: model.SERVICE_CREATED, StatusDetail: "Container is starting up"})
	svc = c.buildServices(true)[0]
	if svc.Status != "RUNNING" || svc.StatusDetail != "" || svc.InstanceList[0].StatusDetail != "" {
		t.Errorf("startup progress must not be reported as a reason: %+v", svc)
	}
}

// A custody record is removed whatever its file is called: one left by an earlier
// version, under the name it used, must not survive a delete and keep the service
// listed.
func TestDeleteRemovesACustodyRecordUnderAnyFileName(t *testing.T) {
	c, _, _ := newSingleNodeMesh(t)
	res := c.DeploySLA([]byte(detailedSLA(hugeMemory)), false)[0]
	if res.Status != "PENDING" {
		t.Fatalf("deploy: %+v", res)
	}
	current, _ := custodyPath(detailedJob, 0)
	dir, _ := custodyDir()
	legacy := filepath.Join(dir, detailedJob+".json")
	if err := os.Rename(current, legacy); err != nil {
		t.Fatal(err)
	}

	if rec := call(t, c, http.MethodDelete, "/api/service/"+detailedJob); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Errorf("the record is still on disk: %v", err)
	}
	if left := c.buildServices(true); len(left) != 0 {
		t.Errorf("services left: %+v", left)
	}
	if rec := call(t, c, http.MethodDelete, "/api/service/"+detailedJob); rec.Code != http.StatusNotFound {
		t.Errorf("deleting it again: %d", rec.Code)
	}
}
