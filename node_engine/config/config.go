package config

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"go_node_engine/logger"
	"go_node_engine/util/iotools"
	"os"
	"strings"
	"sync"
)

const (
	DefaultLogDir  = "/tmp"
	AutoOakNetwork = "default"
	PublicIPFalse  = PublicIPMode("false")
	PublicIPAuto   = PublicIPMode("auto")
)

// Need to use a variable for the config path so that tests can override it
var (
	confDir  = "/etc/oakestra"
	confPath = "/etc/oakestra/conf.json"
)

// RuntimeType is the type of runtime that the node executes
type RuntimeType string

// RuntimeType constants
const (
	CONTAINER_RUNTIME RuntimeType = "docker"
	UNIKERNEL_RUNTIME RuntimeType = "unikernel"
	CROSVM_RUNTIME    RuntimeType = "crosvm"
)

type ConfFile struct {
	ConfVersion     string           `json:"conf_version"`
	Mode            NodeMode         `json:"mode"`
	NodeUUID        string           `json:"node_uuid"`
	ClusterAddress  string           `json:"cluster_address"`
	ClusterSSL      bool             `json:"cluster_ssl"`
	ClusterPort     int              `json:"cluster_port"`
	AppLogs         string           `json:"app_logs"`
	OverlayNetwork  string           `json:"overlay_network"`
	PublicIp        PublicIPMode     `json:"public_ip"`
	NetPort         int              `json:"overlay_network_port"`
	CertFile        string           `json:"mqtt_cert_file"`
	KeyFile         string           `json:"mqtt_key_file"`
	P2P             P2PConfig        `json:"p2p"`
	Addons          []Addon          `json:"addons"`
	Virtualizations []Virtualization `json:"virtualizations"`
	CSIDrivers      []CSIDriverType  `json:"csi_drivers"`
}

// NodeMode selects whether the worker attaches to a cluster orchestrator or runs
// in the decentralised peer-to-peer mesh.
type NodeMode string

const (
	MODE_CLUSTER NodeMode = "cluster"
	MODE_P2P     NodeMode = "p2p"
)

// ParseNodeMode normalises a user-provided mode string, defaulting to cluster mode.
func ParseNodeMode(mode string) NodeMode {
	switch strings.TrimSpace(strings.ToLower(mode)) {
	case string(MODE_P2P):
		return MODE_P2P
	default:
		return MODE_CLUSTER
	}
}

// P2PConfig holds all peer-to-peer mode parameters.
// The gossip PSK keyring and the data-plane AEAD key are obtained at enrollment
// and stored under /etc/oakestra/p2p/ — they are NOT kept in this JSON.
type P2PConfig struct {
	BootstrapPeers       []string      `json:"bootstrap_peers"`          // optional static seeds "ip:port"
	Discovery            string        `json:"discovery"`                // "mdns" (default): seeds plus mDNS on the LAN | "static": seeds only
	NodeCert             string        `json:"node_cert"`                // this node's self-signed cert
	NodeKey              string        `json:"node_key"`                 // this node's private key (never leaves node)
	GossipPort           int           `json:"gossip_port"`              // default 50104
	EnrollPort           int           `json:"enroll_port"`              // TLS enrollment endpoint, default 50106
	ServiceIPBlock       string        `json:"service_ip_block"`         // /24 of 10.30.0.0/16 the node starts allocating service addresses from
	GlobalIPRange        string        `json:"global_ip_range"`          // range of network-wide unique addresses a new network is created with, default 10.20.0.0/14; a joining node takes the network's
	SchedSample          int           `json:"sched_sample"`             // members asked per placement probe, default 3
	SchedProbeTimeoutSec int           `json:"sched_probe_timeout_sec"`  // wait for a probe's answers, default 5
	SchedRetryMaxSec     int           `json:"sched_retry_max_sec"`      // PENDING retry backoff cap, default 300
	ReplicaFactor        int           `json:"replica_factor"`           // SLA custodians per job, default 3
	Pending              PendingEnroll `json:"pending_enroll,omitempty"` // one-shot join params (cleared after enrollment)
	PendingPortal        PendingPortal `json:"pending_portal,omitempty"` // one-shot portal registration (cleared once linked)
}

// PendingPortal carries the parameters of a portal registration from the boot command
// to the daemon, which registers the network with the portal and clears them.
type PendingPortal struct {
	URL          string `json:"url"`          // portal base address
	Installation string `json:"installation"` // installation id issued by the portal
	Code         string `json:"code"`         // one-time registration code
	CertPin      string `json:"cert_pin"`     // optional sha256 fingerprint of the portal's certificate
	Insecure     bool   `json:"insecure"`     // accept a portal reached over plain http
}

// PendingEnroll carries one-shot enrollment parameters from the boot/config command
// to the daemon, which runs the enrollment handshake and clears them.
type PendingEnroll struct {
	Init   bool   `json:"init"`    // genesis: create a new network
	Join   string `json:"join"`    // enrollment bootstrap address ip:port
	Token  string `json:"token"`   // single-use join token
	CaHash string `json:"ca_hash"` // trust-anchor pin (sha256:...)
}

// HasPendingEnroll reports whether the node still needs to run enrollment.
func (p P2PConfig) HasPendingEnroll() bool {
	return p.Pending.Init || p.Pending.Join != ""
}

// GenDefaultP2PConfig returns the P2P defaults. These are inert while Mode=cluster.
func GenDefaultP2PConfig() P2PConfig {
	return P2PConfig{
		BootstrapPeers:       []string{},
		Discovery:            "mdns",
		GossipPort:           50104,
		EnrollPort:           50106,
		SchedSample:          3,
		SchedProbeTimeoutSec: 5,
		SchedRetryMaxSec:     300,
		ReplicaFactor:        3,
	}
}

type PublicIPMode string

func ParsePublicIPMode(mode string) PublicIPMode {
	normalized := strings.TrimSpace(strings.ToLower(mode))
	switch normalized {
	case "", string(PublicIPFalse):
		return PublicIPFalse
	case string(PublicIPAuto), "true":
		return PublicIPAuto
	default:
		return PublicIPMode(strings.TrimSpace(mode))
	}
}

func (m PublicIPMode) normalized() string {
	return strings.TrimSpace(strings.ToLower(string(m)))
}

func (m PublicIPMode) IsDisabled() bool {
	normalized := m.normalized()
	return normalized == "" || normalized == string(PublicIPFalse)
}

func (m PublicIPMode) IsAuto() bool {
	normalized := m.normalized()
	return normalized == string(PublicIPAuto) || normalized == "true"
}

func (m PublicIPMode) Value() string {
	normalized := m.normalized()
	if normalized == "" || normalized == string(PublicIPFalse) {
		return string(PublicIPFalse)
	}
	if normalized == string(PublicIPAuto) || normalized == "true" {
		return string(PublicIPAuto)
	}
	return strings.TrimSpace(string(m))
}

func (m PublicIPMode) MarshalJSON() ([]byte, error) {
	return json.Marshal(m.Value())
}

func (m *PublicIPMode) UnmarshalJSON(data []byte) error {
	var boolMode bool
	if err := json.Unmarshal(data, &boolMode); err == nil {
		if boolMode {
			*m = PublicIPAuto
			return nil
		}
		*m = PublicIPFalse
		return nil
	}

	var stringMode string
	if err := json.Unmarshal(data, &stringMode); err == nil {
		*m = ParsePublicIPMode(stringMode)
		return nil
	}

	return fmt.Errorf("invalid public_ip mode: expected boolean or string, got %s", data)
}

type Addon struct {
	Name   string   `json:"addon_name"`
	Active bool     `json:"addon_active"`
	Config []string `json:"addon_config"`
}

type Virtualization struct {
	Name    string   `json:"virtualization_name"`
	Runtime string   `json:"virtualization_runtime"`
	Active  bool     `json:"virtualization_active"`
	Config  []string `json:"virtualization_config"`
}

// UnmarshalJSON also accepts the misspelled "virutalizaiton_*" keys written by
// NodeEngine versions before the JSON tags were fixed, so existing config files
// keep their virtualization entries.
func (v *Virtualization) UnmarshalJSON(data []byte) error {
	type current Virtualization
	var legacy struct {
		current
		LegacyName    string   `json:"virutalizaiton_name"`
		LegacyRuntime string   `json:"virutalizaiton_runtime"`
		LegacyActive  bool     `json:"virutalizaiton_active"`
		LegacyConfig  []string `json:"virutalizaiton_config"`
	}
	if err := json.Unmarshal(data, &legacy); err != nil {
		return err
	}
	*v = Virtualization(legacy.current)
	if v.Runtime == "" && legacy.LegacyRuntime != "" {
		*v = Virtualization{
			Name:    legacy.LegacyName,
			Runtime: legacy.LegacyRuntime,
			Active:  legacy.LegacyActive,
			Config:  legacy.LegacyConfig,
		}
	}
	return nil
}

// repairVirtualizations drops entries without a runtime, which an older NodeEngine
// leaves behind when it rewrites a config whose keys it cannot read. If that removed
// the container runtime, the default containerd entry is restored: without it the
// node advertises no container support and every container workload is refused.
// It reports whether conf changed.
func repairVirtualizations(conf *ConfFile) bool {
	kept := make([]Virtualization, 0, len(conf.Virtualizations))
	for _, v := range conf.Virtualizations {
		if v.Runtime != "" {
			kept = append(kept, v)
		}
	}
	dropped := len(conf.Virtualizations) - len(kept)
	if dropped == 0 {
		return false
	}
	logger.WarnLogger("Config: dropped %d virtualization entr(ies) without a runtime (written by an incompatible NodeEngine version)", dropped)
	hasContainer := false
	for _, v := range kept {
		if v.Runtime == string(CONTAINER_RUNTIME) {
			hasContainer = true
		}
	}
	if !hasContainer {
		logger.WarnLogger("Config: restoring the default containerd virtualization")
		kept = append(kept, Default().Virtualizations...)
	}
	conf.Virtualizations = kept
	return true
}

// CSIDriverType describes a locally available CSI plugin endpoint.
// The Endpoint must point to the plugin's UNIX domain socket, typically
// provided via the CSI_ENDPOINT environment variable or a per-plugin config.
type CSIDriverType struct {
	// Name is the CSI driver name returned by GetPluginInfo (e.g. "nfs.csi.k8s.io")
	Name string `json:"csi_driver_name"`
	// Endpoint is the UNIX domain socket path for this CSI plugin (e.g. "/var/lib/kubelet/plugins/nfs.csi.k8s.io/csi.sock")
	Endpoint string `json:"csi_driver_endpoint"`
}

// mu serializes all reads and writes to confPath within this process.
var mu sync.Mutex

// Read loads the node configuration from /etc/oakestra/conf.json. If the file
// is missing or empty it writes and returns the default configuration.
func Read() (ConfFile, error) {
	mu.Lock()
	defer mu.Unlock()

	data, err := os.ReadFile(confPath)
	if errors.Is(err, os.ErrNotExist) || (err == nil && len(data) == 0) {
		logger.InfoLogger("Config file missing or empty, using default configuration")
		def := Default()
		return def, writeLocked(def)
	}
	if err != nil {
		return ConfFile{}, err
	}

	var clusterConf ConfFile
	if err := json.Unmarshal(data, &clusterConf); err != nil {
		logger.ErrorLogger("Error reading configuration: %v, resetting the file\n", err)
		if resetErr := writeLocked(Default()); resetErr != nil {
			return ConfFile{}, resetErr
		}
		return ConfFile{}, err
	}
	if repairVirtualizations(&clusterConf) {
		if err := writeLocked(clusterConf); err != nil {
			logger.ErrorLogger("Unable to persist the repaired configuration: %v", err)
		}
	}
	return clusterConf, nil
}

// Write persists the given node configuration to /etc/oakestra/conf.json,
// overwriting any existing content.
func Write(conf ConfFile) error {
	mu.Lock()
	defer mu.Unlock()
	return writeLocked(conf)
}

// ClearPendingEnroll removes the join parameters once they were used.
func ClearPendingEnroll() error {
	return update(func(c *ConfFile) { c.P2P.Pending = PendingEnroll{} })
}

// ClearPendingPortal removes the portal registration once the network is linked.
func ClearPendingPortal() error {
	return update(func(c *ConfFile) { c.P2P.PendingPortal = PendingPortal{} })
}

// update changes the configuration as it is now. A copy read earlier would take back
// what was set since.
func update(change func(*ConfFile)) error {
	conf, err := Read()
	if err != nil {
		return err
	}
	change(&conf)
	return Write(conf)
}

// writeLocked assumes mu is already held by the caller.
func writeLocked(conf ConfFile) error {
	data, err := json.Marshal(conf)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(confDir, 0755); err != nil {
		logger.ErrorLogger("Failed to create config directory %s: %v\n", confDir, err)
		return err
	}
	// The file is world-readable, as tools run by other users read the node's mode from
	// it, except while it holds a join token or a portal registration code: those are
	// secrets until the daemon has used and cleared them.
	perm := os.FileMode(0644)
	if conf.P2P.Pending.Token != "" || conf.P2P.PendingPortal.Code != "" {
		perm = 0600
	}
	// Never in place: a reader in another process would see a part of the file, take it
	// for damaged and reset it.
	return iotools.WriteFileAtomic(confPath, data, perm)
}

// Default returns the built-in node configuration used when no config file
// exists yet or an existing one cannot be parsed.
func Default() ConfFile {
	return ConfFile{
		ConfVersion:    "1.0",
		Mode:           MODE_CLUSTER,
		ClusterAddress: "0.0.0.0",
		ClusterPort:    10100,
		ClusterSSL:     false,
		AppLogs:        DefaultLogDir,
		OverlayNetwork: AutoOakNetwork,
		PublicIp:       PublicIPFalse,
		NetPort:        0,
		P2P:            GenDefaultP2PConfig(),
		Virtualizations: []Virtualization{
			{
				Name:    "containerd",
				Runtime: string(CONTAINER_RUNTIME),
				Active:  true,
				Config:  []string{},
			},
		},
	}
}

// GenerateNodeUUID returns a random RFC-4122-ish v4 UUID string. Used to give a
// p2p node a stable identity in place of the cluster-assigned id.
func GenerateNodeUUID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// Mode returns the configured node mode, defaulting to cluster if unset (back-compat
// with configs written before p2p mode existed).
func (c ConfFile) NodeModeOrDefault() NodeMode {
	if c.Mode == "" {
		return MODE_CLUSTER
	}
	return c.Mode
}
