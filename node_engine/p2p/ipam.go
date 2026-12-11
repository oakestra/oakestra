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
	"sort"
	"strings"
	"sync"
)

// ServiceIPRange is where the addresses a service is reached at as a whole come from.
// Such an address only has to be unique among the services that can see each other, so
// the same one can be in use by several apps that cannot.
const ServiceIPRange = "10.30.0.0/16"

// DefaultGlobalIPRange is where the addresses that must be unique across the whole
// network come from, unless the network was created with another range. It sits inside
// 10.16.0.0/12, which Oakestra already claims.
const DefaultGlobalIPRange = "10.20.0.0/14"

// globalClaim names the node's block of the global range among its block claims;
// serviceClaim names its block of the service range for one app.
const globalClaim = "global"

func serviceClaim(app string) string { return "svc " + app }

// IPAM allocates this node's addresses. A node draws from /24 blocks it claims: one
// inside the global range, for the addresses that identify something network-wide
// (instance addresses, which every packet an instance sends is sourced from, and the
// address of a service every app may reach), and one inside the service range per app
// it creates services for.
//
// Nothing here talks to other nodes. Whether an address or a block is free elsewhere is
// the caller's knowledge, passed in as a function.
type IPAM struct {
	mu          sync.Mutex
	nodeUUID    string
	configured  int // service block index from the configuration, -1 if none
	globalRange netip.Prefix
	path        string
	// allocated holds global addresses as "addr" and service addresses as "app addr":
	// the same service address may be handed out to apps that cannot see each other.
	allocated map[string]bool
	// blocks holds, per claim, the index of the block the node moved to when the one
	// derived from its UUID was taken or full.
	blocks map[string]uint32
}

type ipamFile struct {
	Allocated []string          `json:"allocated"`
	Blocks    map[string]uint32 `json:"blocks,omitempty"`
}

// BlockFor derives the default /24 block octet from the node UUID.
func BlockFor(nodeUUID string) byte {
	return byte(blockIndex(nodeUUID) % 256)
}

func blockIndex(seed string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(seed))
	return h.Sum32()
}

// blockCount is the number of /24 blocks in an IPv4 range; a smaller range is one block.
func blockCount(ipRange netip.Prefix) uint32 {
	if ipRange.Bits() >= 24 {
		return 1
	}
	return uint32(1) << (24 - ipRange.Bits())
}

// blockIn returns the index-th /24 of an IPv4 range, wrapping around at its end. A
// range smaller than a /24 is one block.
func blockIn(ipRange netip.Prefix, index uint32) netip.Prefix {
	if ipRange.Bits() >= 24 {
		return ipRange.Masked()
	}
	base := binary.BigEndian.Uint32(ipRange.Masked().Addr().AsSlice())
	var addr [4]byte
	binary.BigEndian.PutUint32(addr[:], base+(index%blockCount(ipRange))<<8)
	return netip.PrefixFrom(netip.AddrFrom4(addr), 24)
}

// NewIPAM opens (or creates) the persisted allocation set. configuredBlock overrides
// the block the node starts from in the service range; globalRange is the network's
// range of network-wide unique addresses, empty for the default.
func NewIPAM(nodeUUID string, configuredBlock string, globalRange string) (*IPAM, error) {
	dir, err := iotools.CreateOakestraStateDir()
	if err != nil {
		return nil, err
	}
	configured := -1
	if configuredBlock != "" {
		// configured as "10.30.<B>.0/24" or plain "<B>"
		var b int
		if _, err := fmt.Sscanf(configuredBlock, "10.30.%d.0/24", &b); err == nil {
			configured = int(byte(b))
		} else if _, err := fmt.Sscanf(configuredBlock, "%d", &b); err == nil {
			configured = int(byte(b))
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
		nodeUUID:    nodeUUID,
		configured:  configured,
		globalRange: global.Masked(),
		path:        filepath.Join(dir, "ipam.json"),
		allocated:   map[string]bool{},
		blocks:      map[string]uint32{},
	}
	if data, err := os.ReadFile(ip.path); err == nil {
		var file ipamFile
		if json.Unmarshal(data, &file) != nil {
			// written before block moves were recorded: a bare list of addresses
			_ = json.Unmarshal(data, &file.Allocated)
		}
		for _, a := range file.Allocated {
			ip.allocated[a] = true
		}
		for claim, index := range file.Blocks {
			ip.blocks[claim] = index
		}
	}
	return ip, nil
}

// rangeOf returns the range a claim's blocks are cut from.
func (i *IPAM) rangeOf(claim string) netip.Prefix {
	if claim == globalClaim {
		return i.globalRange
	}
	return netip.MustParsePrefix(ServiceIPRange)
}

// indexLocked returns the index of the block a claim currently stands for.
func (i *IPAM) indexLocked(claim string) uint32 {
	if index, moved := i.blocks[claim]; moved {
		return index
	}
	switch {
	case claim == globalClaim:
		return blockIndex(i.nodeUUID)
	case i.configured >= 0:
		return uint32(i.configured)
	default:
		return blockIndex(i.nodeUUID + "|" + claim)
	}
}

func (i *IPAM) blockLocked(claim string) netip.Prefix {
	return blockIn(i.rangeOf(claim), i.indexLocked(claim))
}

// GlobalBlock returns this node's block in the global range, in CIDR form.
func (i *IPAM) GlobalBlock() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.blockLocked(globalClaim).String()
}

// ServiceBlock returns this node's block in the service range for an app, in CIDR form.
func (i *IPAM) ServiceBlock(app string) string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.blockLocked(serviceClaim(app)).String()
}

// BlockClaims are the blocks a node allocates from, as it announces them to the others.
type BlockClaims struct {
	Global string `json:"global"`
	// Service maps an app ("appname.appns") to the node's block for it. Only apps the
	// node holds an address for are listed.
	Service map[string]string `json:"service,omitempty"`
}

// Claims returns the blocks this node currently allocates from.
func (i *IPAM) Claims() BlockClaims {
	i.mu.Lock()
	defer i.mu.Unlock()
	claims := BlockClaims{Global: i.blockLocked(globalClaim).String(), Service: map[string]string{}}
	for key := range i.allocated {
		if app, _, isService := strings.Cut(key, " "); isService {
			claims.Service[app] = i.blockLocked(serviceClaim(app)).String()
		}
	}
	return claims
}

// MoveBlock gives up the block a claim stands for and takes the next one for which
// free answers true, returning it. Addresses already handed out stay where they are;
// only later allocations come from the new block.
func (i *IPAM) MoveBlock(claim string, free func(block netip.Prefix) bool) (netip.Prefix, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	ipRange := i.rangeOf(claim)
	current := i.indexLocked(claim)
	for step := uint32(1); step < blockCount(ipRange); step++ {
		if block := blockIn(ipRange, current+step); free(block) {
			i.blocks[claim] = (current + step) % blockCount(ipRange)
			return block, i.saveLocked()
		}
	}
	return netip.Prefix{}, fmt.Errorf("no free block left in %s", ipRange)
}

// AllocGlobal returns a free address of the node's global block and persists the
// allocation. taken reports addresses known to be in use elsewhere in the network; it
// may be nil.
func (i *IPAM) AllocGlobal(taken func(address string) bool) (string, error) {
	return i.alloc(globalClaim, func(address string) bool {
		return i.allocated[address] || (taken != nil && taken(address))
	}, func(address string) string { return address })
}

// AllocService returns a free address of the node's service block for app and persists
// the allocation. group lists the apps whose services can see app's (app included):
// the address must be free in all of them. taken reports addresses known to be in use
// by the group elsewhere in the network; it may be nil.
func (i *IPAM) AllocService(app string, group []string, taken func(address string) bool) (string, error) {
	return i.alloc(serviceClaim(app), func(address string) bool {
		if i.allocated[address] || i.allocated[app+" "+address] {
			return true
		}
		for _, other := range group {
			if i.allocated[other+" "+address] {
				return true
			}
		}
		return taken != nil && taken(address)
	}, func(address string) string { return app + " " + address })
}

// alloc walks the claim's block, then the blocks after it, for the first address that
// is not inUse. Finding it in a later block moves the claim there.
func (i *IPAM) alloc(claim string, inUse func(address string) bool, key func(address string) string) (string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	ipRange := i.rangeOf(claim)
	start := i.indexLocked(claim)
	for step := uint32(0); step < blockCount(ipRange); step++ {
		block := blockIn(ipRange, start+step)
		// the block's first and last address are left out: valid, but .0 and .255
		// confuse people and some tools
		for candidate := block.Addr().Next(); block.Contains(candidate.Next()); candidate = candidate.Next() {
			if inUse(candidate.String()) {
				continue
			}
			if step > 0 {
				i.blocks[claim] = (start + step) % blockCount(ipRange)
			}
			i.allocated[key(candidate.String())] = true
			return candidate.String(), i.saveLocked()
		}
	}
	return "", fmt.Errorf("no free address left in %s", ipRange)
}

// ReserveService records a service address the node did not pick itself, such as one
// requested in an SLA, so later allocations for the same apps avoid it.
func (i *IPAM) ReserveService(app, address string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.allocated[app+" "+address] = true
	_ = i.saveLocked()
}

// ReserveGlobal records a global address the node did not pick itself.
func (i *IPAM) ReserveGlobal(address string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.allocated[address] = true
	_ = i.saveLocked()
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

// IsGlobal reports whether an address lies in the range of network-wide unique addresses.
func (i *IPAM) IsGlobal(address string) bool {
	addr, err := netip.ParseAddr(address)
	return err == nil && i.globalRange.Contains(addr)
}

// Free releases an address the node holds: a global one, or a service address of app.
// Releasing an address the node does not hold does nothing, so every node that learns
// an address is gone can call this.
func (i *IPAM) Free(app, address string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.allocated, address)
	delete(i.allocated, app+" "+address)
	_ = i.saveLocked()
}

func (i *IPAM) saveLocked() error {
	file := ipamFile{Allocated: make([]string, 0, len(i.allocated)), Blocks: i.blocks}
	for a := range i.allocated {
		file.Allocated = append(file.Allocated, a)
	}
	sort.Strings(file.Allocated)
	data, err := json.Marshal(file)
	if err != nil {
		return err
	}
	return os.WriteFile(i.path, data, 0o600)
}
