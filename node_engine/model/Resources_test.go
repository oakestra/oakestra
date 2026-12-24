package model

import (
	"encoding/json"
	"errors"
	"go_node_engine/util/netusage"
	"testing"
)

// The entry of jobs/resources as it was before traffic.
const resourcesWithoutTraffic = `{"cpu_percent":"1.500000","memory_percent":"2.000000","disk":"10",` +
	`"logs":"l","job_name":"a.b.c.d","virtualization":"docker","instance":0,"status":"RUNNING"`

func testResources() Resources {
	return Resources{
		Cpu: "1.500000", Memory: "2.000000", Disk: "10", Logs: "l",
		Sname: "a.b.c.d", Runtime: "docker", Status: SERVICE_RUNNING,
	}
}

func TestResourcesTraffic(t *testing.T) {
	cases := []struct {
		name    string
		traffic netusage.Traffic
		err     error
		want    string
	}{
		{name: "unknown", err: errors.New("no interface"), want: resourcesWithoutTraffic + `}`},
		{
			name:    "measured",
			traffic: netusage.Traffic{In: 1200, Out: 0, Since: 1700000000000},
			want: resourcesWithoutTraffic +
				`,"network_in_bytes":"1200","network_out_bytes":"0","network_since":"1700000000000"}`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resources := testResources()
			resources.SetTraffic(c.traffic, c.err)

			got, err := json.Marshal(resources)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
		})
	}
}
