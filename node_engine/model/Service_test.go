package model

import (
	"encoding/json"
	"testing"
)

// What a worker reports about a service to its cluster.
func TestResourcesSentToClusterAreUnchanged(t *testing.T) {
	got, err := json.Marshal(Resources{Cpu: "1.5", Memory: "4096", Disk: "1", Logs: "l", Sname: "s", Runtime: "docker", Instance: 1, Status: "RUNNING"})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"cpu_percent":"1.5","memory_percent":"4096","disk":"1","logs":"l","job_name":"s","virtualization":"docker","instance":1,"status":"RUNNING"}`
	if string(got) != want {
		t.Errorf("resources = %s\nwant       %s", got, want)
	}
}
