package model

import (
	"errors"
	"go_node_engine/util/netusage"
	"strconv"
)

// VolumeRequest describes a CSI volume that must be mounted for this service.
type VolumeRequest struct {
	// VolumeID is a unique user-defined identifier for the volume claim
	VolumeID string `json:"volume_id"`
	// CSIDriver is the CSI driver name (must match an available CSIDriverType on the node)
	CSIDriver string `json:"csi_driver"`
	// MountPath is the absolute path inside the container where the volume will be bind-mounted
	MountPath string `json:"mount_path"`
	// Config holds driver-specific parameters that are forwarded verbatim to the CSI plugin
	Config map[string]string `json:"config"`
}

// Service is the struct that describes the service
type Service struct {
	JobID           string          `json:"_id"`
	Sname           string          `json:"job_name"`
	Instance        int             `json:"instance_number"`
	Image           string          `json:"image"`
	Commands        []string        `json:"cmd"`
	Env             []string        `json:"environment"`
	Ports           string          `json:"port"`
	Status          string          `json:"status"`
	Runtime         string          `json:"virtualization"`
	Platform        string          `json:"platform"`
	StatusDetail    string          `json:"status_detail"`
	Vtpus           int             `json:"vtpus"`
	Vgpus           int             `json:"vgpus"`
	Vcpus           int             `json:"vcpus"`
	Memory          int             `json:"memory"`
	UnikernelImages []string        `json:"vm_images"`
	Architectures   []string        `json:"arch"`
	Volumes         []VolumeRequest `json:"volumes"`
	Storage         int             `json:"storage"`
	Pid             int
	OneShot         bool `json:"one_shot"`
	Privileged      bool `json:"privileged"`
	// Visibility is who may reach the service and whom it may reach.
	Visibility Visibility `json:"visibility"`
	// Addon is the name of the addon the service is part of, in a p2p network. Its
	// containers get the addon's API socket mounted; see AddonSocketHostDir.
	Addon string `json:"addon,omitempty"`
}

// An addon in a p2p network operates Oakestra through a UNIX socket of its own, which
// the node engine serves and mounts into the addon's containers only. No other
// container has anything to connect to.
const (
	// AddonSocketMount is the directory the socket is in, inside the container.
	AddonSocketMount = "/run/oakestra"
	// AddonSocketName is the socket's file name.
	AddonSocketName = "api.sock"
)

// ErrInstanceNotRunning is returned by a runtime asked to stop an instance it does not
// run, for example a container that already exited or failed to start.
var ErrInstanceNotRunning = errors.New("service not found")

// AddonSocketRoot is the host directory holding one directory per addon.
var AddonSocketRoot = "/run/oakestra/addons"

// AddonSocketHostDir is the host directory mounted into an addon's containers. The
// directory is mounted, not the socket, so the socket can be created again (after a
// node engine restart) without the containers losing it.
func AddonSocketHostDir(addon string) string {
	return AddonSocketRoot + "/" + addon
}

// Resources is the struct that describes the resources
type Resources struct {
	Cpu      string `json:"cpu_percent"`
	Memory   string `json:"memory_percent"`
	Disk     string `json:"disk"`
	Logs     string `json:"logs"`
	Sname    string `json:"job_name"`
	Runtime  string `json:"virtualization"`
	Instance int    `json:"instance"`
	Status   string `json:"status"`
	// Traffic over the overlay network since NetworkSince (unix milliseconds): bytes the
	// instance received and sent. Left out if unknown.
	NetworkInBytes  string `json:"network_in_bytes,omitempty"`
	NetworkOutBytes string `json:"network_out_bytes,omitempty"`
	NetworkSince    string `json:"network_since,omitempty"`
}

// SetTraffic fills in the traffic as netusage reports it. On an error it stays unknown.
func (r *Resources) SetTraffic(traffic netusage.Traffic, err error) {
	if err != nil {
		return
	}
	r.NetworkInBytes = strconv.FormatUint(traffic.In, 10)
	r.NetworkOutBytes = strconv.FormatUint(traffic.Out, 10)
	r.NetworkSince = strconv.FormatInt(traffic.Since, 10)
}

// ServiceStatus is the struct that describes the service status
const (
	SERVICE_CREATING = "CREATING"
	// SERVICE_CREATED means the service was started and is currently running.
	// This status is managed from outside the runtimes.
	SERVICE_CREATED = "CREATED"
	// SERVICE_FAILED means starting the service failed.
	// This status is managed from outside the runtimes.
	SERVICE_FAILED = "FAILED"
	// SERVICE_DEAD means the service exited without being undeployed/stopped
	// and is not a one-shot service or exited with an error.
	// This status managed by the individual runtimes.
	SERVICE_DEAD = "DEAD"
	// SERVICE_COMPLETED means the service exited without being undeployed/stopped
	// and is a one-shot service and exited successfully.
	// This status managed by the individual runtimes.
	SERVICE_COMPLETED = "COMPLETED"
	// SERVICE_UNDEPLOYED means the service was undeployed successfully and is not running anymore.
	// This status is managed from outside the runtimes.
	SERVICE_UNDEPLOYED = "UNDEPLOYED"
	// SERVICE_RUNNING means the service is running normally.
	// This status is reported by the runtimes during periodic resource updates.
	SERVICE_RUNNING = "RUNNING"
	// SERVICE_INSTANTIATION means the worker accepted the deploy and is creating
	// the container. Emitted before Deploy() starts; cleared on completion.
	SERVICE_INSTANTIATION = "INSTANTIATION"
	// SERVICE_UNKNOWN means the runtime could not determine the state of the service.
	// Reported instead of guessing, so the problem stays diagnosable.
	SERVICE_UNKNOWN = "UNKNOWN"
)
