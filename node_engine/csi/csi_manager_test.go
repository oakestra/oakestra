package csi

import (
	"go_node_engine/model"
	"testing"
)

func TestVolumeContextReservedKeysOverwriteUserConfig(t *testing.T) {
	service := model.Service{Sname: "app.ns.web.ns", Instance: 2}
	vol := model.VolumeRequest{Config: map[string]string{
		"secrets":              "db-password",
		"oakestra.io/job-name": "other.tenant.job.ns",
		"oakestra.io/instance": "0",
		"oakestra.io/node-id":  "spoofed",
	}}

	got := volumeContext(service, vol, "node-1")

	want := map[string]string{
		"secrets":              "db-password",
		"oakestra.io/job-name": "app.ns.web.ns",
		"oakestra.io/instance": "2",
		"oakestra.io/node-id":  "node-1",
	}
	if len(got) != len(want) {
		t.Fatalf("context = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("context[%q] = %q, want %q", k, got[k], v)
		}
	}
	if vol.Config["oakestra.io/job-name"] != "other.tenant.job.ns" {
		t.Error("volumeContext must not modify the service's own config")
	}
}
