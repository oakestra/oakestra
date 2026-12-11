package network

import (
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"runtime"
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
		var table IpTable
		if localContainerAddress.To4() != nil {
			destination = fmt.Sprintf("%s:%s", localContainerAddress, containerPort)
			table = iptable
		} else if localContainerAddress.To16() != nil {
			destination = fmt.Sprintf("[%s]:%s", localContainerAddress, containerPort)
			table = ip6table
		}
		args := []string{"-p", portType, "--dport", hostPort, "-j", "DNAT", "--to-destination", destination}

		var err error
		switch {
		case table == nil:
			err = errors.New("invalid Operation")
		case operation == OpenPorts:
			err = table.Append("nat", chain, args...)
		case operation == ClosePorts:
			err = table.DeleteIfExists("nat", chain, args...)
		default:
			err = fmt.Errorf("invalid rule operation %q", operation)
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
