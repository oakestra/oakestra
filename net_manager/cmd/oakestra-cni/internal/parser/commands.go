// Package parser turns CNI inputs into commands for the local NetManager.
package parser

import (
	"NetManager/model"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/containernetworking/cni/pkg/ns"
	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
)

// AddCommand holds the attach request and the settings for its CNI result.
type AddCommand struct {
	SocketPath string
	Request    model.AttachRequest
	CNIVersion string
	DNS        types.DNS
}

// DelCommand holds the detach request, which identifies the attachment by key.
type DelCommand struct {
	SocketPath string
	Request    model.DetachRequest
}

type networkConfig struct {
	types.NetConf
	SocketPath    string `json:"socketPath"`
	RuntimeConfig struct {
		PortMappings []struct {
			model.PortMapping
			HostIP string `json:"hostIP"`
		} `json:"portMappings"`
	} `json:"runtimeConfig"`
}

type serviceArgs struct {
	types.CommonArgs
	OakestraServiceName    types.UnmarshallableString
	OakestraInstanceNumber types.UnmarshallableString
}

// ParseAdd validates the inputs for CNI ADD and builds an attachment request.
func ParseAdd(args *skel.CmdArgs) (AddCommand, error) {
	conf, err := readConfig(args.StdinData)
	if err != nil {
		return AddCommand{}, err
	}
	if conf.RawPrevResult != nil || conf.IPAM.Type != "" {
		return AddCommand{}, types.NewError(types.ErrInvalidNetworkConfig, "oakestra-cni must be the primary plugin and manages its own IPAM", "")
	}
	if !filepath.IsAbs(args.Netns) {
		return AddCommand{}, types.NewError(types.ErrInvalidNetNS, "CNI_NETNS must be an absolute path", "")
	}
	// The CNI skeleton checks for the host namespace after ADD returns. Check
	// before asking NetManager to make changes as well.
	if same, checkErr := ns.CheckNetNS(args.Netns); checkErr != nil {
		return AddCommand{}, checkErr
	} else if same {
		return AddCommand{}, types.NewError(types.ErrInvalidNetNS, "CNI_NETNS must not be the plugin's network namespace", "")
	}
	var service serviceArgs
	if err := types.LoadArgs(args.Args, &service); err != nil {
		return AddCommand{}, types.NewError(types.ErrInvalidEnvironmentVariables, "invalid CNI_ARGS", err.Error())
	}
	instance, err := strconv.Atoi(string(service.OakestraInstanceNumber))
	if strings.TrimSpace(string(service.OakestraServiceName)) == "" || err != nil || instance < 0 {
		return AddCommand{}, types.NewError(types.ErrInvalidEnvironmentVariables, "CNI_ARGS must supply OakestraServiceName and a non-negative OakestraInstanceNumber", "")
	}

	request := model.AttachRequest{
		Key:       conf.attachmentKey(args),
		NetNSPath: args.Netns,
		Service:   model.ServiceRef{Name: string(service.OakestraServiceName), InstanceNumber: instance},
	}
	for _, mapping := range conf.RuntimeConfig.PortMappings {
		if mapping.HostIP != "" {
			return AddCommand{}, types.NewError(types.ErrUnsupportedField, "portMappings.hostIP is not supported by NetManager", "")
		}
		request.PortMappings = append(request.PortMappings, mapping.PortMapping)
	}
	return AddCommand{SocketPath: conf.SocketPath, Request: request, CNIVersion: conf.CNIVersion, DNS: conf.DNS}, nil
}

func ParseDel(args *skel.CmdArgs) (DelCommand, error) {
	conf, err := readConfig(args.StdinData)
	if err != nil {
		return DelCommand{}, err
	}
	return DelCommand{SocketPath: conf.SocketPath, Request: model.DetachRequest{Key: conf.attachmentKey(args)}}, nil
}

// readConfig Unmarshals data from the cni call into a networkConfig struct.
func readConfig(data []byte) (networkConfig, error) {
	var conf networkConfig
	if err := json.Unmarshal(data, &conf); err != nil {
		return conf, types.NewError(types.ErrDecodingFailure, "invalid oakestra-cni config", err.Error())
	}
	if conf.SocketPath == "" {
		conf.SocketPath = model.LocalSocketPath
	}
	if !filepath.IsAbs(conf.SocketPath) {
		return conf, types.NewError(types.ErrInvalidNetworkConfig, "socketPath must be absolute", "")
	}
	return conf, nil
}

func (conf networkConfig) attachmentKey(args *skel.CmdArgs) model.AttachmentKey {
	return model.AttachmentKey{NetworkName: conf.Name, ContainerID: args.ContainerID, IfName: args.IfName}
}
