package env

import (
	"NetManager/logger"
	"NetManager/mqtt"
	"NetManager/network"
	"errors"
	"fmt"
	"net"
	"runtime/debug"

	"github.com/vishvananda/netlink"
)

type ContainerDeyplomentHandler struct {
	env *Environment
}

var containerHandler *ContainerDeyplomentHandler = nil

func GetContainerNetDeployment() *ContainerDeyplomentHandler {
	if containerHandler == nil {
		logger.ErrorLogger().Fatal("Container Handler not initialized")
	}
	return containerHandler
}

func InitContainerDeployment(env *Environment) {
	containerHandler = &ContainerDeyplomentHandler{
		env: env,
	}
}

// AttachNetworkToContainer Attach a Docker container to the bridge and the current network environment
func (h *ContainerDeyplomentHandler) DeployNetwork(pid int, sname string, instancenumber int, portmapping string) (net.IP, net.IP, error) {
	env := h.env
	env.containerLock.Lock()
	defer env.containerLock.Unlock()

	key := fmt.Sprintf("%s.%d", sname, instancenumber)
	env.deployedServicesLock.RLock()
	_, exists := env.deployedServices[key]
	env.deployedServicesLock.RUnlock()
	if exists {
		return nil, nil, fmt.Errorf("container network %s already exists or needs cleanup", key)
	}

	cleanup := func(veth *netlink.Veth) {
		_ = netlink.LinkDel(veth)
	}

	vethIfce, err := env.createVethsPairAndAttachToBridge(sname, env.mtusize)
	if err != nil {
		go cleanup(vethIfce)
		return nil, nil, err
	}

	// Attach veth2 to the docker container
	logger.DebugLogger().Println("Attaching peerveth to container ")
	peerVeth, err := netlink.LinkByName(vethIfce.PeerName)
	if err != nil {
		cleanup(vethIfce)
		return nil, nil, err
	}
	if err := netlink.LinkSetNsPid(peerVeth, pid); err != nil {
		cleanup(vethIfce)
		return nil, nil, err
	}

	// generate a new ip for this container
	ip, err := env.generateAddress()
	if err != nil {
		cleanup(vethIfce)
		return nil, nil, err
	}

	// generate a new ipv6 for this container
	ipv6, err := env.generateIPv6Address()
	if err != nil {
		cleanup(vethIfce)
		env.freeContainerAddress(ip)
		return nil, nil, err
	}

	// set ip to the container veth
	logger.DebugLogger().Println("Assigning ip ", ip.String()+env.config.HostBridgeMask, " to container ")
	if err := env.addPeerLinkNetwork(pid, ip.String()+env.config.HostBridgeMask, vethIfce.PeerName); err != nil {
		logger.ErrorLogger().Println("Error in addPeerLinkNetwork")
		cleanup(vethIfce)
		env.freeContainerAddress(ip)
		env.freeContainerAddress(ipv6)
		return nil, nil, err
	}

	logger.DebugLogger().Println("Disabling DAD for IPv6")
	if err := env.disableDAD(pid, vethIfce.PeerName); err != nil {
		logger.ErrorLogger().Println("Error in Disabling DAD")
		cleanup(vethIfce)
		env.freeContainerAddress(ip)
		env.freeContainerAddress(ipv6)
		return nil, nil, err
	}

	logger.DebugLogger().Println("Assigning ipv6 ", ipv6.String()+env.config.HostBridgeIPv6Prefix, " to container ")
	if err := env.addPeerLinkNetwork(pid, ipv6.String()+env.config.HostBridgeIPv6Prefix, vethIfce.PeerName); err != nil {
		logger.ErrorLogger().Println("Error in addPeerLinkNetworkv6")
		cleanup(vethIfce)
		env.freeContainerAddress(ip)
		env.freeContainerAddress(ipv6)
		return nil, nil, err
	}

	// Add traffic route to bridge
	logger.DebugLogger().Println("Setting container routes ")
	if err = env.setContainerRoutes(pid, vethIfce.PeerName); err != nil {
		logger.ErrorLogger().Println("Error in setContainerRoutes")
		cleanup(vethIfce)
		env.freeContainerAddress(ip)
		env.freeContainerAddress(ipv6)
		return nil, nil, err
	}

	if err = env.setIPv6ContainerRoutes(pid, vethIfce.PeerName); err != nil {
		logger.ErrorLogger().Println("Error in setIPv6ContainerRoutes")
		cleanup(vethIfce)
		env.freeContainerAddress(ip)
		env.freeContainerAddress(ipv6)
		return nil, nil, err
	}

	env.BookVethNumber()

	if err = env.setVethFirewallRules(vethIfce.Name); err != nil {
		logger.ErrorLogger().Println("Error in setFirewallRules")
		cleanup(vethIfce)
		env.freeContainerAddress(ip)
		env.freeContainerAddress(ipv6)
		return nil, nil, err
	}

	if err = network.ManageContainerPorts(ip, portmapping, network.OpenPorts); err != nil {
		logger.ErrorLogger().Println("Error in ManageContainerPorts v4")
		debug.PrintStack()
		cleanup(vethIfce)
		env.freeContainerAddress(ip)
		env.freeContainerAddress(ipv6)
		return nil, nil, err
	}

	if err = network.ManageContainerPorts(ipv6, portmapping, network.OpenPorts); err != nil {
		logger.ErrorLogger().Println("Error in ManageContainerPorts v6")
		debug.PrintStack()
		cleanup(vethIfce)
		env.freeContainerAddress(ip)
		env.freeContainerAddress(ipv6)
		return nil, nil, err
	}

	env.deployedServicesLock.Lock()
	env.deployedServices[key] = service{
		ip:          ip,
		ipv6:        ipv6,
		sname:       sname,
		portmapping: portmapping,
		veth:        vethIfce,
	}
	env.deployedServicesLock.Unlock()
	return ip, ipv6, nil
}

// DetachContainer tears down the legacy service/instance assignment without
// needing the container's PID. Keep the record until every operation succeeds.
func (env *Environment) DetachContainer(sname string, instance int) error {
	env.containerLock.Lock()
	defer env.containerLock.Unlock()

	key := fmt.Sprintf("%s.%d", sname, instance)
	env.deployedServicesLock.RLock()
	s, ok := env.deployedServices[key]
	env.deployedServicesLock.RUnlock()
	if !ok {
		return nil
	}

	var errs []error
	for _, ip := range []net.IP{s.ip, s.ipv6} {
		if err := network.ManageContainerPorts(ip, s.portmapping, network.ClosePorts); err != nil {
			errs = append(errs, fmt.Errorf("remove port mappings for %s: %w", ip, err))
		}
	}
	if s.veth != nil {
		host, bridge := s.veth.Name, env.config.HostBridgeName
		for _, direction := range [][2]string{{bridge, host}, {host, bridge}} {
			if err := network.ManageContainerForwardRule(direction[0], direction[1], network.ClosePorts); err != nil {
				errs = append(errs, fmt.Errorf("remove forwarding rule %s to %s: %w", direction[0], direction[1], err))
			}
		}
		if err := deleteContainerVeth(host); err != nil {
			errs = append(errs, fmt.Errorf("delete veth %s: %w", host, err))
		}
	}
	if len(errs) != 0 {
		return errors.Join(errs...)
	}

	for _, ip := range []net.IP{s.ip, s.ipv6} {
		if ip != nil {
			_ = env.RemoveNsIPEntry(ip) // A translation may not have been cached.
		}
	}
	env.deployedServicesLock.Lock()
	delete(env.deployedServices, key)
	env.deployedServicesLock.Unlock()
	if !env.IsServiceDeployed(sname) && !mqtt.MqttIsInterestRegistered(sname) {
		env.RemoveServiceEntries(sname)
	}
	env.freeContainerAddress(s.ip)
	env.freeContainerAddress(s.ipv6)
	return nil
}
