// This file manages the lifecycle of container attachments to the Oakestra
// bridge. Each attachment has an in-memory record of its reserved IPs and the
// operations needed to undo setup. Rollback and detach share that record,
// retaining unfinished cleanup for retry even after the container's network
// namespace is gone.
//
// The Linux operations themselves live in ContainerNetworkLinux.go.
//
// TODO: Tag each host veth with its attachment key in the link alias. On a
// NetManager restart, scan those tags before recreating the bridge to identify
// surviving attachments.

package env

import (
	"NetManager/model"
	"NetManager/mqtt"
	"NetManager/network"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
)

// ErrAttachmentExists indicates that the key is in use or still needs cleanup.
var ErrAttachmentExists = errors.New("attachment already exists or needs cleanup")

// Container host operations are separated from the attachment lifecycle so
// rollback can be tested without creating interfaces or changing firewall rules.
type containerNetwork interface {
	// createVeth creates a pair and connects the host end to the bridge.
	// It reports the host name.
	createVeth(serviceName string) (host model.AttachedInterface, peer string, err error)

	// configurePeer moves the peer into the target namespace and sets its
	// name, addresses, and routes.
	configurePeer(path, peer, ifName string, addresses []model.AssignedAddress, routes []model.AttachmentRoute) (model.AttachedInterface, error)

	// deleteVeth removes the pair by its host name. Must be idempotent.
	deleteVeth(name string) error

	// forwardRule adds or removes one IPv4 forwarding rule between two
	// interfaces.
	forwardRule(in, out string, operation network.PortOperation) error

	// portRule adds or removes one DNAT rule for a container address and port
	// mapping.
	portRule(address netip.Addr, mapping model.PortMapping, operation network.PortOperation) error
}

// containerUndo records one cleanup step for rollback or detach. This struct
// is used in litts to maintain a rollback log during dependent operations
type containerUndo struct {
	description string       // Identifies the step if cleanup fails.
	run         func() error // Performs the cleanup; nil means it already succeeded.
}

type containerAttachment struct {
	service   model.ServiceRef
	addresses []net.IP
	undo      []containerUndo
	active    bool
}

// Attach connects a container network namespace to the existing overlay bridge.
func (env *Environment) Attach(request model.AttachRequest) (model.AttachResult, error) {
	// Force iface name from AttachmentRequest on public calls
	return env.attach(request, false)
}

// attach connects an existing container network namespace to the Oakestra
// bridge. It reserves IPs and build the container network settings, creates
// and configures the eth pair, and installs firewall rules.
//
// If keepPeerName is true, the container end keeps its generated veth name
// instead of being renamed to request.Key.IfName. The legacy HTTP API does not
// supply an interface name, so AttachLegacy sets this to preserve its behavior.
// TODO: Remove keepPeerName and fold attach into Attach once the legacy
// container deploy path is removed.
func (env *Environment) attach(request model.AttachRequest, keepPeerName bool) (_ model.AttachResult, err error) {
	if !filepath.IsAbs(request.NetNSPath) {
		return model.AttachResult{}, errors.New("container namespace path must be absolute")
	}
	if request.Service.Name == "" || request.Service.InstanceNumber < 0 {
		return model.AttachResult{}, errors.New("invalid container service reference")
	}
	for _, mapping := range request.PortMappings {
		if !network.ValidPortMapping(mapping) {
			return model.AttachResult{}, fmt.Errorf("invalid port mapping: %+v", mapping)
		}
	}

	env.containerLock.Lock()
	defer env.containerLock.Unlock()
	key := request.Key
	if _, exists := env.containerAttachments[key]; exists {
		return model.AttachResult{}, fmt.Errorf("%w: %+v", ErrAttachmentExists, key)
	}
	record := &containerAttachment{service: request.Service}
	env.containerAttachments[key] = record

	// If attach returns an error from here on, undo the setup that completed.
	// every record.undo = append(...) can add functions to run on failure
	defer func() {
		if err != nil {
			if cleanupErr := env.detachLocked(key, record); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("rollback: %w", cleanupErr))
			}
		}
	}()

	// Allocate an IPv4 and IPv6 address.
	var result model.AttachResult
	for _, family := range []struct {
		allocate func() (net.IP, error)
		gateway  string
		prefix   string
		route    string
	}{
		{env.generateAddress, env.config.HostBridgeIP, env.config.HostBridgeMask, "0.0.0.0/0"},
		{env.generateIPv6Address, env.config.HostBridgeIPv6, env.config.HostBridgeIPv6Prefix, "::/0"},
	} {
		ip, err := family.allocate()
		if err != nil {
			return model.AttachResult{}, err
		}
		record.addresses = append(record.addresses, ip)
		prefix, err := netip.ParsePrefix(ip.String() + family.prefix)
		if err != nil {
			return model.AttachResult{}, err
		}
		gateway, err := netip.ParseAddr(family.gateway)
		if err != nil {
			return model.AttachResult{}, err
		}
		result.Addresses = append(result.Addresses, model.AssignedAddress{Address: prefix, Gateway: gateway})
		result.Routes = append(result.Routes, model.AttachmentRoute{Destination: netip.MustParsePrefix(family.route), Gateway: gateway})
	}

	// Configures and attaches the interface
	ops := env.containerNetwork
	host, peer, err := ops.createVeth(request.Service.Name)
	if host.Name != "" {
		record.undo = append(record.undo, containerUndo{"delete veth", func() error { return ops.deleteVeth(host.Name) }})
	}
	if err != nil {
		return model.AttachResult{}, fmt.Errorf("create veth: %w", err)
	}
	result.HostInterface = host
	ifName := key.IfName
	if keepPeerName {
		ifName = peer
	}
	result.ContainerInterface, err = ops.configurePeer(request.NetNSPath, peer, ifName, result.Addresses, result.Routes)
	if err != nil {
		return model.AttachResult{}, fmt.Errorf("configure container interface: %w", err)
	}

	// Install firewall rules to route traffic to interface
	bridge := env.config.HostBridgeName
	for _, direction := range [][2]string{{host.Name, bridge}, {bridge, host.Name}} {
		in, out := direction[0], direction[1]
		if err := ops.forwardRule(in, out, network.OpenPorts); err != nil {
			return model.AttachResult{}, fmt.Errorf("add forward rule %s → %s: %w", in, out, err)
		}
		record.undo = append(record.undo, containerUndo{
			fmt.Sprintf("remove forward rule %s → %s", in, out),
			func() error { return ops.forwardRule(in, out, network.ClosePorts) },
		})
	}
	for _, address := range result.Addresses {
		ip := address.Address.Addr()
		for _, mapping := range request.PortMappings {
			if err := ops.portRule(ip, mapping, network.OpenPorts); err != nil {
				return model.AttachResult{}, fmt.Errorf("add %s port mapping on %s: %w", mapping.Protocol, ip, err)
			}
			record.undo = append(record.undo, containerUndo{
				fmt.Sprintf("remove %s port mapping %d on %s", mapping.Protocol, mapping.HostPort, ip),
				func() error { return ops.portRule(ip, mapping, network.ClosePorts) },
			})
		}
	}

	env.deployedServicesLock.Lock()
	env.containerServices[key] = record.service
	env.deployedServicesLock.Unlock()
	record.active = true
	return result, nil
}

// Detach looks up an attachment by key and runs its recorded cleanup.
// If no record exists, it returns nil.
func (env *Environment) Detach(request model.DetachRequest) error {
	env.containerLock.Lock()
	defer env.containerLock.Unlock()
	if record, exists := env.containerAttachments[request.Key]; exists {
		return env.detachLocked(request.Key, record)
	}
	return nil
}

// detachLocked runs the recorded cleanup for a detach or a failed attach. If
// any step fails, the record and IP reservations are kept so a later call can
// retry only the unfinished steps.
//
// NB! The caller must hold containerLock.
func (env *Environment) detachLocked(key model.AttachmentKey, record *containerAttachment) error {
	var errs []error
	// Undo the host changes in reverse order. Continue after failures so
	// one bad rule doesn't prevent the rest of the attachment being removed.
	for i := len(record.undo) - 1; i >= 0; i-- {
		action := record.undo[i]
		if action.run == nil {
			continue
		}
		if err := action.run(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", action.description, err))
		} else {
			record.undo[i] = containerUndo{}
		}
	}
	if len(errs) != 0 {
		return errors.Join(errs...)
	}
	if record.active {
		env.deployedServicesLock.Lock()
		delete(env.containerServices, key)
		env.deployedServicesLock.Unlock()
		for _, ip := range record.addresses {
			_ = env.RemoveNsIPEntry(ip) // There may not be a cached translation yet.
		}
		name := record.service.Name
		if !env.IsServiceDeployed(name) && !mqtt.MqttIsInterestRegistered(name) {
			env.RemoveServiceEntries(name)
		}
	}
	for _, ip := range record.addresses {
		env.freeContainerAddress(ip)
	}
	delete(env.containerAttachments, key)
	return nil
}

// legacyAttachmentKey maps the legacy service name and instance to a stable
// key shared by AttachLegacy and DetachLegacy. The network and interface names
// in this key are lookup labels, not the actual network or interface names.
func legacyAttachmentKey(service model.ServiceRef) model.AttachmentKey {
	return model.AttachmentKey{
		NetworkName: model.LegacyAttachmentNetwork,
		ContainerID: fmt.Sprintf("%s.%d", service.Name, service.InstanceNumber),
		IfName:      "legacy", // The legacy API lets NetManager choose the real name.
	}
}

// AttachLegacy lets NodeEngine's PID-based HTTP API use the shared container
// attachment logic while preserving the IPv4 and IPv6 response.
// TODO: Remove AttachLegacy once the legacy container deploy path is removed.
func (env *Environment) AttachLegacy(pid int, name string, instance int, ports string) (net.IP, net.IP, error) {
	mappings, err := network.ParsePortMappings(ports)
	if err != nil {
		return nil, nil, err
	}
	service := model.ServiceRef{Name: name, InstanceNumber: instance}
	result, err := env.attach(model.AttachRequest{
		Key:          legacyAttachmentKey(service),
		NetNSPath:    fmt.Sprintf("/proc/%d/ns/net", pid),
		Service:      service,
		PortMappings: mappings,
	}, true) // Keep the generated peer name for legacy callers.
	if err != nil {
		return nil, nil, err
	}
	var ipv4, ipv6 net.IP
	for _, assigned := range result.Addresses {
		ip := assigned.Address.Addr()
		if ip.Is4() {
			ipv4 = net.IP(ip.AsSlice())
		} else if ip.Is6() {
			ipv6 = net.IP(ip.AsSlice())
		}
	}
	return ipv4, ipv6, nil
}

func (env *Environment) DetachLegacy(name string, instance int) error {
	return env.Detach(model.DetachRequest{Key: legacyAttachmentKey(model.ServiceRef{Name: name, InstanceNumber: instance})})
}
