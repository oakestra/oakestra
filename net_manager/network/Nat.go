package network

import (
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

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

// A published port is opened with a DNAT rule that matches the port and nothing
// else (see ManageContainerPorts), and the chain holding those rules is reached
// from PREROUTING and from OUTPUT. Without the guards below, such a rule also
// rewrites traffic that merely shares the port number but is addressed to the
// overlay, so one service publishing a host port takes that port away from every
// service of the node towards every Service IP and instance address. The ranges
// are registered by whoever knows them, because they are configurable.
var overlayDestinations = struct {
	mu     sync.Mutex
	v4, v6 []string
}{}

// GuardOverlayDestinations keeps the published-port rules off traffic addressed to
// cidrs. Ranges add up, repeating one changes nothing, and the guards are put in
// place at once when the chain already exists, so it can be called before or after
// EnableForwarding.
func GuardOverlayDestinations(v4 []string, v6 []string) {
	overlayDestinations.mu.Lock()
	overlayDestinations.v4 = addRange(overlayDestinations.v4, v4)
	overlayDestinations.v6 = addRange(overlayDestinations.v6, v6)
	overlayDestinations.mu.Unlock()
	installOverlayGuards()
}

func addRange(known []string, add []string) []string {
	for _, cidr := range add {
		if cidr != "" && !slices.Contains(known, cidr) {
			known = append(known, cidr)
		}
	}
	return known
}

// installOverlayGuards puts one RETURN per overlay range at the head of the chain.
// At position 1, because ManageContainerPorts appends: a guard after a DNAT rule
// would be read too late. A range nobody registered guards nothing, which leaves
// the chain as it was before these guards existed.
func installOverlayGuards() {
	overlayDestinations.mu.Lock()
	v4 := slices.Clone(overlayDestinations.v4)
	v6 := slices.Clone(overlayDestinations.v6)
	overlayDestinations.mu.Unlock()

	for _, cidr := range v4 {
		if err := iptable.InsertUnique("nat", chain, 1, "-d", cidr, "-j", "RETURN"); err != nil {
			log.Printf("could not keep published ports off %s: %v", cidr, err)
		}
	}
	for _, cidr := range v6 {
		if err := ip6table.InsertUnique("nat", chain, 1, "-d", cidr, "-j", "RETURN"); err != nil {
			log.Printf("could not keep published ports off %s: %v", cidr, err)
		}
	}
}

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

	// the chain was just recreated, so whatever was registered has to go back in
	installOverlayGuards()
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

	// Allows reaching ports exposed by containers from the host machine
	err = iptable.AppendUnique("nat", "POSTROUTING", "-s", address+mask, "-o", bridgeName,
		"-m", "conntrack", "--ctstate", "DNAT", "-j", "MASQUERADE")
	if err != nil {
		log.Fatal(err.Error())
	}
	err = ip6table.AppendUnique("nat", "POSTROUTING", "-s", addressipv6+ipv6prefix, "-o", bridgeName,
		"-m", "conntrack", "--ctstate", "DNAT", "-j", "MASQUERADE")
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

// ManageContainerPorts open or close container port with the nat rules
func ManageContainerPorts(localContainerAddress net.IP, portmapping string, operation PortOperation) error {
	if portmapping == "" {
		return nil
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	mappings := strings.Split(portmapping, ";")

	for _, portmap := range mappings {

		portType := "tcp"
		if strings.Contains(portmap, "/udp") {
			portmap = strings.Replace(portmap, "/udp", "", -1)
			portType = "udp"
		} else {
			portmap = strings.Replace(portmap, "/tcp", "", -1)
		}
		ports := strings.Split(portmap, ":")
		hostPort := ports[0]
		containerPort := ports[0]
		if len(ports) > 1 {
			containerPort = ports[1]
		}
		if !isValidPort(hostPort) || !isValidPort(containerPort) {
			return errors.New("invalid Port Mapping")
		}
		var destination string

		if ok4 := localContainerAddress.To4(); ok4 != nil {
			destination = fmt.Sprintf("%s:%s", localContainerAddress, containerPort)
		} else if ok6 := localContainerAddress.To16(); ok6 != nil {
			destination = fmt.Sprintf("[%s]:%s", localContainerAddress, containerPort)
		}
		args := []string{"-p", portType, "--dport", hostPort, "-j", "DNAT", "--to-destination", destination}

		err := errors.New("invalid Operation")
		// Make operation on table according to IP address version
		if ok4 := localContainerAddress.To4(); ok4 != nil {
			if operation == OpenPorts {
				err = iptable.Append("nat", chain, args...)
			}
			if operation == ClosePorts {
				err = iptable.Delete("nat", chain, args...)
			}
		} else if ok6 := localContainerAddress.To16(); ok6 != nil {
			if operation == OpenPorts {
				err = ip6table.Append("nat", chain, args...)
			}
			if operation == ClosePorts {
				err = ip6table.Delete("nat", chain, args...)
			}
		}
		if err != nil {
			log.Printf("ERROR: %v", err)
			return err
		}
		log.Printf("Changed port %s status toward destination %s\n", hostPort, destination)

	}
	return nil
}

// check if the string is a valid network port
func isValidPort(port string) bool {
	portInt, err := strconv.Atoi(port)
	if err != nil {
		return false
	}
	if portInt < 0 || portInt > 65535 {
		return false
	}
	return true
}
