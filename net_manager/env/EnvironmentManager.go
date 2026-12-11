package env

import (
	"NetManager/TableEntryCache"
	"NetManager/logger"
	"NetManager/network"
	"NetManager/resolver"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"sync"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

const NamespaceAlreadyDeclared string = "namespace already declared"

type Configuration struct {
	HostBridgeName             string
	HostBridgeIP               string
	HostBridgeMask             string
	HostBridgeIPv6             string
	HostBridgeIPv6Prefix       string
	HostTunName                string
	ConnectedInternetInterface string
	Mtusize                    int
}

type Environment struct {
	//### Environment management variables
	nameSpaces     []string
	nextVethNumber int
	proxyName      string
	config         Configuration
	resolver       *resolver.ServiceResolver
	//### Deployment management variables
	deployedServices     map[string]service // all the deployed services with the ip and ports
	deployedServicesLock sync.RWMutex
	nextContainerIP      net.IP // next address for the next container to be deployed
	nextContainerIPv6    net.IP
	totNextAddr          int // number of addresses currently generated, max 62
	totNextAddrv6        int
	addrCache            []net.IP // Cache used to store the free addresses available for new containers
	addrCachev6          []net.IP
	//### Communication variables
	clusterPort string
	clusterAddr string
	mtusize     int
}

type service struct {
	ip          net.IP
	ipv6        net.IP
	sname       string
	portmapping string
	veth        *netlink.Veth
}

// NewCustom environment constructor
func NewCustom(proxyname string, customConfig Configuration) *Environment {
	e := Environment{
		nameSpaces:        make([]string, 0),
		nextVethNumber:    0,
		proxyName:         proxyname,
		config:            customConfig,
		nextContainerIP:   network.NextIPv4(net.ParseIP(customConfig.HostBridgeIP), 1),
		nextContainerIPv6: network.NextIPv6(net.ParseIP(customConfig.HostBridgeIPv6), 1),
		totNextAddr:       1,
		totNextAddrv6:     1,
		addrCache:         make([]net.IP, 0),
		addrCachev6:       make([]net.IP, 0),
		deployedServices:  make(map[string]service, 0),
		clusterAddr:       os.Getenv("CLUSTER_MANAGER_IP"),
		clusterPort:       os.Getenv("CLUSTER_MANAGER_PORT"),
		mtusize:           customConfig.Mtusize,
	}
	result := &e
	// wire against the pointer, not e: the resolver calls back into
	// IsServiceDeployed and must not see a stale copy of the Environment
	result.resolver = resolver.New(result)

	// Get Connected Internet Interface
	if e.config.ConnectedInternetInterface == "" {
		_, e.config.ConnectedInternetInterface = network.GetLocalIPandIface()
		logger.InfoLogger().Println(e.config.ConnectedInternetInterface)

	}

	// create bridge
	logger.InfoLogger().Println("Creation of goProxyBridge")
	if err := e.CreateHostBridge(); err != nil {
		log.Fatal(err)
	}

	// disable reverse path filtering
	logger.InfoLogger().Println("Disabling reverse path filtering")
	network.DisableReversePathFiltering(e.config.HostBridgeName)

	// Enable tun device forwarding
	logger.InfoLogger().Println("Enabling packet forwarding")
	network.EnableForwarding(e.config.HostBridgeName, proxyname)

	// Enable bridge MASQUERADING
	logger.InfoLogger().Println("Enabling packet masquerading")
	network.EnableMasquerading(e.config.HostBridgeIP, e.config.HostBridgeMask, e.config.HostBridgeIPv6, e.config.HostBridgeIPv6Prefix, e.config.HostBridgeName, e.config.ConnectedInternetInterface)

	// update status with current network configuration
	logger.InfoLogger().Println("Reading the current environment configuration")

	return result
}

// Fixed local subnet shared by every node. Because the proxy resolves the
// destination node from the ServiceIP table entry, the local namespace subnet
// no longer needs to be globally unique, so every node can reuse the same one. This lets
// us drop the per-node subnet request to the cluster/root entirely.
const (
	DefaultFixedSubnetV4 = "10.18.0.0"
	DefaultFixedSubnetV6 = "fc00::"
)

// NewEnvironmentFixedSubnet creates an environment on a fixed local subnet shared by all
// nodes. Used by both cluster and p2p mode. Empty args fall back to defaults.
// mtuOverhead is subtracted from the MTU of the bridge and the container interfaces;
// pass what the proxy tunnel adds to each packet beyond its usual encapsulation
// (proxy.DataEncryptionOverhead when the tunnel encrypts, otherwise 0).
func NewEnvironmentFixedSubnet(proxyname, ipv4Subnet, ipv6Subnet string, mtuOverhead int) *Environment {
	if ipv4Subnet == "" {
		ipv4Subnet = DefaultFixedSubnetV4
	}
	if ipv6Subnet == "" {
		ipv6Subnet = DefaultFixedSubnetV6
	}
	logger.InfoLogger().Printf("Creating environment on fixed shared subnet %s (v6 %s)", ipv4Subnet, ipv6Subnet)

	mtusize, err := strconv.Atoi(os.Getenv("TUN_MTU_SIZE"))
	if mtusize < 0 || err != nil {
		logger.InfoLogger().Printf("Default to mtusize 1450")
		mtusize = 1450
	}
	mtusize -= mtuOverhead
	config := Configuration{
		HostBridgeName:             "goProxyBridge",
		HostBridgeIP:               network.NextIPv4(net.ParseIP(ipv4Subnet), 1).String(),
		HostBridgeMask:             "/26",
		HostBridgeIPv6:             network.NextIPv6(net.ParseIP(ipv6Subnet), 1).String(),
		HostBridgeIPv6Prefix:       "/120",
		HostTunName:                "goProxyTun",
		ConnectedInternetInterface: "",
		Mtusize:                    mtusize,
	}
	return NewCustom(proxyname, config)
}

// NewEnvironmentClusterConfigured is DEPRECATED. The per-node subnet request
// to the cluster is being retired in favour of the fixed shared subnet. It now delegates
// to NewEnvironmentFixedSubnet and no longer performs the MQTT subnet request.
//
// Deprecated: use NewEnvironmentFixedSubnet.
func NewEnvironmentClusterConfigured(proxyname string) *Environment {
	logger.InfoLogger().Println("[DEPRECATED] subnet request skipped; using fixed shared subnet")
	return NewEnvironmentFixedSubnet(proxyname, DefaultFixedSubnetV4, DefaultFixedSubnetV6, 0)
}

func (env *Environment) Destroy() {
	_ = netlink.LinkDel(&netlink.GenericLink{
		LinkAttrs: netlink.LinkAttrs{
			Name: env.config.HostBridgeName,
		},
	})
}

// GetDeployedServiceIPs returns the namespace IPs assigned to a locally deployed
// service instance. Used in p2p mode to fill the registry advertisement.
func (env *Environment) GetDeployedServiceIPs(sname string, instance int) (net.IP, net.IP, bool) {
	env.deployedServicesLock.RLock()
	defer env.deployedServicesLock.RUnlock()
	s, ok := env.deployedServices[fmt.Sprintf("%s.%d", sname, instance)]
	if !ok {
		return nil, nil, false
	}
	return s.ip, s.ipv6, true
}

func (env *Environment) IsServiceDeployed(jobName string) bool {
	env.deployedServicesLock.RLock()
	defer env.deployedServicesLock.RUnlock()
	for _, element := range env.deployedServices {
		if element.sname == jobName {
			return true
		}
	}
	return false
}

// ConfigureDockerNetwork creates a docker network compatible with the enviornment and returns it
func (env *Environment) ConfigureDockerNetwork(containername string) (string, error) {
	return "", errors.New("not yet implemented")
}

// create veth pair and connect one to the host bridge
// returns: bridgeVeth name, free Veth name, Vether interface to the veth pair and eventually an error
func (env *Environment) createVethsPairAndAttachToBridge(sname string, mtu int) (*netlink.Veth, error) {
	// Retrieve current bridge
	logger.DebugLogger().Println("Retrieving current bridge ")
	bridge, err := netlink.LinkByName(env.config.HostBridgeName)
	if err != nil {
		logger.ErrorLogger().Println("Error retrieving current bridge: ", err)
		return nil, err
	}
	logger.DebugLogger().Println("Retrieved current bridge")
	hashedName := network.NameUniqueHash(sname, 4)
	veth1name := fmt.Sprintf("veth%s%s%s", "00", strconv.Itoa(env.nextVethNumber), hashedName)
	veth2name := fmt.Sprintf("veth%s%s%s", "01", strconv.Itoa(env.nextVethNumber), hashedName)
	logger.DebugLogger().Println("creating veth pair: " + veth1name + "@" + veth2name)

	veth := &netlink.Veth{
		LinkAttrs: netlink.LinkAttrs{
			Name: veth1name,
			MTU:  mtu,
		},
		PeerName: veth2name,
	}
	err = netlink.LinkAdd(veth)
	if err != nil {
		return nil, err
	}

	// add veth1 to the bridge
	err = netlink.LinkSetMaster(veth, bridge)
	if err != nil {
		return nil, err
	}

	// set veth status up
	if err = netlink.LinkSetUp(veth); err != nil {
		return nil, err
	}

	return veth, nil
}

// sets the FORWARD firewall rules for the bridge veth
func (env *Environment) setVethFirewallRules(bridgeVethName string) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	// iptables -A FORWARD -o goProxyBridge -i veth -j ACCEPT
	cmd := exec.Command("iptables", "-A", "FORWARD", "-o", env.config.HostBridgeName, "-i", bridgeVethName, "-j", "ACCEPT")
	err := cmd.Run()
	if err != nil {
		return err
	}
	cmd = exec.Command("iptables", "-A", "FORWARD", "-i", env.config.HostBridgeName, "-o", bridgeVethName, "-j", "ACCEPT")
	err = cmd.Run()
	if err != nil {
		return err
	}
	return nil
}

// add routes inside the container namespace to forward the traffic using the bridge
func (env *Environment) setContainerRoutes(containerPid int, peerVeth string) error {
	// Add route to bridge
	// sudo nsenter -n -t 5565 ip route add 0.0.0.0/0 via 127.19.x.y dev veth013
	err := env.execInsideNs(containerPid, func() error {
		link, err := netlink.LinkByName(peerVeth)
		if err != nil {
			return err
		}
		dst, err := netlink.ParseIPNet("0.0.0.0/0")
		if err != nil {
			return err
		}
		gw := net.ParseIP(env.config.HostBridgeIP)
		return netlink.RouteAdd(&netlink.Route{
			LinkIndex: link.Attrs().Index,
			Dst:       dst,
			Gw:        gw,
		})
	})
	if err != nil {
		logger.ErrorLogger().Printf("Impossible to setup route inside the netns: %v\n", err)
		return err
	}
	return nil
}

func (env *Environment) setIPv6ContainerRoutes(containerPid int, peerVeth string) error {
	err := env.execInsideNs(containerPid, func() error {
		link, err := netlink.LinkByName(peerVeth)
		if err != nil {
			return err
		}
		dstv6, err := netlink.ParseIPNet("::/0")
		if err != nil {
			return err
		}
		gwv6 := net.ParseIP(env.config.HostBridgeIPv6)
		return netlink.RouteAdd(&netlink.Route{
			LinkIndex: link.Attrs().Index,
			Dst:       dstv6,
			Gw:        gwv6,
		})
	})
	if err != nil {
		logger.ErrorLogger().Printf("Impossible to setup IPv6 route inside the netns: %v\n", err)
		return err
	}
	return nil
}

// setup the address of the network namespace veth
func (env *Environment) addPeerLinkNetwork(nspid int, addr string, vethname string) error {
	netlinkAddr, err := netlink.ParseAddr(addr)
	if err != nil {
		return err
	}
	err = env.execInsideNs(nspid, func() error {
		link, err := netlink.LinkByName(vethname)
		if err != nil {
			return err
		}
		err = netlink.AddrAdd(link, netlinkAddr)
		if err == nil {
			err = netlink.LinkSetUp(link)
		}
		return err
	})
	if err != nil {
		return err
	}
	return err
}

// setup the address of the network namespace veth based on Ns name
func (env *Environment) addPeerLinkNetworkByNsName(NsName string, addr string, vethname string) error {
	netlinkAddr, err := netlink.ParseAddr(addr)
	if err != nil {
		return err
	}
	err = env.execInsideNsByName(NsName, func() error {
		link, err := netlink.LinkByName(vethname)
		if err != nil {
			return err
		}
		err = netlink.AddrAdd(link, netlinkAddr)
		if err == nil {
			err = netlink.LinkSetUp(link)
		}
		return err
	})
	return err
}

// disable Duplicate Address Detection (DAD) for IPv6 interfaces in namespace
// to prevent interface startup delay
func (env *Environment) disableDAD(pid int, vethname string) error {
	err := env.execInsideNs(pid, func() error {
		cmd := exec.Command("sysctl", "-w", "net.ipv6.conf.default.accept_dad=0")
		err := cmd.Run()
		if err != nil {
			return err
		}
		cmd = exec.Command("sysctl", "-w", "net.ipv6.conf."+vethname+".accept_dad=0")
		err = cmd.Run()
		return err
	})
	return err
}

// Execute function inside a namespace
func (env *Environment) execInsideNs(pid int, function func() error) error {
	var containerNs netns.NsHandle

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	stdNetns, err := netns.Get()
	if err == nil {
		defer func() {
			if err := stdNetns.Close(); err != nil {
				logger.ErrorLogger().Printf("Unable to close the host namespace handle: %v", err)
			}
		}()
		containerNs, err = netns.GetFromPid(pid)
		if err == nil {
			defer func() {
				if err := netns.Set(stdNetns); err != nil {
					logger.ErrorLogger().Printf("Unable to switch back to the host namespace: %v", err)
				}
			}()
			err = netns.Set(containerNs)
			if err == nil {
				err = function()
			}
		}
	}
	return err
}

// Execute function inside a namespace based on Ns name
func (env *Environment) execInsideNsByName(Nsname string, function func() error) error {
	var containerNs netns.NsHandle

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	stdNetns, err := netns.Get()
	if err == nil {
		defer func() {
			if err := stdNetns.Close(); err != nil {
				logger.ErrorLogger().Printf("Unable to close the host namespace handle: %v", err)
			}
		}()
		containerNs, err = netns.GetFromName(Nsname)
		if err == nil {
			defer func() {
				if err := netns.Set(stdNetns); err != nil {
					logger.ErrorLogger().Printf("Unable to switch back to the host namespace: %v", err)
				}
			}()
			err = netns.Set(containerNs)
			if err == nil {
				err = function()
			}
		}
	}
	return err
}

// BookVethNumber Update the veth number to be used for the next veth
func (env *Environment) BookVethNumber() {
	env.nextVethNumber = env.nextVethNumber + 1
}

// CreateHostBridge create host bridge if it has not been created yet, return the current host bridge name or the newly created one
func (env *Environment) CreateHostBridge() error {
	// check current declared bridges
	devices, err := net.Interfaces()
	if err != nil {
		return err
	}

	// is HostBridgeName already created? DESTROY IT
	for _, ifce := range devices {
		if ifce.Name == env.config.HostBridgeName {
			logger.DebugLogger().Println("Removing previous bridge")
			env.Destroy()
		}
	}

	// otherwise create it
	logger.DebugLogger().Printf("Creating new bridge: %s\n", env.config.HostBridgeName)
	createbridgeCmd := exec.Command("ip", "link", "add", "name", env.config.HostBridgeName, "mtu", strconv.Itoa(env.mtusize), "type", "bridge")
	_, err = createbridgeCmd.Output()
	if err != nil {
		return err
	}

	// assign ip to the bridge
	logger.DebugLogger().Println("Assigning IPv4 to the new bridge")
	bridgeIpCmd := exec.Command("ip", "a", "add",
		env.config.HostBridgeIP+env.config.HostBridgeMask, "dev", env.config.HostBridgeName)
	_, err = bridgeIpCmd.Output()
	if err != nil {
		return err
	}

	logger.DebugLogger().Println("Assigning IPv6 to the new bridge")
	bridgeIpv6Cmd := exec.Command("ip", "a", "add",
		env.config.HostBridgeIPv6+env.config.HostBridgeIPv6Prefix, "dev", env.config.HostBridgeName)
	_, err = bridgeIpv6Cmd.Output()
	if err != nil {
		return err
	}

	// bring the bridge up
	logger.DebugLogger().Println("Setting bridge UP")
	bridgeUpCmd := exec.Command("ip", "link", "set", "dev", env.config.HostBridgeName, "up")
	_, err = bridgeUpCmd.Output()
	if err != nil {
		return err
	}

	return nil
}

// Resolver exposes the packet-path Service IP resolver, so it can be wired
// into the proxy and handed to mqtt as a jobEnvironmentManagerActions.
func (env *Environment) Resolver() *resolver.ServiceResolver {
	return env.resolver
}

// GetTableEntriesOnNode performs a search in the local ServiceCache for entries with the NodeIp of this node
func (env *Environment) GetTableEntriesOnNode() []TableEntryCache.TableEntry {
	return env.resolver.GetTableEntriesOnNode()
}

// RefreshServiceTable force a table query refresh for a service
func (env *Environment) RefreshServiceTable(jobname string) {
	env.resolver.RefreshServiceTable(jobname)
}

func (env *Environment) RemoveServiceEntries(jobname string) {
	env.resolver.RemoveServiceEntries(jobname)
}

// RemoveNsIPEntry removes the translation table entry owning ip, for callers
// that already have the address rather than a job name.
func (env *Environment) RemoveNsIPEntry(ip net.IP) error {
	return env.resolver.RemoveNsIPEntry(ip)
}

func (env *Environment) generateAddress() (net.IP, error) {
	var result net.IP
	if len(env.addrCache) > 0 {
		result, env.addrCache = env.addrCache[0], env.addrCache[1:]
	} else {
		result = env.nextContainerIP
		if env.totNextAddr < 62 {
			env.totNextAddr++
		} else {
			logger.ErrorLogger().Printf("exhausted IPv4 address space")
			return result, errors.New("IPv4 address space exhausted")
		}
		env.nextContainerIP = network.NextIPv4(env.nextContainerIP, 1)
	}
	return result, nil
}

func (env *Environment) generateIPv6Address() (net.IP, error) {
	var result net.IP
	if len(env.addrCachev6) > 0 {
		result, env.addrCachev6 = env.addrCachev6[0], env.addrCachev6[1:]
	} else {
		result = env.nextContainerIPv6
		if env.totNextAddrv6 < 255 {
			env.totNextAddrv6++
		} else {
			logger.ErrorLogger().Printf("exhausted IPv6 address space")
			return result, errors.New("IPv6 address space exhausted")
		}
		env.nextContainerIPv6 = network.NextIPv6(env.nextContainerIPv6, 1)
	}
	return result, nil
}

func (env *Environment) freeContainerAddress(ip net.IP) {
	// if ip is an IPv4 addr
	if err := ip.To4(); err != nil {
		env.addrCache = append(env.addrCache, ip)
	} else
	// else check whether it is a correct IPv6 address
	// this cannot be an IPv4-to-IPv6 mapped IPv6 addr, as we handle IPv4 beforehand
	if err = ip.To16(); err != nil {
		env.addrCachev6 = append(env.addrCachev6, ip)
	}
}
