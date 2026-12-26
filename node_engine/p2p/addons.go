package p2p

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go_node_engine/logger"
	"go_node_engine/model"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/gorilla/mux"
)

// An addon is installed in a p2p network as an ordinary application: one service per
// service of its definition, scheduled, failed over and listed like any other. What
// makes it an addon travels with those services (AddonInfo), so every node can tell
// which addons are installed and where their UI is, with no marketplace and no addons
// manager in the network.
//
// The definition is the one the root's marketplace takes. Three things in it mean
// something else here, and are translated at install time:
//   - a service is a container of this network, named <addon>.addon.<service>.addon;
//   - a named volume becomes a hostpath CSI volume on the node that hosts the service;
//   - "root_<service>" (how the services of an addon find each other at a root
//     orchestrator, by container name) becomes the service's address.

// PlaneP2P is what an addon's containers find in the PlaneEnv variable. At a root or
// cluster orchestrator the addons monitor sets "root" or "cluster" there.
const (
	PlaneP2P = "p2p"
	PlaneEnv = "ORCHESTRATION_PLANE"
	// SocketEnv names the socket an addon operates Oakestra through.
	SocketEnv = "OAKESTRA_API_SOCKET"
	// AddonNameEnv tells an addon's containers the addon's name.
	AddonNameEnv = "OAKESTRA_ADDON"
)

const (
	addonNamespace = "addon"
	// HostpathCSIDriver backs an addon's named volumes.
	HostpathCSIDriver = "csi.oakestra.io/hostpath"
	// addonVolumeRoot is where an addon's named volumes live on the hosting
	// node. It names the subtree the hostpath driver exports by default; a
	// driver exporting another one places them below that instead.
	addonVolumeRoot = "/mnt/oakestra/hostpath/addons"
	// addonCreatorPrefix starts the created_by of what an addon deployed itself.
	addonCreatorPrefix = "addon:"
	defaultAddonUIPort = 80
)

// AddonDefinition is an addon as the marketplace describes it. Fields a p2p network has
// no use for (networks, labels) are accepted and ignored.
type AddonDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Services    []AddonService `json:"services"`
	Scope       []string       `json:"scope"`
	UI          *AddonUI       `json:"ui,omitempty"`
}

type AddonService struct {
	ServiceName string            `json:"service_name"`
	Image       string            `json:"image"`
	Command     string            `json:"command"`
	Ports       map[string]string `json:"ports"`
	Environment map[string]string `json:"environment"`
	Volumes     []string          `json:"volumes"`
	Constraints []SLAConstraint   `json:"constraints"`
}

// AddonUI says which service serves the addon's dashboard UI.
type AddonUI struct {
	Service string `json:"service"`
	SDK     string `json:"sdk"`
}

// AddonInfo marks a service as part of an addon. It is the same on every service of
// the addon except for Service.
type AddonInfo struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Service     string   `json:"service"` // service_name in the definition
	Scope       []string `json:"scope,omitempty"`
	UI          *AddonUI `json:"ui,omitempty"`
	// Version is what the dashboard is told the UI's version is.
	Version string `json:"version,omitempty"`
}

var (
	addonNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	// addonVolumePattern is what a named volume of an addon may be called.
	addonVolumePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	notAlnum           = regexp.MustCompile(`[^a-zA-Z0-9]`)

	// ErrAddonExists and ErrAddonUnknown are returned by InstallAddon and RemoveAddon.
	ErrAddonExists  = errors.New("addon already installed")
	ErrAddonUnknown = errors.New("addon not installed")

	// errAddonNoSuchJob says the addon named a service or application the network
	// does not have. Removing what is already gone is the addon repeating itself,
	// not reaching beyond what it owns, so it is answered like the handlers answer
	// it, with 404, and an addon can take its own removal as done.
	errAddonNoSuchJob = errors.New("not found")
	// errAddonAskAgain says nobody reported the service, but a member was silent
	// while that was established. The addon is told to ask again rather than left
	// to conclude that what it deployed is gone.
	errAddonAskAgain = errors.New("the network could not be asked in full; try again")
)

// validPort reports whether s is a port number.
func validPort(s string) bool {
	port, err := strconv.Atoi(s)
	return err == nil && port >= 1 && port <= 65535 && strconv.Itoa(port) == s
}

// alnum reduces a name to what a job name segment may contain.
func alnum(name string) string { return notAlnum.ReplaceAllString(name, "") }

// addonAppID is the application an addon's services belong to.
func addonAppID(name string) string { return alnum(name) + "." + addonNamespace }

// validate reports why a definition cannot be installed in a p2p network.
func (d AddonDefinition) validate() error {
	if !addonNamePattern.MatchString(d.Name) {
		return fmt.Errorf("addon name %q must be lowercase letters, digits and '-'", d.Name)
	}
	if !slices.Contains(d.Scope, PlaneP2P) {
		scope := "root, cluster"
		if len(d.Scope) > 0 {
			scope = strings.Join(d.Scope, ", ")
		}
		return fmt.Errorf("addon %s cannot be installed in a p2p network: its scope is %s", d.Name, scope)
	}
	if len(d.Services) == 0 {
		return fmt.Errorf("addon %s has no services", d.Name)
	}
	seen := map[string]string{}
	for _, s := range d.Services {
		short := alnum(s.ServiceName)
		if short == "" || s.Image == "" {
			return fmt.Errorf("addon %s: every service needs a service_name and an image", d.Name)
		}
		if other, taken := seen[short]; taken {
			return fmt.Errorf("addon %s: services %s and %s cannot be told apart once reduced to letters and digits", d.Name, other, s.ServiceName)
		}
		seen[short] = s.ServiceName
		for _, v := range s.Volumes {
			// The name becomes a directory under the addon's own one on the host; a
			// path, or anything that could lead out of that directory, is refused.
			if source, _, _ := strings.Cut(v, ":"); !addonVolumePattern.MatchString(source) {
				return fmt.Errorf("addon %s: service %s mounts %q; a p2p network only gives addons named volumes, "+
					"whose names are lowercase letters, digits, '_' and '-'", d.Name, s.ServiceName, source)
			}
		}
		for container, host := range s.Ports {
			port, proto, hasProto := strings.Cut(container, "/")
			if !validPort(port) || !validPort(host) || (hasProto && proto != "tcp" && proto != "udp") {
				return fmt.Errorf("addon %s: service %s publishes %q on %q; ports are numbers from 1 to 65535, "+
					"optionally followed by /tcp or /udp for the container's", d.Name, s.ServiceName, container, host)
			}
		}
	}
	if d.UI != nil && !slices.ContainsFunc(d.Services, func(s AddonService) bool { return s.ServiceName == d.UI.Service }) {
		return fmt.Errorf("addon %s: ui.service %q is not one of its services", d.Name, d.UI.Service)
	}
	return nil
}

// uiVersion is the version reported for an addon's UI: the tag of the UI image, unless
// it says nothing.
func (d AddonDefinition) uiVersion() string {
	if d.UI == nil {
		return ""
	}
	for _, s := range d.Services {
		if s.ServiceName != d.UI.Service {
			continue
		}
		image := s.Image
		if at := strings.LastIndex(image, "@"); at >= 0 {
			image = image[:at]
		}
		if colon := strings.LastIndex(image, ":"); colon > strings.LastIndex(image, "/") {
			if tag := image[colon+1:]; tag != "" && tag != "latest" {
				return strings.TrimPrefix(tag, "v")
			}
		}
	}
	return "0.1.0"
}

// microservice translates one service of the definition into an SLA microservice.
func (d AddonDefinition) microservice(s AddonService) map[string]any {
	env := make([]string, 0, len(s.Environment)+3)
	for key, value := range s.Environment {
		// what the node sets is not the definition's to choose
		if key != PlaneEnv && key != SocketEnv && key != AddonNameEnv {
			env = append(env, key+"="+value)
		}
	}
	sort.Strings(env)
	env = append(env,
		PlaneEnv+"="+PlaneP2P,
		SocketEnv+"="+model.AddonSocketMount+"/"+model.AddonSocketName,
		AddonNameEnv+"="+d.Name,
	)

	// {"8080/tcp": "8095"} publishes container port 8080 on host port 8095.
	ports := make([]string, 0, len(s.Ports))
	for container, host := range s.Ports {
		port, proto, _ := strings.Cut(container, "/")
		mapping := host + ":" + port
		if proto != "" {
			mapping += "/" + proto
		}
		ports = append(ports, mapping)
	}
	sort.Strings(ports)

	volumes := make([]map[string]any, 0, len(s.Volumes))
	for _, v := range s.Volumes {
		name, mountPath, _ := strings.Cut(v, ":")
		mountPath, _, _ = strings.Cut(mountPath, ":") // drop a mode such as :ro
		volumes = append(volumes, map[string]any{
			"volume_id":  alnum(d.Name) + "-" + name,
			"csi_driver": HostpathCSIDriver,
			"mount_path": mountPath,
			"config":     map[string]string{"host_path": filepath.Join(addonVolumeRoot, alnum(d.Name), name)},
		})
	}

	ms := map[string]any{
		"microservice_name":      alnum(s.ServiceName),
		"microservice_namespace": addonNamespace,
		"virtualization":         "container",
		"code":                   s.Image,
		"environment":            env,
		// An addon serves the network rather than one application, and the services
		// that will call it are not known when it is installed, so every app may
		// reach it. Inbound only: an addon reaches no further than its own services
		// unless its definition is given an outbound rule of its own.
		"visibility": model.Visibility{
			Inbound: model.VisibilityRule{Scope: model.ScopePlatform},
		},
	}
	if cmd := strings.Fields(s.Command); len(cmd) > 0 {
		ms["cmd"] = cmd
	}
	if len(ports) > 0 {
		ms["port"] = strings.Join(ports, ";")
	}
	if len(volumes) > 0 {
		ms["volumes"] = volumes
	}
	if len(s.Constraints) > 0 {
		ms["constraints"] = s.Constraints
	}
	return ms
}

// services expands the definition into the services to deploy.
func (d AddonDefinition) services() ([]DeployableService, error) {
	microservices := make([]map[string]any, 0, len(d.Services))
	for _, s := range d.Services {
		microservices = append(microservices, d.microservice(s))
	}
	sla, err := json.Marshal(map[string]any{
		"sla_version": "v2.0",
		"applications": []map[string]any{{
			"application_name":      alnum(d.Name),
			"application_namespace": addonNamespace,
			"application_desc":      d.Description,
			"microservices":         microservices,
		}},
	})
	if err != nil {
		return nil, err
	}
	jobs, err := ExpandSLA(sla)
	if err != nil {
		return nil, err
	}
	version := d.uiVersion()
	for i := range jobs {
		jobs[i].Addon = &AddonInfo{
			Name: d.Name, Description: d.Description, Service: d.Services[i].ServiceName,
			Scope: d.Scope, UI: d.UI, Version: version,
		}
		jobs[i].Service.Addon = d.Name
	}
	return jobs, nil
}

// replaceHosts rewrites the names the services of an addon call each other by into
// their addresses. At a root orchestrator a service is reached by its container name,
// "root_<service>" (or "cluster_<service>"); a bare "<service>" is only taken for a
// host where it stands as one, right after "://" or "@".
func replaceHosts(value string, addresses map[string]string) string {
	names := make([]string, 0, len(addresses))
	for name := range addresses {
		names = append(names, name)
	}
	// longest first, so "ooa_ui" is not cut short by "ooa"
	sort.Slice(names, func(a, b int) bool { return len(names[a]) > len(names[b]) })
	isEnd := func(rest string) bool { return rest == "" || strings.ContainsRune(":/,; ?", rune(rest[0])) }
	var out strings.Builder
	for i := 0; i < len(value); {
		replaced := false
		atStart := i == 0 || strings.ContainsRune("/@=,; ", rune(value[i-1]))
		atHost := strings.HasSuffix(value[:i], "://") || (i > 0 && value[i-1] == '@')
		for _, name := range names {
			for _, prefix := range []string{"root_", "cluster_", "p2p_", ""} {
				full := prefix + name
				if !strings.HasPrefix(value[i:], full) || !isEnd(value[i+len(full):]) {
					continue
				}
				if (prefix != "" && atStart) || (prefix == "" && atHost) {
					out.WriteString(addresses[name])
					i += len(full)
					replaced = true
				}
				break
			}
			if replaced {
				break
			}
		}
		if !replaced {
			out.WriteByte(value[i])
			i++
		}
	}
	return out.String()
}

// connectAddonServices tells the services of an addon each other's addresses, once
// those are known; see replaceHosts.
func connectAddonServices(jobs []*DeployableService) {
	addresses := map[string]string{}
	for _, job := range jobs {
		if job.Addon != nil && job.RRIP != "" {
			addresses[job.Addon.Service] = job.RRIP
		}
	}
	for _, job := range jobs {
		for i, entry := range job.Service.Env {
			key, value, _ := strings.Cut(entry, "=")
			job.Service.Env[i] = key + "=" + replaceHosts(value, addresses)
		}
		// what the service is later shown with is what it actually runs with
		var spec map[string]json.RawMessage
		if json.Unmarshal(job.Spec, &spec) == nil {
			spec["environment"], _ = json.Marshal(job.Service.Env)
			job.Spec, _ = json.Marshal(spec)
		}
	}
}

// InstallAddon deploys an addon's services as an application of the network.
func (c *Controller) InstallAddon(def AddonDefinition, createdBy string) ([]DeployResult, error) {
	if err := def.validate(); err != nil {
		return nil, err
	}
	if _, installed := c.addons()[def.Name]; installed {
		return nil, fmt.Errorf("%w: %s", ErrAddonExists, def.Name)
	}
	jobs, err := def.services()
	if err != nil {
		return nil, err
	}
	results := c.deployServices(jobs, false, createdBy, connectAddonServices)
	for _, res := range results {
		if res.Status == ResultError {
			// an addon with a service missing is of no use: take back what was placed
			_ = c.RemoveAddon(def.Name)
			return results, fmt.Errorf("addon %s: %s: %s", def.Name, res.JobName, res.Detail)
		}
	}
	logger.InfoLogger("p2p: addon %s installed by %s", def.Name, createdBy)
	return results, nil
}

// RemoveAddon removes every service of an addon. What the addon itself deployed is not
// touched: those are applications of their own.
func (c *Controller) RemoveAddon(name string) error {
	removed := 0
	prefix := addonAppID(name) + "."
	for job, d := range c.serviceDetails() {
		if d.Addon != nil && d.Addon.Name == name && strings.HasPrefix(job, prefix) {
			if err := c.removeService(job); err != nil {
				return err
			}
			removed++
		}
	}
	if removed == 0 {
		return fmt.Errorf("%w: %s", ErrAddonUnknown, name)
	}
	return nil
}

// ---------- what is installed ----------

// apiAddon is an installed addon, in the shape the root's addons manager lists them.
type apiAddon struct {
	ID          string            `json:"_id"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Status      string            `json:"status"` // installing | active | partially_active | failed
	Scope       []string          `json:"scope"`
	UI          *AddonUI          `json:"ui,omitempty"`
	Version     string            `json:"version,omitempty"`
	Application string            `json:"applicationID"`
	Services    []apiAddonService `json:"services"`
	CreatedBy   string            `json:"created_by"`
	CreatedAt   int64             `json:"created_at"`
}

type apiAddonService struct {
	ServiceName    string `json:"service_name"`
	MicroserviceID string `json:"microserviceID"`
	Status         string `json:"status"`
	StatusDetail   string `json:"status_detail"`
}

// addons lists the installed addons by name, from the services that carry their mark.
func (c *Controller) addons() map[string]*apiAddon {
	services := map[string]apiService{}
	for _, svc := range c.buildServices(false) {
		services[svc.MicroserviceID] = svc
	}
	out := map[string]*apiAddon{}
	for job, d := range c.serviceDetails() {
		if d.Addon == nil {
			continue
		}
		addon, known := out[d.Addon.Name]
		if !known {
			addon = &apiAddon{
				ID: d.Addon.Name, Name: d.Addon.Name, Description: d.Addon.Description, Scope: d.Addon.Scope,
				UI: d.Addon.UI, Version: d.Addon.Version, Application: addonAppID(d.Addon.Name),
				CreatedBy: d.CreatedBy, CreatedAt: d.CreatedAt,
			}
			out[d.Addon.Name] = addon
		}
		svc := services[job]
		addon.Services = append(addon.Services, apiAddonService{
			ServiceName: d.Addon.Service, MicroserviceID: job, Status: svc.Status, StatusDetail: svc.StatusDetail,
		})
	}
	for _, addon := range out {
		sort.Slice(addon.Services, func(a, b int) bool { return addon.Services[a].ServiceName < addon.Services[b].ServiceName })
		running, stopped := 0, 0
		for _, s := range addon.Services {
			switch s.Status {
			case StatusRunning:
				running++
			case StatusFailed, StatusDead:
				stopped++
			}
		}
		switch {
		case running == len(addon.Services):
			addon.Status = "active"
		case stopped == len(addon.Services):
			addon.Status = "failed"
		case stopped > 0:
			addon.Status = "partially_active"
		default:
			addon.Status = "installing"
		}
	}
	return out
}

func (c *Controller) apiAddonsHandler(w http.ResponseWriter, _ *http.Request) {
	installed := c.addons()
	out := make([]apiAddon, 0, len(installed))
	for _, addon := range installed {
		out = append(out, *addon)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	writeJSON(w, out)
}

func (c *Controller) apiAddonHandler(w http.ResponseWriter, r *http.Request) {
	if addon, installed := c.addons()[mux.Vars(r)["name"]]; installed {
		writeJSON(w, addon)
		return
	}
	http.Error(w, "addon not installed", http.StatusNotFound)
}

// mayAdminister says whether the caller may do what only an administrator of the network
// may, such as installing addons or inviting nodes: the CLI on a node, or a portal user
// with the Admin role. An addon may not. Inviting nodes also needs this node's own
// certificate from a caller without a portal, which the invites handler checks.
func mayAdminister(r *http.Request) bool {
	if _, isAddon := r.Context().Value(addonCallerKey{}).(string); isAddon {
		return false
	}
	user, relayed := r.Context().Value(portalUserKey{}).(PortalUser)
	return !relayed || slices.Contains(user.Roles, RoleAdmin)
}

// apiAddonInstallHandler (POST /api/v1/addons) installs the addon whose definition is
// the body.
func (c *Controller) apiAddonInstallHandler(w http.ResponseWriter, r *http.Request) {
	if !mayAdminister(r) {
		http.Error(w, "installing an addon needs the "+RoleAdmin+" role", http.StatusForbidden)
		return
	}
	var def AddonDefinition
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&def); err != nil {
		http.Error(w, "the body must be an addon definition: "+err.Error(), http.StatusBadRequest)
		return
	}
	createdBy, _ := callerOf(r)
	if _, err := c.InstallAddon(def, createdBy); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, ErrAddonExists) {
			status = http.StatusConflict
		}
		http.Error(w, err.Error(), status)
		return
	}
	c.details.invalidate()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(c.addons()[def.Name])
}

func (c *Controller) apiAddonRemoveHandler(w http.ResponseWriter, r *http.Request) {
	if !mayAdminister(r) {
		http.Error(w, "removing an addon needs the "+RoleAdmin+" role", http.StatusForbidden)
		return
	}
	if err := c.RemoveAddon(mux.Vars(r)["name"]); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ErrAddonUnknown) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	writeJSON(w, map[string]string{"message": "addon removed"})
}

// uiAddon is one entry of GET /api/v1/ui-addons, the list a dashboard loads addon UIs
// from. It is the shape the dashboard already reads from a root's addons manager.
type uiAddon struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	SDK     string `json:"sdk"`
}

func (c *Controller) apiUIAddonsHandler(w http.ResponseWriter, _ *http.Request) {
	out := []uiAddon{}
	for _, addon := range c.addons() {
		if addon.UI == nil {
			continue
		}
		// listed once its UI can be served
		for _, s := range addon.Services {
			if s.ServiceName == addon.UI.Service && s.Status == StatusRunning {
				out = append(out, uiAddon{Name: addon.Name, Version: addon.Version, SDK: addon.UI.SDK})
			}
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	writeJSON(w, out)
}

// ---------- the UI and backend of an addon, for a dashboard ----------

const (
	// headerForwarded marks a request another member passed on, so it is not passed
	// on again.
	headerForwarded = "X-Oakestra-Forwarded"
	headerUser      = "X-Oakestra-User"
	headerRoles     = "X-Oakestra-Roles"
)

// addonUIPort is the port an addon's UI container serves on. A variable for tests.
var addonUIPort = defaultAddonUIPort

// addonAssetsHandler (ANY /addon-assets/{name}/{path}) passes a request on to the
// container that serves the addon's UI, which also fronts the addon's backend under
// /api/. A dashboard uses the same path against a root orchestrator. The container is
// reached on the node that hosts it, at its own address on that node's bridge; a
// request arriving elsewhere is handed to that node first.
//
// The addon learns who is asking from X-Oakestra-User and X-Oakestra-Roles. They are
// set here, from the user token the node verified, and never taken from the caller.
func (c *Controller) addonAssetsHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	var uiJob string
	for job, d := range c.serviceDetails() {
		if d.Addon != nil && d.Addon.Name == vars["name"] && d.Addon.UI != nil && d.Addon.UI.Service == d.Addon.Service {
			uiJob = job
		}
	}
	if uiJob == "" {
		http.Error(w, "no addon with a UI is installed under this name", http.StatusNotFound)
		return
	}
	var local, remote string // namespace address here, or the hosting member's address
	members, _ := c.nm.Members()
	for _, e := range c.registrySnapshot() {
		if e.JobName != uiJob {
			continue
		}
		for _, inst := range e.Instances {
			if inst.Status != StatusRunning {
				continue
			}
			if e.NodeUUID == c.NodeUUID && inst.NamespaceIP != "" {
				local = inst.NamespaceIP
			}
			for _, m := range members {
				if m.UUID == e.NodeUUID && m.UUID != c.NodeUUID {
					remote = m.IP()
				}
			}
		}
	}

	forwarded := r.Header.Get(headerForwarded) != ""
	if !forwarded {
		// the identity headers are the node's word, not the caller's: both are
		// overwritten whatever the request came with
		if user, relayed := r.Context().Value(portalUserKey{}).(PortalUser); relayed {
			r.Header.Set(headerUser, user.Name)
			r.Header.Set(headerRoles, strings.Join(user.Roles, ","))
		} else {
			r.Header.Set(headerUser, CreatedByCLI)
			r.Header.Set(headerRoles, RoleAdmin)
		}
	}

	var target *url.URL
	transport := http.DefaultTransport
	switch {
	case local != "":
		target = &url.URL{Scheme: "http", Host: net.JoinHostPort(local, fmt.Sprint(addonUIPort)), Path: "/" + vars["path"]}
	case remote != "" && !forwarded:
		target = &url.URL{Scheme: c.scheme, Host: net.JoinHostPort(remote, fmt.Sprint(c.ControlPort)), Path: r.URL.Path}
		if c.peers.Transport != nil {
			transport = c.peers.Transport
		}
		r.Header.Set(headerForwarded, c.NodeUUID)
	default:
		http.Error(w, "the addon's UI is not running", http.StatusBadGateway)
		return
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(out *httputil.ProxyRequest) {
			out.Out.URL.Scheme, out.Out.URL.Host, out.Out.URL.Path = target.Scheme, target.Host, target.Path
			out.Out.URL.RawPath = ""
			out.Out.Host = target.Host
		},
		Transport:     transport,
		FlushInterval: -1, // server-sent events must not wait in a buffer
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			http.Error(w, "the addon's UI did not answer: "+err.Error(), http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}

// ---------- the socket an addon operates Oakestra through ----------

// addonCallerKey is the request context key of the addon a request on an addon socket
// comes from.
type addonCallerKey struct{}

type addonSockets struct {
	mu      sync.Mutex
	servers map[string]*http.Server
}

// ensureAddonSocket serves the addon's API socket on this node, if it does not yet.
// It must exist before a container of the addon starts, since its directory is mounted
// into the container.
func (c *Controller) ensureAddonSocket(addon string) error {
	c.sockets.mu.Lock()
	defer c.sockets.mu.Unlock()
	if _, serving := c.sockets.servers[addon]; serving {
		return nil
	}
	dir := model.AddonSocketHostDir(addon)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("addon %s: cannot create its socket directory: %w", addon, err)
	}
	path := filepath.Join(dir, model.AddonSocketName)
	_ = os.Remove(path) // left by an earlier run
	listener, err := net.Listen("unix", path)
	if err != nil {
		return fmt.Errorf("addon %s: cannot serve its socket: %w", addon, err)
	}
	// Who may connect is decided by who has the directory mounted, not by the user the
	// container's process runs as.
	if err := os.Chmod(path, 0o666); err != nil {
		_ = listener.Close()
		return err
	}
	server := &http.Server{Handler: c.addonAPI(addon)}
	if c.sockets.servers == nil {
		c.sockets.servers = map[string]*http.Server{}
	}
	c.sockets.servers[addon] = server
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.ErrorLogger("p2p: socket of addon %s stopped: %v", addon, err)
		}
	}()
	logger.InfoLogger("p2p: serving the API socket of addon %s at %s", addon, path)
	return nil
}

// closeAddonSocket stops serving an addon's socket once no container of the addon is
// left on this node.
func (c *Controller) closeAddonSocket(addon string) {
	c.sockets.mu.Lock()
	server := c.sockets.servers[addon]
	delete(c.sockets.servers, addon)
	c.sockets.mu.Unlock()
	if server != nil {
		_ = server.Close()
		_ = os.RemoveAll(model.AddonSocketHostDir(addon))
	}
}

// addonAPI is the API an addon reaches through its socket: the application API of the
// network, limited to what an addon may do (see authorizeAddon).
func (c *Controller) addonAPI(addon string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
			return
		}
		if err := c.authorizeAddon(addon, r.Method, r.URL.Path, body); err != nil {
			status := http.StatusForbidden
			switch {
			case errors.Is(err, errAddonNoSuchJob):
				status = http.StatusNotFound
			case errors.Is(err, errAddonAskAgain):
				status = http.StatusServiceUnavailable
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": err.Error()})
			return
		}
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		c.portalRouter().ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), addonCallerKey{}, addon)))
	})
}

// authorizeAddon decides whether an addon may make a request. An addon may look at the
// network and deploy services of its own. It may change or remove only what it
// deployed itself, it may not deploy anything that could reach out of its container,
// and it has no say over addons, nodes or the network.
func (c *Controller) authorizeAddon(addon, method, path string, body []byte) error {
	path = strings.TrimSuffix(path, "/")
	parts := strings.Split(strings.TrimPrefix(path, "/api/"), "/")
	if !strings.HasPrefix(path, "/api/") {
		return errors.New("an addon can only use paths under /api/")
	}
	if method == http.MethodGet {
		return nil
	}
	creator := addonCreatorPrefix + addon
	owns := func(job string) bool { return c.serviceDetails()[job].CreatedBy == creator }

	switch {
	case method == http.MethodPost && (path == "/api/application" || path == "/api/service"):
		jobs, err := ExpandSLA(body)
		if err != nil {
			return nil // the handler answers with what is wrong with the SLA
		}
		known := c.serviceDetails()
		for _, job := range jobs {
			if d, exists := known[job.JobName]; exists && d.CreatedBy != creator {
				return fmt.Errorf("service %s exists and was not deployed by this addon", job.JobName)
			}
			if job.Service.Privileged {
				return fmt.Errorf("service %s: an addon may not deploy a privileged service", job.JobName)
			}
			for _, v := range job.Service.Volumes {
				if v.CSIDriver == HostpathCSIDriver {
					return fmt.Errorf("service %s: an addon may not deploy a service that mounts host paths", job.JobName)
				}
			}
		}
		return nil
	case len(parts) >= 2 && parts[0] == "service" && (method == http.MethodDelete || method == http.MethodPost):
		// DELETE service/{id}, POST service/{id}/instance, DELETE service/{id}/instance/{n}
		if owns(parts[1]) {
			return nil
		}
		view, complete := c.serviceDetailsView(true)
		if _, exists := view[parts[1]]; exists {
			if view[parts[1]].CreatedBy == creator {
				return nil
			}
			return fmt.Errorf("service %s was not deployed by this addon", parts[1])
		}
		if !complete {
			return fmt.Errorf("%w: service %s", errAddonAskAgain, parts[1])
		}
		return fmt.Errorf("%w: service %s", errAddonNoSuchJob, parts[1])
	case len(parts) == 2 && parts[0] == "application" && method == http.MethodDelete:
		view, complete := c.serviceDetailsView(true)
		found := false
		for job, d := range view {
			if id, _, _ := appIDOf(job); id != parts[1] {
				continue
			}
			if d.CreatedBy != creator {
				return fmt.Errorf("application %s has services this addon did not deploy", parts[1])
			}
			found = true
		}
		if found {
			return nil
		}
		if !complete {
			return fmt.Errorf("%w: application %s", errAddonAskAgain, parts[1])
		}
		return fmt.Errorf("%w: application %s", errAddonNoSuchJob, parts[1])
	}
	return fmt.Errorf("an addon may not %s %s", method, path)
}
