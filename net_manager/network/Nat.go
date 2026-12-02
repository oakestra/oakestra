package network

import (
	"NetManager/model"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/coreos/go-iptables/iptables"
)

type PortOperation string

const (
	OpenPorts  PortOperation = "-A"
	ClosePorts PortOperation = "-D"
)

var (
	chain    = "OAKESTRA"
	iptable  = NewOakestraIPTable(iptables.ProtocolIPv4)
	ip6table = NewOakestraIPTable(iptables.ProtocolIPv6)
)

func IptableFlushAll() {
	_ = iptable.DeleteChain("nat", chain)
	_ = iptable.Delete("nat", "PREROUTING", "-j", chain)
	_ = iptable.Delete("nat", "POSTROUTING", "-j", chain)
	_ = ip6table.DeleteChain("nat", chain)
	_ = ip6table.Delete("nat", "PREROUTING", "-j", chain)
	_ = ip6table.Delete("nat", "POSTROUTING", "-j", chain)
}

func DisableReversePathFiltering(bridgeName string) {
	log.Println("disabling reverse path filtering")
	if err := os.WriteFile("/proc/sys/net/ipv4/conf/all/rp_filter", []byte("0"), 0644); err != nil {
		log.Fatal(err.Error())
	}
	log.Println("enabling IP forwarding")
	if err := exec.Command("sysctl", "-w", "net.ipv4.ip_forward=1").Run(); err != nil {
		log.Fatal(err.Error())
	}
	if err := exec.Command("sysctl", "-w", "net.ipv6.conf.all.forwarding=1").Run(); err != nil {
		log.Fatal(err.Error())
	}
	if err := os.WriteFile("/proc/sys/net/ipv4/conf/"+bridgeName+"/rp_filter", []byte("0"), 0644); err != nil {
		log.Fatal(err.Error())
	}
}

func EnableForwarding(bridgeName string, proxyName string) {
	log.Println("enabling tun device forwarding")
	err := iptable.AppendUnique("filter", "FORWARD", "-i", bridgeName, "-o", proxyName, "-j", "ACCEPT")
	if err != nil {
		log.Fatal(err.Error())
	}
	err = iptable.AppendUnique("filter", "FORWARD", "-o", bridgeName, "-i", proxyName, "-j", "ACCEPT")
	if err != nil {
		log.Fatal(err.Error())
	}
	err = iptable.AppendUnique("filter", "FORWARD", "-o", bridgeName, "-j", "ACCEPT")
	if err != nil {
		log.Fatal(err.Error())
	}
	err = iptable.AppendUnique("filter", "FORWARD", "-i", bridgeName, "-j", "ACCEPT")
	if err != nil {
		log.Fatal(err.Error())
	}

	err = ip6table.AppendUnique("filter", "FORWARD", "-i", bridgeName, "-o", proxyName, "-j", "ACCEPT")
	if err != nil {
		log.Fatal(err.Error())
	}
	err = ip6table.AppendUnique("filter", "FORWARD", "-o", bridgeName, "-i", proxyName, "-j", "ACCEPT")
	if err != nil {
		log.Fatal(err.Error())
	}
	err = ip6table.AppendUnique("filter", "FORWARD", "-o", bridgeName, "-j", "ACCEPT")
	if err != nil {
		log.Fatal(err.Error())
	}
	err = ip6table.AppendUnique("filter", "FORWARD", "-i", bridgeName, "-j", "ACCEPT")
	if err != nil {
		log.Fatal(err.Error())
	}

	_ = iptable.DeleteChain("nat", chain)
	_ = iptable.AddChain("nat", chain)

	_ = ip6table.DeleteChain("nat", chain)
	_ = ip6table.AddChain("nat", chain)

	err = iptable.AppendUnique("nat", "PREROUTING", "-j", chain)
	if err != nil {
		log.Fatal(err.Error())
	}
	err = iptable.AppendUnique("nat", "OUTPUT", "-j", chain)
	if err != nil {
		log.Fatal(err.Error())
	}

	err = ip6table.AppendUnique("nat", "PREROUTING", "-j", chain)
	if err != nil {
		log.Fatal(err.Error())
	}
	err = ip6table.AppendUnique("nat", "OUTPUT", "-j", chain)
	if err != nil {
		log.Fatal(err.Error())
	}
}

func EnableMasquerading(address string, mask string, addressipv6 string, ipv6prefix string, bridgeName string, internetIfce string) {
	log.Printf("add NAT ip MASQUERADING towards %s\n", internetIfce)
	err := iptable.AppendUnique("nat", "POSTROUTING", "-s", address+mask, "-o", internetIfce, "-j", "MASQUERADE")
	if err != nil {
		log.Fatal(err.Error())
	}

	err = ip6table.AppendUnique("nat", "POSTROUTING", "-s", addressipv6+ipv6prefix, "-o", internetIfce, "-j", "MASQUERADE")
	if err != nil {
		log.Fatal(err.Error())
	}

	// masquerating towards additional interfaces
	ifaces := []string{"en", "eth", "wl"}
	localifces, _ := net.Interfaces()
	for _, ifc := range localifces {
		for _, pattern := range ifaces {
			if ifc.Name != internetIfce && strings.Contains(ifc.Name, pattern) {
				log.Printf("add additional NAT ip MASQUERADING towards %s\n", ifc.Name)
				err := iptable.AppendUnique("nat", "POSTROUTING", "-s", address+mask, "-o", ifc.Name, "-j", "MASQUERADE")
				if err != nil {
					log.Fatal(err.Error())
				}

				err = ip6table.AppendUnique("nat", "POSTROUTING", "-s", addressipv6+ipv6prefix, "-o", ifc.Name, "-j", "MASQUERADE")
				if err != nil {
					log.Fatal(err.Error())
				}
			}
		}
	}
}

// ParsePortMappings parses the semicolon-separated string port mappings.
// Each entry has the form hostPort[:containerPort][/protocol]. Ports must be
// integers from 0 to 65535, and the protocol must be tcp or udp. If omitted,
// the container port defaults to the host port and the protocol defaults to tcp.
//
// For example, "80:8080;53/udp" maps host port 80 to container port 8080 over
// TCP and host port 53 to container port 53 over UDP. An empty string means
// no port mappings.
func ParsePortMappings(value string) ([]model.PortMapping, error) {
	if value == "" {
		return nil, nil
	}
	var mappings []model.PortMapping
	for _, spec := range strings.Split(value, ";") {
		ports, protocol, hasProtocol := strings.Cut(spec, "/")
		if !hasProtocol {
			protocol = "tcp"
		}
		host, container, hasContainer := strings.Cut(ports, ":")
		if !hasContainer {
			container = host
		}
		hostPort, hostErr := strconv.Atoi(host)
		containerPort, containerErr := strconv.Atoi(container)
		mapping := model.PortMapping{HostPort: hostPort, ContainerPort: containerPort, Protocol: protocol}
		if hostErr != nil || containerErr != nil || !ValidPortMapping(mapping) {
			return nil, fmt.Errorf("invalid port mapping %q", spec)
		}
		mappings = append(mappings, mapping)
	}
	return mappings, nil
}

// ValidPortMapping reports whether both ports are in the range 0 to 65535
// and the protocol is tcp or udp.
func ValidPortMapping(mapping model.PortMapping) bool {
	return mapping.HostPort >= 0 && mapping.HostPort <= 65535 &&
		mapping.ContainerPort >= 0 && mapping.ContainerPort <= 65535 &&
		(mapping.Protocol == "tcp" || mapping.Protocol == "udp")
}

// ManageContainerPorts adds or removes DNAT rules for one destination IP using
// the semicolon-separated port mapping format accepted by ParsePortMappings.
// It validates the full list before changing rules. An empty list is a no-op.
//
// NB! If a rule change fails, it returns the error without undoing earlier
// changes.
//
// Retrying OpenPorts can add duplicate rules; callers that need rollback
// should use ManageContainerPort and track successful additions. ClosePorts
// can be retried because removing an already-absent rule is not an error.
func ManageContainerPorts(localContainerAddress net.IP, portmapping string, operation PortOperation) error {
	mappings, err := ParsePortMappings(portmapping)
	if err != nil || len(mappings) == 0 {
		return err
	}
	address, ok := netip.AddrFromSlice(localContainerAddress)
	if !ok {
		return errors.New("invalid container address")
	}
	for _, mapping := range mappings {
		if err := ManageContainerPort(address.Unmap(), mapping, operation); err != nil {
			return err
		}
	}
	return nil
}

// ManageContainerPort changes one rule, so the attachment can track which
// rules succeeded and roll them back individually.
func ManageContainerPort(address netip.Addr, mapping model.PortMapping, operation PortOperation) error {
	if !address.IsValid() || !ValidPortMapping(mapping) {
		return errors.New("invalid container address or port mapping")
	}
	table := iptable
	if address.Is6() {
		table = ip6table
	}
	destination := netip.AddrPortFrom(address, uint16(mapping.ContainerPort))
	args := []string{"-p", mapping.Protocol, "--dport", strconv.Itoa(mapping.HostPort),
		"-j", "DNAT", "--to-destination", destination.String()}
	switch operation {
	case OpenPorts:
		return table.Append("nat", chain, args...)
	case ClosePorts:
		return table.DeleteIfExists("nat", chain, args...)
	default:
		return fmt.Errorf("invalid rule operation %q", operation)
	}
}

// ManageContainerForwardRule adds or removes the IPv4 FORWARD rule that allows
// traffic from in to out. Removing an already absent rule succeeds.
func ManageContainerForwardRule(in, out string, operation PortOperation) error {
	args := []string{"-i", in, "-o", out, "-j", "ACCEPT"}
	switch operation {
	case OpenPorts:
		return iptable.Append("filter", "FORWARD", args...)
	case ClosePorts:
		return iptable.DeleteIfExists("filter", "FORWARD", args...)
	default:
		return fmt.Errorf("invalid rule operation %q", operation)
	}
}
