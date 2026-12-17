package p2p

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"go_node_engine/config"
	"go_node_engine/model"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// testAddon is the definition of an addon with a backend, a UI in front of it and a
// named volume, the way a marketplace holds it, allowed in a p2p network.
const testAddon = `{
  "name": "openai-api",
  "description": "An OpenAI-compatible endpoint.",
  "scope": ["root", "p2p"],
  "services": [
    {"service_name": "ooa", "image": "ghcr.io/example/ooa:latest", "ports": {"8080/tcp": "8095"},
     "volumes": ["ooa_data:/data"],
     "environment": {"OOA_PUBLIC_URL": "http://203.0.113.10:8095", "OOA_APP_NS": "ooa", "ORCHESTRATION_PLANE": "moon"}},
    {"service_name": "ooa_ui", "image": "ghcr.io/example/ooa-ui:v1.4.0",
     "environment": {"API_UPSTREAM": "http://root_ooa:8081"}}
  ],
  "volumes": [{"name": "ooa_data"}],
  "ui": {"service": "ooa_ui", "sdk": "^0.1.0"}
}`

const (
	addonBackendJob = "openaiapi.addon.ooa.addon"
	addonUIJob      = "openaiapi.addon.ooaui.addon"
)

func parseAddon(t *testing.T, edit func(*AddonDefinition)) AddonDefinition {
	t.Helper()
	var def AddonDefinition
	if err := json.Unmarshal([]byte(testAddon), &def); err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(&def)
	}
	return def
}

// addonMesh is a single-node network whose addon sockets live in a temporary directory.
func addonMesh(t *testing.T) (*Controller, *registryNetManager, *[]model.Service) {
	t.Helper()
	c, nm, deployed := newSingleNodeMesh(t)
	withHostpathDriver(t)
	root := model.AddonSocketRoot
	// a short path: a socket's is limited to about a hundred characters
	dir, err := os.MkdirTemp("", "oak")
	if err != nil {
		t.Fatal(err)
	}
	model.AddonSocketRoot = dir
	t.Cleanup(func() {
		for _, addon := range []string{"openai-api"} {
			c.closeAddonSocket(addon)
		}
		model.AddonSocketRoot = root
		_ = os.RemoveAll(dir)
	})
	return c, nm, deployed
}

// withHostpathDriver gives the test node the CSI driver an addon's named volumes need.
func withHostpathDriver(t *testing.T) {
	t.Helper()
	node := model.GetNodeInfo()
	node.CSIDrivers = []config.CSIDriverType{{Name: HostpathCSIDriver, Endpoint: "unix:///nowhere"}}
	t.Cleanup(func() { node.CSIDrivers = nil })
}

// Without the driver its volumes need, an addon's service waits, and the addon is
// reported as still installing, with the reason on the service.
func TestAddonWaitsForANodeWithItsVolumeDriver(t *testing.T) {
	c, _, deployed := newSingleNodeMesh(t)
	root := model.AddonSocketRoot
	model.AddonSocketRoot, _ = os.MkdirTemp("", "oak")
	t.Cleanup(func() {
		c.closeAddonSocket("openai-api")
		_ = os.RemoveAll(model.AddonSocketRoot)
		model.AddonSocketRoot = root
	})
	if _, err := c.InstallAddon(parseAddon(t, nil), CreatedByCLI); err != nil {
		t.Fatal(err)
	}
	addon := c.addons()["openai-api"]
	if len(*deployed) != 1 || addon == nil || addon.Status != "installing" {
		t.Fatalf("deployed %d service(s), addon %+v", len(*deployed), addon)
	}
	if s := addon.Services[0]; s.ServiceName != "ooa" || s.Status != "PENDING" || !strings.Contains(s.StatusDetail, HostpathCSIDriver) {
		t.Errorf("the waiting service: %+v", s)
	}
}

func envOf(svc model.Service, key string) string {
	for _, entry := range svc.Env {
		if name, value, _ := strings.Cut(entry, "="); name == key {
			return value
		}
	}
	return ""
}

// An addon's definition becomes services of an application: named after the addon,
// told where they run and where their socket is, with ports and volumes translated.
func TestAddonDefinitionBecomesServices(t *testing.T) {
	jobs, err := parseAddon(t, nil).services()
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 || jobs[0].JobName != addonBackendJob || jobs[1].JobName != addonUIJob {
		t.Fatalf("jobs: %+v", jobs)
	}
	backend, ui := jobs[0], jobs[1]
	if backend.Service.Addon != "openai-api" || backend.Addon.Service != "ooa" || ui.Addon.Service != "ooa_ui" ||
		ui.Addon.UI == nil || ui.Addon.Version != "1.4.0" || !slices.Contains(ui.Addon.Scope, PlaneP2P) {
		t.Errorf("addon marks: %+v / %+v", backend.Addon, ui.Addon)
	}
	if envOf(backend.Service, PlaneEnv) != PlaneP2P || envOf(backend.Service, SocketEnv) != "/run/oakestra/api.sock" ||
		envOf(backend.Service, AddonNameEnv) != "openai-api" || envOf(backend.Service, "OOA_APP_NS") != "ooa" {
		t.Errorf("environment: %v", backend.Service.Env)
	}
	if backend.Service.Ports != "8095:8080/tcp" {
		t.Errorf("ports: %q", backend.Service.Ports)
	}
	for _, job := range jobs {
		// every app may call an addon; the addon itself stays within its own app
		if job.Service.Visibility.Inbound.Scope != model.ScopePlatform ||
			job.Service.Visibility.Outbound.Scope != "" {
			t.Errorf("%s visibility: %+v", job.JobName, job.Service.Visibility)
		}
	}
	if len(backend.Service.Volumes) != 1 || backend.Service.Volumes[0].CSIDriver != HostpathCSIDriver ||
		backend.Service.Volumes[0].MountPath != "/data" ||
		backend.Service.Volumes[0].Config["host_path"] != "/mnt/oakestra/hostpath/addons/openaiapi/ooa_data" {
		t.Errorf("volumes: %+v", backend.Service.Volumes)
	}
}

// A service of an addon is placed by the same constraints an SLA uses, so the one
// holding a named volume can be kept on the node that holds its data.
func TestAddonServiceIsPinnedByAConstraint(t *testing.T) {
	pin := func(constraint SLAConstraint) func(*AddonDefinition) {
		return func(d *AddonDefinition) { d.Services[0].Constraints = []SLAConstraint{constraint} }
	}

	jobs, err := parseAddon(t, pin(SLAConstraint{Type: ConstraintDirect, Node: "node-uuid-1"})).services()
	if err != nil {
		t.Fatal(err)
	}
	if jobs[0].Node != "node-uuid-1" {
		t.Errorf("%s: pinned to %q", jobs[0].JobName, jobs[0].Node)
	}
	if jobs[1].Node != "" {
		t.Errorf("%s: pinned to %q, want the service left where it may go", jobs[1].JobName, jobs[1].Node)
	}

	// the SLA's own rules hold, so a definition cannot name another cluster
	if _, err := parseAddon(t, pin(SLAConstraint{
		Type: ConstraintDirect, Cluster: "cluster-1", Node: "node-uuid-1",
	})).services(); err == nil {
		t.Error("a constraint naming another cluster was accepted")
	}
}

// What a p2p network cannot or must not run is refused with the reason.
func TestAddonDefinitionsThatAreRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*AddonDefinition)
		want string
	}{
		"not for p2p": {func(d *AddonDefinition) { d.Scope = []string{"root", "cluster"} }, "its scope is root, cluster"},
		"no scope":    {func(d *AddonDefinition) { d.Scope = nil }, "its scope is root, cluster"},
		"host path": {func(d *AddonDefinition) {
			d.Services[0].Volumes = []string{"/var/run/docker.sock:/var/run/docker.sock"}
		}, "named volumes"},
		"volume leaving the addon's directory": {func(d *AddonDefinition) {
			d.Services[0].Volumes = []string{"x/../../../../:/host"}
		}, "named volumes"},
		"host port with more in it": {func(d *AddonDefinition) {
			d.Services[0].Ports = map[string]string{"8080/tcp": "8095;9999"}
		}, "ports are numbers"},
		"unknown protocol": {func(d *AddonDefinition) {
			d.Services[0].Ports = map[string]string{"8080/icmp": "8095"}
		}, "ports are numbers"},
		"ui not a service": {func(d *AddonDefinition) { d.UI.Service = "nope" }, "not one of its services"},
		"bad name":         {func(d *AddonDefinition) { d.Name = "Open AI" }, "lowercase"},
		"same short name":  {func(d *AddonDefinition) { d.Services[1].ServiceName = "o_o_a" }, "cannot be told apart"},
		"no services":      {func(d *AddonDefinition) { d.Services = nil }, "no services"},
	} {
		if err := parseAddon(t, tc.edit).validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v; want an error with %q", name, err, tc.want)
		}
	}
	if err := parseAddon(t, nil).validate(); err != nil {
		t.Errorf("the unchanged definition: %v", err)
	}
}

func TestReplaceHosts(t *testing.T) {
	addresses := map[string]string{"ooa": "10.30.7.1", "ooa_ui": "10.30.7.2"}
	for value, want := range map[string]string{
		"http://root_ooa:8081":           "http://10.30.7.1:8081",
		"http://cluster_ooa_ui/":         "http://10.30.7.2/",
		"root_ooa":                       "10.30.7.1",
		"http://ooa:8081/v1":             "http://10.30.7.1:8081/v1",
		"postgres://user:pw@ooa:5432/db": "postgres://user:pw@10.30.7.1:5432/db",
		"a=root_ooa:1,b=root_ooa_ui:2":   "a=10.30.7.1:1,b=10.30.7.2:2",
		"ooa":                            "ooa",                            // a bare word is not taken for a host
		"http://system_manager:10000":    "http://system_manager:10000",    // not a service of the addon
		"http://root_ooa_other:1":        "http://root_ooa_other:1",        // another name
		"http://myroot_ooa:1":            "http://myroot_ooa:1",            // inside another name
		"http://203.0.113.10:8095/ooa/x": "http://203.0.113.10:8095/ooa/x", // a path, not a host
		"https://ooa.example.com":        "https://ooa.example.com",        // a longer host
	} {
		if got := replaceHosts(value, addresses); got != want {
			t.Errorf("replaceHosts(%q) = %q; want %q", value, got, want)
		}
	}
}

// Installing an addon deploys its services like any application, connected to each
// other, and the network then reports the addon and its UI. Removing it removes them.
func TestAddonIsInstalledListedAndRemoved(t *testing.T) {
	c, _, deployed := addonMesh(t)
	rec := httptest.NewRecorder()
	c.portalRouter().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/addons", strings.NewReader(testAddon)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("install: %d %s", rec.Code, rec.Body)
	}
	if len(*deployed) != 2 {
		t.Fatalf("deployed: %+v", *deployed)
	}
	backend, ui := (*deployed)[0], (*deployed)[1]
	if backend.Addon != "openai-api" || ui.Addon != "openai-api" {
		t.Errorf("the runtime must know the services belong to the addon: %q %q", backend.Addon, ui.Addon)
	}
	services := map[string]apiService{}
	for _, s := range c.buildServices(true) {
		services[s.MicroserviceID] = s
	}
	if want := "http://" + services[addonBackendJob].RRip + ":8081"; envOf(ui, "API_UPSTREAM") != want || services[addonBackendJob].RRip == "" {
		t.Errorf("API_UPSTREAM = %q; want %q", envOf(ui, "API_UPSTREAM"), want)
	}
	if !strings.Contains(string(services[addonUIJob].SLA), services[addonBackendJob].RRip) {
		t.Errorf("the service must be shown with the environment it runs with: %s", services[addonUIJob].SLA)
	}
	if _, err := os.Stat(filepath.Join(model.AddonSocketHostDir("openai-api"), model.AddonSocketName)); err != nil {
		t.Errorf("the addon's socket must exist before its containers start: %v", err)
	}

	var addons []apiAddon
	_ = json.Unmarshal(call(t, c, http.MethodGet, "/api/v1/addons").Body.Bytes(), &addons)
	if len(addons) != 1 || addons[0].Name != "openai-api" || addons[0].Status != "active" || len(addons[0].Services) != 2 ||
		addons[0].Application != "openaiapi.addon" || addons[0].CreatedBy != CreatedByCLI || addons[0].UI == nil {
		t.Errorf("addons: %+v", addons)
	}
	if got := strings.TrimSpace(call(t, c, http.MethodGet, "/api/v1/ui-addons").Body.String()); got != `[{"name":"openai-api","version":"1.4.0","sdk":"^0.1.0"}]` {
		t.Errorf("ui-addons: %s", got)
	}

	rec = httptest.NewRecorder()
	c.portalRouter().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/addons", strings.NewReader(testAddon)))
	if rec.Code != http.StatusConflict {
		t.Errorf("installing it twice: %d %s", rec.Code, rec.Body)
	}

	if rec := call(t, c, http.MethodDelete, "/api/v1/addons/openai-api"); rec.Code != http.StatusOK {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body)
	}
	if left := c.buildServices(true); len(left) != 0 {
		t.Errorf("services left: %+v", left)
	}
	if _, err := os.Stat(model.AddonSocketHostDir("openai-api")); !os.IsNotExist(err) {
		t.Errorf("the socket of a removed addon must be gone: %v", err)
	}
	if rec := call(t, c, http.MethodDelete, "/api/v1/addons/openai-api"); rec.Code != http.StatusNotFound {
		t.Errorf("removing it twice: %d", rec.Code)
	}
}

// Only an administrator installs addons through a portal.
func TestOnlyAnAdminInstallsAddonsThroughAPortal(t *testing.T) {
	c, _, portal := linkedSingleNodeMesh(t)
	withHostpathDriver(t)
	root := model.AddonSocketRoot
	model.AddonSocketRoot, _ = os.MkdirTemp("", "oak")
	t.Cleanup(func() {
		c.closeAddonSocket("openai-api")
		_ = os.RemoveAll(model.AddonSocketRoot)
		model.AddonSocketRoot = root
	})
	if got := relayed(t, c, portal, []string{RoleApplicationProvider}, "POST", "/api/v1/addons", testAddon); got.Status != http.StatusForbidden {
		t.Errorf("an application provider installing an addon: %d %s", got.Status, got.Body)
	}
	if got := relayed(t, c, portal, []string{RoleAdmin}, "POST", "/api/v1/addons", testAddon); got.Status != http.StatusCreated {
		t.Fatalf("an admin installing an addon: %d %s", got.Status, got.Body)
	}
	if got := c.addons()["openai-api"]; got == nil || got.CreatedBy != "alice" {
		t.Errorf("addon: %+v", got)
	}
}

// socketClient talks to the API the way an addon's container does.
func socketClient(addon string) *http.Client {
	path := filepath.Join(model.AddonSocketHostDir(addon), model.AddonSocketName)
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		},
	}}
}

func onSocket(t *testing.T, client *http.Client, method, path, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, "http://oakestra"+path, strings.NewReader(body))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(answer)
}

// Through its socket an addon sees the network and deploys services of its own, which
// it can then scale and remove. It cannot touch what others deployed, deploy something
// that reaches out of its container, or manage addons.
func TestAddonOperatesOakestraThroughItsSocket(t *testing.T) {
	c, _, _ := addonMesh(t)
	if _, err := c.InstallAddon(parseAddon(t, nil), CreatedByCLI); err != nil {
		t.Fatal(err)
	}
	c.DeploySLA([]byte(scalingSLA), false) // somebody else's service
	client := socketClient("openai-api")
	engine := func(extra string) string {
		return `{"sla_version":"v2.0","applications":[{"application_name":"openaiapi","application_namespace":"ooa",
			"microservices":[{"microservice_name":"engine","microservice_namespace":"ooa","virtualization":"container",
			"code":"docker.io/vllm/vllm-openai:v0.29.0","memory":10` + extra + `}]}]}`
	}
	const engineJob = "openaiapi.ooa.engine.ooa"

	if status, body := onSocket(t, client, "GET", "/api/services", ""); status != 200 || !strings.Contains(body, scalingJob) {
		t.Errorf("list services: %d %s", status, body)
	}
	if status, body := onSocket(t, client, "GET", "/api/clusters", ""); status != 200 || !strings.Contains(body, `"nodes"`) {
		t.Errorf("list nodes: %d %s", status, body)
	}
	if status, body := onSocket(t, client, "POST", "/api/application", engine("")); status != 200 {
		t.Fatalf("deploy: %d %s", status, body)
	}
	if d := c.serviceDetails()[engineJob]; d.CreatedBy != "addon:openai-api" {
		t.Errorf("created_by = %q", d.CreatedBy)
	}
	if status, body := onSocket(t, client, "POST", "/api/service/"+engineJob+"/instance", ""); status != 200 {
		t.Errorf("deploy an instance of its own service: %d %s", status, body)
	}

	for name, tc := range map[string]struct{ method, path, body string }{
		"remove another's service":      {"DELETE", "/api/service/" + scalingJob, ""},
		"remove another's instance":     {"DELETE", "/api/service/" + scalingJob + "/instance/0", ""},
		"scale another's service":       {"POST", "/api/service/" + scalingJob + "/instance", ""},
		"remove another's application":  {"DELETE", "/api/application/app.ns", ""},
		"remove its own addon services": {"DELETE", "/api/application/openaiapi.addon", ""},
		"replace another's service":     {"POST", "/api/service", scalingSLA},
		"privileged service":            {"POST", "/api/application", engine(`,"privileged":true`)},
		"host path volume": {"POST", "/api/application", engine(`,"volumes":[{"volume_id":"/etc","csi_driver":"` +
			HostpathCSIDriver + `","mount_path":"/host"}]`)},
		"install an addon":   {"POST", "/api/v1/addons", testAddon},
		"remove an addon":    {"DELETE", "/api/v1/addons/openai-api", ""},
		"the control API":    {"POST", "/ctrl/revoke", "{}"},
		"another addon's UI": {"GET", "/addon-assets/openai-api/x", ""},
	} {
		if status, body := onSocket(t, client, tc.method, tc.path, tc.body); status != http.StatusForbidden {
			t.Errorf("%s: %d %s; want 403", name, status, body)
		}
	}
	if left := c.instancesOf(scalingJob); len(left) != 1 {
		t.Errorf("the other service was touched: instances %v", left)
	}

	if status, body := onSocket(t, client, "DELETE", "/api/service/"+engineJob, ""); status != 200 {
		t.Errorf("remove its own service: %d %s", status, body)
	}
	if left := c.instancesOf(engineJob); len(left) != 0 {
		t.Errorf("instances left: %v", left)
	}
}

// An addon that removes what is already gone is told it is not there, not that it does
// not own it: the second removal is the addon repeating itself, and a refusal it can
// never satisfy would leave it undeploying for good.
func TestAddonRemovingWhatIsGoneIsNotRefused(t *testing.T) {
	c, _, _ := addonMesh(t)
	if _, err := c.InstallAddon(parseAddon(t, nil), CreatedByCLI); err != nil {
		t.Fatal(err)
	}
	client := socketClient("openai-api")
	const engineJob = "openaiapi.ooa.engine.ooa"
	sla := `{"sla_version":"v2.0","applications":[{"application_name":"openaiapi","application_namespace":"ooa",
		"microservices":[{"microservice_name":"engine","microservice_namespace":"ooa","virtualization":"container",
		"code":"docker.io/vllm/vllm-openai:v0.29.0","memory":10}]}]}`
	if status, body := onSocket(t, client, "POST", "/api/application", sla); status != 200 {
		t.Fatalf("deploy: %d %s", status, body)
	}
	if status, body := onSocket(t, client, "DELETE", "/api/service/"+engineJob, ""); status != 200 {
		t.Fatalf("remove its own service: %d %s", status, body)
	}

	for name, path := range map[string]string{
		"the same service again":     "/api/service/" + engineJob,
		"a service never deployed":   "/api/service/openaiapi.ooa.ghost.ooa",
		"the emptied application":    "/api/application/openaiapi.ooa",
		"an application never there": "/api/application/ghost.ns",
	} {
		if status, body := onSocket(t, client, "DELETE", path, ""); status != http.StatusNotFound {
			t.Errorf("%s: %d %s; want 404", name, status, body)
		}
	}
}

// While a member cannot be asked, a service nobody reported may still be running
// there, so the addon is told to ask again instead of that its service is gone.
func TestAddonIsToldToAskAgainWhileAMemberIsSilent(t *testing.T) {
	c, nm, _ := addonMesh(t)
	if _, err := c.InstallAddon(parseAddon(t, nil), CreatedByCLI); err != nil {
		t.Fatal(err)
	}
	mute := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "busy", http.StatusInternalServerError)
	}))
	t.Cleanup(mute.Close)
	muteURL, _ := url.Parse(mute.URL)
	c.ControlPort, _ = strconv.Atoi(muteURL.Port())
	nm.mu.Lock()
	nm.others = []MemberInfo{{UUID: "other", Addr: "127.0.0.1:7946"}}
	nm.mu.Unlock()
	c.details.invalidate()

	client := socketClient("openai-api")
	status, body := onSocket(t, client, "DELETE", "/api/service/openaiapi.ooa.engine.ooa", "")
	if status != http.StatusServiceUnavailable {
		t.Errorf("remove while a member is silent: %d %s; want 503", status, body)
	}
}

// uiBackend stands for an addon's UI container.
func uiBackend(t *testing.T) (port int, seen func() http.Header) {
	t.Helper()
	var mu sync.Mutex
	var last http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		last = r.Header.Clone()
		mu.Unlock()
		switch r.URL.Path {
		case "/mf-manifest.json":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Set-Cookie", "session=1")
			_, _ = io.WriteString(w, `{"name":"openai-api"}`)
		case "/assets/big.js":
			w.Header().Set("Content-Type", "text/javascript")
			_, _ = w.Write([]byte(strings.Repeat("x", 3*portalChunk+17)))
		case "/api/chat":
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			for _, word := range []string{"one", "two", string(body)} {
				_, _ = fmt.Fprintf(w, "data: %s?%s\n\n", word, r.URL.RawQuery)
				w.(http.Flusher).Flush()
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	port, _ = strconv.Atoi(u.Port())
	return port, func() http.Header { mu.Lock(); defer mu.Unlock(); return last }
}

// streamed relays one addon request and returns the messages the portal would get.
func streamed(t *testing.T, c *Controller, portal *fakePortal, roles []string, req portalMessage) (frames []portalMessage, body string) {
	t.Helper()
	req.Type, req.ID, req.Token = "request", "7", portal.token(t, roles, nil)
	c.streamPortal(context.Background(), newTokenVerifier(portalState()), req, func(m portalMessage) error {
		frames = append(frames, m)
		return nil
	})
	var raw []byte
	for i, f := range frames {
		chunk, err := base64.StdEncoding.DecodeString(f.BodyB64)
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		raw = append(raw, chunk...)
		if f.ID != "7" || f.More != (i < len(frames)-1) || (i == 0) != (f.Type == "response") || (i > 0 && f.Type != "response_part") {
			t.Fatalf("frame %d of %d is out of line: type %s, more %v", i, len(frames), f.Type, f.More)
		}
	}
	if len(raw) == 0 && len(frames) > 0 {
		raw = frames[0].Body
	}
	return frames, string(raw)
}

// A dashboard reaches an addon's UI and backend through the relay: files of any size
// and kind, and streamed answers as they are produced. The addon is told who the user
// is by the node, and by nobody else.
func TestAddonUIIsServedThroughTheRelay(t *testing.T) {
	c, nm, portal := linkedSingleNodeMesh(t)
	withHostpathDriver(t)
	root := model.AddonSocketRoot
	model.AddonSocketRoot, _ = os.MkdirTemp("", "oak")
	port, seen := uiBackend(t)
	uiPort := addonUIPort
	addonUIPort = port
	t.Cleanup(func() {
		c.closeAddonSocket("openai-api")
		_ = os.RemoveAll(model.AddonSocketRoot)
		model.AddonSocketRoot, addonUIPort = root, uiPort
	})
	if _, err := c.InstallAddon(parseAddon(t, nil), CreatedByCLI); err != nil {
		t.Fatal(err)
	}
	// the NetManager fills in where on the node's bridge the container is
	nm.mu.Lock()
	entry := nm.entries[addonUIJob]
	entry.Instances[0].NamespaceIP = "127.0.0.1"
	nm.entries[addonUIJob] = entry
	nm.mu.Unlock()
	reader := []string{RoleInfrastructureProvider}

	frames, body := streamed(t, c, portal, reader, portalMessage{Method: "GET", Path: "/addon-assets/openai-api/mf-manifest.json",
		Headers: map[string]string{"accept": "application/json", "X-Oakestra-User": "mallory", "X-Oakestra-Roles": "Admin", "Cookie": "a=b"}})
	if len(frames) == 0 || frames[0].Status != 200 || body != `{"name":"openai-api"}` ||
		frames[0].Headers["Content-Type"] != "application/json" || frames[0].Headers["Cache-Control"] != "no-cache" {
		t.Errorf("manifest: %+v %q", frames, body)
	}
	if _, leaked := frames[0].Headers["Set-Cookie"]; leaked {
		t.Error("only the listed response headers may pass")
	}
	if h := seen(); h.Get("X-Oakestra-User") != "alice" || h.Get("X-Oakestra-Roles") != RoleInfrastructureProvider ||
		h.Get("Accept") != "application/json" || h.Get("Cookie") != "" {
		t.Errorf("headers the addon saw: %v", h)
	}

	frames, body = streamed(t, c, portal, reader, portalMessage{Method: "GET", Path: "/addon-assets/openai-api/assets/big.js"})
	if len(frames) < 4 || len(body) != 3*portalChunk+17 || frames[0].Headers["Content-Type"] != "text/javascript" {
		t.Errorf("a large file: %d frames, %d bytes", len(frames), len(body))
	}
	for i, f := range frames {
		if len(f.BodyB64) > portalMaxMessage/2 {
			t.Errorf("frame %d is %d bytes, too close to the message limit", i, len(f.BodyB64))
		}
	}

	// a user who may only read the network may still use an addon: POST, streamed
	frames, body = streamed(t, c, portal, reader, portalMessage{Method: "POST", Path: "/addon-assets/openai-api/api/chat", Query: "stream=1",
		BodyB64: base64.StdEncoding.EncodeToString([]byte("three"))})
	if len(frames) < 3 || body != "data: one?stream=1\n\ndata: two?stream=1\n\ndata: three?stream=1\n\n" ||
		frames[0].Headers["Content-Type"] != "text/event-stream" {
		t.Errorf("a streamed answer must arrive in pieces: %d frames, %q", len(frames), body)
	}

	for name, tc := range map[string]struct {
		req  portalMessage
		want int
	}{
		"a file the addon lacks": {portalMessage{Method: "GET", Path: "/addon-assets/openai-api/nope.js"}, 404},
		"an addon without a UI":  {portalMessage{Method: "GET", Path: "/addon-assets/other/x.js"}, 404},
		"a body that is not b64": {portalMessage{Method: "POST", Path: "/addon-assets/openai-api/api/chat", BodyB64: "%%"}, 400},
	} {
		if frames, body := streamed(t, c, portal, reader, tc.req); len(frames) == 0 || frames[0].Status != tc.want {
			t.Errorf("%s: %+v %q; want %d", name, frames, body, tc.want)
		}
	}
	var refused []portalMessage
	c.streamPortal(context.Background(), newTokenVerifier(portalState()), portalMessage{ID: "8", Method: "GET",
		Path: "/addon-assets/openai-api/mf-manifest.json", Token: "not a token"}, func(m portalMessage) error {
		refused = append(refused, m)
		return nil
	})
	if len(refused) != 1 || refused[0].Status != http.StatusUnauthorized {
		t.Errorf("without a valid user token: %+v", refused)
	}
}

// A request for an addon's UI that reaches a node not hosting it is handed to the node
// that does, with who is asking.
func TestAddonUIRequestIsHandedToTheHostingNode(t *testing.T) {
	c, nm, _ := addonMesh(t)
	var got *http.Request
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ctrl/details" {
			writeJSON(w, []serviceDetail{{JobName: addonUIJob, CreatedBy: "ada",
				Addon: &AddonInfo{Name: "openai-api", Service: "ooa_ui", UI: &AddonUI{Service: "ooa_ui", SDK: "^0.1.0"}}}})
			return
		}
		got = r.Clone(context.Background())
		_, _ = io.WriteString(w, "from the host")
	}))
	t.Cleanup(peer.Close)
	peerURL, _ := url.Parse(peer.URL)
	c.ControlPort, _ = strconv.Atoi(peerURL.Port())
	nm.mu.Lock()
	nm.others = []MemberInfo{{UUID: "other", Addr: "127.0.0.1:7946"}}
	nm.foreign = []RegistryEntry{{JobName: addonUIJob, NodeUUID: "other", Instances: []InstanceEntry{{Status: "RUNNING", NamespaceIP: "10.18.0.9"}}}}
	nm.mu.Unlock()

	rec := call(t, c, http.MethodGet, "/addon-assets/openai-api/assets/a.js")
	if rec.Code != 200 || rec.Body.String() != "from the host" || got == nil {
		t.Fatalf("answer: %d %s", rec.Code, rec.Body)
	}
	if got.URL.Path != "/addon-assets/openai-api/assets/a.js" || got.Header.Get(headerForwarded) != "self" || got.Header.Get(headerUser) != CreatedByCLI {
		t.Errorf("what the host was asked: %s %v", got.URL.Path, got.Header)
	}

	// what the caller claims about itself does not reach the addon
	spoofed := httptest.NewRequest(http.MethodGet, "/addon-assets/openai-api/assets/a.js", nil)
	spoofed.Header.Set(headerUser, "mallory")
	spoofed.Header.Set(headerRoles, "Admin,Everything")
	c.portalRouter().ServeHTTP(httptest.NewRecorder(), spoofed)
	if got.Header.Get(headerUser) != CreatedByCLI || got.Header.Get(headerRoles) != RoleAdmin {
		t.Errorf("identity passed on: %q %q", got.Header.Get(headerUser), got.Header.Get(headerRoles))
	}

	// a request that was already handed on is not handed on again
	req := httptest.NewRequest(http.MethodGet, "/addon-assets/openai-api/assets/a.js", nil)
	req.Header.Set(headerForwarded, "another")
	loop := httptest.NewRecorder()
	c.portalRouter().ServeHTTP(loop, req)
	if loop.Code != http.StatusBadGateway {
		t.Errorf("a forwarded request for a UI that is not here: %d", loop.Code)
	}
}
