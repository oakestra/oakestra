package model

import "net/netip"

// LocalSocketPath is the default path for the NetManager Unix socket.
const LocalSocketPath = "/etc/netmanager/netmanager.sock"

// LegacyAttachmentNetwork is reserved for keys derived from legacy HTTP requests.
const LegacyAttachmentNetwork = "oakestra-legacy"

// AttachmentKey identifies one container interface on a network, independently
// of the container's PID or Oakestra service name.
type AttachmentKey struct {
	NetworkName string `json:"networkName"`
	ContainerID string `json:"containerID"`
	IfName      string `json:"ifName"`
}

type ServiceRef struct {
	Name           string `json:"name"`
	InstanceNumber int    `json:"instanceNumber"`
}

type PortMapping struct {
	HostPort      int    `json:"hostPort"`
	ContainerPort int    `json:"containerPort"`
	Protocol      string `json:"protocol"`
}

// AttachRequest describes how to attach an existing container network
// namespace. NetNSPath must be absolute. PortMappings is optional.
type AttachRequest struct {
	Key          AttachmentKey `json:"key"`
	NetNSPath    string        `json:"netnsPath"`
	Service      ServiceRef    `json:"service"`
	PortMappings []PortMapping `json:"portMappings,omitempty"`
}

// DetachRequest identifies an attachment by key. Cleanup does not require
// the container's PID or a live network namespace.
type DetachRequest struct {
	Key AttachmentKey `json:"key"`
}

type AttachedInterface struct {
	Name string `json:"name"`
	MAC  string `json:"mac"`
}

type AssignedAddress struct {
	Address netip.Prefix `json:"address"`
	Gateway netip.Addr   `json:"gateway"`
}

type AttachmentRoute struct {
	Destination netip.Prefix `json:"destination"`
	Gateway     netip.Addr   `json:"gateway"`
}

// AttachResult describes both ends of the link. Addresses and routes belong
// to ContainerInterface.
type AttachResult struct {
	HostInterface      AttachedInterface `json:"hostInterface"`
	ContainerInterface AttachedInterface `json:"containerInterface"`
	Addresses          []AssignedAddress `json:"addresses"`
	Routes             []AttachmentRoute `json:"routes"`
}
