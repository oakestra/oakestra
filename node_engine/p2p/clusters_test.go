package p2p

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The network is reported as one cluster in the root's shape, with its members listed:
// the node that answers with live figures, a member that does not answer as unreachable
// but still with the instances the registry says it hosts.
func TestClustersEndpointReportsTheNetworkAndItsNodes(t *testing.T) {
	setTestNode(t)
	running := []InstanceEntry{{InstanceNumber: 0, Status: "RUNNING"}}
	claims, _ := json.Marshal(BlockClaims{Global: "10.20.5.0/24"})
	c := &Controller{
		NodeUUID:    "self",
		ControlPort: 1, // nothing listens there: "peer" cannot be reached
		scheme:      "http",
		peers:       &http.Client{Timeout: time.Second},
		maintenance: map[string]int64{},
		nm: fakeNetManager(t,
			[]MemberInfo{{UUID: "self", Addr: "10.0.0.1:7946"}, {UUID: "peer", Addr: "127.0.0.1:7946"}},
			[]RegistryEntry{
				{JobName: "app.ns.web.ns", NodeUUID: "self", Instances: running},
				{JobName: "app.ns.db.ns", NodeUUID: "peer", Instances: running},
				{JobName: BlocksJobName, NodeUUID: "self", Meta: string(claims)},
				capsEntry(t, "self", Capabilities{Runtimes: []string{"docker"}}),
			}),
	}

	rec := httptest.NewRecorder()
	c.apiClustersHandler(rec, httptest.NewRequest(http.MethodGet, "/api/clusters/", nil))
	var clusters []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &clusters); err != nil || len(clusters) != 1 {
		t.Fatalf("response %s: %v; want a list with one cluster", rec.Body, err)
	}
	cluster := clusters[0]
	if cluster["_id"] != P2PClusterID || cluster["cluster_name"] != P2PClusterID || cluster["mode"] != "p2p" || cluster["active"] != true {
		t.Errorf("cluster identity: %v", cluster)
	}
	if cluster["active_nodes"] != float64(1) || cluster["total_cpu_cores"] != float64(2) {
		t.Errorf("totals count nodes that did not answer: active_nodes=%v total_cpu_cores=%v", cluster["active_nodes"], cluster["total_cpu_cores"])
	}

	nodes := cluster["nodes"].([]any)
	if len(nodes) != 2 {
		t.Fatalf("%d nodes; want 2", len(nodes))
	}
	peer, self := nodes[0].(map[string]any), nodes[1].(map[string]any)
	if peer["node_id"] != "peer" || peer["status"] != NodeUnreachable || peer["error"] == nil || peer["self"] != false {
		t.Errorf("unreachable member: %v", peer)
	}
	if hosted := peer["instances"].([]any); len(hosted) != 1 || hosted[0].(map[string]any)["service_id"] != "app.ns.db.ns" {
		t.Errorf("an unreachable member must still list what the registry says it hosts: %v", peer["instances"])
	}
	if self["node_id"] != "self" || self["status"] != NodeActive || self["self"] != true || self["address"] != "10.0.0.1" {
		t.Errorf("answering node: %v", self)
	}
	if self["cpu_cores"] != float64(2) || self["address_block"] != "10.20.5.0/24" {
		t.Errorf("answering node figures: %v", self)
	}
	if runtimes := self["virtualization"].([]any); len(runtimes) != 1 {
		t.Errorf("virtualization: %v", runtimes)
	}

	c.maintMu.Lock()
	c.maintenance["self"] = time.Now().Add(time.Hour).Unix()
	c.maintMu.Unlock()
	rec = httptest.NewRecorder()
	c.apiClustersHandler(rec, httptest.NewRequest(http.MethodGet, "/api/clusters/", nil))
	_ = json.Unmarshal(rec.Body.Bytes(), &clusters)
	if status := clusters[0]["nodes"].([]any)[1].(map[string]any)["status"]; status != NodeMaintenance {
		t.Errorf("status of a node in maintenance: %v", status)
	}
}

// Instances point at the one cluster, so a client can join them to it.
func TestInstancesCarryTheClusterID(t *testing.T) {
	c, _, _ := newSingleNodeMesh(t)
	c.DeploySLA([]byte(scalingSLA), false)
	services := c.buildServices(true)
	if len(services) != 1 || len(services[0].InstanceList) != 1 || services[0].InstanceList[0].ClusterID != P2PClusterID {
		t.Errorf("services: %+v", services)
	}
}

// call runs one request against the root-compatible API of a node.
func call(t *testing.T, c *Controller, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	c.portalRouter().ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

// Deleting a service removes all its instances, and deleting an application all its
// services; afterwards neither exists.
func TestServiceAndApplicationCanBeDeleted(t *testing.T) {
	c, _, _ := newSingleNodeMesh(t)
	c.DeploySLA([]byte(scalingSLA), false)
	c.Scale(scalingJob, 2)

	if rec := call(t, c, http.MethodGet, "/api/application/app.ns"); rec.Code != http.StatusOK {
		t.Fatalf("get application: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, c, http.MethodGet, "/api/application/nope.ns"); rec.Code != http.StatusNotFound {
		t.Errorf("get unknown application: %d", rec.Code)
	}
	if rec := call(t, c, http.MethodDelete, "/api/service/"+scalingJob); rec.Code != http.StatusOK {
		t.Fatalf("delete service: %d %s", rec.Code, rec.Body)
	}
	if left := c.instancesOf(scalingJob); len(left) != 0 {
		t.Errorf("instances left after deleting the service: %v", left)
	}
	if rec := call(t, c, http.MethodDelete, "/api/service/"+scalingJob); rec.Code != http.StatusNotFound {
		t.Errorf("deleting a service that is gone: %d", rec.Code)
	}

	c.DeploySLA([]byte(scalingSLA), false)
	if rec := call(t, c, http.MethodDelete, "/api/application/app.ns"); rec.Code != http.StatusOK {
		t.Fatalf("delete application: %d %s", rec.Code, rec.Body)
	}
	if apps := c.buildApplications(); len(apps) != 0 {
		t.Errorf("applications left: %+v", apps)
	}
	if rec := call(t, c, http.MethodDelete, "/api/application/app.ns"); rec.Code != http.StatusNotFound {
		t.Errorf("deleting an application that is gone: %d", rec.Code)
	}
}
