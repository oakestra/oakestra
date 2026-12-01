// Package containercni integrates NodeEngine's containerd runtime with the
// oakestra-cni binary. It translates task metadata and SLA port mappings into
// CNI inputs and uses the same attachment key for ADD and DEL. The binary
// calls NetManager over its Unix socket to attach or detach the Oakestra
// overlay.
package containercni

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/containernetworking/cni/pkg/invoke"
	"github.com/containernetworking/cni/pkg/types"
)

const (
	pluginName = "oakestra-cni"
	pluginPath = "/opt/cni/bin/" + pluginName

	// CommandTimeout gives the plugin's 30-second HTTP request time to return
	// an error.
	CommandTimeout = 35 * time.Second
)

// Plugin holds the executable and Unix socket selected at worker startup.
type Plugin struct {
	path       string // path of the cni executable
	socketPath string // path of the socket for NetManager communication
}

// NewPlugin checks that the worker can invoke the plugin
func NewPlugin(socketPath string) (*Plugin, error) {
	if !filepath.IsAbs(socketPath) {
		return nil, fmt.Errorf("container CNI requires an absolute NetManager socket path")
	}
	path, err := exec.LookPath(pluginPath)
	if err != nil {
		return nil, fmt.Errorf("container CNI requires an executable at %s: %w", pluginPath, err)
	}
	return &Plugin{path: path, socketPath: socketPath}, nil
}

// networkConfig is the CNI plugin configuration sent as JSON on stdin.
// socketPath is an Oakestra extension that selects the NetManager Unix socket.
type networkConfig struct {
	CNIVersion    string `json:"cniVersion"`
	Name          string `json:"name"`
	Type          string `json:"type"`
	SocketPath    string `json:"socketPath"`
	RuntimeConfig struct {
		PortMappings []portMapping `json:"portMappings,omitempty"`
	} `json:"runtimeConfig"`
}

// portMapping is one entry in the CNI portMappings, passed under
// runtimeConfig.portMappings.
type portMapping struct {
	HostPort      int    `json:"hostPort"`
	ContainerPort int    `json:"containerPort"`
	Protocol      string `json:"protocol"`
}

// Attachment runs CNI ADD and DEL for one container interface. The struct
// stores the network name, container ID, and interface name. Both ADD and DEL
// need this information
type Attachment struct {
	path   string
	config []byte
	args   invoke.Args
}

func (p *Plugin) NewAttachment(id string, pid uint32, serviceName string, instance int, ports string) (*Attachment, error) {
	// CNI uses ; delimited key=value;key2=value pairs in CNI_ARGS, so we need
	// to ensure the values dont have ; or = in them.
	// https://github.com/containernetworking/cni/blob/3f51e8803ebbdba0ebeed735b42137e4c7302403/SPEC.md#section-2-execution-protocol
	// https://github.com/containernetworking/cni/blob/v1.3.1/pkg/types/args.go#L73-L88
	if strings.ContainsAny(serviceName, ";=") {
		return nil, fmt.Errorf("service name contains characters not representable in CNI_ARGS")
	}
	mappings, err := parsePortMappings(ports)
	if err != nil {
		return nil, err
	}
	conf := networkConfig{CNIVersion: "1.0.0", Name: "oakestra", Type: pluginName, SocketPath: p.socketPath}
	conf.RuntimeConfig.PortMappings = mappings
	data, err := json.Marshal(conf)
	if err != nil {
		return nil, err
	}
	return &Attachment{
		path:   p.path,
		config: data,
		args: invoke.Args{
			ContainerID: id,
			IfName:      "eth0",
			NetNS:       fmt.Sprintf("/proc/%d/ns/net", pid),
			Path:        filepath.Dir(p.path),
			PluginArgs: [][2]string{
				{"OakestraServiceName", serviceName},
				{"OakestraInstanceNumber", strconv.Itoa(instance)},
			},
		},
	}, nil
}

// Add attaches the network and returns the decoded CNI result.
func (a *Attachment) Add(ctx context.Context) (types.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, CommandTimeout)
	defer cancel()
	args := a.args
	args.Command = "ADD"
	return invoke.ExecPluginWithResult(ctx, a.path, a.config, &args, nil)
}

// Del detaches by key; NetManager does not need the task namespace or service
// arguments.
func (a *Attachment) Del(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, CommandTimeout)
	defer cancel()
	args := a.args
	args.Command = "DEL"
	args.NetNS = ""
	args.PluginArgs = nil
	return invoke.ExecPluginWithoutResult(ctx, a.path, a.config, &args, nil)
}

// parsePortMappings translates the SLA's legacy host[:container][/protocol]
// entries to the CNI portMappings capability (defaulting to TCP and the host port).
func parsePortMappings(ports string) ([]portMapping, error) {
	if ports == "" {
		return nil, nil
	}
	var mappings []portMapping
	for entry := range strings.SplitSeq(ports, ";") {
		pair, protocol, hasProtocol := strings.Cut(entry, "/")
		if !hasProtocol {
			protocol = "tcp"
		}
		host, container, hasContainer := strings.Cut(pair, ":")
		if !hasContainer {
			container = host
		}
		hostPort, hostErr := strconv.Atoi(host)
		containerPort, containerErr := strconv.Atoi(container)
		if hostErr != nil || containerErr != nil || hostPort < 0 || hostPort > 65535 ||
			containerPort < 0 || containerPort > 65535 || (protocol != "tcp" && protocol != "udp") {
			return nil, fmt.Errorf("invalid port mapping %q", entry)
		}
		mappings = append(mappings, portMapping{HostPort: hostPort, ContainerPort: containerPort, Protocol: protocol})
	}
	return mappings, nil
}
