package p2p

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"go_node_engine/config"
	"go_node_engine/logger"
	"go_node_engine/util/iotools"
	"io"
	"io/fs"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Security & onboarding (gossip-anchored roster — no CA):
//   - every node has a locally-generated keypair + SELF-SIGNED cert
//   - trust = a roster of member cert fingerprints, handed over at enrollment
//   - admission = single-use short-TTL join tokens minted by any member
//   - the enrollment endpoint (:50106, TLS) is run by EVERY member, so any member
//     can onboard and only members can (they alone hold the PSK + token mint)

// credsDirPath is a var (not const) so tests can point it at a temp dir.
var credsDirPath = "/etc/oakestra/p2p"

// Creds is the persisted p2p identity + trust state (/etc/oakestra/p2p/).
type Creds struct {
	GossipKey string            `json:"gossip_key"`      // PSK passphrase (keyed via DeriveGossipKey)
	Roster    map[string]string `json:"roster"`          // node UUID -> cert fingerprint (sha256:...)
	Seeds     []string          `json:"seeds,omitempty"` // known gossip endpoints
	// GlobalIPRange is the network's range of network-wide unique addresses. Every member
	// must route the same one, so it is fixed at genesis and handed to each joiner.
	GlobalIPRange string `json:"global_ip_range,omitempty"`
	// Portal is the network's link to a portal, if it has or had one; see portal.go.
	Portal *PortalLink `json:"portal,omitempty"`
	// Revoked holds the members that were locked out, node UUID -> cert fingerprint. A
	// revoked node's own announcement of its fingerprint can outlive the revocation in
	// the gossiped registry; it is not trusted while the node is listed here.
	Revoked map[string]string `json:"revoked,omitempty"`
}

// credsMu serialises every read-modify-write of the stored credentials and tokens.
var credsMu sync.Mutex

// credsEpoch counts the changes to the stored credentials, so that what was derived
// from them (the trusted fingerprints) is known to be stale.
var credsEpoch atomic.Uint64

// GlobalIPRange returns the range of network-wide unique addresses of the network this
// node belongs to.
func GlobalIPRange() string {
	if creds, ok := LoadCreds(); ok && creds.GlobalIPRange != "" {
		return creds.GlobalIPRange
	}
	return DefaultGlobalIPRange
}

type issuedToken struct {
	ID     string `json:"id"`
	Hash   string `json:"hash"` // sha256 of the full token — the secret itself is never stored
	Expiry int64  `json:"expiry"`
	Used   bool   `json:"used"`
}

func credsDir() (string, error) {
	if err := os.MkdirAll(credsDirPath, 0o700); err != nil {
		return "", err
	}
	return credsDirPath, nil
}

// LoadCreds returns the stored credentials, or ok=false if the node is not enrolled.
func LoadCreds() (Creds, bool) {
	var c Creds
	data, err := os.ReadFile(filepath.Join(credsDirPath, "creds.json"))
	if err != nil || json.Unmarshal(data, &c) != nil || c.GossipKey == "" {
		return Creds{}, false
	}
	return c, true
}

// CredsAccessError returns why this process cannot read the persisted credentials,
// typically a permission error for a non-root user. It returns nil when they are
// readable or do not exist yet (pre-genesis).
func CredsAccessError() error {
	_, err := os.ReadFile(filepath.Join(credsDirPath, "creds.json"))
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// SaveCreds stores the credentials. To change the stored ones use UpdateCreds, which
// does not lose a change made in between.
func SaveCreds(c Creds) error {
	credsMu.Lock()
	defer credsMu.Unlock()
	return saveCreds(c)
}

func saveCreds(c Creds) error {
	dir, err := credsDir()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	// LoadCreds runs concurrently (on every TLS handshake, among others) and must
	// never see a partly written file.
	if err := iotools.WriteFileAtomic(filepath.Join(dir, "creds.json"), data, 0o600); err != nil {
		return err
	}
	credsEpoch.Add(1)
	return nil
}

// errNotEnrolled is returned when the node has no stored credentials.
var errNotEnrolled = errors.New("this node is not enrolled in a p2p network")

// UpdateCreds changes the stored credentials: change is given the current ones and
// what it leaves in them is stored, unless it returns an error. Concurrent updates
// are applied one after the other.
func UpdateCreds(change func(*Creds) error) (Creds, error) {
	credsMu.Lock()
	defer credsMu.Unlock()
	creds, ok := LoadCreds()
	if !ok {
		return Creds{}, errNotEnrolled
	}
	if err := change(&creds); err != nil {
		return Creds{}, err
	}
	return creds, saveCreds(creds)
}

// EnsureIdentity loads or creates the node's keypair + self-signed cert (the private key
// never leaves the node). Returns the TLS certificate and the
// cert fingerprint ("sha256:<hex>").
func EnsureIdentity(nodeUUID string) (tls.Certificate, string, error) {
	dir, err := credsDir()
	if err != nil {
		return tls.Certificate{}, "", err
	}
	certPath := filepath.Join(dir, "node.crt")
	keyPath := filepath.Join(dir, "node.key")

	if cert, err := tls.LoadX509KeyPair(certPath, keyPath); err == nil {
		return cert, Fingerprint(cert.Certificate[0]), nil
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	template := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: nodeUUID, Organization: []string{"oakestra-p2p"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(5 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	keyDer, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	certPem := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPem := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDer})
	if err := os.WriteFile(certPath, certPem, 0o600); err != nil {
		return tls.Certificate{}, "", err
	}
	if err := os.WriteFile(keyPath, keyPem, 0o600); err != nil {
		return tls.Certificate{}, "", err
	}
	cert, err := tls.X509KeyPair(certPem, keyPem)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	return cert, Fingerprint(der), nil
}

// Fingerprint returns "sha256:<hex>" of a DER certificate — the roster identity.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Genesis creates a brand-new p2p network on this node (`--init`):
// mints the gossip PSK, generates the self-signed identity, rosters self. globalRange
// is the range of network-wide unique addresses the network will use, empty for the
// default.
func Genesis(nodeUUID string, globalRange string) (Creds, error) {
	if creds, ok := LoadCreds(); ok {
		return creds, nil // already initialised — idempotent
	}
	_, fp, err := EnsureIdentity(nodeUUID)
	if err != nil {
		return Creds{}, err
	}
	if globalRange == "" {
		globalRange = DefaultGlobalIPRange
	}
	if prefix, err := netip.ParsePrefix(globalRange); err != nil || !prefix.Addr().Is4() {
		return Creds{}, fmt.Errorf("global IP range %q is not an IPv4 range in CIDR form", globalRange)
	}
	pskBytes := make([]byte, 32)
	if _, err := rand.Read(pskBytes); err != nil {
		return Creds{}, err
	}
	creds := Creds{
		GossipKey:     hex.EncodeToString(pskBytes),
		Roster:        map[string]string{nodeUUID: fp},
		GlobalIPRange: globalRange,
	}
	if err := SaveCreds(creds); err != nil {
		return Creds{}, err
	}
	removeKnownMembers()
	logger.InfoLogger("p2p genesis: new network created (node %s rostered)", nodeUUID)
	return creds, nil
}

// ---------- join tokens ----------

func tokensPath() string { return filepath.Join(credsDirPath, "tokens.json") }

func loadTokens() []issuedToken {
	var list []issuedToken
	if data, err := os.ReadFile(tokensPath()); err == nil {
		_ = json.Unmarshal(data, &list)
	}
	return list
}

func saveTokens(list []issuedToken) error {
	dir, err := credsDir()
	if err != nil {
		return err
	}
	data, _ := json.Marshal(list)
	return iotools.WriteFileAtomic(filepath.Join(dir, "tokens.json"), data, 0o600)
}

// MintToken creates a single-use join token "<id>.<secret>" valid for ttl. Only the
// token's hash is stored.
func MintToken(ttl time.Duration) (string, error) {
	idB := make([]byte, 3)
	secretB := make([]byte, 12)
	if _, err := rand.Read(idB); err != nil {
		return "", err
	}
	if _, err := rand.Read(secretB); err != nil {
		return "", err
	}
	token := hex.EncodeToString(idB) + "." + hex.EncodeToString(secretB)
	sum := sha256.Sum256([]byte(token))
	credsMu.Lock()
	defer credsMu.Unlock()
	list := loadTokens()
	list = append(list, issuedToken{
		ID:     hex.EncodeToString(idB),
		Hash:   hex.EncodeToString(sum[:]),
		Expiry: time.Now().Add(ttl).Unix(),
	})
	return token, saveTokens(list)
}

// consumeToken validates a presented token and marks it used (single-use). The caller
// holds credsMu, so that of two requests presenting the same token only one passes.
func consumeToken(token string) error {
	sum := sha256.Sum256([]byte(token))
	hash := hex.EncodeToString(sum[:])
	list := loadTokens()
	for i, t := range list {
		if t.Hash != hash {
			continue
		}
		if t.Used {
			return errors.New("token already used")
		}
		if time.Now().Unix() > t.Expiry {
			return errors.New("token expired")
		}
		list[i].Used = true
		return saveTokens(list)
	}
	return errors.New("unknown token")
}

// ---------- enrollment endpoint + join flow ----------

type enrollRequest struct {
	Token       string `json:"token"`
	NodeUUID    string `json:"node_uuid"`
	Fingerprint string `json:"fingerprint"`
	GossipPort  int    `json:"gossip_port"`
}

type enrollResponse struct {
	GossipKey string            `json:"gossip_key"`
	Roster    map[string]string `json:"roster"`
	Seeds     []string          `json:"seeds"`
	// GlobalIPRange is the network's range of network-wide unique addresses.
	GlobalIPRange string `json:"global_ip_range,omitempty"`
	// Portal is the network's link to a portal, so a joiner can act as its gateway.
	Portal *PortalLink `json:"portal,omitempty"`
	// Revoked are the members locked out so far, node UUID -> cert fingerprint.
	Revoked map[string]string `json:"revoked,omitempty"`
}

// maxEnrollBody bounds the body of an enrollment request, which anyone can send.
const maxEnrollBody = 16 << 10

var (
	// nodeUUIDPattern and fingerprintPattern are what a joiner may present as its
	// identity: both end up in the roster every member receives.
	nodeUUIDPattern    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	fingerprintPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

	errUUIDTaken = errors.New("a member with this node UUID exists already: revoke it before enrolling the node anew")
)

// ServeEnrollment runs the members-only onboarding endpoint on :<enrollPort> over TLS
// with the node's self-signed cert. Every member runs it — "any node can onboard".
func ServeEnrollment(nodeUUID string, enrollPort, gossipPort int) error {
	cert, _, err := EnsureIdentity(nodeUUID)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/enroll", enrollHandler(gossipPort))

	server := &http.Server{
		Addr:      fmt.Sprintf(":%d", enrollPort),
		Handler:   mux,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
	}
	logger.InfoLogger("p2p: enrollment endpoint listening on :%d (TLS)", enrollPort)
	return server.ListenAndServeTLS("", "")
}

// enrollHandler admits the node a join request comes from, if it presents a valid token.
func enrollHandler(gossipPort int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req enrollRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxEnrollBody)).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		// Checked before the token is spent, so a malformed request does not use it up.
		if !nodeUUIDPattern.MatchString(req.NodeUUID) || !fingerprintPattern.MatchString(req.Fingerprint) {
			http.Error(w, "node_uuid or fingerprint is malformed", http.StatusBadRequest)
			return
		}
		creds, err := UpdateCreds(func(creds *Creds) error {
			// A token admits a new node. It does not let its holder take the place of
			// a member: that member has to be revoked first.
			if known, isMember := creds.Roster[req.NodeUUID]; isMember && known != req.Fingerprint {
				return errUUIDTaken
			}
			if err := consumeToken(req.Token); err != nil {
				return err
			}
			// Admit: roster the new node's fingerprint (a PSK-authenticated
			// roster update; gossiped to the mesh via the registry on next advertisement).
			if creds.Roster == nil {
				creds.Roster = map[string]string{}
			}
			creds.Roster[req.NodeUUID] = req.Fingerprint
			delete(creds.Revoked, req.NodeUUID)
			return nil
		})
		if err != nil {
			status := http.StatusForbidden
			if errors.Is(err, errNotEnrolled) {
				status = http.StatusServiceUnavailable
			}
			logger.ErrorLogger("p2p enroll: rejected join from %s: %v", req.NodeUUID, err)
			http.Error(w, err.Error(), status)
			return
		}

		seeds := []string{fmt.Sprintf("%s:%d", requestHostIP(r), gossipPort)}
		writeJSON(w, enrollResponse{GossipKey: creds.GossipKey, Roster: creds.Roster, Seeds: seeds, GlobalIPRange: creds.GlobalIPRange, Portal: creds.Portal, Revoked: creds.Revoked})
		logger.InfoLogger("p2p enroll: admitted %s (%s)", req.NodeUUID, req.Fingerprint[:23])

	}
}

// requestHostIP extracts the IP the joiner reached us on (best seed address for it).
func requestHostIP(r *http.Request) string {
	host := r.Host
	if i := strings.LastIndex(host, ":"); i > 0 {
		host = host[:i]
	}
	return host
}

// Join performs the enrollment handshake against a bootstrap member:
// verify the trust-anchor pin, present token + our fingerprint, receive PSK + roster.
func Join(nodeUUID string, pending config.PendingEnroll) (Creds, error) {
	_, fp, err := EnsureIdentity(nodeUUID)
	if err != nil {
		return Creds{}, err
	}
	pin := strings.TrimPrefix(pending.CaHash, "sha256:")

	client := &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				// Self-signed certs: authenticity comes from the out-of-band pin
				// (--ca-hash) carried in the addp2p command — defeats MITM.
				InsecureSkipVerify: true, //nolint:gosec // pin-verified below
				VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
					if len(rawCerts) == 0 {
						return errors.New("no peer certificate")
					}
					sum := sha256.Sum256(rawCerts[0])
					if hex.EncodeToString(sum[:]) != pin {
						return errors.New("trust-anchor pin mismatch — possible MITM, refusing to join")
					}
					return nil
				},
			},
		},
	}

	body, _ := json.Marshal(enrollRequest{Token: pending.Token, NodeUUID: nodeUUID, Fingerprint: fp})
	resp, err := client.Post(fmt.Sprintf("https://%s/enroll", pending.Join), "application/json", bytes.NewBuffer(body))
	if err != nil {
		return Creds{}, fmt.Errorf("enrollment failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(resp.Body)
		return Creds{}, fmt.Errorf("enrollment rejected: %s", strings.TrimSpace(string(msg)))
	}
	var er enrollResponse
	if err := json.NewDecoder(resp.Body).Decode(&er); err != nil {
		return Creds{}, err
	}
	creds := Creds{GossipKey: er.GossipKey, Roster: er.Roster, Seeds: er.Seeds, GlobalIPRange: er.GlobalIPRange, Portal: er.Portal, Revoked: er.Revoked}
	if creds.Roster == nil {
		creds.Roster = map[string]string{}
	}
	creds.Roster[nodeUUID] = fp
	if err := SaveCreds(creds); err != nil {
		return Creds{}, err
	}
	removeKnownMembers() // those of a network this node was in before
	logger.InfoLogger("p2p: enrolled via %s 🟢 (%d member(s) in roster)", pending.Join, len(creds.Roster))
	return creds, nil
}

// Revoke drops a node from the local roster only. Locking the node out also needs the
// gossip PSK and data key rotated on every member, which Controller.RevokeAndRotate
// does; this is the fallback the CLI uses when the daemon is not running.
func Revoke(nodeUUID string) error {
	_, err := UpdateCreds(func(creds *Creds) error {
		fp, present := creds.Roster[nodeUUID]
		if !present {
			return fmt.Errorf("node %s is not in the roster", nodeUUID)
		}
		delete(creds.Roster, nodeUUID)
		if creds.Revoked == nil {
			creds.Revoked = map[string]string{}
		}
		creds.Revoked[nodeUUID] = fp
		return nil
	})
	return err
}

// ---------- remembered gossip seeds ----------

// MaxRememberedSeeds caps the stored seed list: enough that several members can be down
// at once without cutting the node off, few enough that a restart's join stays one short
// burst of dials.
const MaxRememberedSeeds = 32

// errSeedsUnchanged aborts the credentials update when the seed list would not change,
// so the periodic refresh does not rewrite creds.json (and invalidate what is derived
// from it) once a minute for nothing.
var errSeedsUnchanged = errors.New("seeds unchanged")

// RememberSeeds merges the gossip endpoints of live peers into the stored seed list.
// Only the seed handed over by enrollment is stored otherwise, so without this the node
// that CREATED the network has no seed at all — nothing ever gave it one — and a restart
// brings it back as a mesh of one, unreachable by the members that are still running:
// they only dial seeds at startup. Returns whether the stored list changed.
func RememberSeeds(addrs []string) bool {
	fresh := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if dialableSeed(a) {
			fresh = append(fresh, a)
		}
	}
	if len(fresh) == 0 {
		return false
	}
	if _, err := UpdateCreds(func(creds *Creds) error {
		merged := mergeSeeds(creds.Seeds, fresh)
		if slices.Equal(merged, creds.Seeds) {
			return errSeedsUnchanged
		}
		creds.Seeds = merged
		return nil
	}); err != nil {
		if !errors.Is(err, errSeedsUnchanged) {
			logger.ErrorLogger("p2p: could not store gossip seeds: %v", err)
		}
		return false
	}
	return true
}

// dialableSeed reports whether an address is worth storing as a seed: a host:port that
// something other than this node answers on. A name is fine — gossip resolves it when it
// dials — but a loopback address is not: that is what a peer publishes when its own
// hostname resolves to 127.0.0.1, and dialling it reaches this node, never that peer.
func dialableSeed(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || port == "" {
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || (!ip.IsLoopback() && !ip.IsUnspecified())
}

// mergeSeeds builds the list to store: the endpoints that are live now, then the ones
// stored earlier for as long as there is room. Live ones come first so that the cap can
// never keep a stale address in place of a member that is up — a list that only grew
// would fill with addresses of nodes long gone and then refuse every new one. Each part
// is sorted, so an unchanged membership yields an identical list and nothing is written.
func mergeSeeds(stored, fresh []string) []string {
	live := slices.Clone(fresh)
	slices.Sort(live)
	live = slices.Compact(live)
	if len(live) > MaxRememberedSeeds {
		return live[:MaxRememberedSeeds]
	}
	older := make([]string, 0, len(stored))
	for _, s := range stored {
		if dialableSeed(s) && !slices.Contains(live, s) {
			older = append(older, s)
		}
	}
	slices.Sort(older)
	older = slices.Compact(older)
	if room := MaxRememberedSeeds - len(live); len(older) > room {
		older = older[:room]
	}
	return append(live, older...)
}

// ResetSeeds replaces the stored seeds with the given live endpoints, dropping every
// older one. Used when a member is revoked: the stored list holds addresses only, so the
// revoked node's cannot be picked out of it. Nothing is changed when no dialable
// endpoint is given, since an empty list would leave the node with no way back in.
func ResetSeeds(addrs []string) {
	fresh := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if dialableSeed(a) {
			fresh = append(fresh, a)
		}
	}
	if len(fresh) == 0 {
		return
	}
	if _, err := UpdateCreds(func(creds *Creds) error {
		creds.Seeds = mergeSeeds(nil, fresh)
		return nil
	}); err != nil {
		logger.ErrorLogger("p2p: could not reset gossip seeds: %v", err)
	}
}
