package p2p

import (
	"encoding/json"
	"errors"
	"go_node_engine/internal/store"
	"go_node_engine/model"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/mux"
)

const scalingJob = "app.ns.web.ns"

const scalingSLA = `{"sla_version":"v2.0","applications":[{"application_name":"app","application_namespace":"ns",
	"microservices":[{"microservice_name":"web","microservice_namespace":"ns","virtualization":"container",
	"code":"docker.io/library/nginx:latest","memory":10,"vcpus":1}]}]}`

// registryNetManager is a NetManager for a mesh of one node ("self") that keeps the
// registry entries it is given, as the real one does: an advertisement replaces the
// node's entry for that job, a withdrawal removes one instance from it.
type registryNetManager struct {
	mu      sync.Mutex
	entries map[string]RegistryEntry // by job name
	// foreign holds what other nodes advertised, for tests that need a wider network
	foreign []RegistryEntry
	// others are the members besides "self"
	others []MemberInfo
}

func newSingleNodeMesh(t *testing.T) (*Controller, *registryNetManager, *[]model.Service) {
	t.Helper()
	setTestNode(t)
	nm := &registryNetManager{entries: map[string]RegistryEntry{}}
	router := mux.NewRouter()
	router.HandleFunc("/p2p/members", func(w http.ResponseWriter, _ *http.Request) {
		nm.mu.Lock()
		defer nm.mu.Unlock()
		writeJSON(w, append([]MemberInfo{{UUID: "self", Addr: "127.0.0.1:7946"}}, nm.others...))
	})
	router.HandleFunc("/p2p/services", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, nm.snapshot())
	})
	router.HandleFunc("/p2p/service", func(w http.ResponseWriter, r *http.Request) {
		var entry RegistryEntry
		_ = json.NewDecoder(r.Body).Decode(&entry)
		nm.mu.Lock()
		nm.entries[entry.JobName] = entry
		nm.mu.Unlock()
	}).Methods("POST")
	router.HandleFunc("/p2p/service/{job}/{instance}", func(w http.ResponseWriter, r *http.Request) {
		vars := mux.Vars(r)
		instance, _ := strconv.Atoi(vars["instance"])
		nm.mu.Lock()
		entry := nm.entries[vars["job"]]
		entry.Instances = slices.DeleteFunc(entry.Instances, func(i InstanceEntry) bool { return i.InstanceNumber == instance })
		nm.entries[vars["job"]] = entry
		nm.mu.Unlock()
	}).Methods("DELETE")
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	ipam, err := NewIPAM("self", "7", "")
	if err != nil {
		t.Fatal(err)
	}
	deployed := &[]model.Service{}
	c := &Controller{
		NodeUUID:  "self",
		ipam:      ipam,
		peers:     http.DefaultClient,
		scheme:    "http",
		nm:        &NMClient{http: http.DefaultClient, base: srv.URL},
		runInline: true,
		DeployFn: func(svc model.Service) error {
			*deployed = append(*deployed, svc)
			return nil
		},
		UndeployFn:            func(string, int) error { return nil },
		statuses:              map[instanceKey]instanceStatus{},
		createdAwaitingDeploy: map[string]bool{},
	}
	return c, nm, deployed
}

func (nm *registryNetManager) snapshot() []RegistryEntry {
	nm.mu.Lock()
	defer nm.mu.Unlock()
	out := make([]RegistryEntry, 0, len(nm.entries))
	for _, e := range nm.entries {
		out = append(out, e)
	}
	return append(out, nm.foreign...)
}

func (nm *registryNetManager) instances(job string) []InstanceEntry {
	nm.mu.Lock()
	defer nm.mu.Unlock()
	return slices.Clone(nm.entries[job].Instances)
}

func serviceIP(inst InstanceEntry, kind string) string {
	for _, sip := range inst.ServiceIP {
		if sip.Type == kind {
			return sip.Address
		}
	}
	return ""
}

func (i *IPAM) holds(ip string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	for key := range i.allocated {
		if key == ip || strings.HasSuffix(key, " "+ip) {
			return true
		}
	}
	return false
}

func TestCustodyIsKeptPerInstance(t *testing.T) {
	setTestNode(t)
	for instance := range 2 {
		job := DeployableService{JobName: scalingJob, Service: model.Service{Instance: instance}}
		if err := SaveCustody(CustodyRecord{Job: job, HostUUID: "self"}); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(LoadCustody()); got != 2 {
		t.Fatalf("%d custody records; want one per instance", got)
	}
	DeleteCustody(scalingJob, 0)
	left := LoadCustody()
	if len(left) != 1 || left[0].Job.Service.Instance != 1 {
		t.Fatalf("after deleting instance 0: %v; want only instance 1", left)
	}
}

// Scaling a service places further instances behind the same RR ServiceIP, each with
// its own instance IP and custody record, and the node advertises all of them.
func TestScaleUpAddsInstancesBehindOneServiceIP(t *testing.T) {
	c, nm, deployed := newSingleNodeMesh(t)

	created := c.DeploySLA([]byte(scalingSLA), false)
	if len(created) != 1 || created[0].Status != "SCHEDULED" || created[0].Instance != 0 {
		t.Fatalf("create: %+v", created)
	}
	rrIP := created[0].RRIP

	res := c.Scale(scalingJob, 3)
	if res.Error != "" || res.Replicas != 3 || len(res.Added) != 2 {
		t.Fatalf("scale to 3: %+v", res)
	}
	if res.Added[0].Instance != 1 || res.Added[1].Instance != 2 {
		t.Errorf("new instances numbered %d, %d; want 1, 2", res.Added[0].Instance, res.Added[1].Instance)
	}
	if len(*deployed) != 3 {
		t.Fatalf("%d instances started; want 3", len(*deployed))
	}

	advertised := nm.instances(scalingJob)
	if len(advertised) != 3 {
		t.Fatalf("registry advertises %d instance(s); want all 3: %+v", len(advertised), advertised)
	}
	instanceIPs := map[string]bool{}
	for _, inst := range advertised {
		if got := serviceIP(inst, "RR"); got != rrIP {
			t.Errorf("instance %d has RR ServiceIP %s; want the service's %s", inst.InstanceNumber, got, rrIP)
		}
		instanceIPs[serviceIP(inst, "InstanceNumber")] = true
	}
	if len(instanceIPs) != 3 {
		t.Errorf("instance IPs are not distinct: %v", instanceIPs)
	}
	if got := len(LoadCustody()); got != 3 {
		t.Errorf("%d custody records; want one per instance", got)
	}
}

// Scaling down removes the highest-numbered instances. The RR ServiceIP belongs to the
// service: it stays allocated while any instance exists and is released with the last.
func TestScaleDownKeepsServiceIPUntilTheServiceIsGone(t *testing.T) {
	c, nm, _ := newSingleNodeMesh(t)
	rrIP := c.DeploySLA([]byte(scalingSLA), false)[0].RRIP
	c.Scale(scalingJob, 3)

	res := c.Scale(scalingJob, 1)
	if res.Error != "" || res.Replicas != 1 || !slices.Equal(res.Removed, []int{2, 1}) {
		t.Fatalf("scale to 1: %+v; want instances 2 and 1 removed", res)
	}
	if left := nm.instances(scalingJob); len(left) != 1 || left[0].InstanceNumber != 0 {
		t.Fatalf("registry after scale down: %+v; want only instance 0", left)
	}
	if !c.ipam.holds(rrIP) {
		t.Fatal("the RR ServiceIP was released while the service still has an instance")
	}

	if err := c.Undeploy(scalingJob, 0); err != nil {
		t.Fatal(err)
	}
	if c.ipam.holds(rrIP) {
		t.Error("the RR ServiceIP is still allocated after the service's last instance was removed")
	}
	if left := LoadCustody(); len(left) != 0 {
		t.Errorf("custody left behind: %v", left)
	}
	if res := c.Scale(scalingJob, 1); !strings.Contains(res.Error, "unknown service") {
		t.Errorf("scaling a deleted service: %+v; want an unknown-service error", res)
	}
}

// A container that exited or failed to start is unknown to the runtime while its record
// is still kept. Removing the service must clear that record instead of failing.
func TestUndeployRemovesAnInstanceTheRuntimeNoLongerRuns(t *testing.T) {
	c, nm, _ := newSingleNodeMesh(t)
	rrIP := c.DeploySLA([]byte(scalingSLA), false)[0].RRIP
	c.UndeployFn = func(string, int) error { return model.ErrInstanceNotRunning }

	if err := c.Undeploy(scalingJob, 0); err != nil {
		t.Fatalf("undeploy of an instance that is not running: %v", err)
	}
	if records, _ := store.Load(); len(records) != 0 {
		t.Errorf("deployment record left behind: %+v", records)
	}
	if left := nm.instances(scalingJob); len(left) != 0 {
		t.Errorf("registry still advertises %+v", left)
	}
	if c.ipam.holds(rrIP) {
		t.Error("the RR ServiceIP is still allocated")
	}

	c.UndeployFn = func(string, int) error { return errors.New("runtime is down") }
	c.DeploySLA([]byte(scalingSLA), false)
	if err := c.Undeploy(scalingJob, 0); err == nil {
		t.Error("a runtime failure was swallowed")
	}
}

// Through the root-compatible API, the deploy that follows a create is the instance the
// create already placed; each later deploy adds one. The counts match a root orchestrator.
func TestAPIDeployAfterCreateDoesNotAddAnInstance(t *testing.T) {
	c, nm, _ := newSingleNodeMesh(t)

	create := httptest.NewRecorder()
	c.apiDeployHandler(create, httptest.NewRequest(http.MethodPost, "/api/application", strings.NewReader(scalingSLA)))
	if create.Code != http.StatusOK {
		t.Fatalf("create: %d %s", create.Code, create.Body)
	}
	deploy := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := mux.SetURLVars(httptest.NewRequest(http.MethodPost, "/api/service/"+scalingJob+"/instance", nil),
			map[string]string{"id": scalingJob})
		c.apiInstanceDeployHandler(rec, req)
		return rec
	}

	if rec := deploy(); rec.Code != http.StatusOK || len(nm.instances(scalingJob)) != 1 {
		t.Fatalf("first deploy after create: %d, %d instance(s); want 1", rec.Code, len(nm.instances(scalingJob)))
	}
	if rec := deploy(); rec.Code != http.StatusOK || len(nm.instances(scalingJob)) != 2 {
		t.Fatalf("second deploy: %d, %d instance(s); want 2", rec.Code, len(nm.instances(scalingJob)))
	}
}

// A node hosting several instances of a job advertises them in one entry, each with its
// own generation and last reported status.
func TestAdvertiseJobCarriesStatusAndGenerationPerInstance(t *testing.T) {
	c, nm, _ := newSingleNodeMesh(t)
	c.DeploySLA([]byte(scalingSLA), false)
	c.Scale(scalingJob, 2)

	c.ReportStatus(model.Service{Sname: scalingJob, Instance: 1, Status: model.SERVICE_FAILED})

	status := map[int]string{}
	for _, inst := range nm.instances(scalingJob) {
		status[inst.InstanceNumber] = inst.Status
	}
	if status[0] != "RUNNING" || status[1] != "FAILED" {
		t.Errorf("statuses %v; want instance 0 RUNNING and instance 1 FAILED", status)
	}
}

const scopedSLA = `{"applications":[{"application_name":"scale","application_namespace":"test","microservices":[{
	"microservice_name":"web","microservice_namespace":"prod","virtualization":"container","code":"nginx",
	"visibility":{"inbound":{"scope":"shared","apps":["other.test"]},"outbound":{"scope":"service"}}}]}]}`

func TestVisibilityTravelsFromTheSLAToTheRegistry(t *testing.T) {
	c, nm, _ := newSingleNodeMesh(t)
	c.DeploySLA([]byte(scopedSLA), false)

	nm.mu.Lock()
	got := nm.entries["scale.test.web.prod"].Visibility
	nm.mu.Unlock()
	if got.Inbound.Scope != model.ScopeShared || len(got.Inbound.Apps) != 1 || got.Outbound.Scope != model.ScopeService {
		t.Errorf("advertised visibility = %+v", got)
	}
}

func TestExpandSLARejectsVisibilityThatCannotBeEnforced(t *testing.T) {
	for name, visibility := range map[string]string{
		"platform outbound":   `{"outbound":{"scope":"platform"}}`,
		"shared without apps": `{"inbound":{"scope":"shared"}}`,
		"app with a list":     `{"inbound":{"scope":"app","apps":["other.test"]}}`,
		"unknown scope":       `{"outbound":{"scope":"cluster"}}`,
	} {
		sla := `{"applications":[{"application_name":"a","application_namespace":"b","microservices":[{
			"microservice_name":"c","microservice_namespace":"d","visibility":` + visibility + `}]}]}`
		if _, err := ExpandSLA([]byte(sla)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func slaWith(visibility, addresses string) []byte {
	return []byte(`{"applications":[{"application_name":"scale","application_namespace":"test","microservices":[{
		"microservice_name":"web","microservice_namespace":"prod","virtualization":"container","code":"nginx",
		"visibility":` + visibility + `,"addresses":` + addresses + `}]}]}`)
}

// A service every app may reach is addressed in the global range, where no service of
// any app can hold the same address; every other service stays in the service range.
func TestPlatformWideServiceIsAddressedInTheGlobalRange(t *testing.T) {
	const platform, app = `{"inbound":{"scope":"platform"}}`, `{}`
	global := netip.MustParsePrefix(DefaultGlobalIPRange)
	service := netip.MustParsePrefix(ServiceIPRange)

	c, _, _ := newSingleNodeMesh(t)
	res := c.DeploySLA(slaWith(platform, `{}`), false)[0]
	if res.Status == "ERROR" || !global.Contains(netip.MustParseAddr(res.RRIP)) {
		t.Fatalf("platform-wide service got %+v; want an address in %s", res, global)
	}

	c, _, _ = newSingleNodeMesh(t)
	res = c.DeploySLA(slaWith(app, `{}`), false)[0]
	if res.Status == "ERROR" || !service.Contains(netip.MustParseAddr(res.RRIP)) {
		t.Fatalf("app-scoped service got %+v; want an address in %s", res, service)
	}

	for name, sla := range map[string][]byte{
		"platform-wide service asking for a service-range address": slaWith(platform, `{"rr_ip":"10.30.1.1"}`),
		"app-scoped service asking for a global-range address":     slaWith(app, `{"rr_ip":"10.20.1.1"}`),
		"address that is not one":                                  slaWith(app, `{"rr_ip":"ten"}`),
	} {
		c, _, deployed := newSingleNodeMesh(t)
		if res := c.DeploySLA(sla, false)[0]; res.Status != "ERROR" || len(*deployed) != 0 {
			t.Errorf("%s: %+v, %d deployed; want an error and nothing deployed", name, res, len(*deployed))
		}
	}

	c, _, _ = newSingleNodeMesh(t)
	if res := c.DeploySLA(slaWith(platform, `{"rr_ip":"10.21.7.7"}`), false)[0]; res.Status == "ERROR" || res.RRIP != "10.21.7.7" {
		t.Errorf("platform-wide service asking for a global-range address: %+v", res)
	}
}
