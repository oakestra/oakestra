package main

import (
	"NetManager/model"
	"fmt"
	"net"
	"net/netip"

	"github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
)

// attachmentResult converts NetManager's reply to a CNI result.
func attachmentResult(attachment model.AttachResult, ifName, netns string, dns types.DNS) (*current.Result, error) {
	if attachment.HostInterface.Name == "" || attachment.ContainerInterface.Name != ifName || len(attachment.Addresses) == 0 {
		return nil, fmt.Errorf("NetManager returned an incomplete attachment for %s", ifName)
	}
	result := &current.Result{
		CNIVersion: current.ImplementedSpecVersion,
		Interfaces: []*current.Interface{
			{Name: attachment.HostInterface.Name, Mac: attachment.HostInterface.MAC},
			{Name: attachment.ContainerInterface.Name, Mac: attachment.ContainerInterface.MAC, Sandbox: netns},
		},
		DNS: dns,
	}
	for _, address := range attachment.Addresses {
		if !address.Address.IsValid() {
			return nil, fmt.Errorf("NetManager returned an invalid assigned address")
		}
		result.IPs = append(result.IPs, &current.IPConfig{
			Address: cniIPNet(address.Address), Gateway: net.IP(address.Gateway.AsSlice()), Interface: current.Int(1),
		})
	}
	for _, route := range attachment.Routes {
		if !route.Destination.IsValid() {
			return nil, fmt.Errorf("NetManager returned an invalid route destination")
		}
		result.Routes = append(result.Routes, &types.Route{Dst: cniIPNet(route.Destination), GW: net.IP(route.Gateway.AsSlice())})
	}
	return result, nil
}

func cniIPNet(prefix netip.Prefix) net.IPNet {
	return net.IPNet{IP: net.IP(prefix.Addr().AsSlice()), Mask: net.CIDRMask(prefix.Bits(), prefix.Addr().BitLen())}
}
