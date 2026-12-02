// This file implements the Linux operations for container attachments. It
// connects one end of a veth pair to the Oakestra bridge, configures the peer
// inside the container's network namespace, and adds or removes firewall rules.
// Deleting the host end removes the pair without needing the namespace.
//
// ContainerNetDeployment.go decides when to run these operations.

package env

import (
	"NetManager/logger"
	"NetManager/model"
	"NetManager/network"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"syscall"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

type linuxContainerNetwork struct {
	env *Environment
}

func (n linuxContainerNetwork) createVeth(serviceName string) (model.AttachedInterface, string, error) {
	veth, err := n.env.createVethsPairAndAttachToBridge(serviceName, n.env.mtusize)
	if veth == nil {
		return model.AttachedInterface{}, "", err
	}
	host := model.AttachedInterface{Name: veth.Name}
	if err != nil {
		return host, veth.PeerName, err
	}
	link, err := netlink.LinkByName(host.Name)
	if err == nil {
		host.MAC = link.Attrs().HardwareAddr.String()
	}
	return host, veth.PeerName, err
}

// configurePeer moves the container end of the veth pair into the namespace
// at path, renames it if needed, and applies the supplied addresses and routes.
// On failure, the caller can remove the pair by deleting its host end.
func (linuxContainerNetwork) configurePeer(path, peer, ifName string, addresses []model.AssignedAddress, routes []model.AttachmentRoute) (model.AttachedInterface, error) {
	ns, err := netns.GetFromPath(path)
	if err != nil {
		return model.AttachedInterface{}, fmt.Errorf("open network namespace: %w", err)
	}
	defer func() {
		if err := ns.Close(); err != nil {
			logger.ErrorLogger().Printf("Close container network namespace %q: %v", path, err)
		}
	}()
	handle, err := netlink.NewHandleAt(ns, unix.NETLINK_ROUTE)
	if err != nil {
		return model.AttachedInterface{}, fmt.Errorf("open namespace netlink handle: %w", err)
	}
	defer handle.Close()

	link, err := netlink.LinkByName(peer)
	if err != nil {
		return model.AttachedInterface{}, err
	}
	if err := netlink.LinkSetNsFd(link, int(ns)); err != nil {
		return model.AttachedInterface{}, fmt.Errorf("move veth peer: %w", err)
	}
	link, err = handle.LinkByName(peer)
	if err != nil {
		return model.AttachedInterface{}, err
	}
	if ifName != peer {
		if err := handle.LinkSetName(link, ifName); err != nil {
			return model.AttachedInterface{}, fmt.Errorf("rename veth peer to %s: %w", ifName, err)
		}
	}

	for _, assigned := range addresses {
		addr := &netlink.Addr{IPNet: prefixIPNet(assigned.Address)}
		if assigned.Address.Addr().Is6() {
			addr.Flags = unix.IFA_F_NODAD
		}
		if err := handle.AddrAdd(link, addr); err != nil {
			return model.AttachedInterface{}, fmt.Errorf("add address %s: %w", assigned.Address, err)
		}
	}
	if err := handle.LinkSetUp(link); err != nil {
		return model.AttachedInterface{}, err
	}
	for _, route := range routes {
		if err := handle.RouteAdd(&netlink.Route{
			LinkIndex: link.Attrs().Index,
			Dst:       prefixIPNet(route.Destination),
			Gw:        net.IP(route.Gateway.AsSlice()),
		}); err != nil {
			return model.AttachedInterface{}, fmt.Errorf("add route to %s: %w", route.Destination, err)
		}
	}
	return model.AttachedInterface{Name: ifName, MAC: link.Attrs().HardwareAddr.String()}, nil
}

func prefixIPNet(prefix netip.Prefix) *net.IPNet {
	addr := prefix.Addr()
	return &net.IPNet{IP: net.IP(addr.AsSlice()), Mask: net.CIDRMask(prefix.Bits(), addr.BitLen())}
}

func (linuxContainerNetwork) deleteVeth(name string) error {
	return deleteContainerVeth(name)
}

func deleteContainerVeth(name string) error {
	link, err := netlink.LinkByName(name)
	if err == nil {
		err = netlink.LinkDel(link)
	}
	var notFound netlink.LinkNotFoundError
	if errors.As(err, &notFound) || errors.Is(err, syscall.ENODEV) {
		// The namespace may already be gone and have taken both ends with it.
		return nil
	}
	return err
}

func (linuxContainerNetwork) forwardRule(in, out string, operation network.PortOperation) error {
	return network.ManageContainerForwardRule(in, out, operation)
}

func (linuxContainerNetwork) portRule(address netip.Addr, mapping model.PortMapping, operation network.PortOperation) error {
	return network.ManageContainerPort(address, mapping, operation)
}
