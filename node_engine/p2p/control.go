package p2p

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"go_node_engine/config"
	"go_node_engine/internal/store"
	"go_node_engine/logger"
	"go_node_engine/model"
	"go_node_engine/util/taskid"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
)

// DefaultControlPort is the node control API port: deploy/bid/assign between
// members, plus status/logs observability. Identical on every node.
const DefaultControlPort = 50105

// Controller is the p2p brain of the NodeEngine: coordinator (placement), host
// (assign handling), custodian (failover + pending retry), and observability endpoint.
type Controller struct {
	NodeUUID    string
	Conf        config.ConfFile
	ControlPort int
	// DeployFn/UndeployFn wrap the runtime manager (wired by the daemon).
	DeployFn   func(model.Service) error
	UndeployFn func(sname string, instance int) error

	nm     *NMClient
	ipam   *IPAM
	peers  *http.Client
	scheme string // "https" (roster-pinned mTLS) or "http" (pre-genesis fallback)
	roster *rosterVerifier

	// maintenance suppression: nodeUUID -> unix deadline. While a node is in
	// its maintenance window, its death does NOT trigger failover — it reclaims on return.
	maintMu     sync.Mutex
	maintenance map[string]int64

	// runInline makes launch create the instance before it returns. Tests only.
	runInline bool

	// assignMu makes accepting an instance one step: checking that there is room for it
	// and that it is not hosted here yet, and recording it, which is what the next
	// check sees.
	assignMu sync.Mutex
	// deploying holds the jobs a deployment received by this node is creating, so a
	// second request for the same job does not create it a second time. Guarded by
	// stateMu.
	deploying map[string]bool

	// stateMu guards statuses and createdAwaitingDeploy.
	stateMu sync.Mutex
	// statuses holds the last reported status of each locally hosted instance, so an
	// advertisement can carry every instance of a job this node hosts.
	statuses map[instanceKey]instanceStatus
	// createdAwaitingDeploy marks services just created through the root-compatible
	// API, whose first instance is already running; see apiInstanceDeployHandler.
	createdAwaitingDeploy map[string]bool
	// announcedBlocks is the block claim last gossiped, to gossip it again only when
	// it changes.
	announcedBlocks string
	// portal is this node's part in the network's link to a portal; see portal.go.
	portal portalRuntime
	// details caches the network-wide service details; see details.go.
	details detailsCache
	// sockets are the API sockets of the addons this node hosts; see addons.go.
	sockets addonSockets

	// known are the members seen so far, also those that are not here now
	known knownMembers
}

// instanceStatus is the status of a hosted instance and the runtime's explanation of it.
type instanceStatus struct {
	status, detail string
}

// maxStatusDetail bounds the explanation of a status, since it is gossiped. It is far
// above the length of a runtime error, which is meant to arrive whole.
const maxStatusDetail = 4096

// instanceKey identifies one instance of a job.
type instanceKey struct {
	job      string
	instance int
}

// NewController wires the p2p controller. deploy/undeploy wrap the runtime manager.
func NewController(conf config.ConfFile, deploy func(model.Service) error, undeploy func(string, int) error) (*Controller, error) {
	ipam, err := NewIPAM(conf.NodeUUID, conf.P2P.ServiceIPBlock, GlobalIPRange())
	if err != nil {
		return nil, err
	}
	nm := NewNMClient()
	peers, scheme := NewMemberHTTPClient(conf.NodeUUID, nm, 15*time.Second)
	return &Controller{
		NodeUUID:    conf.NodeUUID,
		Conf:        conf,
		ControlPort: DefaultControlPort,
		DeployFn:    deploy,
		UndeployFn:  undeploy,
		nm:          nm,
		ipam:        ipam,
		peers:       peers,
		scheme:      scheme,
		roster:      newRosterVerifier(nm),
		maintenance: map[string]int64{},
		statuses:    map[instanceKey]instanceStatus{},

		createdAwaitingDeploy: map[string]bool{},
	}, nil
}

// AnnounceRoster gossips this node's cert fingerprint as a __roster__ registry entry so
// every member can verify our mTLS identity. Retries until the NetManager's
// p2p layer is up.
func (c *Controller) AnnounceRoster() {
	_, fp, err := EnsureIdentity(c.NodeUUID)
	if err != nil {
		logger.ErrorLogger("p2p: cannot announce roster identity: %v", err)
		return
	}
	entry := RegistryEntry{JobName: RosterJobName, NodeUUID: c.NodeUUID, Meta: fp}
	for attempt := 0; attempt < 30; attempt++ {
		if err := c.nm.Advertise(entry); err == nil {
			logger.InfoLogger("p2p: roster identity announced (%s)", fp[:23])
			return
		}
		time.Sleep(2 * time.Second)
	}
	logger.ErrorLogger("p2p: roster announcement failed — peers may reject our mTLS connections")
}

// Serve starts the control API (blocking). Run in a goroutine from the daemon.
func (c *Controller) Serve() error {
	router := mux.NewRouter().StrictSlash(true)
	router.HandleFunc("/ctrl/deploy", c.deployHandler).Methods("POST")
	router.HandleFunc("/ctrl/bid", c.bidHandler).Methods("POST")
	router.HandleFunc("/ctrl/assign", c.assignHandler).Methods("POST")
	router.HandleFunc("/ctrl/custody", c.custodyHandler).Methods("POST")
	router.HandleFunc("/ctrl/custody/{job}", c.custodyGetHandler).Methods("GET")
	router.HandleFunc("/ctrl/details", c.detailsHandler).Methods("GET")
	router.HandleFunc("/ctrl/custody/{job}/{instance}", c.custodyDeleteHandler).Methods("DELETE")
	router.HandleFunc("/ctrl/scale", c.scaleHandler).Methods("POST")
	router.HandleFunc("/ctrl/nodeleave", c.nodeLeaveHandler).Methods("POST")
	router.HandleFunc("/ctrl/nodejoin", c.nodeJoinHandler).Methods("POST")
	router.HandleFunc("/ctrl/maintenance", c.maintenanceHandler).Methods("POST")
	router.HandleFunc("/ctrl/maintenance-mark", c.maintenanceMarkHandler).Methods("POST")
	router.HandleFunc("/ctrl/revoke", c.revokeHandler).Methods("POST")
	router.HandleFunc("/ctrl/rotate", c.rotateHandler).Methods("POST")
	router.HandleFunc("/ctrl/forget", c.forgetHandler).Methods("POST")
	router.HandleFunc("/ctrl/leave", c.leaveHandler).Methods("POST")
	router.HandleFunc("/ctrl/services", c.servicesHandler).Methods("GET")
	router.HandleFunc("/ctrl/services/{job}/{instance}", c.hostUndeployHandler).Methods("DELETE")
	router.HandleFunc("/ctrl/logs", c.logsHandler).Methods("GET")
	router.HandleFunc("/ctrl/capacity", c.capacityHandler).Methods("GET")
	router.HandleFunc("/ctrl/portal", c.portalLinkHandler).Methods("POST")
	router.HandleFunc("/ctrl/portal", c.portalUnlinkHandler).Methods("DELETE")
	router.HandleFunc("/ctrl/portal", c.portalStatusHandler).Methods("GET")
	router.HandleFunc("/ctrl/portal/config", c.portalConfigHandler).Methods("GET")
	c.apiRoutes(router)

	go c.pendingRetryLoop()
	go c.duplicateLoop()
	go c.seedRefreshLoop()
	go c.portalLoop(context.Background())

	// Roster-pinned mutual TLS: serve with our self-signed
	// cert and require every client to present a rostered cert. Plain HTTP only as a
	// pre-genesis fallback (creds always exist after daemon startup in p2p mode).
	if _, ok := LoadCreds(); ok {
		tlsCfg, err := c.roster.serverTLSConfig(c.NodeUUID)
		if err != nil {
			return err
		}
		server := &http.Server{
			Addr:      fmt.Sprintf(":%d", c.ControlPort),
			Handler:   router,
			TLSConfig: tlsCfg,
		}
		logger.InfoLogger("p2p: control API listening on :%d (mTLS, roster-pinned) 🔒", c.ControlPort)
		return server.ListenAndServeTLS("", "")
	}
	logger.InfoLogger("p2p: control API listening on :%d (PLAIN — no p2p creds found)", c.ControlPort)
	return http.ListenAndServe(fmt.Sprintf(":%d", c.ControlPort), router)
}

// apiRoutes registers the root-API-compatible subset, so `oak app`/`oak service` and a
// dashboard written for a root orchestrator work against a p2p worker. Shapes match
// the root system manager; see the compat section below. The same routes answer the
// requests a portal relays (see portal.go).
func (c *Controller) apiRoutes(router *mux.Router) {
	router.HandleFunc("/api/application", c.apiDeployHandler).Methods("POST", "PUT")
	router.HandleFunc("/api/application/", c.apiDeployHandler).Methods("POST", "PUT")
	router.HandleFunc("/api/application/{appID}", c.apiGetApplicationHandler).Methods("GET")
	router.HandleFunc("/api/application/{appID}", c.apiDeleteApplicationHandler).Methods("DELETE")
	router.HandleFunc("/api/applications", c.apiListApplicationsHandler).Methods("GET")
	router.HandleFunc("/api/applications/", c.apiListApplicationsHandler).Methods("GET")
	router.HandleFunc("/api/services", c.apiListServicesHandler).Methods("GET")
	router.HandleFunc("/api/services/", c.apiListServicesHandler).Methods("GET")
	router.HandleFunc("/api/services/{appID}", c.apiListServicesHandler).Methods("GET")
	// Adding services to an application is the same operation as creating it: the
	// body is an SLA either way.
	router.HandleFunc("/api/service", c.apiDeployHandler).Methods("POST")
	router.HandleFunc("/api/service/", c.apiDeployHandler).Methods("POST")
	router.HandleFunc("/api/service/{id}", c.apiGetServiceHandler).Methods("GET")
	router.HandleFunc("/api/service/{id}", c.apiDeleteServiceHandler).Methods("DELETE")
	router.HandleFunc("/api/service/{id}/instance", c.apiInstanceDeployHandler).Methods("POST")
	router.HandleFunc("/api/service/{id}/instance/{n}", c.apiInstanceUndeployHandler).Methods("DELETE")
	router.HandleFunc("/api/service/{id}/instance/{n}/logs", c.apiInstanceLogsHandler).Methods("GET")
	router.HandleFunc("/api/clusters", c.apiClustersHandler).Methods("GET")
	router.HandleFunc("/api/clusters/", c.apiClustersHandler).Methods("GET")
	// the one cluster a p2p network is, is always active
	router.HandleFunc("/api/clusters/active", c.apiClustersHandler).Methods("GET")
	// addons, under the paths of the root's addons manager
	router.HandleFunc("/api/v1/addons", c.apiAddonsHandler).Methods("GET")
	router.HandleFunc("/api/v1/addons", c.apiAddonInstallHandler).Methods("POST")
	router.HandleFunc("/api/v1/addons/{name}", c.apiAddonHandler).Methods("GET")
	router.HandleFunc("/api/v1/addons/{name}", c.apiAddonRemoveHandler).Methods("DELETE")
	router.HandleFunc("/api/v1/ui-addons", c.apiUIAddonsHandler).Methods("GET")
	router.HandleFunc("/addon-assets/{name}/{path:.*}", c.addonAssetsHandler)
}

// ---------- deploy (coordinator role) ----------

type DeployRequest struct {
	SLA   json.RawMessage `json:"sla"`
	Local bool            `json:"local"`
}

type DeployResult struct {
	JobName string `json:"job_name"`
	// Instance is the instance number that was placed (0 for a new service).
	Instance int    `json:"instance"`
	Host     string `json:"host,omitempty"`
	RRIP     string `json:"rr_ip,omitempty"`
	Status   string `json:"status"` // one of the Result constants
	Detail   string `json:"detail,omitempty"`
}

func (c *Controller) deployHandler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req DeployRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	results := c.DeploySLA(req.SLA, req.Local)
	writeJSON(w, results)
}

// DeploySLA deploys an SLA on behalf of the node's own CLI; see DeploySLAAs.
func (c *Controller) DeploySLA(sla []byte, localOnly bool) []DeployResult {
	return c.DeploySLAAs(sla, localOnly, CreatedByCLI)
}

// DeploySLAAs expands the SLA and schedules the first instance of every service,
// recording who asked for it. The service's RR ServiceIP is fixed here, for as long as
// the service exists: every later instance, and every failover, keeps it.
func (c *Controller) DeploySLAAs(sla []byte, localOnly bool, createdBy string) []DeployResult {
	services, err := ExpandSLA(sla)
	if err != nil {
		return []DeployResult{{Status: ResultError, Detail: err.Error()}}
	}
	return c.deployServices(services, localOnly, createdBy, nil)
}

// deployServices gives every service its address and then places them. addressed, if
// set, is called in between with the services that got one, and may still change them:
// an addon's services are told each other's addresses this way.
func (c *Controller) deployServices(services []DeployableService, localOnly bool, createdBy string, addressed func([]*DeployableService)) []DeployResult {
	defer c.details.invalidate()
	results := make([]DeployResult, len(services))
	entries, _ := c.nm.Services()
	view := c.addressView(entries, services)
	if a, b, address, clash := view.linkClash(c.addressView(entries, nil)); clash {
		detail := fmt.Sprintf("this deployment would let %s and %s see each other, and both are reached at %s; "+
			"redeploy one of them first so it gets another address", a, b, address)
		for i, job := range services {
			results[i] = DeployResult{JobName: job.JobName, Status: ResultError, Detail: detail}
		}
		return results
	}
	now := time.Now().Unix()
	allocated := make([]string, len(services))
	ready := make([]*DeployableService, 0, len(services))
	for i := range services {
		job := &services[i]
		// Creating a service that exists leaves it alone. A client whose request was
		// cut off asks again, and must not get a second copy or a refusal for it. The
		// same goes for one that is being created by a request still under way.
		c.stateMu.Lock()
		underWay := c.deploying[job.JobName]
		if !underWay {
			if c.deploying == nil {
				c.deploying = map[string]bool{}
			}
			c.deploying[job.JobName] = true
			defer func(name string) {
				c.stateMu.Lock()
				delete(c.deploying, name)
				c.stateMu.Unlock()
			}(job.JobName)
		}
		c.stateMu.Unlock()
		if underWay {
			results[i] = DeployResult{JobName: job.JobName, Status: ResultExists,
				Detail: "the service is being created by another request and was left as it is"}
			continue
		}
		if len(c.instancesOf(job.JobName)) > 0 {
			results[i] = DeployResult{JobName: job.JobName, RRIP: c.serviceDetails()[job.JobName].RRIP,
				Status: ResultExists, Detail: "the service exists already and was left as it is; remove it first to change it"}
			continue
		}
		job.CreatedAt, job.CreatedBy = now, createdBy
		app := appOf(job.JobName)
		// RR ServiceIP: honour the SLA's rr_ip, else allocate from our block. A
		// service every app may reach takes its address from the global range.
		platformWide := job.Service.Visibility.Inbound.Scope == model.ScopePlatform
		var err error
		switch {
		case job.RRIP != "":
			err = c.ipam.CheckServiceAddress(job.RRIP, platformWide)
			if holder, inUse := view.holderOf(*job, platformWide); err == nil && inUse {
				err = fmt.Errorf("rr_ip %s is already the address of %s, which %s could not be told apart from", job.RRIP, holder, job.JobName)
			}
			if err == nil {
				allocated[i] = job.RRIP
				if platformWide {
					c.ipam.ReserveGlobal(job.RRIP)
				} else {
					c.ipam.ReserveService(app, job.RRIP)
				}
			}
		case platformWide:
			allocated[i], err = c.ipam.AllocGlobal(view.globalTaken())
		default:
			// unique among the services this app's group can see, not network-wide
			allocated[i], err = c.ipam.AllocService(app, view.groups.members(app), view.serviceTaken(app))
		}
		if err != nil {
			results[i] = DeployResult{JobName: job.JobName, Status: ResultError, Detail: err.Error()}
			continue
		}
		if allocated[i] != "" {
			job.RRIP = allocated[i]
		}
		view.seeService(*job)
		ready = append(ready, job)
	}
	if addressed != nil {
		addressed(ready)
	}
	for i, job := range services {
		if results[i].Status == ResultError || results[i].Status == ResultExists {
			continue
		}
		results[i] = c.place(job, localOnly)
		if results[i].Status == ResultError && allocated[i] != "" {
			c.ipam.Free(appOf(job.JobName), allocated[i]) // the service was never created
		}
	}
	return results
}

// place schedules one instance of a job and records the outcome with its custodians:
// hosted, or parked as PENDING when no node can take it right now.
func (c *Controller) place(job DeployableService, localOnly bool) DeployResult {
	res := DeployResult{JobName: job.JobName, Instance: job.Service.Instance, RRIP: job.RRIP}
	host, err := c.ScheduleJob(job, localOnly, 0)
	switch {
	case err == nil:
		c.replicateCustody(CustodyRecord{Job: job, HostUUID: host, Generation: 0})
		res.Host, res.Status = host, ResultScheduled
	case errors.Is(err, ErrUnschedulable):
		// Park as PENDING on the HRW custodians instead of dropping.
		c.parkPending(job, 0, err.Error())
		res.Status, res.Detail = ResultPending, err.Error()+" — parked, retried when capacity appears"
	default:
		res.Status, res.Detail, res.RRIP = ResultError, err.Error(), ""
	}
	return res
}

// ---------- scaling ----------
//
// A service runs as numbered instances behind one RR ServiceIP. Each instance is placed
// on its own, so replicas spread over the nodes that have room, and each has its own
// custody record, so they fail over independently.

type ScaleRequest struct {
	JobName  string `json:"job_name"`
	Replicas int    `json:"replicas"`
}

type ScaleResult struct {
	JobName  string         `json:"job_name"`
	Replicas int            `json:"replicas"` // instances after scaling
	Added    []DeployResult `json:"added,omitempty"`
	Removed  []int          `json:"removed,omitempty"`
	Error    string         `json:"error,omitempty"`
}

func (c *Controller) scaleHandler(w http.ResponseWriter, r *http.Request) {
	var req ScaleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.JobName == "" || req.Replicas < 0 {
		http.Error(w, "expected {job_name, replicas >= 0}", http.StatusBadRequest)
		return
	}
	// A scale that could not be completed still reports what it did, in res.Error.
	writeJSON(w, c.Scale(req.JobName, req.Replicas))
}

// Scale brings a service to the requested number of instances: it places new ones, or
// removes the highest-numbered ones. Scaling to zero deletes the service.
func (c *Controller) Scale(jobName string, replicas int) ScaleResult {
	defer c.details.invalidate()
	res := ScaleResult{JobName: jobName}
	current := c.instancesOf(jobName)
	if len(current) == 0 {
		res.Error = "unknown service " + jobName + ": deploy it first"
		return res
	}
	for n := len(current); n < replicas; n++ {
		added := c.ScaleUp(jobName)
		res.Added = append(res.Added, added)
		if added.Status == ResultError {
			res.Error = added.Detail
			break
		}
	}
	for n := len(current); n > replicas; n-- {
		instance := current[n-1]
		if err := c.Undeploy(jobName, instance); err != nil {
			res.Error = err.Error()
			break
		}
		res.Removed = append(res.Removed, instance)
	}
	res.Replicas = len(current) + len(res.Added) - len(res.Removed)
	return res
}

// ScaleUp places one more instance of an existing service, with the next free instance
// number and the service's own RR ServiceIP. Two nodes scaling the same service at the
// same moment can pick the same number; the duplicate check then keeps one of the two.
func (c *Controller) ScaleUp(jobName string) DeployResult {
	job, ok := c.findSpec(jobName)
	if !ok {
		return DeployResult{JobName: jobName, Status: ResultError, Detail: "unknown service " + jobName + ": deploy it first"}
	}
	job.Service.Instance = 0
	if instances := c.instancesOf(jobName); len(instances) > 0 {
		job.Service.Instance = instances[len(instances)-1] + 1
	}
	return c.place(job, false)
}

// instancesOf returns, in ascending order, the instance numbers of a service known to
// this node: those advertised in the registry by any node, plus those it holds custody
// for (which covers instances parked as PENDING).
func (c *Controller) instancesOf(jobName string) []int {
	seen := map[int]bool{}
	if entries, err := c.nm.Services(); err == nil {
		for _, e := range entries {
			if e.JobName != jobName {
				continue
			}
			for _, inst := range e.Instances {
				seen[inst.InstanceNumber] = true
			}
		}
	}
	for _, rec := range LoadCustody() {
		if rec.Job.JobName == jobName {
			seen[rec.Job.Service.Instance] = true
		}
	}
	instances := make([]int, 0, len(seen))
	for n := range seen {
		instances = append(instances, n)
	}
	sort.Ints(instances)
	return instances
}

// localSpec returns a custody record this node holds for the job, if any. Every record
// of a job carries the same service definition.
func localSpec(jobName string) (CustodyRecord, bool) {
	for _, rec := range LoadCustody() {
		if rec.Job.JobName == jobName {
			return rec, true
		}
	}
	return CustodyRecord{}, false
}

// findSpec returns the definition of a service: from this node's own custody records,
// or else from a node that hosts one of its instances (a host is always a custodian of
// what it runs).
func (c *Controller) findSpec(jobName string) (DeployableService, bool) {
	if rec, ok := localSpec(jobName); ok {
		return rec.Job, true
	}
	entries, err := c.nm.Services()
	if err != nil {
		return DeployableService{}, false
	}
	members, _ := c.nm.Members()
	for _, e := range entries {
		if e.JobName != jobName || len(e.Instances) == 0 {
			continue
		}
		for _, m := range members {
			if m.UUID != e.NodeUUID || m.UUID == c.NodeUUID {
				continue
			}
			resp, err := c.peers.Get(fmt.Sprintf("%s://%s:%d/ctrl/custody/%s", c.scheme, m.IP(), c.ControlPort, jobName))
			if err != nil {
				continue
			}
			var rec CustodyRecord
			err = json.NewDecoder(resp.Body).Decode(&rec)
			_ = resp.Body.Close()
			if err == nil && resp.StatusCode == http.StatusOK && rec.Job.JobName == jobName {
				return rec.Job, true
			}
		}
	}
	return DeployableService{}, false
}

// ---------- bid + assign (host role) ----------

func (c *Controller) bidHandler(w http.ResponseWriter, r *http.Request) {
	var req BidRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !validJobName(req.JobName) {
		http.Error(w, "invalid job name", http.StatusBadRequest)
		return
	}
	writeJSON(w, c.evaluateBid(req))
}

func (c *Controller) assignHandler(w http.ResponseWriter, r *http.Request) {
	var req AssignRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := checkJob(req.Job); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, c.handleAssign(req))
}

// handleAssign runs on the winning host: TOCTOU re-check, instance-IP allocation from
// OUR block, persist, advertise, self-custody. The instance is then created in the
// background: pulling an image or publishing a volume can take many minutes, far longer
// than whoever asked should wait for an answer. Until it runs it is listed as CREATING.
func (c *Controller) handleAssign(req AssignRequest) AssignResponse {
	rec, err := c.reserveInstance(req)
	if err != nil {
		return AssignResponse{Ok: false, Reason: err.Error()}
	}
	c.launch(rec)
	return AssignResponse{Ok: true}
}

// reserveInstance checks that this node can take an instance and records it as being
// created, in one step: two assignments arriving together are not both promised the
// same room, nor is one instance accepted twice.
func (c *Controller) reserveInstance(req AssignRequest) (store.Record, error) {
	job := req.Job
	c.assignMu.Lock()
	defer c.assignMu.Unlock()

	// TOCTOU re-check: capacity may be gone since we bid.
	check := c.evaluateBid(newBidRequest(job))
	if !check.Ok {
		return store.Record{}, errors.New("resources no longer available")
	}
	if c.hostsInstance(job.JobName, job.Service.Instance) {
		return store.Record{}, errors.New("this node hosts the instance already")
	}

	instanceIP, err := c.ipam.AllocGlobal(c.globalTakenNow())
	if err != nil {
		return store.Record{}, err
	}

	if job.Service.Addon != "" {
		if err := c.ensureAddonSocket(job.Service.Addon); err != nil {
			c.ipam.Free(appOf(job.JobName), instanceIP)
			return store.Record{}, err
		}
	}

	// Persisted before it is started, so a node that restarts meanwhile picks it up.
	rec := store.Record{
		JobName:      job.JobName,
		Service:      job.Service,
		RRip:         job.RRIP,
		InstanceIP:   instanceIP,
		Generation:   req.Generation,
		DesiredState: store.DesiredRunning,
		CreatedAt:    job.CreatedAt,
		RREpoch:      job.RREpoch,
	}
	if err := store.Upsert(rec); err != nil {
		c.ipam.Free(appOf(job.JobName), instanceIP)
		return store.Record{}, err
	}
	// From here on the instance counts against what this node can still take.
	c.setStatus(rec.JobName, rec.Service.Instance, StatusCreating, creatingDetail)
	// The host is always one of its own custodians.
	_ = SaveCustody(CustodyRecord{Job: job, HostUUID: c.NodeUUID, Generation: req.Generation})

	logger.InfoLogger("p2p: accepted %s.%d (gen %d, instance IP %s)", job.JobName, job.Service.Instance, req.Generation, instanceIP)
	return rec, nil
}

// hostsInstance reports whether this node has a deployment record of the instance.
func (c *Controller) hostsInstance(job string, instance int) bool {
	records, _ := store.Load()
	return slices.ContainsFunc(records, func(r store.Record) bool {
		return r.JobName == job && r.Service.Instance == instance
	})
}

// launch advertises a locally hosted instance as CREATING and starts it in the
// background. The NetManager fills the namespace IP into the advertisement.
func (c *Controller) launch(rec store.Record) {
	c.setStatus(rec.JobName, rec.Service.Instance, StatusCreating, creatingDetail)
	c.advertiseJob(rec.JobName)
	if c.runInline {
		c.create(rec)
		return
	}
	go c.create(rec)
}

// create deploys the instance of a record and advertises how that went: RUNNING, or
// FAILED with the runtime's reason. A failed instance stays listed on this node, like
// one whose container exited, so whoever deployed it can read why.
func (c *Controller) create(rec store.Record) {
	job, instance := rec.JobName, rec.Service.Instance
	err := c.DeployFn(rec.Service)

	if !c.hostsInstance(job, instance) {
		// Undeployed while it was being created. The runtime had nothing to stop then,
		// so what was started since has to be stopped now. The runtime is found through
		// the record, hence it is put back for the moment.
		if err == nil {
			_ = store.Upsert(rec)
			_ = c.UndeployFn(rec.Service.Sname, instance)
			_ = store.Remove(rec.Service.Sname, instance)
			_ = c.nm.Withdraw(job, instance)
			c.stateMu.Lock()
			delete(c.statuses, instanceKey{job, instance})
			c.stateMu.Unlock()
		}
		return
	}

	if err != nil {
		logger.ErrorLogger("p2p: could not start %s.%d: %v", job, instance, err)
		c.setStatus(job, instance, StatusFailed, err.Error())
	} else {
		// unless the container exited already and the runtime said so
		c.stateMu.Lock()
		if c.statuses[instanceKey{job, instance}].status == StatusCreating {
			c.statuses[instanceKey{job, instance}] = instanceStatus{StatusRunning, ""}
		}
		c.stateMu.Unlock()
		logger.InfoLogger("p2p: deployed %s.%d (gen %d)", job, instance, rec.Generation)
	}
	c.advertiseJob(job)
}

// setStatus records the status of a locally hosted instance for the next advertisement.
func (c *Controller) setStatus(job string, instance int, status, detail string) {
	if len(detail) > maxStatusDetail {
		detail = strings.ToValidUTF8(detail[:maxStatusDetail], "") + "…"
	}
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.statuses == nil {
		c.statuses = map[instanceKey]instanceStatus{}
	}
	c.statuses[instanceKey{job, instance}] = instanceStatus{status, detail}
}

// advertiseJob publishes every instance of a job this node hosts as its registry entry
// for that job. The entry is rebuilt from the deployment store each time, because the
// registry keeps one entry per (job, node): publishing a single instance would drop the
// node's other instances of the same job.
func (c *Controller) advertiseJob(jobName string) {
	records, _ := store.Load()
	entry := RegistryEntry{JobName: jobName, NodeUUID: c.NodeUUID}
	c.stateMu.Lock()
	for _, rec := range records {
		if rec.JobName != jobName {
			continue
		}
		reported := c.statuses[instanceKey{jobName, rec.Service.Instance}]
		if reported.status == "" {
			reported.status = StatusRunning
		}
		entry.Instances = append(entry.Instances, InstanceEntry{
			InstanceNumber: rec.Service.Instance,
			Status:         reported.status,
			StatusDetail:   reported.detail,
			Generation:     rec.Generation,
			HostIP:         model.GetNodeInfo().Ip,
			HostPort:       50103,
			ServiceIP: []ServiceIPEntry{
				{Type: "RR", Address: rec.RRip},
				{Type: "InstanceNumber", Address: rec.InstanceIP},
			},
		})
		entry.Generation = max(entry.Generation, rec.Generation)
		entry.Visibility = rec.Service.Visibility
		entry.CreatedAt, entry.RREpoch = rec.CreatedAt, rec.RREpoch
	}
	c.stateMu.Unlock()
	if len(entry.Instances) == 0 {
		return
	}
	if err := c.nm.Advertise(entry); err != nil {
		logger.ErrorLogger("p2p: advertise %s failed: %v", jobName, err)
	}
}

// ReportStatus propagates coarse app-status transitions into the registry. An instance
// that is no longer running carries what the runtime says about it (its error, or how
// the container exited), the same text a worker reports to its cluster orchestrator.
// Wired as the runtime status callback in p2p mode.
func (c *Controller) ReportStatus(svc model.Service) {
	status := map[string]string{
		model.SERVICE_CREATED:   StatusRunning,
		model.SERVICE_DEAD:      StatusDead,
		model.SERVICE_FAILED:    StatusFailed,
		model.SERVICE_COMPLETED: StatusCompleted,
	}[svc.Status]
	if status == "" {
		return
	}
	records, _ := store.Load()
	for _, rec := range records {
		if rec.Service.Sname == svc.Sname && rec.Service.Instance == svc.Instance {
			// while it runs, the runtime's text is only startup progress
			detail := svc.StatusDetail
			if status == StatusRunning {
				detail = ""
			}
			if status == StatusCompleted {
				// kept, so that a restart of this node does not run the job again
				if err := store.MarkCompleted(rec.Service.Sname, rec.Service.Instance, detail); err != nil {
					logger.ErrorLogger("p2p: could not record that %s.%d finished: %v", rec.JobName, rec.Service.Instance, err)
				}
			}
			c.setStatus(rec.JobName, rec.Service.Instance, status, detail)
			c.advertiseJob(rec.JobName)
			return
		}
	}
}

// ---------- custody + failover + pending ----------

func (c *Controller) custodyHandler(w http.ResponseWriter, r *http.Request) {
	var rec CustodyRecord
	if err := json.NewDecoder(r.Body).Decode(&rec); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := checkJob(rec.Job); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	_ = SaveCustody(rec)
	w.WriteHeader(http.StatusOK)
}

// custodyDeleteHandler drops the custody record of one instance. When the caller removed
// the service's last instance it also passes the service's RR ServiceIP in free_rr, so
// the node that allocated the address returns it to its block.
func (c *Controller) custodyDeleteHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	instance, _ := strconv.Atoi(vars["instance"])
	DeleteCustody(vars["job"], instance)
	c.known.dropInstance(vars["job"], instance)
	if rrIP := r.URL.Query().Get("free_rr"); rrIP != "" {
		c.ipam.Free(appOf(vars["job"]), rrIP)
	}
	w.WriteHeader(http.StatusOK)
}

// custodyGetHandler returns a custody record this node holds for the job, which carries
// the service's definition. A coordinator scaling a service it has no copy of asks a
// node that hosts it.
func (c *Controller) custodyGetHandler(w http.ResponseWriter, r *http.Request) {
	if rec, ok := localSpec(mux.Vars(r)["job"]); ok {
		writeJSON(w, rec)
		return
	}
	http.Error(w, "no custody record for this job", http.StatusNotFound)
}

// replicateCustody copies the SLA to the job's custodian set: host + k−1 HRW backups.
// Directed unicast — never a broadcast.
func (c *Controller) replicateCustody(rec CustodyRecord) {
	members, err := c.nm.Members()
	if err != nil {
		return
	}
	uuids := make([]string, 0, len(members))
	byUUID := map[string]MemberInfo{}
	for _, m := range members {
		uuids = append(uuids, m.UUID)
		byUUID[m.UUID] = m
	}
	k := c.Conf.P2P.ReplicaFactor
	if k <= 0 {
		k = 3
	}
	for _, uuid := range Custodians(rec.Job.JobName, uuids, k, rec.HostUUID) {
		if uuid == c.NodeUUID {
			_ = SaveCustody(rec)
			continue
		}
		if m, ok := byUUID[uuid]; ok {
			if err := c.postPeer(m, "/ctrl/custody", rec, nil); err != nil {
				logger.ErrorLogger("p2p: custody replication of %s to %s failed: %v", rec.Job.JobName, uuid, err)
			}
		}
	}
}

// parkPending stores an unschedulable job on its custodians for automatic retry.
func (c *Controller) parkPending(job DeployableService, generation int, why string) {
	defer c.details.invalidate()
	rec := CustodyRecord{Job: job, Generation: generation, Pending: true, Detail: why}
	_ = SaveCustody(rec)
	c.replicateCustody(rec)
	logger.InfoLogger("p2p: %s parked as PENDING (no capable node)", job.JobName)
}

type nodeEventPayload struct {
	NodeUUID string          `json:"node_uuid"`
	Lost     []RegistryEntry `json:"lost"`
}

// nodeLeaveHandler is the failover trigger: the NetManager forwards the SWIM
// NodeLeave event; if this node is the primary live custodian for an affected job, it
// reschedules it with a bumped generation.
func (c *Controller) nodeLeaveHandler(w http.ResponseWriter, r *http.Request) {
	var evt nodeEventPayload
	if err := json.NewDecoder(r.Body).Decode(&evt); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
	go c.handleNodeLeave(evt.NodeUUID) // failover does not wait for the bookkeeping
	// nor does the NetManager, which holds the membership lock until it is answered
	go c.memberDeparted(evt.NodeUUID, evt.Lost)
}

func (c *Controller) handleNodeLeave(deadUUID string) {
	// A node in its maintenance window is rebooting on purpose — do not fail over its
	// jobs; it reclaims them from its own store on return.
	if c.inMaintenance(deadUUID) {
		logger.InfoLogger("p2p: %s left during its maintenance window — reschedule suppressed", deadUUID)
		return
	}
	members, err := c.nm.Members()
	if err != nil {
		return
	}
	live := make([]string, 0, len(members))
	for _, m := range members {
		live = append(live, m.UUID)
	}
	entries, _ := c.nm.Services()
	for _, rec := range LoadCustody() {
		if rec.HostUUID != deadUUID {
			continue
		}
		// Per-SLA opt-out: one-shot / pinned jobs are reported, not moved.
		if !rec.Job.ShouldReschedule() {
			logger.InfoLogger("p2p failover: host %s died but %s has restart policy 'none' — not rescheduling", deadUUID, rec.Job.JobName)
			continue
		}
		// Exactly one node reschedules: the primary live custodian by HRW.
		if PrimaryLiveCustodian(rec.Job.JobName, live, deadUUID) != c.NodeUUID {
			continue
		}
		// The record may be stale: the job can already run elsewhere (a duplicate that
		// was resolved, or a placement this custodian never heard of). Follow it instead
		// of creating another copy.
		if host, gen, ok := livePlacement(entries, rec.Job.JobName, rec.Job.Service.Instance, deadUUID); ok {
			logger.InfoLogger("p2p failover: %s already runs on %s (gen %d) — not rescheduling", rec.Job.JobName, host, gen)
			rec.HostUUID, rec.Generation = host, gen
			_ = SaveCustody(rec)
			continue
		}
		gen := rec.Generation + 1
		logger.InfoLogger("p2p failover: host %s died, rescheduling %s (gen %d)", deadUUID, rec.Job.JobName, gen)
		host, err := c.ScheduleJob(rec.Job, false, gen) // RR ServiceIP preserved in rec.Job
		if err == nil {
			c.replicateCustody(CustodyRecord{Job: rec.Job, HostUUID: host, Generation: gen})
		} else {
			c.parkPending(rec.Job, gen, err.Error())
		}
	}
	// Membership changed: custodian sets shift — restore k live copies.
	c.reReplicateCustody()
}

// reReplicateCustody re-copies each custody record this node holds for jobs it HOSTS to
// the current custodian set, restoring k live copies after membership churn.
// Only the host re-replicates, so exactly one node does it per job.
func (c *Controller) reReplicateCustody() {
	for _, rec := range LoadCustody() {
		if rec.HostUUID == c.NodeUUID && !rec.Pending {
			c.replicateCustody(rec)
		}
	}
}

// ---------- maintenance suppression (`drain --maintenance`) ----------

type maintenanceRequest struct {
	NodeUUID string `json:"node_uuid"`
	Until    int64  `json:"until"` // unix seconds
	Duration string `json:"duration,omitempty"`
}

func (c *Controller) inMaintenance(nodeUUID string) bool {
	c.maintMu.Lock()
	defer c.maintMu.Unlock()
	return time.Now().Unix() < c.maintenance[nodeUUID]
}

// maintenanceHandler (local CLI entry): broadcast "I am going down on purpose for <dur>,
// do not reschedule my jobs" to every member.
func (c *Controller) maintenanceHandler(w http.ResponseWriter, r *http.Request) {
	var req maintenanceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	dur, err := time.ParseDuration(req.Duration)
	if err != nil || dur <= 0 {
		http.Error(w, "invalid duration", http.StatusBadRequest)
		return
	}
	mark := maintenanceRequest{NodeUUID: c.NodeUUID, Until: time.Now().Add(dur).Unix()}
	members, err := c.nm.Members()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	for _, m := range members {
		if m.UUID == c.NodeUUID {
			continue
		}
		if err := c.postPeer(m, "/ctrl/maintenance-mark", mark, nil); err != nil {
			logger.ErrorLogger("p2p: maintenance mark to %s failed: %v", m.UUID, err)
		}
	}
	logger.InfoLogger("p2p: maintenance window announced until %s — failover suppressed", time.Unix(mark.Until, 0))
	w.WriteHeader(http.StatusOK)
}

// ---------- revocation + key rotation ----------

type rotateRequest struct {
	GossipKey string            `json:"gossip_key"`
	Roster    map[string]string `json:"roster,omitempty"`
	// Revoked are the members locked out so far, node UUID -> cert fingerprint.
	Revoked map[string]string `json:"revoked,omitempty"`
}

// revokeHandler (local CLI entry): evict a member and rotate the network keys so it can
// no longer decrypt gossip or the data plane. Fan-out rides the roster-pinned
// mTLS control plane, which the PSK rotation does not disturb.
func (c *Controller) revokeHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		NodeUUID string `json:"node_uuid"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.NodeUUID == "" {
		http.Error(w, "node_uuid required", http.StatusBadRequest)
		return
	}
	if req.NodeUUID == c.NodeUUID {
		http.Error(w, "refusing to revoke self", http.StatusBadRequest)
		return
	}
	if err := c.RevokeAndRotate(req.NodeUUID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// RevokeAndRotate drops a node from the roster and rotates the gossip PSK + data key
// across all remaining members: a compromised node knew the shared symmetric
// keys — rotating them is what actually locks it out.
func (c *Controller) RevokeAndRotate(revokedUUID string) error {
	if err := Revoke(revokedUUID); err != nil {
		// Only the member that admitted a node, and those that joined after it, have it
		// in their roster. Any member that knows the node can revoke it.
		member, known := c.known.get(revokedUUID)
		if !known {
			return err
		}
		if _, err := UpdateCreds(func(creds *Creds) error {
			if creds.Revoked == nil {
				creds.Revoked = map[string]string{}
			}
			creds.Revoked[revokedUUID] = c.ownFingerprint(member)
			return nil
		}); err != nil {
			return err
		}
	}
	creds, ok := LoadCreds()
	if !ok {
		return fmt.Errorf("no p2p credentials")
	}

	// Mint the replacement PSK.
	newKeyBytes := make([]byte, 32)
	if _, err := rand.Read(newKeyBytes); err != nil {
		return err
	}
	newKey := fmt.Sprintf("%x", newKeyBytes)

	// Fan out to every remaining member over mTLS (unaffected by the PSK change).
	members, err := c.nm.Members()
	if err != nil {
		return err
	}
	rotate := rotateRequest{GossipKey: newKey, Roster: creds.Roster, Revoked: creds.Revoked}
	var missed []MemberInfo
	for _, m := range members {
		if m.UUID == c.NodeUUID || m.UUID == revokedUUID {
			continue
		}
		if err := c.postPeer(m, "/ctrl/rotate", rotate, nil); err != nil {
			logger.ErrorLogger("p2p: key rotation to %s failed: %v — trying again in the background", m.UUID, err)
			missed = append(missed, m)
		}
	}
	// A member that keeps the old key cannot gossip with the rest any more, and the
	// revoked node can still talk to it. The control API does not depend on the key, so
	// the rotation is offered to it again for a while.
	if len(missed) > 0 {
		go c.retryRotation(rotate, missed)
	}

	// Apply locally last.
	if err := c.applyRotation(rotate); err != nil {
		return err
	}
	logger.InfoLogger("p2p: %s revoked; network keys rotated 🔒", revokedUUID)
	return nil
}

// rotateHandler applies a key rotation received from the revoking member (mTLS-verified).
func (c *Controller) rotateHandler(w http.ResponseWriter, r *http.Request) {
	var req rotateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.GossipKey == "" {
		http.Error(w, "gossip_key required", http.StatusBadRequest)
		return
	}
	if err := c.applyRotation(req); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// retryRotation offers a key rotation again to the members it did not reach.
func (c *Controller) retryRotation(rotate rotateRequest, missed []MemberInfo) {
	for attempt := 1; attempt <= rotationRetries && len(missed) > 0; attempt++ {
		time.Sleep(rotationRetryInterval)
		// Superseded by a later rotation, which goes to every member anyway.
		if creds, ok := LoadCreds(); !ok || creds.GossipKey != rotate.GossipKey {
			return
		}
		var still []MemberInfo
		for _, m := range missed {
			if err := c.postPeer(m, "/ctrl/rotate", rotate, nil); err != nil {
				still = append(still, m)
			} else {
				logger.InfoLogger("p2p: key rotation reached %s", m.UUID)
			}
		}
		missed = still
	}
	for _, m := range missed {
		logger.ErrorLogger("p2p: key rotation never reached %s: it is cut off from the network until it is enrolled again", m.UUID)
	}
}

var (
	rotationRetries       = 20
	rotationRetryInterval = 30 * time.Second
)

func (c *Controller) applyRotation(req rotateRequest) error {
	updated, err := UpdateCreds(func(creds *Creds) error {
		creds.GossipKey = req.GossipKey
		if req.Roster != nil {
			creds.Roster = req.Roster
		}
		for uuid, fp := range req.Revoked {
			if creds.Revoked == nil {
				creds.Revoked = map[string]string{}
			}
			creds.Revoked[uuid] = fp
		}
		// a member enrolled again since it was revoked is a member; one revoked without
		// a certificate is, once the rotation's roster holds it
		for uuid, fp := range creds.Roster {
			if was, revoked := creds.Revoked[uuid]; revoked && (was == fp || was == "" && req.Roster[uuid] != "") {
				delete(creds.Revoked, uuid)
			}
		}
		return nil
	})
	if errors.Is(err, errNotEnrolled) {
		return fmt.Errorf("no p2p credentials")
	}
	if err != nil {
		return err
	}
	c.known.dropRevoked(updated.Revoked)
	// The stored seeds may hold the revoked node's address: keep only the members that
	// are live and still trusted.
	if len(req.Revoked) > 0 {
		if addrs, ok := c.liveSeedAddrs(); ok {
			ResetSeeds(addrs)
		}
	}
	// Rotate the live gossip keyring + data-plane key in the NetManager (no restart).
	if err := c.nm.Rotate(req.GossipKey); err != nil {
		logger.ErrorLogger("p2p: NetManager key rotation failed (will apply on next restart): %v", err)
	}
	return nil
}

// maintenanceMarkHandler records a peer's announced maintenance window.
func (c *Controller) maintenanceMarkHandler(w http.ResponseWriter, r *http.Request) {
	var req maintenanceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	c.maintMu.Lock()
	c.maintenance[req.NodeUUID] = req.Until
	c.maintMu.Unlock()
	w.WriteHeader(http.StatusOK)
}

// nodeJoinHandler retries PENDING jobs when capacity appears (retry trigger)
// and re-replicates custody — the joiner may now be in some jobs' HRW custodian sets.
func (c *Controller) nodeJoinHandler(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	go func() {
		// Store the newcomer's endpoint now rather than on the next refresh, so that a
		// node restarted minutes after the mesh formed still has it to dial.
		c.rememberMemberSeeds()
		c.retryPending()
		c.reReplicateCustody()
		c.refreshKnownMembers()
	}()
}

// SeedRefreshInterval is how often the live membership is written back to the stored
// gossip seeds. Short enough that a node which joined minutes ago is already a way back
// in after a restart, long enough to cost nothing.
var SeedRefreshInterval = 60 * time.Second

// seedRefreshLoop keeps the stored gossip seeds in step with the live membership. A node
// dials its seeds only while starting up, so what is on disk when it goes down decides
// whether it comes back into the mesh or alone: see RememberSeeds.
func (c *Controller) seedRefreshLoop() {
	t := time.NewTicker(SeedRefreshInterval)
	defer t.Stop()
	for {
		c.rememberMemberSeeds()
		c.refreshKnownMembers()
		<-t.C
	}
}

// rememberMemberSeeds stores the gossip endpoints of the other live members.
func (c *Controller) rememberMemberSeeds() {
	if addrs, ok := c.liveSeedAddrs(); ok && RememberSeeds(addrs) {
		logger.InfoLogger("p2p: remembered %d peer gossip endpoint(s) to re-join after a restart", len(addrs))
	}
}

// liveSeedAddrs returns the gossip endpoints of the other live members, leaving out the
// revoked ones: a revoked node stays in the membership until the key rotation has gone
// round, and its address must not be kept as a way back into the network.
func (c *Controller) liveSeedAddrs() ([]string, bool) {
	members, err := c.nm.Members()
	if err != nil {
		// the NetManager's p2p layer is not up yet, or is restarting — retried on the tick
		return nil, false
	}
	creds, _ := LoadCreds()
	addrs := make([]string, 0, len(members))
	for _, m := range members {
		if m.UUID == c.NodeUUID || m.Addr == "" {
			continue
		}
		if _, revoked := creds.Revoked[m.UUID]; revoked {
			continue
		}
		addrs = append(addrs, m.Addr)
	}
	return addrs, true
}

// pendingRetryLoop is the backstop timer for PENDING retries.
func (c *Controller) pendingRetryLoop() {
	interval := time.Duration(c.Conf.P2P.SchedRetryMaxSec) * time.Second
	if interval <= 0 {
		interval = 300 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for range t.C {
		c.retryPending()
	}
}

func (c *Controller) retryPending() {
	members, err := c.nm.Members()
	if err != nil {
		return
	}
	live := make([]string, 0, len(members))
	for _, m := range members {
		live = append(live, m.UUID)
	}
	for _, rec := range LoadCustody() {
		if !rec.Pending {
			continue
		}
		// One deterministic owner per pending job.
		if PrimaryLiveCustodian(rec.Job.JobName, live, "") != c.NodeUUID {
			continue
		}
		gen := rec.Generation + 1
		host, err := c.ScheduleJob(rec.Job, false, gen)
		if err != nil {
			logger.InfoLogger("p2p: PENDING %s still not placed: %v", rec.Job.JobName, err)
			// Not when the instance was deleted while this attempt ran: saving the
			// record again would bring it back.
			if rec.Detail != err.Error() && HoldsCustody(rec.Job.JobName, rec.Job.Service.Instance) {
				// the reason shown for the service follows the latest attempt
				rec.Detail = err.Error()
				_ = SaveCustody(rec)
				c.replicateCustody(rec)
			}
			continue
		}
		logger.InfoLogger("p2p: PENDING %s placed on %s (gen %d)", rec.Job.JobName, host, gen)
		c.replicateCustody(CustodyRecord{Job: rec.Job, HostUUID: host, Generation: gen})
	}
}

// ReconcileP2P restores persisted deployments after a reboot, but yields to any newer
// placement made while this node was down (generation rule): reconcile
// BEFORE reclaiming.
func (c *Controller) ReconcileP2P() {
	// Let gossip anti-entropy converge after the re-join before consulting the registry.
	time.Sleep(3 * time.Second)
	entries, _ := c.nm.Services()
	records, err := store.Load()
	if err != nil || len(records) == 0 {
		return
	}
	for _, rec := range records {
		if rec.DesiredState != store.DesiredRunning {
			continue
		}
		// The same instance live on another host with >= generation means it was failed
		// over (or re-placed) while we were down — the newer decision wins and the
		// returning host yields.
		_, gen, placed := livePlacement(entries, rec.JobName, rec.Service.Instance, c.NodeUUID)
		if placed && gen >= rec.Generation {
			logger.InfoLogger("p2p reconcile: %s was re-placed while we were down — yielding", rec.JobName)
			_ = store.Remove(rec.Service.Sname, rec.Service.Instance)
			c.ipam.Free(appOf(rec.JobName), rec.InstanceIP)
			continue
		}
		if rec.Completed {
			// a finished job is listed as before, not run again
			c.setStatus(rec.JobName, rec.Service.Instance, StatusCompleted, rec.StatusDetail)
			c.advertiseJob(rec.JobName)
			continue
		}
		// Reclaim: restart from the store with the SAME IPs and generation, re-advertise.
		if rec.Service.Addon != "" {
			if err := c.ensureAddonSocket(rec.Service.Addon); err != nil {
				logger.ErrorLogger("p2p reconcile: %v", err)
				continue
			}
		}
		logger.InfoLogger("p2p reconcile: restoring %s.%d (gen %d)", rec.JobName, rec.Service.Instance, rec.Generation)
		c.launch(rec)
	}
}

// ---------- observability + undeploy ----------

type ServiceView struct {
	JobName    string `json:"job_name"`
	Host       string `json:"host"`
	Local      bool   `json:"local"`
	Generation int    `json:"generation"`
	Instance   int    `json:"instance"`
	Status     string `json:"status"`
	RRIP       string `json:"rr_ip,omitempty"`
	InstanceIP string `json:"instance_ip,omitempty"`
	Pending    bool   `json:"pending,omitempty"`
}

// servicesHandler renders the network-wide view from the gossiped registry —
// no per-node query needed — plus any PENDING jobs this node holds custody for.
func (c *Controller) servicesHandler(w http.ResponseWriter, r *http.Request) {
	views := make([]ServiceView, 0)
	entries, err := c.nm.Services()
	if err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.JobName, "__") { // internal entries (e.g. roster)
				continue
			}
			for _, inst := range e.Instances {
				v := ServiceView{
					JobName: e.JobName, Host: e.NodeUUID, Local: e.NodeUUID == c.NodeUUID,
					Generation: inst.Generation, Instance: inst.InstanceNumber, Status: inst.Status,
				}
				for _, sip := range inst.ServiceIP {
					if sip.Type == "RR" {
						v.RRIP = sip.Address
					} else if sip.Type == "InstanceNumber" {
						v.InstanceIP = sip.Address
					}
				}
				views = append(views, v)
			}
		}
	}
	for _, rec := range LoadCustody() {
		if rec.Pending {
			views = append(views, ServiceView{JobName: rec.Job.JobName, Instance: rec.Job.Service.Instance, Status: "PENDING (unschedulable, retrying)",
				Generation: rec.Generation, RRIP: rec.Job.RRIP, Pending: true})
		}
	}
	writeJSON(w, views)
}

// ErrHostUnconfirmed is the error of a removal that the instance's host did not
// confirm. Nothing was forgotten, so the removal can be tried again.
var ErrHostUnconfirmed = errors.New("the host did not confirm the removal")

// removalStatus is the HTTP status a failed removal is answered with.
func removalStatus(err error) int {
	if errors.Is(err, ErrHostUnconfirmed) {
		return http.StatusBadGateway
	}
	return http.StatusInternalServerError
}

// hostUndeployHandler serves DELETE /ctrl/services/{job}/{instance}, which both the CLI
// on this node and another member removing an instance it does not host send. The member
// only wants this node's copy stopped: it drops custody itself, once every host has
// confirmed. It is told 404 when there is no copy here.
func (c *Controller) hostUndeployHandler(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(headerForwarded) == "" {
		c.undeployHandler(w, r)
		return
	}
	vars := mux.Vars(r)
	job := vars["job"]
	instance, _ := strconv.Atoi(vars["instance"])
	defer c.details.invalidate()
	records, err := store.Load()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	for _, rec := range records {
		if rec.JobName == job && rec.Service.Instance == instance {
			if err := c.stopLocal(rec); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
			return
		}
	}
	// an advertisement left without a record would keep the instance listed
	_ = c.nm.Withdraw(job, instance)
	http.Error(w, "this node does not host the instance", http.StatusNotFound)
}

func (c *Controller) undeployHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	instance, _ := strconv.Atoi(vars["instance"])
	if err := c.Undeploy(vars["job"], instance); err != nil {
		http.Error(w, err.Error(), removalStatus(err))
		return
	}
	w.WriteHeader(http.StatusOK)
}

// Undeploy removes one instance of a service from the network: it is stopped on its
// host, withdrawn from the registry, and its custody dropped everywhere. A host that
// does not confirm leaves custody as it was and returns ErrHostUnconfirmed.
func (c *Controller) Undeploy(job string, instance int) error {
	defer c.details.invalidate()
	records, _ := store.Load()
	for _, rec := range records {
		if rec.JobName == job && rec.Service.Instance == instance {
			// hosted here: stop, deregister everywhere
			if err := c.stopLocal(rec); err != nil {
				return err
			}
			c.forget(job, instance, rec.RRip)
			return nil
		}
	}

	// Not hosted here. The registry names the members that advertise the instance. A
	// host that has dropped out of the network is named by the custody records only.
	entries, err := c.nm.Services()
	if err != nil {
		return fmt.Errorf("%w of %s.%d: %v", ErrHostUnconfirmed, job, instance, err)
	}
	members, err := c.nm.Members()
	if err != nil {
		return fmt.Errorf("%w of %s.%d: %v", ErrHostUnconfirmed, job, instance, err)
	}
	view, complete := c.serviceDetailsView(true)
	details := view[job]

	hosts := []string{}
	for _, e := range entries {
		if e.JobName == job && hostsInstance(e, instance) {
			hosts = append(hosts, e.NodeUUID)
		}
	}
	if p := details.Placements[instance]; p.Host != "" && !slices.Contains(hosts, p.Host) {
		hosts = append(hosts, p.Host)
	}
	// With nothing naming a host, a custodian that did not answer may know one.
	if len(hosts) == 0 && !complete && !slices.Contains(details.Pending, instance) {
		return fmt.Errorf("%w of %s.%d: its host is not known, as not every member answered; try again", ErrHostUnconfirmed, job, instance)
	}
	// A revoked node that has dropped out has left for good: it is not waited for.
	creds, _ := LoadCreds()
	isMember := func(host string) bool {
		return slices.ContainsFunc(members, func(m MemberInfo) bool { return m.UUID == host })
	}
	hosts = slices.DeleteFunc(hosts, func(host string) bool {
		_, revoked := creds.Revoked[host]
		return host == c.NodeUUID || (revoked && !isMember(host))
	})
	// Every host has to be there before any is asked: stopping some copies only would
	// leave the service half removed.
	for _, host := range hosts {
		if !isMember(host) {
			return fmt.Errorf("%w of %s.%d: its host %[4]s is not in the network; try again when it is back, "+
				"or run `NodeEngine revoke %[4]s` on any member that knows it if it is gone for good",
				ErrHostUnconfirmed, job, instance, host)
		}
	}
	for _, host := range hosts {
		if err := c.undeployOn(members, host, job, instance); err != nil {
			return fmt.Errorf("%w of %s.%d: %v", ErrHostUnconfirmed, job, instance, err)
		}
	}

	// Stopped, or only PENDING custody, here or on other nodes: drop it.
	rrIP := details.RRIP
	for _, rec := range LoadCustody() {
		if rec.Job.JobName == job && rec.Job.Service.Instance == instance {
			rrIP = rec.Job.RRIP
		}
	}
	c.forget(job, instance, rrIP)
	return nil
}

// undeployOn asks a member to stop its copy of an instance. A member that answers that
// it has none is done too.
func (c *Controller) undeployOn(members []MemberInfo, host, job string, instance int) error {
	i := slices.IndexFunc(members, func(m MemberInfo) bool { return m.UUID == host })
	target := fmt.Sprintf("%s://%s:%d/ctrl/services/%s/%d", c.scheme, members[i].IP(), c.ControlPort, job, instance)
	req, err := http.NewRequest(http.MethodDelete, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set(headerForwarded, c.NodeUUID)
	resp, err := c.peers.Do(req)
	if err != nil {
		return fmt.Errorf("its host %s did not answer: %v", host, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		reason, _ := io.ReadAll(io.LimitReader(resp.Body, maxStatusDetail))
		return fmt.Errorf("its host %s answered %d: %s", host, resp.StatusCode, strings.TrimSpace(string(reason)))
	}
	return nil
}

func hostsInstance(e RegistryEntry, instance int) bool {
	for _, inst := range e.Instances {
		if inst.InstanceNumber == instance {
			return true
		}
	}
	return false
}

// forget drops an instance's custody on every node. When no other instance of the
// service is left, the service itself is gone, and only then is its RR ServiceIP
// released: the address belongs to the service, not to an instance or a node.
func (c *Controller) forget(job string, instance int, rrIP string) {
	DeleteCustody(job, instance)
	c.known.dropInstance(job, instance)
	freeRR := ""
	// The registry may not have heard yet that a remote host stopped this instance.
	others := slices.DeleteFunc(c.instancesOf(job), func(n int) bool { return n == instance })
	// One whose host is away may be known to other custodians only.
	for n := range c.serviceDetails()[job].Placements {
		if n != instance {
			others = append(others, n)
		}
	}
	if rrIP != "" && len(others) == 0 {
		freeRR = rrIP
		c.ipam.Free(appOf(job), rrIP)
	}
	c.dropCustodyEverywhere(job, instance, freeRR)
}

// stopLocal stops a locally hosted instance and releases everything it held here: the
// runtime instance, the persisted record, its registry advertisement and its instance IP.
func (c *Controller) stopLocal(rec store.Record) error {
	// An instance that exited or never started keeps its record but has nothing left to
	// stop. Failing here would leave that record, and the service, impossible to remove.
	if err := c.UndeployFn(rec.Service.Sname, rec.Service.Instance); err != nil && !errors.Is(err, model.ErrInstanceNotRunning) {
		return err
	}
	_ = store.Remove(rec.Service.Sname, rec.Service.Instance)
	_ = c.nm.Withdraw(rec.JobName, rec.Service.Instance)
	c.ipam.Free(appOf(rec.JobName), rec.InstanceIP)
	c.stateMu.Lock()
	delete(c.statuses, instanceKey{rec.JobName, rec.Service.Instance})
	c.stateMu.Unlock()
	if addon := rec.Service.Addon; addon != "" {
		left, _ := store.Load()
		if !slices.ContainsFunc(left, func(r store.Record) bool { return r.Service.Addon == addon }) {
			c.closeAddonSocket(addon)
		}
	}
	return nil
}

// dropCustodyEverywhere tells every other member to drop its custody record of one
// instance and, if freeRR is set, to release that RR ServiceIP if it allocated it.
func (c *Controller) dropCustodyEverywhere(job string, instance int, freeRR string) {
	members, err := c.nm.Members()
	if err != nil {
		return
	}
	for _, m := range members {
		if m.UUID == c.NodeUUID {
			continue
		}
		target := fmt.Sprintf("%s://%s:%d/ctrl/custody/%s/%d", c.scheme, m.IP(), c.ControlPort, job, instance)
		if freeRR != "" {
			target += "?free_rr=" + url.QueryEscape(freeRR)
		}
		req, _ := http.NewRequest(http.MethodDelete, target, nil)
		if resp, err := c.peers.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}
}

// logsHandler streams the tail of an app's log. If the service is hosted elsewhere, the
// request is proxied to the hosting node — the kubectl-logs→kubelet pattern
// (logs never gossip; they are fetched from the host on demand).
func (c *Controller) logsHandler(w http.ResponseWriter, r *http.Request) {
	job := r.URL.Query().Get("job")
	instance, _ := strconv.Atoi(r.URL.Query().Get("instance"))
	tail, _ := strconv.Atoi(r.URL.Query().Get("tail"))
	if tail <= 0 {
		tail = 100
	}
	// The name becomes a file name here and part of a URL below.
	if !validJobName(job) {
		http.Error(w, "invalid job name", http.StatusBadRequest)
		return
	}
	path := filepath.Join(model.GetNodeInfo().LogDirectory, taskid.Generate(job, instance))
	data, err := os.ReadFile(path)
	if err == nil {
		lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
		if len(lines) > tail {
			lines = lines[len(lines)-tail:]
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(strings.Join(lines, "\n") + "\n"))
		return
	}

	// Not hosted here: resolve the host from the registry and proxy once (no loops:
	// the proxied request only ever lands on the host, which serves the file directly).
	if r.Header.Get("X-Oakestra-Proxied") == "" {
		if entries, err := c.nm.Services(); err == nil {
			members, _ := c.nm.Members()
			for _, e := range entries {
				if e.JobName != job || e.NodeUUID == c.NodeUUID {
					continue
				}
				for _, m := range members {
					if m.UUID != e.NodeUUID {
						continue
					}
					target := fmt.Sprintf("%s://%s:%d/ctrl/logs?job=%s&instance=%d&tail=%d",
						c.scheme, m.IP(), c.ControlPort, url.QueryEscape(job), instance, tail)
					req, _ := http.NewRequest(http.MethodGet, target, nil)
					req.Header.Set("X-Oakestra-Proxied", "1")
					if resp, err := c.peers.Do(req); err == nil {
						defer func() { _ = resp.Body.Close() }()
						w.Header().Set("Content-Type", "text/plain")
						w.WriteHeader(resp.StatusCode)
						_, _ = io.Copy(w, resp.Body)
						return
					}
				}
			}
		}
	}
	http.Error(w, fmt.Sprintf("no logs found for %s.%d anywhere in the network", job, instance), http.StatusNotFound)
}

// ---------- root-API compatibility for the oak CLI ----------
//
// These endpoints return the SAME JSON shapes as the root system_manager so the oak CLI
// (Python and Go) works unmodified against a p2p worker. The p2p network is flat, so we
// synthesise the root's app/service/instance hierarchy from the gossiped registry:
//   - applicationID / applicationName ← "app.appns" of a job name
//   - microserviceID / name           ← the full 4-part job name
//   - instance_list                   ← the registry instances for that job

// apiApplication mirrors the root's Application JSON shape.
type apiApplication struct {
	ApplicationID        string   `json:"applicationID"`
	ApplicationName      string   `json:"application_name"`
	ApplicationNamespace string   `json:"application_namespace"`
	ApplicationDesc      string   `json:"application_desc"`
	Microservices        []string `json:"microservices"`
}

// apiService mirrors the root's Service JSON shape (subset consumed by the CLI).
type apiService struct {
	MicroserviceID        string        `json:"microserviceID"`
	MicroserviceName      string        `json:"microservice_name"`
	MicroserviceNamespace string        `json:"microservice_namespace"`
	ApplicationID         string        `json:"applicationID"`
	ApplicationName       string        `json:"application_name"`
	ApplicationNamespace  string        `json:"application_namespace"`
	Status                string        `json:"status"`
	RRip                  string        `json:"RR_ip"`
	InstanceList          []apiInstance `json:"instance_list"`
	// StatusDetail says why a service is PENDING or FAILED.
	StatusDetail    string `json:"status_detail"`
	ApplicationDesc string `json:"application_desc"`
	CreatedAt       int64  `json:"created_at"`
	CreatedBy       string `json:"created_by"`
	// SLA is the microservice entry of the SLA the service was deployed with.
	SLA json.RawMessage `json:"sla,omitempty"`
}

type apiInstance struct {
	InstanceNumber int    `json:"instance_number"`
	Status         string `json:"status"`
	// StatusDetail is the host's explanation of the status, such as an exit code.
	StatusDetail string `json:"status_detail"`
	PublicIP     string `json:"publicip"`
	HostIP       string `json:"host_ip"`
	HostPort     int    `json:"host_port"`
	WorkerID     string `json:"worker_id"`
	// ClusterID is always P2PClusterID: the network is the one cluster there is.
	ClusterID string `json:"cluster_id"`
}

// registrySnapshot returns the network-wide registry entries, skipping internal ones.
func (c *Controller) registrySnapshot() []RegistryEntry {
	entries, err := c.nm.Services()
	if err != nil {
		return nil
	}
	out := make([]RegistryEntry, 0, len(entries))
	for _, e := range entries {
		if !strings.HasPrefix(e.JobName, "__") {
			out = append(out, e)
		}
	}
	return out
}

// appIDOf returns the "app.appns" identity for a 4-part job name.
func appIDOf(jobName string) (id, name, ns string) {
	parts := strings.Split(jobName, ".")
	if len(parts) >= 2 {
		return parts[0] + "." + parts[1], parts[0], parts[1]
	}
	return jobName, jobName, ""
}

// newAPIService returns the root-shaped service a job name stands for, with no instances.
func newAPIService(jobName string) *apiService {
	appID, appName, appNs := appIDOf(jobName)
	parts := strings.Split(jobName, ".")
	msName, msNs := jobName, ""
	if len(parts) == 4 {
		msName, msNs = parts[2], parts[3]
	}
	return &apiService{
		MicroserviceID: jobName, MicroserviceName: msName, MicroserviceNamespace: msNs,
		ApplicationID: appID, ApplicationName: appName, ApplicationNamespace: appNs,
		InstanceList: []apiInstance{},
	}
}

// buildServices lists the network's services: those with instances in the registry,
// and those accepted but parked because no node has room for them yet. Each carries
// what it was deployed with, from its custody records; withEnvironment says whether
// the caller may see the environment it was given.
func (c *Controller) buildServices(withEnvironment bool) []apiService {
	byJob := map[string]*apiService{}
	order := []string{}
	// why the instance a service takes its status from is not running
	stopped := map[string]string{}
	for _, e := range c.registrySnapshot() {
		if len(e.Instances) == 0 {
			// what a host leaves behind for a while after its last instance of the
			// job is gone, so the removal spreads; not a service
			continue
		}
		svc, ok := byJob[e.JobName]
		if !ok {
			svc = newAPIService(e.JobName)
			byJob[e.JobName] = svc
			order = append(order, e.JobName)
		}
		if svc.CreatedAt == 0 || (e.CreatedAt != 0 && e.CreatedAt < svc.CreatedAt) {
			svc.CreatedAt = e.CreatedAt
		}
		for _, inst := range e.Instances {
			for _, sip := range inst.ServiceIP {
				if sip.Type == "RR" && svc.RRip == "" {
					svc.RRip = sip.Address
				}
			}
			svc.Status = inst.Status
			delete(stopped, e.JobName)
			if inst.Status == StatusFailed || inst.Status == StatusDead {
				why := inst.StatusDetail
				if why == "" {
					why = "its log has the reason"
				}
				stopped[e.JobName] = fmt.Sprintf("instance %d on node %s: %s", inst.InstanceNumber, e.NodeUUID, why)
			}
			svc.InstanceList = append(svc.InstanceList, apiInstance{
				InstanceNumber: inst.InstanceNumber, Status: inst.Status, StatusDetail: inst.StatusDetail,
				PublicIP: inst.HostIP, HostIP: inst.HostIP, HostPort: inst.HostPort,
				WorkerID: e.NodeUUID, ClusterID: P2PClusterID,
			})
		}
	}

	details := c.serviceDetails()
	parked := []string{}
	for job, d := range details {
		if _, hosted := byJob[job]; !hosted && len(d.Pending) > 0 {
			parked = append(parked, job)
		}
	}
	sort.Strings(parked)
	for _, job := range parked {
		svc := newAPIService(job)
		svc.Status = StatusPending
		svc.StatusDetail = details[job].PendingDetail
		if svc.StatusDetail == "" {
			svc.StatusDetail = "no node can take the service right now"
		}
		svc.StatusDetail += "; retried when capacity appears"
		byJob[job] = svc
		order = append(order, job)
	}

	out := make([]apiService, 0, len(order))
	for _, job := range order {
		svc := byJob[job]
		if why, known := stopped[job]; known {
			svc.StatusDetail = why
		}
		if d, known := details[job]; known {
			if svc.RRip == "" {
				svc.RRip = d.RRIP
			}
			if d.CreatedAt != 0 {
				svc.CreatedAt = d.CreatedAt
			}
			svc.ApplicationDesc, svc.CreatedBy = d.AppDesc, d.CreatedBy
			svc.SLA = shownSLA(d.Spec, svc.RRip, withEnvironment)
		}
		out = append(out, *svc)
	}
	return out
}

func (c *Controller) buildApplications() []apiApplication {
	byApp := map[string]*apiApplication{}
	order := []string{}
	for _, svc := range c.buildServices(false) {
		app, ok := byApp[svc.ApplicationID]
		if !ok {
			app = &apiApplication{
				ApplicationID: svc.ApplicationID, ApplicationName: svc.ApplicationName,
				ApplicationNamespace: svc.ApplicationNamespace, Microservices: []string{},
			}
			byApp[svc.ApplicationID] = app
			order = append(order, svc.ApplicationID)
		}
		if app.ApplicationDesc == "" {
			app.ApplicationDesc = svc.ApplicationDesc
		}
		app.Microservices = append(app.Microservices, svc.MicroserviceID)
	}
	out := make([]apiApplication, 0, len(order))
	for _, a := range order {
		out = append(out, *byApp[a])
	}
	return out
}

// apiDeployHandler (POST /api/application): deploy an SLA and return the created
// applications in the root shape (the CLI matches by application_name).
func (c *Controller) apiDeployHandler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	createdBy, _ := callerOf(r)
	if err := mayDeploy(r, body); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	results := c.DeploySLAAs(body, false, createdBy)

	// Group the scheduling results into root-shaped applications.
	byApp := map[string]*apiApplication{}
	order := []string{}
	anyError := ""
	for _, res := range results {
		if res.Status == ResultError {
			anyError = res.Detail
			continue
		}
		appID, appName, appNs := appIDOf(res.JobName)
		app, ok := byApp[appID]
		if !ok {
			app = &apiApplication{ApplicationID: appID, ApplicationName: appName,
				ApplicationNamespace: appNs, Microservices: []string{}}
			byApp[appID] = app
			order = append(order, appID)
		}
		app.Microservices = append(app.Microservices, res.JobName)
		// the service's first instance is placed already: the deploy call that
		// follows a create asks for that same instance, not for a second one
		if res.Status == ResultExists {
			continue
		}
		c.stateMu.Lock()
		c.createdAwaitingDeploy[res.JobName] = true
		c.stateMu.Unlock()
	}
	if len(order) == 0 && anyError != "" {
		http.Error(w, anyError, http.StatusBadRequest)
		return
	}
	apps := make([]apiApplication, 0, len(order))
	for _, a := range order {
		apps = append(apps, *byApp[a])
	}
	writeJSON(w, apps)
}

// apiListApplicationsHandler (GET /api/applications).
func (c *Controller) apiListApplicationsHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, c.buildApplications())
}

// apiGetServiceHandler (GET /api/service/{id}) returns a single service by job name.
func (c *Controller) apiGetServiceHandler(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	_, mayWrite := callerOf(r)
	for _, s := range c.buildServices(mayWrite) {
		if s.MicroserviceID == id {
			writeJSON(w, s)
			return
		}
	}
	http.Error(w, fmt.Sprintf("service %s not found", id), http.StatusNotFound)
}

// apiGetApplicationHandler (GET /api/application/{appID}) returns one application.
func (c *Controller) apiGetApplicationHandler(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["appID"]
	for _, app := range c.buildApplications() {
		if app.ApplicationID == id {
			writeJSON(w, app)
			return
		}
	}
	http.Error(w, fmt.Sprintf("application %s not found", id), http.StatusNotFound)
}

// removeService removes every instance of a service, which is what deletes it: a p2p
// network keeps no record of a service that runs nowhere.
func (c *Controller) removeService(jobName string) error {
	instances := c.instancesOf(jobName)
	// Instances only other nodes hold a record of: parked ones, and those whose host
	// has dropped out of the network.
	view, complete := c.serviceDetailsView(false)
	details := view[jobName]
	others := slices.Clone(details.Pending)
	for instance := range details.Placements {
		others = append(others, instance)
	}
	for _, instance := range others {
		if !slices.Contains(instances, instance) {
			instances = append(instances, instance)
		}
	}
	sort.Ints(instances)
	if len(instances) == 0 && !complete {
		return fmt.Errorf("%w of %s: not every member answered; try again", ErrHostUnconfirmed, jobName)
	}
	if len(instances) == 0 {
		return fmt.Errorf("service %s not found", jobName)
	}
	// one that cannot be removed now does not keep the others
	var failed []error
	for _, instance := range instances {
		failed = append(failed, c.Undeploy(jobName, instance))
	}
	return errors.Join(failed...)
}

// apiDeleteServiceHandler (DELETE /api/service/{id}) removes a service with all its instances.
func (c *Controller) apiDeleteServiceHandler(w http.ResponseWriter, r *http.Request) {
	if err := c.removeService(mux.Vars(r)["id"]); err != nil {
		status := http.StatusNotFound
		if errors.Is(err, ErrHostUnconfirmed) {
			status = http.StatusBadGateway
		}
		http.Error(w, err.Error(), status)
		return
	}
	writeJSON(w, map[string]string{"message": "service deleted"})
}

// apiDeleteApplicationHandler (DELETE /api/application/{appID}) removes every service
// of an application, and with them the application.
func (c *Controller) apiDeleteApplicationHandler(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["appID"]
	jobs := []string{}
	for _, svc := range c.buildServices(false) {
		if svc.ApplicationID == id {
			jobs = append(jobs, svc.MicroserviceID)
		}
	}
	// A service whose host has dropped out of the network is not listed, but it is
	// still part of the application.
	for job := range c.serviceDetails() {
		if appID, _, _ := appIDOf(job); appID == id && !slices.Contains(jobs, job) {
			jobs = append(jobs, job)
		}
	}
	var failed []error
	for _, job := range jobs {
		failed = append(failed, c.removeService(job))
	}
	if err := errors.Join(failed...); err != nil {
		http.Error(w, err.Error(), removalStatus(err))
		return
	}
	if len(jobs) == 0 {
		http.Error(w, fmt.Sprintf("application %s not found", id), http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]string{"message": "application deleted"})
}

// apiInstanceLogsHandler (GET /api/service/{id}/instance/{n}/logs[?tail=N]) returns the
// tail of one instance's log as plain text, fetched from its host.
func (c *Controller) apiInstanceLogsHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	query := url.Values{"job": {vars["id"]}, "instance": {vars["n"]}}
	if tail := r.URL.Query().Get("tail"); tail != "" {
		query.Set("tail", tail)
	}
	r2 := r.Clone(r.Context())
	r2.URL.RawQuery = query.Encode()
	c.logsHandler(w, r2)
}

// apiInstanceDeployHandler (POST /api/service/{id}/instance) deploys one more instance
// of a service, as it does on the root orchestrator.
//
// One difference is absorbed here. On the root, creating an application registers its
// services with no instances and the first deploy starts instance 0. A p2p network has
// nowhere to keep a service that runs nowhere, so creating it already places instance 0.
// The first deploy after a create is therefore that instance, and only later ones add
// instances; `oak app create -d` and `oak service deploy` end up with the same number
// of instances as on a root orchestrator. The marker is kept in memory on the node
// that received the create.
func (c *Controller) apiInstanceDeployHandler(w http.ResponseWriter, r *http.Request) {
	jobName := mux.Vars(r)["id"]
	c.stateMu.Lock()
	first := c.createdAwaitingDeploy[jobName]
	delete(c.createdAwaitingDeploy, jobName)
	c.stateMu.Unlock()
	if first {
		writeJSON(w, map[string]string{"status": "already scheduled (p2p)"})
		return
	}
	res := c.ScaleUp(jobName)
	if res.Status == ResultError {
		http.Error(w, res.Detail, http.StatusNotFound)
		return
	}
	writeJSON(w, res)
}

// apiInstanceUndeployHandler (DELETE /api/service/{id}/instance/{n}) maps onto the p2p
// undeploy path (stops + deregisters, forwarding to the host if remote).
func (c *Controller) apiInstanceUndeployHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	r2 := r.Clone(r.Context())
	r2 = mux.SetURLVars(r2, map[string]string{"job": vars["id"], "instance": vars["n"]})
	c.undeployHandler(w, r2)
}

// apiListServicesHandler (GET /api/services[/{appID}]).
func (c *Controller) apiListServicesHandler(w http.ResponseWriter, r *http.Request) {
	appID := strings.TrimPrefix(r.URL.Path, "/api/services")
	appID = strings.Trim(appID, "/")
	_, mayWrite := callerOf(r)
	all := c.buildServices(mayWrite)
	if appID == "" {
		writeJSON(w, all)
		return
	}
	filtered := make([]apiService, 0)
	for _, s := range all {
		if s.ApplicationID == appID {
			filtered = append(filtered, s)
		}
	}
	writeJSON(w, filtered)
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
