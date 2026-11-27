package p2p

import (
	"encoding/json"
	"go_node_engine/internal/store"
	"go_node_engine/logger"
	"go_node_engine/model"
	"net/netip"
	"sort"
	"strings"
)

// Addresses are handed out by whichever node creates a service or hosts an instance,
// with nobody to ask. What keeps them from clashing is, in this order:
//
//   - a node looks at what it already knows before it picks an address;
//   - every node announces the blocks it allocates from, and two nodes on the same
//     block part ways, so that after the first exchange they cannot pick the same
//     address even at the same moment;
//   - whatever still slips through - both of the above need the two nodes to have heard
//     of each other, which a partition prevents - is found afterwards and repaired: the
//     younger of two holders of an address moves to a new one.
//
// Every node applies the same rules to the same registry, so they agree on who moves
// without coordinating.
//
// How far an address has to be unique depends on its range. A global address
// (an instance address, or the address of a service every app may reach) must be
// unique in the whole network. A service address must be unique within its app's
// group: the apps connected to it through "shared" visibility rules, directly or
// through other apps. One rule is enough to connect two apps, whichever side declares it.

// BlocksJobName is the reserved registry job name carrying each member's block claims.
const BlocksJobName = "__blocks__"

// appOf returns the "appname.appns" part of a job name.
func appOf(jobName string) string {
	parts := strings.SplitN(jobName, ".", 3)
	if len(parts) < 2 {
		return jobName
	}
	return parts[0] + "." + parts[1]
}

// appGroups partitions apps into groups whose services may see each other.
type appGroups struct {
	parent map[string]string
}

func newAppGroups() *appGroups {
	return &appGroups{parent: map[string]string{}}
}

func (g *appGroups) find(app string) string {
	root, known := g.parent[app]
	if !known {
		g.parent[app] = app
		return app
	}
	if root == app {
		return app
	}
	root = g.find(root)
	g.parent[app] = root
	return root
}

func (g *appGroups) link(a, b string) {
	if rootA, rootB := g.find(a), g.find(b); rootA != rootB {
		g.parent[rootA] = rootB
	}
}

// linkJob connects a job's app with every app its visibility shares with.
func (g *appGroups) linkJob(jobName string, visibility model.Visibility) {
	app := appOf(jobName)
	g.find(app)
	for _, rule := range []model.VisibilityRule{visibility.Inbound, visibility.Outbound} {
		for _, other := range rule.Apps {
			g.link(app, other)
		}
	}
}

func (g *appGroups) same(a, b string) bool {
	return a == b || g.find(a) == g.find(b)
}

// members lists the apps of app's group, app included.
func (g *appGroups) members(app string) []string {
	members := []string{app}
	for other := range g.parent {
		if other != app && g.same(app, other) {
			members = append(members, other)
		}
	}
	sort.Strings(members)
	return members
}

// holder is one user of an address: a service as a whole (instance -1), or one instance
// of a service on one node.
type holder struct {
	job       string
	instance  int
	node      string
	createdAt int64
	address   string
}

// keeps reports whether a keeps an address b also holds. The service created first
// keeps it; the rest of the comparison only makes the answer the same on every node.
func (a holder) keeps(b holder) bool {
	if a.createdAt != b.createdAt {
		return a.createdAt < b.createdAt
	}
	if a.job != b.job {
		return a.job < b.job
	}
	if a.instance != b.instance {
		return a.instance < b.instance
	}
	return a.node <= b.node
}

// serviceAddress is what the network currently says about a service's own address.
type serviceAddress struct {
	holder
	epoch int
}

// addressView is everything a node knows about who holds which address.
type addressView struct {
	groups    *appGroups
	services  map[string]serviceAddress // by job name
	instances []holder
	claims    map[string]BlockClaims // by node UUID
	// firstHost is, per job, the node hosting its lowest instance number: the one node
	// that gives the service a new address when it has to move.
	firstHost map[string]holder
}

// seeService records one sighting of a service's address. Sightings can disagree while
// a new address spreads: the higher epoch is the newer decision, and of two addresses
// chosen for the same epoch the smaller one wins everywhere.
func (v *addressView) seeService(job DeployableService) {
	v.groups.linkJob(job.JobName, job.Service.Visibility)
	if job.RRIP == "" {
		return
	}
	seen := serviceAddress{
		holder: holder{job: job.JobName, instance: -1, createdAt: job.CreatedAt, address: job.RRIP},
		epoch:  job.RREpoch,
	}
	if current, known := v.services[job.JobName]; known && !newerAddress(seen.epoch, seen.address, current.epoch, current.address) {
		return
	}
	v.services[job.JobName] = seen
}

// newerAddress reports whether address a, chosen in epochA, supersedes address b.
func newerAddress(epochA int, a string, epochB int, b string) bool {
	if epochA != epochB {
		return epochA > epochB
	}
	return a < b
}

// addressView builds the view from the registry, the custody records held here (which
// is where services nobody hosts yet are known from) and extra, services about to be
// created.
func (c *Controller) addressView(entries []RegistryEntry, extra []DeployableService) *addressView {
	view := &addressView{
		groups:    newAppGroups(),
		services:  map[string]serviceAddress{},
		claims:    map[string]BlockClaims{},
		firstHost: map[string]holder{},
	}
	for _, e := range entries {
		if e.JobName == BlocksJobName {
			var claims BlockClaims
			if json.Unmarshal([]byte(e.Meta), &claims) == nil {
				view.claims[e.NodeUUID] = claims
			}
			continue
		}
		if strings.HasPrefix(e.JobName, "__") || len(e.Instances) == 0 {
			continue
		}
		job := DeployableService{JobName: e.JobName, CreatedAt: e.CreatedAt, RREpoch: e.RREpoch}
		job.Service.Visibility = e.Visibility
		for _, inst := range e.Instances {
			here := holder{job: e.JobName, instance: inst.InstanceNumber, node: e.NodeUUID, createdAt: e.CreatedAt}
			if first, known := view.firstHost[e.JobName]; !known || here.keeps(first) {
				view.firstHost[e.JobName] = here
			}
			for _, sip := range inst.ServiceIP {
				switch sip.Type {
				case "RR":
					job.RRIP = sip.Address
				case "InstanceNumber":
					here.address = sip.Address
				}
			}
			if here.address != "" {
				view.instances = append(view.instances, here)
			}
		}
		view.seeService(job)
	}
	for _, rec := range LoadCustody() {
		view.seeService(rec.Job)
	}
	for _, job := range extra {
		view.groups.linkJob(job.JobName, job.Service.Visibility)
	}
	return view
}

// linkClash looks for two services holding the same service address that v puts in one
// group although before, the view without the services about to be created, kept
// them apart. Creating those services would make one address mean two things to
// whoever can now see both, and there is no way to fix that without taking a running
// service's address away.
func (v *addressView) linkClash(before *addressView) (first, second, address string, found bool) {
	byAddress := map[string][]string{}
	for job, service := range v.services {
		byAddress[service.address] = append(byAddress[service.address], job)
	}
	for addr, jobs := range byAddress {
		sort.Strings(jobs)
		for i, a := range jobs {
			for _, b := range jobs[i+1:] {
				appA, appB := appOf(a), appOf(b)
				if v.groups.same(appA, appB) && !before.groups.same(appA, appB) {
					return a, b, addr, true
				}
			}
		}
	}
	return "", "", "", false
}

// holderOf returns the other service or instance already holding the address a
// service asks for, in the scope where that address has to be unique.
func (v *addressView) holderOf(job DeployableService, global bool) (string, bool) {
	for _, rival := range v.rivals(holder{job: job.JobName, instance: -1, address: job.RRIP}, global) {
		return rival.job, true
	}
	return "", false
}

// serviceTaken reports which service addresses are in use by the group of app.
func (v *addressView) serviceTaken(app string) func(address string) bool {
	return func(address string) bool {
		for job, service := range v.services {
			if service.address == address && v.groups.same(app, appOf(job)) {
				return true
			}
		}
		return false
	}
}

// globalTaken reports which global addresses are in use anywhere.
func (v *addressView) globalTaken() func(address string) bool {
	used := map[string]bool{}
	for _, instance := range v.instances {
		used[instance.address] = true
	}
	for _, service := range v.services {
		used[service.address] = true
	}
	return func(address string) bool { return used[address] }
}

// rivals returns the other holders of an address a holder clashes with. A global
// address clashes with any other use of it; a service address only with a service the
// holder's group can see.
func (v *addressView) rivals(h holder, global bool) []holder {
	var rivals []holder
	for job, service := range v.services {
		if job == h.job || service.address != h.address {
			continue
		}
		if global || v.groups.same(appOf(h.job), appOf(job)) {
			rivals = append(rivals, service.holder)
		}
	}
	if global {
		for _, instance := range v.instances {
			if instance.address == h.address && (instance.job != h.job || instance.instance != h.instance || instance.node != h.node) {
				rivals = append(rivals, instance)
			}
		}
	}
	return rivals
}

// mustMove reports whether a holder has to give its address up to one of its rivals.
func (v *addressView) mustMove(h holder, global bool) (holder, bool) {
	for _, rival := range v.rivals(h, global) {
		if !h.keeps(rival) {
			return rival, true
		}
	}
	return holder{}, false
}

// globalTakenNow is globalTaken on a fresh view, for callers that have none at hand.
func (c *Controller) globalTakenNow() func(address string) bool {
	entries, _ := c.nm.Services()
	return c.addressView(entries, nil).globalTaken()
}

// reconcileAddresses applies the rules above to everything this node holds.
func (c *Controller) reconcileAddresses() {
	entries, err := c.nm.Services()
	if err != nil {
		return
	}
	view := c.addressView(entries, nil)
	c.adoptServiceAddresses(view)
	c.resolveBlockClaims(view)
	c.resolveServiceClashes(view)
	c.resolveInstanceClashes(view)
	c.announceBlocks()
}

// announceBlocks gossips the blocks this node allocates from whenever they changed.
func (c *Controller) announceBlocks() {
	data, err := json.Marshal(c.ipam.Claims())
	if err != nil {
		return
	}
	c.stateMu.Lock()
	unchanged := c.announcedBlocks == string(data)
	c.stateMu.Unlock()
	if unchanged {
		return
	}
	if err := c.nm.Advertise(RegistryEntry{JobName: BlocksJobName, NodeUUID: c.NodeUUID, Meta: string(data)}); err != nil {
		return
	}
	c.stateMu.Lock()
	c.announcedBlocks = string(data)
	c.stateMu.Unlock()
}

// resolveBlockClaims moves this node off every block a node with a lower UUID also
// allocates from. Nothing already handed out changes; the two nodes just stop drawing
// from the same pool.
func (c *Controller) resolveBlockClaims(view *addressView) {
	mine := c.ipam.Claims()

	globalClaimed := func(block string, lowerOnly bool) bool {
		for node, claims := range view.claims {
			if node != c.NodeUUID && claims.Global == block && (!lowerOnly || node < c.NodeUUID) {
				return true
			}
		}
		return false
	}
	if globalClaimed(mine.Global, true) {
		block, err := c.ipam.MoveBlock(globalClaim, func(b netip.Prefix) bool { return !globalClaimed(b.String(), false) })
		if err == nil {
			logger.InfoLogger().Printf("p2p: global block %s is also claimed by a node with a lower UUID — moved to %s", mine.Global, block)
		}
	}

	for app, block := range mine.Service {
		serviceClaimed := func(block string, lowerOnly bool) bool {
			for node, claims := range view.claims {
				if node == c.NodeUUID || (lowerOnly && node > c.NodeUUID) {
					continue
				}
				for other, claimed := range claims.Service {
					if claimed == block && view.groups.same(app, other) {
						return true
					}
				}
			}
			return false
		}
		if !serviceClaimed(block, true) {
			continue
		}
		moved, err := c.ipam.MoveBlock(serviceClaim(app), func(b netip.Prefix) bool { return !serviceClaimed(b.String(), false) })
		if err == nil {
			logger.InfoLogger().Printf("p2p: service block %s for %s is also claimed by a node with a lower UUID — moved to %s", block, app, moved)
		}
	}
}

// localJobs returns the records of the instances hosted here, by job.
func localJobs() map[string][]store.Record {
	records, _ := store.Load()
	jobs := map[string][]store.Record{}
	for _, rec := range records {
		jobs[rec.JobName] = append(jobs[rec.JobName], rec)
	}
	return jobs
}

// adoptServiceAddresses brings what this node holds about each service - the instances
// it hosts and the custody records it keeps - in line with the service's current address.
func (c *Controller) adoptServiceAddresses(view *addressView) {
	for job, records := range localJobs() {
		current, known := view.services[job]
		if !known || !newerAddress(current.epoch, current.address, records[0].RREpoch, records[0].RRip) {
			continue
		}
		c.setServiceAddress(job, records, current.address, current.epoch)
	}
	for _, rec := range LoadCustody() {
		current, known := view.services[rec.Job.JobName]
		if !known || !newerAddress(current.epoch, current.address, rec.Job.RREpoch, rec.Job.RRIP) {
			continue
		}
		c.ipam.Free(appOf(rec.Job.JobName), rec.Job.RRIP)
		rec.Job.RRIP, rec.Job.RREpoch = current.address, current.epoch
		_ = SaveCustody(rec)
	}
}

// setServiceAddress switches the instances of a job hosted here to a new service
// address and advertises it. The old address is released if this node had handed it out.
func (c *Controller) setServiceAddress(job string, records []store.Record, address string, epoch int) {
	for _, rec := range records {
		c.ipam.Free(appOf(job), rec.RRip)
		rec.RRip, rec.RREpoch = address, epoch
		_ = store.Upsert(rec)
	}
	for _, cust := range LoadCustody() {
		if cust.Job.JobName == job {
			cust.Job.RRIP, cust.Job.RREpoch = address, epoch
			_ = SaveCustody(cust)
		}
	}
	c.advertiseJob(job)
}

// resolveServiceClashes gives a service hosted here a new address when a service
// created earlier holds the same one where the two can see each other. Only the node
// hosting the service's lowest instance picks the new address; the others adopt it.
func (c *Controller) resolveServiceClashes(view *addressView) {
	for job, records := range localJobs() {
		service, known := view.services[job]
		if !known || view.firstHost[job].node != c.NodeUUID {
			continue
		}
		global := c.ipam.IsGlobal(service.address)
		rival, move := view.mustMove(service.holder, global)
		if !move {
			continue
		}
		app := appOf(job)
		var address string
		var err error
		if global {
			address, err = c.ipam.AllocGlobal(view.globalTaken())
		} else {
			address, err = c.ipam.AllocService(app, view.groups.members(app), view.serviceTaken(app))
		}
		if err != nil {
			logger.ErrorLogger().Printf("p2p: %s shares %s with %s and no free address is left: %v", job, service.address, rival.job, err)
			continue
		}
		logger.InfoLogger().Printf("p2p: %s shares %s with %s, which was created first — moving to %s", job, service.address, rival.job, address)
		c.setServiceAddress(job, records, address, service.epoch+1)
		view.services[job] = serviceAddress{holder: holder{job: job, instance: -1, createdAt: service.createdAt, address: address}, epoch: service.epoch + 1}
	}
}

// resolveInstanceClashes gives an instance hosted here a new instance address when
// something created earlier holds the same one anywhere in the network.
func (c *Controller) resolveInstanceClashes(view *addressView) {
	records, _ := store.Load()
	for _, rec := range records {
		if rec.InstanceIP == "" {
			continue
		}
		mine := holder{job: rec.JobName, instance: rec.Service.Instance, node: c.NodeUUID, createdAt: rec.CreatedAt, address: rec.InstanceIP}
		rival, move := view.mustMove(mine, true)
		if !move {
			continue
		}
		address, err := c.ipam.AllocGlobal(view.globalTaken())
		if err != nil {
			logger.ErrorLogger().Printf("p2p: %s.%d shares %s with %s and no free address is left: %v", rec.JobName, rec.Service.Instance, rec.InstanceIP, rival.job, err)
			continue
		}
		logger.InfoLogger().Printf("p2p: %s.%d shares instance address %s with %s — moving to %s", rec.JobName, rec.Service.Instance, rec.InstanceIP, rival.job, address)
		c.ipam.Free(appOf(rec.JobName), rec.InstanceIP)
		rec.InstanceIP = address
		_ = store.Upsert(rec)
		view.instances = append(view.instances, holder{job: rec.JobName, instance: rec.Service.Instance, node: c.NodeUUID, createdAt: rec.CreatedAt, address: address})
		c.advertiseJob(rec.JobName)
	}
}
