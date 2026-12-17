package resolver

import (
	"NetManager/TableEntryCache"
	"NetManager/logger"
	"NetManager/model"
	"NetManager/mqtt"
	"NetManager/scope"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"
)

// ServiceLookup is the result of resolving a Service IP on the packet path.
// Entries is empty on a miss; Resolving is then a channel that closes when
// the background resolution finishes, or nil if the caller should just drop
// the packet. Generation is the table generation Entries was read under, so
// a cached route tagged with the same generation is still current.
type ServiceLookup struct {
	Entries    []TableEntryCache.TableEntry
	Generation uint64
	Resolving  <-chan struct{}
}

// Query is one Service IP lookup on the packet path: which local service is
// asking, and for which address.
type Query struct {
	// Src is the namespace IP the packet left from. A Service IP only resolves
	// for a service deployed on this node; anything else gets no answer.
	Src netip.Addr
	Dst netip.Addr
	// Established says the packet continues an exchange the other side
	// started, so it may be answered at the caller's instance address even
	// where this service could not open a connection to it.
	Established bool
}

// Resolver takes netip.Addr rather than net.IP because the packet parser
// already produces netip.Addr, and converting back would allocate per packet.
type Resolver interface {
	// GetTableEntryByServiceIP starts a background resolution on a miss
	// instead of blocking (see resolveServiceIPOnce).
	// Only the instances the asking service is allowed to reach are returned.
	GetTableEntryByServiceIP(q Query) ServiceLookup
	// GetInstanceIP resolves just the instance address, not the whole table
	// entry, since copying a TableEntry per packet dominated the outgoing path.
	GetInstanceIP(addr netip.Addr, version uint8) (netip.Addr, bool)
	// TableGeneration lets the datapath tell whether a cached route is still
	// current without consulting the table itself.
	TableGeneration() uint64
	// AdmitCaller decides whether a packet that arrived through the tunnel
	// from the instance address caller may open an exchange with the local
	// service at namespace address local. Like GetTableEntryByServiceIP it
	// never blocks: a caller it does not know yet is resolved in the background.
	AdmitCaller(caller, local netip.Addr) Admission
}

// Admission is the answer to AdmitCaller. When Allowed is false and Resolving
// is not nil, the caller is still being looked up: the channel closes when
// that finishes, and asking again then gives the final answer.
type Admission struct {
	Allowed   bool
	Resolving <-chan struct{}
}

// LocalDeployments decouples the MQTT interest bookkeeping below from the
// host/namespace management that actually tracks deployments.
type LocalDeployments interface {
	IsServiceDeployed(job string) bool
}

// ServiceResolver resolves Service IPs, Namespace IPs and Instance IPs on the
// packet path against the local translation table, kicking off background MQTT
// table queries on a miss.
type ServiceResolver struct {
	translationTable TableEntryCache.TableManager
	deployments      LocalDeployments
	// guards pendingResolves and failedServiceIPs, both lazily created
	resolveLock      sync.Mutex
	pendingResolves  map[netip.Addr]chan struct{} // ServiceIP -> closed when its in-flight resolution finishes
	failedServiceIPs map[netip.Addr]time.Time     // ServiceIP -> when resolution last failed
	// nil selects the real MQTT round trip; tests substitute a stub
	tableQuery func(netip.Addr) ([]TableEntryCache.TableEntry, error)
	// nil registers through MQTT; tests substitute a recorder instead
	interestRegistrar func(string)
}

// New builds a ServiceResolver. deployments may be nil in tests that don't exercise MQTT interest bookkeeping.
func New(deployments LocalDeployments) *ServiceResolver {
	return &ServiceResolver{
		translationTable: TableEntryCache.NewTableManager(),
		deployments:      deployments,
	}
}

// IsServiceDeployed lets ServiceResolver satisfy mqtt's interest-registration
// interface directly; reports false rather than panicking if deployments is nil.
func (r *ServiceResolver) IsServiceDeployed(job string) bool {
	if r.deployments == nil {
		return false
	}
	return r.deployments.IsServiceDeployed(job)
}

// GetTableEntriesOnNode performs a search in the local ServiceCache for entries with the NodeIp of this node
func (r *ServiceResolver) GetTableEntriesOnNode() []TableEntryCache.TableEntry {
	ip := net.ParseIP(model.NetConfig.NodePublicAddress)
	return r.translationTable.SearchByNodeIp(ip)
}

// rate-limits retries against a ServiceIP that just failed to resolve, so a
// sustained stream of packets to an unresolvable VIP doesn't start a fresh
// MQTT round trip on every packet
const negativeResolveCacheTTL = 2 * time.Second

// caps in-flight table queries; each blocks up to 5s on MQTT, so an unbounded
// scan of the (large, especially in IPv6) proxy subnetwork would otherwise
// spawn one goroutine and broker request per destination
const maxConcurrentResolves = 32

// caps the negative cache so a scan can't grow it without bound
const maxFailedServiceIPs = 1024

// GetTableEntryByServiceIP searches the local table for the instances behind
// q.Dst that q.Src may reach. When there are none it starts resolution in the
// background instead of blocking here, because this runs on the single
// outgoing-packet goroutine and resolution needs an MQTT round trip. The
// returned channel signals completion so the caller can hold the packet and
// retry.
//
// A table that knows the address but nothing reachable behind it is resolved
// again as well: the same address can belong to another service outside the
// caller's reach, and the one inside it may simply not be loaded yet.
func (r *ServiceResolver) GetTableEntryByServiceIP(q Query) ServiceLookup {
	src, known := r.translationTable.SearchByNsIP(q.Src)
	if !known {
		return ServiceLookup{}
	}
	if lookup := r.reachable(&src, q); len(lookup.Entries) > 0 {
		lookup.Entries[0].Touch() // keep the job's MQTT interest from expiring
		return lookup
	}
	return ServiceLookup{Resolving: r.resolveServiceIPOnce(q.Dst, func() bool {
		return len(r.reachable(&src, q).Entries) > 0
	})}
}

// AdmitCaller is the receiving node's half of visibility. The calling node's
// proxy already refuses to route what the rules forbid, but that only holds
// while every node runs an unmodified proxy; this check catches one that does
// not apply the rules. It is no defence against a member that forges packets:
// the caller is identified by the packet's source address, which whoever holds
// the network secret can set at will.
//
// A packet for a namespace address no local service holds is not this check's
// business and is let through. A caller that cannot be identified, because its
// instance address resolves to nothing, is refused.
func (r *ServiceResolver) AdmitCaller(caller, local netip.Addr) Admission {
	callee, hosted := r.translationTable.SearchByNsIP(local)
	if !hosted || !r.translationTable.IsLocal(&callee) {
		return Admission{Allowed: true}
	}
	if from, known := r.callerAt(caller); known {
		return Admission{Allowed: scope.Allowed(from.Identity(), from.Visibility, callee.Identity(), callee.Visibility)}
	}
	return Admission{Resolving: r.resolveServiceIPOnce(caller, func() bool {
		_, known := r.callerAt(caller)
		return known
	})}
}

// callerAt returns the instance that sends from the given instance address.
func (r *ServiceResolver) callerAt(instance netip.Addr) (TableEntryCache.TableEntry, bool) {
	entries, _ := r.translationTable.SearchByServiceIP(instance)
	for i := range entries {
		if entries[i].HasInstanceAddr(instance) {
			return entries[i], true
		}
	}
	return TableEntryCache.TableEntry{}, false
}

func (r *ServiceResolver) reachable(src *TableEntryCache.TableEntry, q Query) ServiceLookup {
	table, generation := r.translationTable.SearchByServiceIP(q.Dst)
	return ServiceLookup{Entries: Reachable(src, table, q), Generation: generation}
}

// Reachable returns the candidates src may send this packet to. It hands
// candidates back untouched when all of them qualify, the usual case, and
// never modifies it.
func Reachable(src *TableEntryCache.TableEntry, candidates []TableEntryCache.TableEntry, q Query) []TableEntryCache.TableEntry {
	// Replicas of one job share one verdict and sit next to each other, so
	// the rules are evaluated once per job rather than once per replica.
	var job string
	var allowed bool
	srcIdentity := src.Identity()
	permits := func(dst *TableEntryCache.TableEntry) bool {
		if dst.JobName != job || job == "" {
			job = dst.JobName
			allowed = scope.Allowed(srcIdentity, src.Visibility, dst.Identity(), dst.Visibility)
		}
		return allowed || (q.Established && dst.HasInstanceAddr(q.Dst))
	}
	for i := range candidates {
		if permits(&candidates[i]) {
			continue
		}
		reachable := append([]TableEntryCache.TableEntry(nil), candidates[:i]...)
		for j := i + 1; j < len(candidates); j++ {
			if permits(&candidates[j]) {
				reachable = append(reachable, candidates[j])
			}
		}
		return reachable
	}
	return candidates
}

// resolveServiceIPOnce starts background resolution for key and returns a
// channel closed once it finishes. Returns nil (caller should drop the
// packet) if a recent attempt already failed or too many are in flight. An
// attempt that loads the address but leaves answered false counts as failed:
// the caller still has nowhere to send, and must not ask again per packet.
func (r *ServiceResolver) resolveServiceIPOnce(key netip.Addr, answered func() bool) <-chan struct{} {
	r.resolveLock.Lock()

	if done, ok := r.pendingResolves[key]; ok {
		r.resolveLock.Unlock()
		return done
	}

	if failedAt, ok := r.failedServiceIPs[key]; ok {
		if time.Since(failedAt) < negativeResolveCacheTTL {
			r.resolveLock.Unlock()
			return nil
		}
	}

	if len(r.pendingResolves) >= maxConcurrentResolves {
		r.resolveLock.Unlock()
		return nil
	}

	if r.pendingResolves == nil {
		r.pendingResolves = make(map[netip.Addr]chan struct{})
	}
	done := make(chan struct{})
	r.pendingResolves[key] = done
	r.resolveLock.Unlock()

	go func() {
		failed := r.resolveServiceIP(key) != nil || !answered()

		r.resolveLock.Lock()
		delete(r.pendingResolves, key)
		if failed {
			r.rememberFailureLocked(key)
		} else {
			delete(r.failedServiceIPs, key)
		}
		r.resolveLock.Unlock()

		close(done)
	}()

	return done
}

// rememberFailureLocked records a failed resolution, sweeping expired entries
// first and dropping the map wholesale if it's still full afterwards.
func (r *ServiceResolver) rememberFailureLocked(key netip.Addr) {
	if r.failedServiceIPs == nil {
		r.failedServiceIPs = make(map[netip.Addr]time.Time)
	}

	if len(r.failedServiceIPs) >= maxFailedServiceIPs {
		now := time.Now()
		for k, failedAt := range r.failedServiceIPs {
			if now.Sub(failedAt) >= negativeResolveCacheTTL {
				delete(r.failedServiceIPs, k)
			}
		}
		if len(r.failedServiceIPs) >= maxFailedServiceIPs {
			r.failedServiceIPs = make(map[netip.Addr]time.Time)
		}
	}

	r.failedServiceIPs[key] = time.Now()
}

// resolveServiceIP performs the blocking table query and populates the
// translation table. Must only run off the packet path. Every failure to
// resolve addr must be returned as an error, not just logged: the caller
// uses it to decide whether to arm the negative cache.
func (r *ServiceResolver) resolveServiceIP(addr netip.Addr) error {
	entryList, err := r.queryTable(addr)
	if err != nil {
		return err
	}
	if len(entryList) < 1 {
		return fmt.Errorf("table query for %s returned no instances", addr)
	}

	// An address that is only unique among the services that can see each
	// other may come back with more than one job behind it. Validate them all
	// before touching the table: ReplaceJobEntries displaces whatever holds the
	// claimed namespace IPs, so install-then-reject would take a working route
	// down with it. A well-formed response can still resolve the wrong address
	// for a job.
	var jobs []string
	byJob := make(map[string][]TableEntryCache.TableEntry)
	for _, entry := range entryList {
		if _, seen := byJob[entry.JobName]; !seen {
			jobs = append(jobs, entry.JobName)
		}
		byJob[entry.JobName] = append(byJob[entry.JobName], entry)
	}
	for _, job := range jobs {
		if !resolvesServiceIP(byJob[job], addr) {
			return fmt.Errorf("table query for %s resolved job %s but not that address", addr, job)
		}
		for _, entry := range byJob[job] {
			if !TableEntryCache.IsValid(entry) {
				return fmt.Errorf("table query for %s returned an invalid entry for job %s", addr, job)
			}
		}
	}
	for _, job := range jobs {
		if err := r.translationTable.ReplaceJobEntries(job, byJob[job]); err != nil {
			return err
		}
		r.registerInterest(job)
	}
	r.registerInterest(addr.String()) // avoid re-querying this address too
	return nil
}

func (r *ServiceResolver) registerInterest(target string) {
	if r.interestRegistrar != nil {
		r.interestRegistrar(target)
		return
	}
	mqtt.MqttRegisterInterest(target, r)
}

// resolvesServiceIP reports whether any entry actually advertises addr as one
// of its Service IPs.
func resolvesServiceIP(entries []TableEntryCache.TableEntry, addr netip.Addr) bool {
	for i := range entries {
		for _, sip := range entries[i].ServiceIP {
			if a, ok := TableEntryCache.AddrFromIP(sip.Address); ok && a == addr {
				return true
			}
			if a, ok := TableEntryCache.AddrFromIP(sip.Address_v6); ok && a == addr {
				return true
			}
		}
	}
	return false
}

func (r *ServiceResolver) queryTable(addr netip.Addr) ([]TableEntryCache.TableEntry, error) {
	if r.tableQuery != nil {
		return r.tableQuery(addr)
	}
	return tableQueryByIP(addr)
}

// GetInstanceIP Given a NamespaceIP finds the instance address identifying that
// service instance, in the requested address family. This search is local
// because the networking component MUST have all the entries for the local
// deployed services.
func (r *ServiceResolver) GetInstanceIP(addr netip.Addr, version uint8) (netip.Addr, bool) {
	return r.translationTable.SearchInstanceIPByNsIP(addr, version)
}

// TableGeneration returns the translation table's current generation. Takes
// no lock since it runs on every packet; see TableManager.Generation.
func (r *ServiceResolver) TableGeneration() uint64 {
	return r.translationTable.Generation()
}

// RefreshServiceTable force a table query refresh for a service
func (r *ServiceResolver) RefreshServiceTable(jobname string) {
	logger.DebugLogger().Printf("Requested table query refresh for %s", jobname)
	entryList, err := tableQueryByJobName(jobname, true)
	if err != nil {
		logger.ErrorLogger().Printf("Table query refresh for %s failed: %v", jobname, err)
		return
	}
	if err := r.translationTable.ReplaceJobEntries(jobname, entryList); err != nil {
		logger.ErrorLogger().Println(err)
	}
}

func (r *ServiceResolver) RemoveServiceEntries(jobname string) {
	err := r.translationTable.RemoveByJobName(jobname)
	if err != nil {
		logger.ErrorLogger().Printf("CRITICAL-ERROR: %v", err)
	}
}

// RemoveNsIPEntry removes the translation table entry that owns ip. Used by
// the container/unikernel teardown paths.
func (r *ServiceResolver) RemoveNsIPEntry(ip net.IP) error {
	return r.translationTable.RemoveByNsip(ip)
}
