package p2p

import (
	"encoding/json"
	"go_node_engine/model"
	"go_node_engine/util/netusage"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func usageReading(incarnation uint64, cpu time.Duration, memory uint64) model.Usage {
	return model.Usage{Sname: "app.ns.web.ns", Incarnation: incarnation, CPUTime: &cpu, MemoryBytes: &memory}
}

// The CPU share is the CPU time used between two readings over that of the whole machine.
func TestUsageSampler(t *testing.T) {
	var s usageSampler
	start := time.Now()
	read := func(after time.Duration, readings ...model.Usage) string {
		t.Helper()
		for i := range readings {
			readings[i].At = start.Add(after)
		}
		s.add(readings, 4)
		data, err := json.Marshal(s.current())
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	const memory = `[{"service_id":"app.ns.web.ns","instance_number":0,"memory_bytes":100}]`
	withCPU := func(percent string) string {
		return `[{"service_id":"app.ns.web.ns","instance_number":0,"cpu_percent":` + percent + `,"memory_bytes":100}]`
	}

	for _, step := range []struct {
		name string
		got  string
		want string
	}{
		{"one reading says nothing about the CPU", read(0, usageReading(1, time.Second, 100)), memory},
		{"2 CPU seconds in 5 s on 4 CPUs", read(5*time.Second, usageReading(1, 3*time.Second, 100)), withCPU("10")},
		{"an idle instance uses 0", read(10*time.Second, usageReading(1, 3*time.Second, 100)), withCPU("0")},
		{"another run counts from zero", read(15*time.Second, usageReading(2, 9*time.Second, 100)), memory},
		{"a count that went back", read(20*time.Second, usageReading(2, time.Second, 100)), memory},
		{"no instance left", read(25 * time.Second), `[]`},
		{"an instance that was gone is new", read(30*time.Second, usageReading(2, 2*time.Second, 100)), memory},
	} {
		if step.got != step.want {
			t.Errorf("%s: %s; want %s", step.name, step.got, step.want)
		}
	}
}

// Instances of different runtimes are read at different moments; each share covers the
// time between its own two readings.
func TestUsageSamplerTimesEveryReading(t *testing.T) {
	var s usageSampler
	start := time.Now()
	read := func(name string, after, cpu time.Duration) model.Usage {
		return model.Usage{Sname: name, At: start.Add(after), CPUTime: &cpu}
	}
	s.add([]model.Usage{read("a", 0, 0), read("b", 0, 0)}, 1)
	// b's runtime answered 15 s late
	s.add([]model.Usage{read("a", 5*time.Second, 5*time.Second), read("b", 20*time.Second, 10*time.Second)}, 1)

	got := s.current()
	if len(got) != 2 || got[0].CpuPercent == nil || got[1].CpuPercent == nil || *got[0].CpuPercent != 100 || *got[1].CpuPercent != 50 {
		data, _ := json.Marshal(got)
		t.Errorf("figures = %s; want 100 for a and 50 for b", data)
	}
}

// Traffic is passed on as counted, a zero included, and left out when it was not read.
func TestUsageSamplerPassesTrafficOn(t *testing.T) {
	var s usageSampler
	s.add([]model.Usage{
		{Sname: "a", Traffic: &netusage.Traffic{In: 1234, Out: 0, Since: 1798100000000}},
		{Sname: "b"},
	}, 4)

	data, err := json.Marshal(s.current())
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"service_id":"a","instance_number":0,"network_in_bytes":1234,"network_out_bytes":0,"network_since":1798100000000},` +
		`{"service_id":"b","instance_number":0}]`
	if string(data) != want {
		t.Errorf("figures = %s; want %s", data, want)
	}
}

// Every node's figures appear on the instances listed for that node; what was not
// measured has no field.
func TestApiClustersCarriesUsage(t *testing.T) {
	setTestNode(t)
	idle, memory := 0.0, uint64(268435456)
	sent, since := uint64(0), int64(1798100000000)
	running := []InstanceEntry{{InstanceNumber: 0, Status: StatusRunning}, {InstanceNumber: 1, Status: StatusRunning}}
	c := &Controller{NodeUUID: "self", scheme: "http", peers: http.DefaultClient}
	// a member of an older version, which reports no usage
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"node_uuid":"old","vcpus":4}`))
	}))
	t.Cleanup(old.Close)
	c.ControlPort, _ = strconv.Atoi(old.URL[strings.LastIndex(old.URL, ":")+1:])
	c.nm = fakeNetManager(t,
		[]MemberInfo{{UUID: "self", Addr: "10.0.0.1:7946"}, {UUID: "old", Addr: "127.0.0.1:7946"}},
		[]RegistryEntry{
			{JobName: "app.ns.web.ns", NodeUUID: "self", Instances: running},
			{JobName: "app.ns.db.ns", NodeUUID: "old", Instances: running},
		})
	c.usage.figures = []InstanceUsage{
		{ServiceID: "app.ns.web.ns", InstanceNumber: 0, CpuPercent: &idle, MemoryBytes: &memory,
			NetworkInBytes: &memory, NetworkOutBytes: &sent, NetworkSince: &since},
		// reported by this node, but listed for the other one
		{ServiceID: "app.ns.db.ns", InstanceNumber: 0, MemoryBytes: &memory},
	}

	rec := httptest.NewRecorder()
	c.apiClustersHandler(rec, httptest.NewRequest(http.MethodGet, "/api/clusters/", nil))
	body := rec.Body.String()

	want := `{"service_id":"app.ns.web.ns","instance_number":0,"status":"RUNNING","cpu_percent":0,"memory_bytes":268435456,` +
		`"network_in_bytes":268435456,"network_out_bytes":0,"network_since":1798100000000}`
	for _, part := range []string{
		want,
		`{"service_id":"app.ns.web.ns","instance_number":1,"status":"RUNNING"}`,
		`{"service_id":"app.ns.db.ns","instance_number":0,"status":"RUNNING"}`,
	} {
		if !strings.Contains(body, part) {
			t.Errorf("answer lacks %s:\n%s", part, body)
		}
	}
}

// A node without instances says nothing about usage.
func TestCapacityWithoutInstancesHasNoUsage(t *testing.T) {
	setTestNode(t)
	c := &Controller{NodeUUID: "self"}
	c.usage.add(nil, 4)

	data, err := json.Marshal(c.localCapacity(nil))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"usage"`) {
		t.Errorf("capacity = %s; want no usage", data)
	}
}
