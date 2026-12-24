package p2p

import (
	"cmp"
	"encoding/json"
	"errors"
	"go_node_engine/logger"
	"go_node_engine/util/iotools"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Membership only holds the members gossip can reach: a node that is switched off drops
// out of it. So that such a node stays visible, every node keeps a list of the members
// it has known. The list is for showing only: placement, custody and the gateway choice
// go by the live membership.

const (
	knownFileName = "known-members.json"
	knownVersion  = 1
	// maxKnownMembers bounds the list; beyond it the longest absent are dropped.
	maxKnownMembers = 1000
	// lastSeenPrecision is how far the stored last_seen of a present member may lag
	// behind, so that the file is not rewritten at every refresh.
	lastSeenPrecision = time.Hour
	// ForgetGrace is how long after a node said it is leaving it is not recorded again:
	// it stays a member for a moment.
	ForgetGrace = 5 * time.Minute
)

// knownMember is a member as last seen.
type knownMember struct {
	UUID     string `json:"uuid"`
	Addr     string `json:"addr,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	Arch     string `json:"architecture,omitempty"`
	// LastSeen (unix seconds) is when this node last saw the member.
	LastSeen int64 `json:"last_seen"`
	// Fingerprint is that of the certificate it announced, for revoking it on a member
	// whose roster does not hold it.
	Fingerprint string            `json:"fingerprint,omitempty"`
	Instances   []apiNodeInstance `json:"instances,omitempty"`
}

// knownList is the stored list.
type knownList struct {
	Version int           `json:"version"`
	Members []knownMember `json:"members,omitempty"`
}

type knownMembers struct {
	// update keeps a refresh and a departure apart, so that a refresh that started
	// before a member left does not record over what it hosted
	update   sync.Mutex
	mu       sync.Mutex
	loaded   bool
	readOnly bool // the file is from a newer version and is left alone
	members  map[string]knownMember
	saved    map[string]int64 // last_seen as stored
	dirty    bool
	// leaving are the members that said they are leaving, with the time of it
	leaving map[string]time.Time
}

// load reads the file once. Without a usable file the list starts empty.
func (k *knownMembers) load() {
	if k.loaded {
		return
	}
	k.loaded = true
	k.members, k.saved = map[string]knownMember{}, map[string]int64{}
	k.leaving = map[string]time.Time{}
	dir, err := iotools.CreateOakestraStateDir()
	if err != nil {
		logger.ErrorLogger("p2p: known members: %v", err)
		return
	}
	var list knownList
	data, err := os.ReadFile(filepath.Join(dir, knownFileName))
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err == nil {
		err = json.Unmarshal(data, &list)
	}
	switch {
	case list.Version > knownVersion:
		k.readOnly = true
		logger.ErrorLogger("p2p: %s is from a newer version and is left as it is", knownFileName)
	case err != nil:
		logger.ErrorLogger("p2p: %s cannot be read, starting a new list: %v", knownFileName, err)
	default:
		for _, m := range list.Members {
			k.members[m.UUID], k.saved[m.UUID] = m, m.LastSeen
		}
	}
}

// save writes the list if it changed.
func (k *knownMembers) save() {
	k.bound()
	if !k.dirty || k.readOnly {
		return
	}
	dir, err := iotools.CreateOakestraStateDir()
	if err == nil {
		var data []byte
		if data, err = json.Marshal(k.list()); err == nil {
			err = iotools.WriteFileAtomic(filepath.Join(dir, knownFileName), data, 0o600)
		}
	}
	if err != nil {
		logger.ErrorLogger("p2p: could not store the known members: %v", err)
		return
	}
	k.dirty = false
	for uuid, m := range k.members {
		k.saved[uuid] = m.LastSeen
	}
}

func (k *knownMembers) bound() {
	extra := len(k.members) - maxKnownMembers
	if extra <= 0 {
		return
	}
	oldest := k.list().Members
	slices.SortFunc(oldest, func(a, b knownMember) int { return cmp.Compare(a.LastSeen, b.LastSeen) })
	for _, m := range oldest[:extra] {
		delete(k.members, m.UUID)
	}
	k.dirty = true
}

func (k *knownMembers) list() knownList {
	list := knownList{Version: knownVersion}
	for _, m := range k.members {
		list.Members = append(list.Members, m)
	}
	return list
}

// snapshot returns a copy of the list.
func (k *knownMembers) snapshot() []knownMember {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.load()
	return k.list().Members
}

// seen records a member this node sees right now. hostname, arch and instances are
// kept from before where nothing is given (nil instances).
func (k *knownMembers) seen(now time.Time, uuid, addr, hostname, arch string, instances []apiNodeInstance) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.load()
	if at, leaving := k.leaving[uuid]; leaving && now.Sub(at) < ForgetGrace {
		return
	}
	m, known := k.members[uuid]
	before := m
	m.UUID, m.LastSeen = uuid, now.Unix()
	m.Addr = cmp.Or(addr, m.Addr)
	m.Hostname, m.Arch = cmp.Or(hostname, m.Hostname), cmp.Or(arch, m.Arch)
	if instances != nil {
		m.Instances = instances
	}
	k.members[uuid] = m
	if !known || m.Addr != before.Addr || m.Hostname != before.Hostname || m.Arch != before.Arch ||
		!slices.Equal(m.Instances, before.Instances) || m.LastSeen-k.saved[uuid] >= int64(lastSeenPrecision.Seconds()) {
		k.dirty = true
	}
}

// forget drops a node that said it is leaving the network.
func (k *knownMembers) forget(uuid string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.load()
	k.leaving[uuid] = time.Now()
	k.remove(uuid)
	k.save()
}

// dropRevoked removes the members that have been revoked.
func (k *knownMembers) dropRevoked(revoked map[string]string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.load()
	for uuid := range revoked {
		k.remove(uuid)
	}
	k.save()
}

func (k *knownMembers) remove(uuid string) {
	if _, known := k.members[uuid]; known {
		delete(k.members, uuid)
		k.dirty = true
	}
}

// dropInstance removes an instance that was removed from the network.
func (k *knownMembers) dropInstance(job string, instance int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.load()
	for uuid, m := range k.members {
		kept := slices.DeleteFunc(slices.Clone(m.Instances), func(i apiNodeInstance) bool {
			return i.ServiceID == job && i.InstanceNumber == instance
		})
		if len(kept) != len(m.Instances) {
			m.Instances, k.dirty = kept, true
			k.members[uuid] = m
		}
	}
	k.save()
}

func (k *knownMembers) get(uuid string) (knownMember, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.load()
	m, ok := k.members[uuid]
	return m, ok
}

// describe keeps what a recorded member said about itself.
func (k *knownMembers) describe(uuid, hostname, arch string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.load()
	m, ok := k.members[uuid]
	if !ok {
		return
	}
	before := m
	m.Hostname, m.Arch = cmp.Or(hostname, m.Hostname), cmp.Or(arch, m.Arch)
	if m.Hostname != before.Hostname || m.Arch != before.Arch {
		k.members[uuid], k.dirty = m, true
	}
}

// noteFingerprint keeps the certificate fingerprint a recorded member was first seen
// announcing: any member can announce another one under its name later.
func (k *knownMembers) noteFingerprint(uuid, fingerprint string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.load()
	if m, ok := k.members[uuid]; ok && m.Fingerprint == "" {
		m.Fingerprint, k.dirty = fingerprint, true
		k.members[uuid] = m
	}
}

// ownFingerprint is the certificate a member announced, or "" if another node has the
// same one: revoking it would lock that node out.
func (c *Controller) ownFingerprint(m knownMember) string {
	others := map[string][]string{}
	creds, _ := LoadCreds()
	for uuid, fp := range creds.Roster {
		others[fp] = append(others[fp], uuid)
	}
	entries, _ := c.nm.Services()
	for _, e := range entries {
		if e.JobName == RosterJobName {
			others[e.Meta] = append(others[e.Meta], e.NodeUUID)
		}
	}
	for _, known := range c.known.snapshot() {
		others[known.Fingerprint] = append(others[known.Fingerprint], known.UUID)
	}
	if slices.ContainsFunc(others[m.Fingerprint], func(uuid string) bool { return uuid != m.UUID }) {
		return ""
	}
	return m.Fingerprint
}

// removeKnownMembers deletes the stored list.
func removeKnownMembers() {
	if dir, err := iotools.CreateOakestraStateDir(); err == nil {
		_ = os.Remove(filepath.Join(dir, knownFileName))
	}
}

// hostedInstances returns the instances the registry entries say each node hosts.
func hostedInstances(entries []RegistryEntry) map[string][]apiNodeInstance {
	hosted := map[string][]apiNodeInstance{}
	for _, e := range entries {
		if strings.HasPrefix(e.JobName, "__") {
			continue
		}
		for _, inst := range e.Instances {
			hosted[e.NodeUUID] = append(hosted[e.NodeUUID], apiNodeInstance{
				ServiceID: e.JobName, InstanceNumber: inst.InstanceNumber, Status: inst.Status,
			})
		}
	}
	for _, instances := range hosted {
		slices.SortFunc(instances, func(a, b apiNodeInstance) int {
			return cmp.Or(cmp.Compare(a.ServiceID, b.ServiceID), cmp.Compare(a.InstanceNumber, b.InstanceNumber))
		})
	}
	return hosted
}

// refreshKnownMembers records who is here and what each hosts. It asks no member.
func (c *Controller) refreshKnownMembers() {
	c.known.update.Lock()
	defer c.known.update.Unlock()
	members, err := c.nm.Members()
	if err != nil {
		return
	}
	entries, err := c.nm.Services()
	if err != nil {
		return
	}
	hosted := hostedInstances(entries)
	creds, _ := LoadCreds()
	c.known.dropRevoked(creds.Revoked)
	for _, m := range members {
		if _, revoked := creds.Revoked[m.UUID]; revoked || m.UUID == c.NodeUUID {
			continue
		}
		instances := hosted[m.UUID]
		if instances == nil {
			instances = []apiNodeInstance{}
		}
		c.known.seen(time.Now(), m.UUID, m.Addr, "", "", instances)
	}
	for _, e := range entries {
		if e.JobName == RosterJobName && e.Meta != "" {
			c.known.noteFingerprint(e.NodeUUID, e.Meta)
		}
	}
	c.known.mu.Lock()
	defer c.known.mu.Unlock()
	c.known.load()
	c.known.save()
}

// memberDeparted keeps what a member that has just dropped out was hosting.
func (c *Controller) memberDeparted(uuid string, lost []RegistryEntry) {
	c.known.update.Lock()
	defer c.known.update.Unlock()
	if _, known := c.known.get(uuid); !known {
		return
	}
	instances := hostedInstances(lost)[uuid]
	if instances == nil {
		instances = []apiNodeInstance{}
	}
	c.known.seen(time.Now(), uuid, "", "", "", instances)
	c.known.mu.Lock()
	defer c.known.mu.Unlock()
	c.known.dirty = true
	c.known.save()
}

// absentNodes returns the known members that are not among present, as unreachable
// nodes. An instance that runs elsewhere by now, or waits to be placed again, is not
// listed with them.
func (c *Controller) absentNodes(present map[string]bool, hosted map[string][]apiNodeInstance) []apiNode {
	type instance struct {
		job    string
		number int
	}
	elsewhere := map[instance]bool{}
	for uuid, instances := range hosted {
		if present[uuid] {
			for _, i := range instances {
				elsewhere[instance{i.ServiceID, i.InstanceNumber}] = true
			}
		}
	}
	creds, _ := LoadCreds()
	nodes := []apiNode{}
	var details map[string]serviceDetail
	// the latest sighting first: an instance two absent members had is listed with it
	absent := c.known.snapshot()
	slices.SortFunc(absent, func(a, b knownMember) int {
		return cmp.Or(cmp.Compare(b.LastSeen, a.LastSeen), cmp.Compare(a.UUID, b.UUID))
	})
	for _, m := range absent {
		if _, revoked := creds.Revoked[m.UUID]; revoked || present[m.UUID] || m.UUID == c.NodeUUID {
			continue
		}
		if details == nil {
			details = c.serviceDetails()
		}
		instances := slices.DeleteFunc(slices.Clone(m.Instances), func(i apiNodeInstance) bool {
			key := instance{i.ServiceID, i.InstanceNumber}
			listed := elsewhere[key] || slices.Contains(details[i.ServiceID].Pending, i.InstanceNumber)
			elsewhere[key] = true
			return listed
		})
		if instances == nil {
			instances = []apiNodeInstance{}
		}
		nodes = append(nodes, apiNode{
			NodeID: m.UUID, Address: MemberInfo{Addr: m.Addr}.IP(), Status: NodeUnreachable,
			Hostname: m.Hostname, Architecture: m.Arch, LastSeen: m.LastSeen,
			Error:          "not in the network since " + time.Unix(m.LastSeen, 0).UTC().Format(time.RFC3339),
			Virtualization: []string{}, CSIDrivers: []string{}, Instances: instances,
		})
	}
	return nodes
}

type forgetRequest struct {
	NodeUUID string `json:"node_uuid"`
}

// forgetHandler receives a member's word that it is leaving the network. It is taken
// only from that member: the certificate of the connection has to be the one of the
// node it names. Removing another node is what revoking is for.
func (c *Controller) forgetHandler(w http.ResponseWriter, r *http.Request) {
	var req forgetRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !nodeUUIDPattern.MatchString(req.NodeUUID) {
		http.Error(w, "node_uuid required", http.StatusBadRequest)
		return
	}
	if !c.sentBy(r, req.NodeUUID) {
		http.Error(w, "only a node itself can say that it is leaving", http.StatusForbidden)
		return
	}
	if req.NodeUUID != c.NodeUUID {
		c.known.forget(req.NodeUUID)
	}
	w.WriteHeader(http.StatusOK)
}

// sentBy says whether the request came over a connection with the node's certificate:
// the one rostered at its admission, else the one it was first seen with, else the one
// it announces.
func (c *Controller) sentBy(r *http.Request, nodeUUID string) bool {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return false
	}
	creds, _ := LoadCreds()
	want := creds.Roster[nodeUUID]
	if want == "" {
		m, _ := c.known.get(nodeUUID)
		want = m.Fingerprint
	}
	if want == "" {
		entries, err := c.nm.Services()
		if err != nil {
			return false
		}
		for _, e := range entries {
			if e.JobName == RosterJobName && e.NodeUUID == nodeUUID {
				want = e.Meta
			}
		}
	}
	return want != "" && Fingerprint(r.TLS.PeerCertificates[0].Raw) == want
}

// leaveHandler (local CLI entry) tells every member that this node is leaving the
// network on purpose, so that they do not list it as unreachable. Best effort.
func (c *Controller) leaveHandler(w http.ResponseWriter, r *http.Request) {
	// only this node's own CLI, which connects with this node's certificate
	if !c.sentBy(r, c.NodeUUID) {
		http.Error(w, "only this node can say that it is leaving", http.StatusForbidden)
		return
	}
	members, err := c.nm.Members()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	var report LeaveReport
	for _, m := range members {
		if m.UUID == c.NodeUUID {
			continue
		}
		report.Members++
		if err := c.postPeer(m, "/ctrl/forget", forgetRequest{NodeUUID: c.NodeUUID}, nil); err != nil {
			logger.ErrorLogger("p2p: could not tell %s that this node is leaving: %v", m.UUID, err)
			continue
		}
		report.Told++
	}
	if report.Members > 0 && report.Told == 0 {
		http.Error(w, "no member could be told that this node is leaving", http.StatusBadGateway)
		return
	}
	writeJSON(w, report)
}

// LeaveReport says how many of the other members were told that this node is leaving.
type LeaveReport struct {
	Told    int `json:"told"`
	Members int `json:"members"`
}
