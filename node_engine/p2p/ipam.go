package p2p

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"go_node_engine/util/iotools"
	"hash/fnv"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
)

// ServiceIPRange is where the addresses a service is reached at as a whole come from.
const ServiceIPRange = "10.30.0.0/16"

// DefaultGlobalIPRange is where the addresses that must be unique across the whole
// network come from, unless the network was created with another range. It sits inside
// 10.16.0.0/12, which Oakestra already claims.
const DefaultGlobalIPRange = "10.20.0.0/14"

// IPAM allocates this node's addresses. A node draws only from /24 blocks it owns: one
// inside the service range for the addresses services are reached at, one inside the
// global range for instance addresses, which every packet an instance sends is sourced
// from and which therefore identify it network-wide.
type IPAM struct {
	mu      sync.Mutex
	service netip.Prefix
	global  netip.Prefix
	// globalRange is the whole range global is a block of.
	globalRange netip.Prefix
	path        string
	allocated   map[string]bool
}

// BlockFor derives the default /24 block octet from the node UUID.
func BlockFor(nodeUUID string) byte {
	return byte(blockIndex(nodeUUID) % 256)
}

func blockIndex(nodeUUID string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(nodeUUID))
	return h.Sum32()
}

// blockIn returns the index-th /24 of an IPv4 range, wrapping around at its end. A
// range smaller than a /24 is one block.
func blockIn(ipRange netip.Prefix, index uint32) netip.Prefix {
	if ipRange.Bits() >= 24 {
		return ipRange.Masked()
	}
	blocks := uint32(1) << (24 - ipRange.Bits())
	base := binary.BigEndian.Uint32(ipRange.Masked().Addr().AsSlice())
	var addr [4]byte
	binary.BigEndian.PutUint32(addr[:], base+(index%blocks)<<8)
	return netip.PrefixFrom(netip.AddrFrom4(addr), 24)
}

// NewIPAM opens (or creates) the persisted allocation set. configuredBlock overrides
// the node's block in the service range; globalRange is the network's range of
// network-wide unique addresses, empty for the default.
func NewIPAM(nodeUUID string, configuredBlock string, globalRange string) (*IPAM, error) {
	dir, err := iotools.CreateOakestraStateDir()
	if err != nil {
		return nil, err
	}
	block := uint32(BlockFor(nodeUUID))
	if configuredBlock != "" {
		// configured as "10.30.<B>.0/24" or plain "<B>"
		var b int
		if _, err := fmt.Sscanf(configuredBlock, "10.30.%d.0/24", &b); err == nil {
			block = uint32(byte(b))
		} else if _, err := fmt.Sscanf(configuredBlock, "%d", &b); err == nil {
			block = uint32(byte(b))
		}
	}
	if globalRange == "" {
		globalRange = DefaultGlobalIPRange
	}
	global, err := netip.ParsePrefix(globalRange)
	if err != nil || !global.Addr().Is4() {
		return nil, fmt.Errorf("global IP range %q is not an IPv4 range in CIDR form", globalRange)
	}
	ip := &IPAM{
		service:     blockIn(netip.MustParsePrefix(ServiceIPRange), block),
		global:      blockIn(global, blockIndex(nodeUUID)),
		globalRange: global.Masked(),
		path:        filepath.Join(dir, "ipam.json"),
		allocated:   map[string]bool{},
	}
	data, err := os.ReadFile(ip.path)
	if err == nil {
		var list []string
		if json.Unmarshal(data, &list) == nil {
			for _, a := range list {
				ip.allocated[a] = true
			}
		}
	}
	return ip, nil
}

// Block returns this node's block in the service range, in CIDR form.
func (i *IPAM) Block() string { return i.service.String() }

// GlobalBlock returns this node's block in the global range, in CIDR form.
func (i *IPAM) GlobalBlock() string { return i.global.String() }

// Alloc returns the next free address of the node's service block and persists the
// allocation.
func (i *IPAM) Alloc() (string, error) {
	return i.allocIn(i.service)
}

// AllocGlobal returns the next free address of the node's global block and persists
// the allocation. These are the addresses that are unique network-wide: instance
// addresses, and the service address of a service every app may reach.
func (i *IPAM) AllocGlobal() (string, error) {
	return i.allocIn(i.global)
}

// CheckServiceAddress reports whether a service may be reached at an address its SLA
// asks for. A service visible platform-wide can be called from anywhere, so its
// address has to come from the global range, where nothing else can hold it; every
// other service address belongs in the service range, where an address only has to
// be unique among the services that can see each other.
func (i *IPAM) CheckServiceAddress(address string, platformWide bool) error {
	addr, err := netip.ParseAddr(address)
	if err != nil {
		return fmt.Errorf("rr_ip %q is not an IP address", address)
	}
	if platformWide {
		if !i.globalRange.Contains(addr) {
			return fmt.Errorf("rr_ip %s: a service with inbound scope \"platform\" needs an address in %s", address, i.globalRange)
		}
		return nil
	}
	if !netip.MustParsePrefix(ServiceIPRange).Contains(addr) {
		return fmt.Errorf("rr_ip %s is outside %s", address, ServiceIPRange)
	}
	return nil
}

func (i *IPAM) allocIn(block netip.Prefix) (string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	// the block's first and last address are left out: valid, but .0 and .255 confuse
	// people and some tools
	candidate := block.Addr().Next()
	for ; block.Contains(candidate.Next()); candidate = candidate.Next() {
		if !i.allocated[candidate.String()] {
			i.allocated[candidate.String()] = true
			return candidate.String(), i.saveLocked()
		}
	}
	return "", fmt.Errorf("address block %s exhausted", block)
}

// Free releases an IP back to the block.
func (i *IPAM) Free(ip string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.allocated, ip)
	_ = i.saveLocked()
}

func (i *IPAM) saveLocked() error {
	list := make([]string, 0, len(i.allocated))
	for a := range i.allocated {
		list = append(list, a)
	}
	data, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return os.WriteFile(i.path, data, 0o600)
}
