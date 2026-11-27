package resolver

import (
	"NetManager/TableEntryCache"
	"NetManager/events"
	mqttifce "NetManager/mqtt"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

func resolvableEntry(job, vip string) TableEntryCache.TableEntry {
	return TableEntryCache.TableEntry{
		JobName:          job,
		Appname:          "app",
		Appns:            "ns",
		Servicename:      "svc",
		Servicenamespace: "svcns",
		Instancenumber:   0,
		Cluster:          0,
		Nodeip:           net.ParseIP("10.0.0.1"),
		Nodeport:         50103,
		Nsip:             net.ParseIP("10.19.1.1"),
		Nsipv6:           net.ParseIP("fc00::1"),
		ServiceIP: []TableEntryCache.ServiceIP{{
			IpType:     TableEntryCache.RoundRobin,
			Address:    net.ParseIP(vip),
			Address_v6: net.ParseIP("fdff::1"),
		}},
	}
}

// callerNsIP is the namespace IP of the local service the lookups in these tests
// come from: a Service IP only resolves for a service deployed on this node.
const callerNsIP = "10.19.9.9"

func addCaller(t testing.TB, r *ServiceResolver) {
	t.Helper()
	caller := resolvableEntry("app.ns.caller.svcns", "10.30.200.1")
	caller.Servicename = "caller"
	caller.Nsip = net.ParseIP(callerNsIP)
	caller.Nsipv6 = net.ParseIP("fc00::99")
	if err := r.translationTable.Add(caller); err != nil {
		t.Fatal(err)
	}
}

// answered stands in for a caller whose lookup the resolution satisfied.
func answered() bool { return true }

func fromCaller(dst netip.Addr) Query {
	return Query{Src: netip.MustParseAddr(callerNsIP), Dst: dst}
}

// an unresolved query must return an error, or the negative cache never arms
// and every packet burst restarts a blocking MQTT round trip
func TestUnresolvedQueryIsAFailure(t *testing.T) {
	const vip = "10.30.9.9"
	addr := netip.MustParseAddr(vip)

	for name, query := range map[string]func(netip.Addr) ([]TableEntryCache.TableEntry, error){
		"query failed": func(netip.Addr) ([]TableEntryCache.TableEntry, error) {
			return nil, errors.New("mqtt timeout")
		},
		"empty response": func(netip.Addr) ([]TableEntryCache.TableEntry, error) {
			return nil, nil
		},
		"invalid entries": func(netip.Addr) ([]TableEntryCache.TableEntry, error) { //nolint:unparam // must match the tableQuery signature
			bad := resolvableEntry("job", vip)
			bad.Nodeip = nil
			return []TableEntryCache.TableEntry{bad}, nil
		},
		"response for a different address": func(netip.Addr) ([]TableEntryCache.TableEntry, error) { //nolint:unparam // must match the tableQuery signature
			return []TableEntryCache.TableEntry{resolvableEntry("job", "10.30.1.1")}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := &ServiceResolver{
				translationTable: TableEntryCache.NewTableManager(),
				tableQuery:       query,
			}

			if err := r.resolveServiceIP(addr); err == nil {
				t.Fatal("resolveServiceIP reported success for an address it did not resolve")
			}

			<-r.resolveServiceIPOnce(addr, answered)
			r.resolveLock.Lock()
			_, remembered := r.failedServiceIPs[addr]
			r.resolveLock.Unlock()
			if !remembered {
				t.Error("the failed resolution was not recorded in the negative cache")
			}

			if again := r.resolveServiceIPOnce(addr, answered); again != nil {
				t.Error("a second resolution was started inside the negative-cache TTL")
			}
		})
	}
}

func TestNegativeCacheExpires(t *testing.T) {
	addr := netip.MustParseAddr("10.30.9.9")
	r := &ServiceResolver{
		translationTable: TableEntryCache.NewTableManager(),
		tableQuery: func(netip.Addr) ([]TableEntryCache.TableEntry, error) {
			return nil, errors.New("mqtt timeout")
		},
	}

	<-r.resolveServiceIPOnce(addr, answered)
	if r.resolveServiceIPOnce(addr, answered) != nil {
		t.Fatal("expected the negative cache to suppress an immediate retry")
	}

	r.resolveLock.Lock()
	r.failedServiceIPs[addr] = time.Now().Add(-2 * negativeResolveCacheTTL)
	r.resolveLock.Unlock()

	done := r.resolveServiceIPOnce(addr, answered)
	if done == nil {
		t.Fatal("expected a retry once the negative-cache TTL had passed")
	}
	<-done
}

// The proxy replay tests cover what happens after Resolving closes; this one
// covers the resolver side: sharing one in-flight query and installing the
// full response so later lookups hit the local cache.
func TestSuccessfulLookupInstallsAndReusesResolvedEntries(t *testing.T) {
	const (
		job = "app.ns.svc.svcns"
		vip = "10.30.9.9"
	)
	addr := netip.MustParseAddr(vip)
	events.Delete(job)
	t.Cleanup(func() { events.Delete(job) })

	firstEntry := resolvableEntry(job, vip)
	secondEntry := resolvableEntry(job, vip)
	secondEntry.Instancenumber = 1
	secondEntry.Nsip = net.ParseIP("10.19.1.2")
	secondEntry.Nsipv6 = net.ParseIP("fc00::2")

	queryStarted := make(chan struct{}, 1)
	releaseQuery := make(chan struct{})
	interests := make(chan string, 64)
	var queries atomic.Int32
	r := &ServiceResolver{
		translationTable: TableEntryCache.NewTableManager(),
		tableQuery: func(got netip.Addr) ([]TableEntryCache.TableEntry, error) {
			if got != addr {
				t.Errorf("queried %s; want %s", got, addr)
			}
			queries.Add(1)
			select {
			case queryStarted <- struct{}{}:
			default:
			}
			<-releaseQuery
			return []TableEntryCache.TableEntry{firstEntry, secondEntry}, nil
		},
		interestRegistrar: func(target string) {
			interests <- target
		},
	}

	addCaller(t, r)

	first := r.GetTableEntryByServiceIP(fromCaller(addr))
	if len(first.Entries) != 0 || first.Resolving == nil {
		t.Fatalf("cold lookup = %+v; want no entries and an in-flight resolution", first)
	}
	select {
	case <-queryStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the table query to start")
	}

	// A burst behind the same cold VIP must join the existing query rather than
	// starting one MQTT round trip per packet.
	for i := 0; i < 16; i++ {
		lookup := r.GetTableEntryByServiceIP(fromCaller(addr))
		if lookup.Resolving != first.Resolving {
			t.Fatalf("lookup %d received a different resolution channel", i)
		}
	}
	if got := queries.Load(); got != 1 {
		t.Fatalf("started %d table queries for one Service IP; want 1", got)
	}

	close(releaseQuery)
	select {
	case <-first.Resolving:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the successful resolution")
	}

	activity := events.GetOrCreate(job)
	if idle := activity.IdleFor(); idle != time.Duration(1<<63-1) {
		t.Fatalf("activity was touched before the first cache hit: idle for %v", idle)
	}
	lookup := r.GetTableEntryByServiceIP(fromCaller(addr))
	if lookup.Resolving != nil {
		t.Error("a resolved lookup still reports an in-flight query")
	}
	if len(lookup.Entries) != 2 {
		t.Fatalf("installed %d entries; want the complete 2-entry response", len(lookup.Entries))
	}
	if lookup.Generation == 0 {
		t.Error("resolved entries were returned without a table generation")
	}
	if got := queries.Load(); got != 1 {
		t.Errorf("cache hit started another table query; total queries = %d", got)
	}
	if activity.IdleFor() == time.Duration(1<<63-1) {
		t.Error("the cache hit did not touch the job activity tracker")
	}

	for i, want := range []string{job, vip} {
		select {
		case got := <-interests:
			if got != want {
				t.Errorf("interest %d registered for %q; want %q", i, got, want)
			}
		default:
			t.Fatalf("interest %d for %q was not registered", i, want)
		}
	}
	select {
	case extra := <-interests:
		t.Errorf("unexpected extra interest registered for %q", extra)
	default:
	}
}

// a rejected response must not displace the existing route sharing its namespace IP
func TestWrongAddressResponseLeavesTableUntouched(t *testing.T) {
	const wantedVIP = "10.30.9.9"

	good := resolvableEntry("goodjob", "10.30.1.1")

	r := &ServiceResolver{
		translationTable: TableEntryCache.NewTableManager(),
		tableQuery: func(netip.Addr) ([]TableEntryCache.TableEntry, error) {
			// valid response, but for a different job and a different Service IP than asked
			return []TableEntryCache.TableEntry{resolvableEntry("otherjob", "10.30.2.2")}, nil
		},
	}
	if err := r.translationTable.Add(good); err != nil {
		t.Fatal(err)
	}

	if err := r.resolveServiceIP(netip.MustParseAddr(wantedVIP)); err == nil {
		t.Fatal("expected an error for a response that does not resolve the requested address")
	}

	if got := len(r.translationTable.SearchByJobName("goodjob")); got != 1 {
		t.Errorf("the rejected response displaced the existing route: goodjob has %d entries, want 1", got)
	}
	if got := len(r.translationTable.SearchByJobName("otherjob")); got != 0 {
		t.Errorf("the rejected response was installed anyway: otherjob has %d entries, want 0", got)
	}
	if entries, _ := r.translationTable.SearchByServiceIP(netip.MustParseAddr("10.30.1.1")); len(entries) != 1 {
		t.Errorf("the existing route is no longer resolvable: %d entries", len(entries))
	}
}

// One address can stand for different services in parts of the system that
// cannot see each other, so a query may return several jobs. Each is installed,
// and each caller is handed only the one it may reach.
func TestAddressSharedByTwoJobsResolvesPerCaller(t *testing.T) {
	const vip = "10.30.9.9"
	mine := resolvableEntry("app.ns.svc.svcns", vip)
	theirs := resolvableEntry("other.ns.svc.svcns", vip)
	theirs.Appname = "other"
	theirs.Nsip = net.ParseIP("10.19.1.2")
	theirs.Nsipv6 = net.ParseIP("fc00::2")
	r := &ServiceResolver{
		translationTable: TableEntryCache.NewTableManager(),
		tableQuery: func(netip.Addr) ([]TableEntryCache.TableEntry, error) {
			return []TableEntryCache.TableEntry{mine, theirs}, nil
		},
		interestRegistrar: func(string) {},
	}
	addCaller(t, r)

	if err := r.resolveServiceIP(netip.MustParseAddr(vip)); err != nil {
		t.Fatal(err)
	}
	for _, job := range []string{mine.JobName, theirs.JobName} {
		if got := len(r.translationTable.SearchByJobName(job)); got != 1 {
			t.Errorf("%s has %d entries; want 1", job, got)
		}
	}
	lookup := r.GetTableEntryByServiceIP(fromCaller(netip.MustParseAddr(vip)))
	if len(lookup.Entries) != 1 || lookup.Entries[0].JobName != mine.JobName {
		t.Fatalf("caller in app \"app\" resolved %+v; want only its own app's service", lookup.Entries)
	}
}

// A job in the response that does not advertise the queried address makes the
// whole response suspect; none of it is installed.
func TestJobNotAdvertisingTheAddressRejectsTheResponse(t *testing.T) {
	r := &ServiceResolver{
		translationTable: TableEntryCache.NewTableManager(),
		tableQuery: func(netip.Addr) ([]TableEntryCache.TableEntry, error) {
			first := resolvableEntry("jobone", "10.30.9.9")
			second := resolvableEntry("jobtwo", "10.30.7.7")
			second.Nsip = net.ParseIP("10.19.1.2")
			return []TableEntryCache.TableEntry{first, second}, nil
		},
	}

	if err := r.resolveServiceIP(netip.MustParseAddr("10.30.9.9")); err == nil {
		t.Fatal("expected an error for a job that does not advertise the address")
	}
	if got := len(r.translationTable.SearchByJobName("jobone")); got != 0 {
		t.Errorf("a malformed response was partially installed: jobone has %d entries", got)
	}
}

// A service outside the caller's reach is not resolved for it, and the caller
// is not allowed to restart the table query on every packet.
func TestUnreachableServiceIsNotResolved(t *testing.T) {
	const vip = "10.30.9.9"
	var queries atomic.Int32
	foreign := resolvableEntry("other.ns.svc.svcns", vip)
	foreign.Appname = "other"
	r := &ServiceResolver{
		translationTable: TableEntryCache.NewTableManager(),
		tableQuery: func(netip.Addr) ([]TableEntryCache.TableEntry, error) {
			queries.Add(1)
			return []TableEntryCache.TableEntry{foreign}, nil
		},
		interestRegistrar: func(string) {},
	}
	addCaller(t, r)
	query := fromCaller(netip.MustParseAddr(vip))

	first := r.GetTableEntryByServiceIP(query)
	if first.Resolving == nil {
		t.Fatal("a cold lookup must start a resolution")
	}
	<-first.Resolving
	if again := r.GetTableEntryByServiceIP(query); len(again.Entries) != 0 || again.Resolving != nil {
		t.Fatalf("lookup after a denied resolution = %+v; want nothing and no new resolution", again)
	}
	if got := queries.Load(); got != 1 {
		t.Errorf("ran %d table queries; want 1", got)
	}

	// Unless the packet answers a caller, and only at that caller's own address.
	query.Established = true
	if lookup := r.GetTableEntryByServiceIP(query); len(lookup.Entries) != 0 {
		t.Error("an established exchange reached a shared service address it has no visibility of")
	}
	foreign.ServiceIP = append(foreign.ServiceIP, TableEntryCache.ServiceIP{
		IpType: TableEntryCache.InstanceNumber, Address: net.ParseIP("10.30.9.10"), Address_v6: net.ParseIP("fdff::910"),
	})
	if err := r.translationTable.ReplaceJobEntries(foreign.JobName, []TableEntryCache.TableEntry{foreign}); err != nil {
		t.Fatal(err)
	}
	query.Dst = netip.MustParseAddr("10.30.9.10")
	if lookup := r.GetTableEntryByServiceIP(query); len(lookup.Entries) != 1 {
		t.Error("an answer to a caller's instance address was refused")
	}
	query.Established = false
	if lookup := r.GetTableEntryByServiceIP(query); len(lookup.Entries) != 0 {
		t.Error("a new connection to an instance address outside the caller's reach was allowed")
	}
}

func queryInstance(number int, vip string) mqttifce.ServiceInstance {
	return mqttifce.ServiceInstance{
		InstanceNumber: number,
		NamespaceIp:    fmt.Sprintf("10.19.1.%d", number+1),
		NamespaceIpv6:  fmt.Sprintf("fc00::%x", number+1),
		HostIp:         "10.0.0.1",
		HostPort:       50103,
		ServiceIp:      []mqttifce.Sip{{Type: "RR", Address: vip, Address_v6: "fdff::1"}},
	}
}

func queryResponse(instances ...mqttifce.ServiceInstance) mqttifce.TableQueryResponse {
	return mqttifce.TableQueryResponse{JobName: "app.ns.svc.svcns", InstanceList: instances}
}

func parsedQuery(response mqttifce.TableQueryResponse) func(netip.Addr) ([]TableEntryCache.TableEntry, error) {
	return func(netip.Addr) ([]TableEntryCache.TableEntry, error) {
		return responseParser(response)
	}
}

// one bad instance must not cost the job its healthy ones
func TestInvalidInstanceDoesNotBlockTheRest(t *testing.T) {
	const vip = "10.30.9.9"
	bad := queryInstance(0, vip)
	bad.HostIp = ""

	r := &ServiceResolver{
		translationTable:  TableEntryCache.NewTableManager(),
		interestRegistrar: func(string) {},
		tableQuery:        parsedQuery(queryResponse(bad, queryInstance(1, vip))),
	}

	if err := r.resolveServiceIP(netip.MustParseAddr(vip)); err != nil {
		t.Fatalf("a response with a valid instance was rejected: %v", err)
	}
	entries := r.translationTable.SearchByJobName("app.ns.svc.svcns")
	if len(entries) != 1 || entries[0].Instancenumber != 1 {
		t.Errorf("want only the valid instance installed, got %+v", entries)
	}
}

// skipping the invalid entry must not let the query pass as a success: addr
// would stay unresolved with the negative cache unarmed
func TestAddressOnlyOnInvalidInstanceIsAFailure(t *testing.T) {
	const wantedVIP = "10.30.9.9"
	bad := queryInstance(1, wantedVIP)
	bad.HostIp = ""

	r := &ServiceResolver{
		translationTable:  TableEntryCache.NewTableManager(),
		interestRegistrar: func(string) {},
		tableQuery:        parsedQuery(queryResponse(queryInstance(0, "10.30.1.1"), bad)),
	}

	if err := r.resolveServiceIP(netip.MustParseAddr(wantedVIP)); err == nil {
		t.Fatal("expected an error when only an invalid instance advertises the address")
	}
	if got := len(r.translationTable.SearchByJobName("app.ns.svc.svcns")); got != 0 {
		t.Errorf("the failed query installed %d entries", got)
	}
}

func TestResponseWithNoValidInstanceIsAnError(t *testing.T) {
	bad := queryInstance(0, "10.30.9.9")
	bad.HostIp = ""
	if _, err := responseParser(queryResponse(bad)); err == nil {
		t.Fatal("expected an error, an empty result would wipe the job's routes")
	}
}

func TestEmptyResponseMeansNoInstances(t *testing.T) {
	entries, err := responseParser(queryResponse())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("got %d entries from an empty response", len(entries))
	}
}

// localCallee is a service hosted on this node, and remoteCaller one hosted
// elsewhere that sends from the instance address 10.20.0.9.
func admissionFixture(t *testing.T, callerApp string, known bool) (*ServiceResolver, netip.Addr, netip.Addr) {
	t.Helper()
	callee := resolvableEntry("app.ns.svc.svcns", "10.30.1.1")
	caller := resolvableEntry(callerApp+".ns.cli.svcns", "10.30.1.2")
	caller.Appname, caller.Servicename = callerApp, "cli"
	caller.Nodeip, caller.Nsip, caller.Nsipv6 = net.ParseIP("10.0.0.2"), net.ParseIP("10.19.1.7"), net.ParseIP("fc00::7")
	caller.ServiceIP = append(caller.ServiceIP, TableEntryCache.ServiceIP{
		IpType: TableEntryCache.InstanceNumber, Address: net.ParseIP("10.20.0.9"), Address_v6: net.ParseIP("fdff::9"),
	})
	r := &ServiceResolver{
		translationTable: TableEntryCache.NewTableManager(),
		tableQuery: func(netip.Addr) ([]TableEntryCache.TableEntry, error) {
			return []TableEntryCache.TableEntry{caller}, nil
		},
		interestRegistrar: func(string) {},
	}
	r.SetLocalNode(net.ParseIP("10.0.0.1"))
	if err := r.translationTable.Add(callee); err != nil {
		t.Fatal(err)
	}
	if known {
		if err := r.translationTable.Add(caller); err != nil {
			t.Fatal(err)
		}
	}
	return r, netip.MustParseAddr("10.20.0.9"), netip.MustParseAddr("10.19.1.1")
}

func TestAdmitCallerAppliesTheCalleesVisibility(t *testing.T) {
	r, caller, local := admissionFixture(t, "app", true)
	if admission := r.AdmitCaller(caller, local); !admission.Allowed {
		t.Error("a caller of the same app was refused")
	}
	r, caller, local = admissionFixture(t, "other", true)
	if admission := r.AdmitCaller(caller, local); admission.Allowed || admission.Resolving != nil {
		t.Errorf("a caller of another app: %+v; want a plain refusal", admission)
	}
	// Nothing hosted here at that address: not a question of visibility.
	if admission := r.AdmitCaller(caller, netip.MustParseAddr("10.19.1.200")); !admission.Allowed {
		t.Error("a packet for an address no local service holds was refused")
	}
}

// A caller this node has never routed to is looked up, not refused outright.
func TestAdmitCallerResolvesAnUnknownCaller(t *testing.T) {
	r, caller, local := admissionFixture(t, "app", false)
	first := r.AdmitCaller(caller, local)
	if first.Allowed || first.Resolving == nil {
		t.Fatalf("unknown caller: %+v; want a lookup in flight", first)
	}
	select {
	case <-first.Resolving:
	case <-time.After(time.Second):
		t.Fatal("the lookup never finished")
	}
	if admission := r.AdmitCaller(caller, local); !admission.Allowed {
		t.Error("the caller was still refused after it resolved")
	}
}
