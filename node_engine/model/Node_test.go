package model

import (
	"encoding/json"
	"go_node_engine/config"
	"testing"
)

// The node is what a worker sends to its cluster, on registration and with every update.
// The cluster reads "memory" as the memory that is available.
func TestNodeSentToClusterIsUnchanged(t *testing.T) {
	node := Node{
		Id: "id", Host: "host", Ip: "10.0.0.1", Port: "3000", SystemInfo: map[string]string{"a": "b"},
		CpuUsage: 1.5, CpuCores: 4, CpuArch: "amd64", MemoryUsed: 75, MemoryMB: 16384,
		DiskInfo: map[string]string{"/": "10"}, NetworkInfo: map[string]string{},
		GpuDriver: "-", GpuUsage: 2, GpuCores: 1, GpuTemp: 40, GpuMemUsage: 3, GpuTotMem: 8192,
		GpuVramFree: []float64{8000}, Technology: []config.RuntimeType{CONTAINER_RUNTIME},
		SupportedAddons: []AddonType{}, CSIDrivers: []config.CSIDriverType{},
		OverlaySocket: "/s", MemoryTotalMB: 65536,
	}
	want := `{"id":"id","host":"host","ip":"10.0.0.1","port":"3000","system_info":{"a":"b"},"cpu_percent":1.5,` +
		`"vcpus":4,"architecture":"amd64","memory_percent":75,"memory":16384,"disk_info":{"/":"10"},"network_info":{},` +
		`"gpu_driver":"-","gpu_percent":2,"vgpus":1,"gpu_temp":40,"vram_percent":3,"vram":8192,"gpu_vram_free":[8000],` +
		`"virtualization":["docker"],"supported_addons":[],"csi_drivers":[],"Overlay":false,"OverlaySocket":"/s",` +
		`"LogDirectory":"","NetManagerPort":0,"ClusterAddress":""}`

	got, err := json.Marshal(node)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("node = %s\nwant   %s", got, want)
	}
}
