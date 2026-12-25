package p2p

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go_node_engine/logger"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
)

// A p2p network can be linked to a portal: a web application, hosted anywhere the nodes
// can reach, through which its users manage the network. The nodes are not expected to
// be reachable from the portal, so the network connects to it, not the other way round.
//
//   - Linking registers the network with the portal once, using a one-time code, and
//     stores what came back with the network credentials. Every member ends up with it.
//   - One member at a time, the gateway, keeps a WebSocket open to the portal. Which one
//     follows from the membership, so when it disappears the next one takes over.
//   - The portal sends requests for the root-compatible API (/api/...) down that
//     connection, each with the token of the user who made it. The gateway answers for
//     the whole network. Nothing is sent unless asked for.
//   - A portal can ask, once per connection, for usage figures at a fixed interval
//     (history.go). No user token goes with that request, and nothing but figures comes of
//     it. The operator can switch it off.
//
// The wire protocol is documented for portal authors in P2P_PORTAL.md.

// PortalJobName is the reserved registry job name each member announces its view of the
// portal link under.
const PortalJobName = "__portal__"

// PortalProtocol is the version of the node-portal protocol spoken here, also used as
// the WebSocket subprotocol name.
const (
	PortalProtocol    = 1
	portalSubprotocol = "oakestra.p2p.v1"
)

// Timing of the link. Variables so tests can shorten them.
var (
	// portalTick is how often a node re-evaluates who the gateway is.
	portalTick = 5 * time.Second
	// portalPingInterval keeps an idle connection alive through proxies.
	portalPingInterval = 30 * time.Second
	// portalFirstDialJitter spreads the first connection of many networks that start,
	// or lose the portal, at the same moment.
	portalFirstDialJitter = 5 * time.Second
	// portalBackoffBase and portalBackoffMax bound the wait between attempts, which
	// doubles after each failure and is randomised in full.
	portalBackoffBase = time.Second
	portalBackoffMax  = 5 * time.Minute
	// portalGiveUpAfter is how long a gateway keeps failing before it steps aside for
	// portalUnreachableFor, so a member with a working uplink can take over.
	portalGiveUpAfter    = time.Minute
	portalUnreachableFor = 10 * time.Minute
	// portalSteadyAfter is how long a connection has to last to count as working.
	portalSteadyAfter = 30 * time.Second
)

const (
	// portalMaxMessage bounds one message in either direction.
	portalMaxMessage = 1 << 20
	// portalMaxConcurrent bounds the requests answered at the same time.
	portalMaxConcurrent = 8
	// portalMaxQueued bounds the requests waiting to be answered on top of those.
	portalMaxQueued = 64
	// portalMaxClockSkew is how far ahead of this node's clock a link state may be
	// dated and still be taken over from another member.
	portalMaxClockSkew = 5 * time.Minute
	// portalMaxStreams bounds the addon requests answered at the same time. They have
	// a limit of their own because one can stay open for long (a streamed answer), and
	// must not keep the network's API from being answered.
	portalMaxStreams = 16
	// portalChunk is how much of an addon's answer goes into one message.
	portalChunk = 256 << 10
)

// PortalLink is a network's link to a portal. It is part of the network credentials:
// every member holds the same one.
type PortalLink struct {
	// URL is the portal's base address, e.g. https://portal.example.org.
	URL string `json:"url,omitempty"`
	// InstallationID names this network at the portal.
	InstallationID string `json:"installation_id,omitempty"`
	// CertPin, if set, is the sha256 fingerprint of the portal's TLS certificate
	// ("sha256:<hex>"), for a portal whose certificate no public authority signed.
	CertPin string `json:"cert_pin,omitempty"`
	// LinkSecret authenticates the network's connection to the portal.
	LinkSecret string `json:"link_secret,omitempty"`
	// Issuer and JWKSURI identify the identity provider whose user tokens the network
	// accepts; Audience is the value those tokens must be addressed to (the
	// installation id unless the portal said otherwise).
	Issuer   string `json:"issuer,omitempty"`
	JWKSURI  string `json:"jwks_uri,omitempty"`
	Audience string `json:"audience,omitempty"`
	// LinkedAt is when this state was set, in unix seconds. Of two members' states the
	// later one is current.
	LinkedAt int64 `json:"linked_at"`
	// Unlinked marks a link that was removed, so the removal spreads like a link does.
	Unlinked bool `json:"unlinked,omitempty"`
	// Insecure lets the portal be reached without TLS although it is not on this
	// machine. The link secret and the user tokens then cross the network in the clear.
	Insecure bool `json:"insecure,omitempty"`
	// NoUsage switches off the sending of usage figures (history.go). It is kept when the
	// network is unlinked or linked again.
	NoUsage bool `json:"no_usage,omitempty"`
}

// checkTransport reports why an address must not be used for this link: plain HTTP
// carries the link secret in the clear, so it is refused unless the address is on this
// machine or the link was explicitly created as insecure.
func (l PortalLink) checkTransport(address *url.URL) error {
	switch address.Scheme {
	case "https":
		return nil
	case "http":
		host := address.Hostname()
		if ip := net.ParseIP(host); l.Insecure || host == "localhost" || (ip != nil && ip.IsLoopback()) {
			return nil
		}
		return fmt.Errorf("%s is not an https address; link with --insecure to use it regardless", address.Redacted())
	}
	return fmt.Errorf("%q is not an http(s) URL", address.Redacted())
}

// acceptable reports why a link state received from another member is not taken over.
func (l PortalLink) acceptable() error {
	if !l.active() {
		return nil // a removal carries no addresses
	}
	if _, err := l.endpoint("", false); err != nil {
		return err
	}
	return l.checkKeySource()
}

func (l PortalLink) active() bool {
	return l.URL != "" && !l.Unlinked
}

func (l PortalLink) audience() string {
	if l.Audience != "" {
		return l.Audience
	}
	return l.InstallationID
}

// tlsConfig returns the TLS settings for talking to the portal: the system's trust
// store, or the pinned certificate alone when there is a pin.
func (l PortalLink) tlsConfig() *tls.Config {
	pin := strings.TrimPrefix(l.CertPin, "sha256:")
	if pin == "" {
		return &tls.Config{MinVersion: tls.VersionTLS12}
	}
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true, //nolint:gosec // the certificate is checked against the pin below
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return errors.New("no peer certificate")
			}
			sum := sha256.Sum256(rawCerts[0])
			if !strings.EqualFold(hex.EncodeToString(sum[:]), pin) {
				return errors.New("the portal's certificate does not match the pinned fingerprint")
			}
			return nil
		},
	}
}

// httpClient returns a client for the portal and the identity provider. The pin only
// applies to the portal's own host; any other host is verified the usual way.
func (l PortalLink) httpClient(timeout time.Duration) *http.Client {
	portal, _ := url.Parse(l.URL)
	pinned := &http.Transport{TLSClientConfig: l.tlsConfig()}
	return &http.Client{Timeout: timeout, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if portal != nil && r.URL.Host == portal.Host {
			return pinned.RoundTrip(r)
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// endpoint returns the address of one of the portal's endpoints for nodes.
func (l PortalLink) endpoint(path string, webSocket bool) (string, error) {
	base, err := url.Parse(strings.TrimRight(l.URL, "/"))
	if err != nil || base.Host == "" {
		return "", fmt.Errorf("portal address %q is not an http(s) URL", l.URL)
	}
	if err := l.checkTransport(base); err != nil {
		return "", fmt.Errorf("portal address: %w", err)
	}
	if webSocket {
		base.Scheme = map[string]string{"https": "wss", "http": "ws"}[base.Scheme]
	}
	base.Path += path
	return base.String(), nil
}

// checkKeySource reports why the address the user-token keys are read from must not
// be used: whoever can alter what it serves decides which tokens the network accepts.
func (l PortalLink) checkKeySource() error {
	keys, err := url.Parse(l.JWKSURI)
	if err != nil || keys.Host == "" {
		return fmt.Errorf("jwks_uri %q is not an http(s) URL", l.JWKSURI)
	}
	if err := l.checkTransport(keys); err != nil {
		return fmt.Errorf("jwks_uri: %w", err)
	}
	return nil
}

type portalRegistration struct {
	InstallationID string `json:"installation_id"`
	Code           string `json:"code"`
	NodeID         string `json:"node_id"`
	Protocol       int    `json:"protocol"`
}

type portalRegistered struct {
	LinkSecret string `json:"link_secret"`
	Issuer     string `json:"issuer"`
	JWKSURI    string `json:"jwks_uri"`
	Audience   string `json:"audience"`
}

// LinkPortal registers this node's network with a portal, using the one-time code the
// portal issued for the installation, and stores the link with the network
// credentials. The other members pick it up from this node.
func LinkPortal(nodeUUID, portalURL, installationID, code, certPin string, insecure bool) (PortalLink, error) {
	if _, enrolled := LoadCreds(); !enrolled {
		return PortalLink{}, errors.New("this node is not part of a p2p network yet")
	}
	if installationID == "" || code == "" {
		return PortalLink{}, errors.New("an installation id and a registration code are required")
	}
	link := PortalLink{URL: strings.TrimRight(portalURL, "/"), InstallationID: installationID, CertPin: certPin, Insecure: insecure}
	target, err := link.endpoint("/p2p/v1/register", false)
	if err != nil {
		return PortalLink{}, err
	}
	body, _ := json.Marshal(portalRegistration{InstallationID: installationID, Code: code, NodeID: nodeUUID, Protocol: PortalProtocol})
	resp, err := link.httpClient(20*time.Second).Post(target, "application/json", bytes.NewReader(body))
	if err != nil {
		return PortalLink{}, fmt.Errorf("cannot reach the portal: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, portalMaxMessage))
	if resp.StatusCode != http.StatusOK {
		return PortalLink{}, fmt.Errorf("the portal refused the registration (%d): %s", resp.StatusCode, strings.TrimSpace(string(answer)))
	}
	var registered portalRegistered
	if err := json.Unmarshal(answer, &registered); err != nil {
		return PortalLink{}, fmt.Errorf("the portal's answer is not valid: %w", err)
	}
	if registered.LinkSecret == "" || registered.Issuer == "" || registered.JWKSURI == "" {
		return PortalLink{}, errors.New("the portal's answer lacks link_secret, issuer or jwks_uri")
	}
	link.LinkSecret, link.Issuer, link.JWKSURI, link.Audience = registered.LinkSecret, registered.Issuer, registered.JWKSURI, registered.Audience
	if err := link.checkKeySource(); err != nil {
		return PortalLink{}, err
	}
	link.LinkedAt = time.Now().Unix()
	if _, err := UpdateCreds(func(creds *Creds) error {
		if old := creds.Portal; old != nil {
			link.NoUsage, link.LinkedAt = old.NoUsage, linkDateAfter(old.LinkedAt)
		}
		creds.Portal = &link
		return nil
	}); err != nil {
		return PortalLink{}, err
	}
	logger.InfoLogger("p2p portal: network linked to %s as installation %s", link.URL, link.InstallationID)
	return link, nil
}

// UnlinkPortal removes the network's portal link. The removal spreads to the other
// members the same way a link does.
func UnlinkPortal() error {
	_, err := UpdateCreds(func(creds *Creds) error {
		removed := PortalLink{Unlinked: true, LinkedAt: time.Now().Unix()}
		if old := creds.Portal; old != nil {
			removed.NoUsage, removed.LinkedAt = old.NoUsage, linkDateAfter(old.LinkedAt)
		}
		creds.Portal = &removed
		return nil
	})
	if errors.Is(err, errNotEnrolled) {
		return errors.New("this node is not part of a p2p network yet")
	}
	return err
}

// linkDateAfter dates a change of the link: later than the state it replaces, unless that
// one is dated so far ahead that the other members would not follow (syncPortalLink).
func linkDateAfter(old int64) int64 {
	now := time.Now()
	if old >= now.Add(portalMaxClockSkew).Unix() {
		return now.Unix()
	}
	return max(now.Unix(), old+1)
}

// SetPortalUsage switches the sending of usage figures on or off for the whole network.
// The change spreads to the other members like the link does.
func SetPortalUsage(on bool) error {
	_, err := UpdateCreds(func(creds *Creds) error {
		if creds.Portal == nil || !creds.Portal.active() {
			return errors.New("this network is not linked to a portal")
		}
		// Also when nothing changes here: a new date makes the members copy the link again,
		// also one that lost the setting and has nobody to take it from.
		link := *creds.Portal
		link.NoUsage, link.LinkedAt = !on, linkDateAfter(link.LinkedAt)
		creds.Portal = &link
		return nil
	})
	return err
}

// portalState is the link as stored on this node: the zero value when the network was
// never linked.
func portalState() PortalLink {
	if creds, ok := LoadCreds(); ok && creds.Portal != nil {
		return *creds.Portal
	}
	return PortalLink{}
}

// portalNotice is what a member gossips about the link.
type portalNotice struct {
	// LinkedAt is the LinkedAt of the link state the member holds, so members holding
	// an older one know whom to fetch the current one from.
	LinkedAt int64 `json:"linked_at"`
	// UnreachableUntil is set by a member that could not reach the portal as gateway;
	// until then (unix seconds) it is passed over.
	UnreachableUntil int64 `json:"unreachable_until,omitempty"`
	// NoUsage is the NoUsage of the link state the member holds.
	NoUsage bool `json:"no_usage,omitempty"`
}

// portalRuntime is the gateway's connection state, for `portal status`.
type portalRuntime struct {
	mu               sync.Mutex
	connected        bool
	since            time.Time
	lastError        string
	unreachableUntil int64
	announced        string
	router           *mux.Router
}

// PortalStatus is what `NodeEngine portal status` reports.
type PortalStatus struct {
	Linked         bool   `json:"linked"`
	URL            string `json:"url,omitempty"`
	InstallationID string `json:"installation_id,omitempty"`
	// UsageOff says that the operator switched off the sending of usage figures.
	UsageOff bool `json:"usage_off,omitempty"`
	// Gateway is the member currently holding the connection to the portal, as this
	// node sees it; empty when every member has stepped aside for now.
	Gateway string `json:"gateway,omitempty"`
	// IsGateway and the fields after it describe this node's own connection.
	IsGateway        bool   `json:"is_gateway"`
	Connected        bool   `json:"connected"`
	ConnectedSince   int64  `json:"connected_since,omitempty"`
	LastError        string `json:"last_error,omitempty"`
	UnreachableUntil int64  `json:"unreachable_until,omitempty"`
}

// ---------- control API ----------

type portalLinkRequest struct {
	URL            string `json:"url"`
	InstallationID string `json:"installation_id"`
	Code           string `json:"code"`
	CertPin        string `json:"cert_pin"`
	Insecure       bool   `json:"insecure"`
}

func (c *Controller) portalLinkHandler(w http.ResponseWriter, r *http.Request) {
	var req portalLinkRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if _, err := LinkPortal(c.NodeUUID, req.URL, req.InstallationID, req.Code, req.CertPin, req.Insecure); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	c.portal.mu.Lock()
	c.portal.unreachableUntil = 0
	c.portal.mu.Unlock()
	writeJSON(w, c.PortalStatus())
}

func (c *Controller) portalUnlinkHandler(w http.ResponseWriter, r *http.Request) {
	if err := UnlinkPortal(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, c.PortalStatus())
}

type portalUsageRequest struct {
	On bool `json:"on"`
}

func (c *Controller) portalUsageHandler(w http.ResponseWriter, r *http.Request) {
	var req portalUsageRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// The setting is a new date on this node's copy of the link: on an old copy it would
	// undo a link or a removal made on another member.
	c.syncPortalLink()
	if err := SetPortalUsage(req.On); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	writeJSON(w, c.PortalStatus())
}

func (c *Controller) portalStatusHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, c.PortalStatus())
}

// portalConfigHandler hands the link, secret included, to another member. The control
// API only answers members, which already hold the network's other secrets.
func (c *Controller) portalConfigHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, portalState())
}

// PortalStatus reports the link and this node's part in it.
func (c *Controller) PortalStatus() PortalStatus {
	link := portalState()
	status := PortalStatus{Linked: link.active()}
	if !status.Linked {
		return status
	}
	status.URL, status.InstallationID, status.UsageOff = link.URL, link.InstallationID, link.NoUsage
	status.Gateway = c.portalGateway()
	status.IsGateway = status.Gateway == c.NodeUUID
	c.portal.mu.Lock()
	defer c.portal.mu.Unlock()
	status.Connected, status.LastError = c.portal.connected, c.portal.lastError
	if c.portal.connected {
		status.ConnectedSince = c.portal.since.Unix()
	}
	if c.portal.unreachableUntil > time.Now().Unix() {
		status.UnreachableUntil = c.portal.unreachableUntil
	}
	return status
}

// ---------- who is the gateway ----------

// portalNotices returns what the other members gossip about the link.
func (c *Controller) portalNotices() map[string]portalNotice {
	notices := map[string]portalNotice{}
	entries, err := c.nm.Services()
	if err != nil {
		return notices
	}
	for _, e := range entries {
		if e.JobName != PortalJobName || e.NodeUUID == c.NodeUUID {
			continue
		}
		var notice portalNotice
		if json.Unmarshal([]byte(e.Meta), &notice) == nil {
			notices[e.NodeUUID] = notice
		}
	}
	return notices
}

// portalGateway returns the member that holds the connection to the portal: the one
// with the lowest UUID among the members that are up, are not going down on purpose,
// and have not reported the portal out of their reach. Every member computes this from
// its own view of the membership, so when the gateway disappears from it the next
// member finds itself first and takes over; nothing has to be agreed on.
//
// The answer is empty when every member has stepped aside, until the first of them
// tries again.
func (c *Controller) portalGateway() string {
	members, err := c.nm.Members()
	if err != nil || len(members) == 0 {
		members = []MemberInfo{{UUID: c.NodeUUID}}
	}
	notices := c.portalNotices()
	c.portal.mu.Lock()
	notices[c.NodeUUID] = portalNotice{UnreachableUntil: c.portal.unreachableUntil}
	c.portal.mu.Unlock()

	uuids := make([]string, 0, len(members))
	for _, m := range members {
		uuids = append(uuids, m.UUID)
	}
	sort.Strings(uuids)
	now := time.Now().Unix()
	for _, uuid := range uuids {
		if notices[uuid].UnreachableUntil > now || c.inMaintenance(uuid) {
			continue
		}
		return uuid
	}
	return ""
}

// syncPortalLink brings this node's copy of the link up to date with the newest one any
// member holds, and announces what it holds itself.
func (c *Controller) syncPortalLink() {
	mine := portalState()
	newest, from := mine.LinkedAt, ""
	// The later state wins, so one dated in the future would win over every change
	// made until then. A member whose clock runs that far ahead is not followed.
	latest := time.Now().Add(portalMaxClockSkew).Unix()
	notices := c.portalNotices()
	for uuid, notice := range notices {
		if notice.LinkedAt > newest && notice.LinkedAt <= latest {
			newest, from = notice.LinkedAt, uuid
		}
	}
	if from != "" {
		if link, err := c.fetchPortalLink(from); err != nil {
			logger.ErrorLogger("p2p portal: cannot fetch the link from %s: %v", from, err)
		} else if err := link.acceptable(); err != nil {
			logger.ErrorLogger("p2p portal: the link held by %s is not taken over: %v", from, err)
		} else if link.LinkedAt > mine.LinkedAt && link.LinkedAt <= latest {
			if _, err := UpdateCreds(func(creds *Creds) error {
				// a change made here while the link was fetched stands
				if held := creds.Portal; held == nil || held.LinkedAt < link.LinkedAt {
					creds.Portal = &link
					logger.InfoLogger("p2p portal: link state taken over from %s", from)
				}
				return nil
			}); err == nil {
				mine = portalState()
			}
		}
	}
	// A version without the usage setting drops it when it copies the link, but keeps the
	// date. Of two states of one date, the one that says off is therefore the complete one.
	for uuid, notice := range notices {
		if !notice.NoUsage || mine.NoUsage || notice.LinkedAt != mine.LinkedAt {
			continue
		}
		if _, err := UpdateCreds(func(creds *Creds) error {
			if held := creds.Portal; held != nil && held.LinkedAt == notice.LinkedAt {
				link := *held
				link.NoUsage = true
				creds.Portal = &link
				logger.InfoLogger("p2p portal: usage figures are switched off, as %s has it", uuid)
			}
			return nil
		}); err == nil {
			mine = portalState()
		}
	}

	c.portal.mu.Lock()
	notice := portalNotice{LinkedAt: mine.LinkedAt, NoUsage: mine.NoUsage}
	if c.portal.unreachableUntil > time.Now().Unix() {
		notice.UnreachableUntil = c.portal.unreachableUntil
	}
	data, _ := json.Marshal(notice)
	unchanged := c.portal.announced == string(data)
	c.portal.mu.Unlock()
	if unchanged || (mine.LinkedAt == 0 && notice.UnreachableUntil == 0) {
		return
	}
	if err := c.nm.Advertise(RegistryEntry{JobName: PortalJobName, NodeUUID: c.NodeUUID, Meta: string(data)}); err == nil {
		c.portal.mu.Lock()
		c.portal.announced = string(data)
		c.portal.mu.Unlock()
	}
}

func (c *Controller) fetchPortalLink(memberUUID string) (PortalLink, error) {
	members, err := c.nm.Members()
	if err != nil {
		return PortalLink{}, err
	}
	for _, m := range members {
		if m.UUID != memberUUID {
			continue
		}
		resp, err := c.peers.Get(fmt.Sprintf("%s://%s:%d/ctrl/portal/config", c.scheme, m.IP(), c.ControlPort))
		if err != nil {
			return PortalLink{}, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return PortalLink{}, fmt.Errorf("status %d", resp.StatusCode)
		}
		var link PortalLink
		err = json.NewDecoder(resp.Body).Decode(&link)
		return link, err
	}
	return PortalLink{}, errors.New("not a member any more")
}

// ---------- the connection ----------

// portalLoop keeps the network connected to its portal for as long as this node is the
// gateway. It runs for the daemon's lifetime on every member; on all but one it only
// watches. It returns when ctx is cancelled.
func (c *Controller) portalLoop(ctx context.Context) {
	wait := portalBackoffBase
	var failingSince time.Time
	first := true
	// pause waits, and reports whether the loop should go on.
	pause := func(d time.Duration) bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(d):
			return true
		}
	}
	for ctx.Err() == nil {
		c.syncPortalLink()
		link := portalState()
		if !link.active() || c.portalGateway() != c.NodeUUID {
			wait, failingSince, first = portalBackoffBase, time.Time{}, true
			pause(portalTick)
			continue
		}
		if first {
			// Many networks lose and regain the portal at the same moment.
			first = false
			if !pause(rand.N(portalFirstDialJitter + 1)) {
				return
			}
		}

		started := time.Now()
		retryAfter, err := c.servePortal(ctx, link)
		c.portal.mu.Lock()
		c.portal.connected = false
		if err != nil {
			c.portal.lastError = err.Error()
		}
		c.portal.mu.Unlock()

		if time.Since(started) >= portalSteadyAfter {
			wait, failingSince = portalBackoffBase, time.Time{}
		} else if failingSince.IsZero() {
			failingSince = started
		}
		if err != nil {
			logger.ErrorLogger("p2p portal: %v", err)
		}
		if !failingSince.IsZero() && time.Since(failingSince) >= portalGiveUpAfter {
			// The portal may be down, or only out of this node's reach. Step aside so
			// the next member tries; if it is down for everyone, they all end up here
			// and the network stays quiet until the first of them is due again.
			until := time.Now().Add(portalUnreachableFor).Unix()
			c.portal.mu.Lock()
			c.portal.unreachableUntil = until
			c.portal.mu.Unlock()
			logger.InfoLogger("p2p portal: could not stay connected for %s — stepping aside as gateway for %s", portalGiveUpAfter, portalUnreachableFor)
			wait, failingSince = portalBackoffBase, time.Time{}
			continue
		}

		delay := rand.N(wait + 1) // full jitter
		if retryAfter > delay {
			delay = retryAfter
		}
		if wait *= 2; wait > portalBackoffMax {
			wait = portalBackoffMax
		}
		pause(delay)
	}
}

// portalMessage is one frame of the node-portal protocol.
type portalMessage struct {
	Type string `json:"type"`

	// hello (node to portal, first frame)
	Protocol       int    `json:"protocol,omitempty"`
	InstallationID string `json:"installation_id,omitempty"`
	NodeID         string `json:"node_id,omitempty"`
	// Features names what this node understands beyond the base protocol.
	Features []string `json:"features,omitempty"`

	// request (portal to node) and response (node to portal)
	ID     string          `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Path   string          `json:"path,omitempty"`
	Query  string          `json:"query,omitempty"`
	Token  string          `json:"token,omitempty"`
	Status int             `json:"status,omitempty"`
	Body   json.RawMessage `json:"body,omitempty"`

	// Requests under /addon-assets/ and their answers (response, response_part) are
	// not JSON documents: a body travels base64-encoded in BodyB64, with the headers
	// that say what it is. More is set on every message of an answer but the last.
	Headers map[string]string `json:"headers,omitempty"`
	BodyB64 string            `json:"body_b64,omitempty"`
	More    bool              `json:"more,omitempty"`

	// usage (node to portal): the end of the interval in unix seconds, the seconds of it
	// that were covered, and the figures of each node
	Time    int64             `json:"time,omitempty"`
	Seconds int               `json:"seconds,omitempty"`
	Nodes   []json.RawMessage `json:"nodes,omitempty"`

	// retire (portal to node): close and come back after this many seconds
	RetryAfter int `json:"retry_after,omitempty"`
}

// servePortal connects to the portal and answers its requests until the connection
// ends, the link changes, or this node stops being the gateway. It returns how long the
// portal asked the node to stay away, if it did.
func (c *Controller) servePortal(parent context.Context, link PortalLink) (retryAfter time.Duration, err error) {
	target, err := link.endpoint("/p2p/v1/connect", true)
	if err != nil {
		return 0, err
	}
	dialer := websocket.Dialer{
		TLSClientConfig:  link.tlsConfig(),
		HandshakeTimeout: 15 * time.Second,
		Subprotocols:     []string{portalSubprotocol},
	}
	header := http.Header{}
	header.Set("Authorization", "Bearer "+link.LinkSecret)
	header.Set("X-Oakestra-Installation", link.InstallationID)
	header.Set("X-Oakestra-Node", c.NodeUUID)
	conn, resp, err := dialer.Dial(target, header)
	if err != nil {
		if resp != nil {
			_ = resp.Body.Close()
			seconds, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
			return time.Duration(seconds) * time.Second, fmt.Errorf("the portal refused the connection (%d)", resp.StatusCode)
		}
		return 0, fmt.Errorf("cannot connect to the portal: %w", err)
	}
	defer func() { _ = conn.Close() }()
	conn.SetReadLimit(portalMaxMessage)

	var writeMu sync.Mutex
	send := func(msg portalMessage) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
		return conn.WriteJSON(msg)
	}
	features := []string{PortalFeatureAddonAssets}
	if !link.NoUsage {
		features = append(features, PortalFeatureUsage)
	}
	if err := send(portalMessage{Type: "hello", Protocol: PortalProtocol, InstallationID: link.InstallationID, NodeID: c.NodeUUID,
		Features: features}); err != nil {
		return 0, err
	}

	c.portal.mu.Lock()
	c.portal.connected, c.portal.since, c.portal.lastError = true, time.Now(), ""
	c.portal.mu.Unlock()
	logger.InfoLogger("p2p portal: connected to %s as gateway of installation %s", link.URL, link.InstallationID)

	// The connection is dropped by whichever comes first: silence from the portal for
	// three pings, the link changing, or another member becoming the gateway.
	alive := func() { _ = conn.SetReadDeadline(time.Now().Add(3 * portalPingInterval)) }
	alive()
	conn.SetPongHandler(func(string) error { alive(); return nil })
	ctx, stop := context.WithCancel(parent)
	// Nothing started for this connection outlives it.
	var running sync.WaitGroup
	defer func() {
		stop()
		_ = conn.Close()
		running.Wait()
	}()
	running.Add(1)
	go func() {
		defer running.Done()
		ping := time.NewTicker(portalPingInterval)
		check := time.NewTicker(portalTick)
		defer ping.Stop()
		defer check.Stop()
		for {
			select {
			case <-ctx.Done():
				_ = conn.Close()
				return
			case <-ping.C:
				writeMu.Lock()
				_ = conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second))
				writeMu.Unlock()
			case <-check.C:
				c.syncPortalLink()
				if portalState() != link || c.portalGateway() != c.NodeUUID {
					_ = conn.Close()
					return
				}
			}
		}
	}()

	verifier := newTokenVerifier(link)
	slots := make(chan struct{}, portalMaxConcurrent)
	queued := make(chan struct{}, portalMaxConcurrent+portalMaxQueued)
	streams := make(chan struct{}, portalMaxStreams)
	var open sync.Map // request id -> cancel, for the addon requests being answered
	sendingUsage := false
	for {
		var msg portalMessage
		if err := conn.ReadJSON(&msg); err != nil {
			if ctx.Err() != nil || portalState() != link || c.portalGateway() != c.NodeUUID {
				return 0, nil // we hung up ourselves
			}
			return 0, fmt.Errorf("connection to the portal lost: %w", err)
		}
		alive()
		switch msg.Type {
		case "request":
			if strings.HasPrefix(msg.Path, addonAssetsPrefix) {
				select {
				case streams <- struct{}{}:
				default:
					body, _ := json.Marshal(map[string]string{"message": "too many addon requests are open"})
					_ = send(portalMessage{Type: "response", ID: msg.ID, Status: http.StatusTooManyRequests, Body: body})
					continue
				}
				reqCtx, cancel := context.WithCancel(ctx)
				open.Store(msg.ID, cancel)
				running.Add(1)
				go func(req portalMessage) {
					defer running.Done()
					defer func() { <-streams }()
					defer func() { open.Delete(req.ID); cancel() }()
					c.streamPortal(reqCtx, verifier, req, send)
				}(msg)
				continue
			}
			// Never wait here: this loop also reads the portal's pongs and cancels.
			select {
			case queued <- struct{}{}:
			default:
				body, _ := json.Marshal(map[string]string{"message": "too many requests are waiting"})
				_ = send(portalMessage{Type: "response", ID: msg.ID, Status: http.StatusTooManyRequests, Body: body})
				continue
			}
			running.Add(1)
			go func(req portalMessage) {
				defer running.Done()
				defer func() { <-queued }()
				select {
				case slots <- struct{}{}:
				case <-ctx.Done():
					return
				}
				defer func() { <-slots }()
				_ = send(c.answerPortal(verifier, req))
			}(msg)
		case "cancel":
			// the portal no longer wants the answer to an addon request
			if cancel, found := open.Load(msg.ID); found {
				cancel.(context.CancelFunc)()
			}
		case "usage_subscribe":
			// one sender per connection, however often the portal subscribes
			if link.NoUsage || sendingUsage {
				continue
			}
			sendingUsage = true
			interval := c.aggregationIntervalSec()
			logger.InfoLogger("p2p portal: sending usage figures every %d seconds", interval)
			running.Add(1)
			go func() {
				defer running.Done()
				c.sendUsage(ctx, time.Duration(interval)*usageSecond, send)
			}()
		case "retire":
			return time.Duration(msg.RetryAfter) * time.Second, nil
		}
	}
}

const (
	// PortalFeatureAddonAssets is announced in the hello message by a node that
	// answers requests under /addon-assets/.
	PortalFeatureAddonAssets = "addon-assets"
	addonAssetsPrefix        = "/addon-assets/"
)

// Headers that pass between a dashboard and an addon. Everything else stays behind:
// the relay is not a general HTTP proxy.
var (
	relayedRequestHeaders  = []string{"Content-Type", "Accept", "Last-Event-ID", "If-None-Match", "If-Modified-Since"}
	relayedResponseHeaders = []string{"Content-Type", "Content-Encoding", "Cache-Control", "ETag", "Last-Modified"}
)

// verifyPortal checks the user token of a relayed request and returns the user, or
// the refusal to answer with.
func verifyPortal(verifier *tokenVerifier, req portalMessage, method string) (PortalUser, *portalMessage) {
	refuse := func(status int, reason string) (PortalUser, *portalMessage) {
		body, _ := json.Marshal(map[string]string{"message": reason})
		return PortalUser{}, &portalMessage{Type: "response", ID: req.ID, Status: status, Body: body}
	}
	user, err := verifier.verify(req.Token)
	if err != nil {
		return refuse(http.StatusUnauthorized, err.Error())
	}
	if err := authorize(user, method); err != nil {
		return refuse(http.StatusForbidden, err.Error())
	}
	return user, nil
}

// streamPortal answers one relayed request for an addon's UI or backend. Unlike the
// network's own API, what an addon serves is not JSON and can be large or streamed, so
// the answer goes out as it arrives, in as many messages as it takes.
//
// Any user of the installation may make such a request, whatever its method: what a
// user may do in an addon is the addon's decision, which it takes from the name and
// roles the node passes on.
func (c *Controller) streamPortal(ctx context.Context, verifier *tokenVerifier, req portalMessage, send func(portalMessage) error) {
	user, refusal := verifyPortal(verifier, req, http.MethodGet)
	if refusal != nil {
		_ = send(*refusal)
		return
	}
	method := strings.ToUpper(req.Method)
	body := []byte(req.Body)
	if req.BodyB64 != "" {
		decoded, err := base64.StdEncoding.DecodeString(req.BodyB64)
		if err != nil {
			msg, _ := json.Marshal(map[string]string{"message": "body_b64 is not base64"})
			_ = send(portalMessage{Type: "response", ID: req.ID, Status: http.StatusBadRequest, Body: msg})
			return
		}
		body = decoded
	}
	target := req.Path
	if req.Query != "" {
		target += "?" + req.Query
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		msg, _ := json.Marshal(map[string]string{"message": err.Error()})
		_ = send(portalMessage{Type: "response", ID: req.ID, Status: http.StatusBadRequest, Body: msg})
		return
	}
	for _, name := range relayedRequestHeaders {
		for given, value := range req.Headers {
			if strings.EqualFold(given, name) {
				httpReq.Header.Set(name, value)
			}
		}
	}
	if len(body) > 0 && httpReq.Header.Get("Content-Type") == "" {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	httpReq = httpReq.WithContext(context.WithValue(httpReq.Context(), portalUserKey{}, user))

	w := &frameWriter{id: req.ID, send: send, status: http.StatusOK}
	c.portalRouter().ServeHTTP(w, httpReq)
	w.finish()
	logger.InfoLogger("p2p portal: %s %s %s -> %d", user.Name, method, req.Path, w.status)
}

// frameWriter sends what a handler writes to the portal as it is written: a "response"
// message with the status and headers first, then "response_part" messages, the last
// one without More.
type frameWriter struct {
	id      string
	send    func(portalMessage) error
	header  http.Header
	status  int
	buf     bytes.Buffer
	started bool
	failed  error
}

func (w *frameWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *frameWriter) WriteHeader(status int) {
	if !w.started {
		w.status = status
	}
}

func (w *frameWriter) Write(b []byte) (int, error) {
	if w.failed != nil {
		return 0, w.failed
	}
	written := len(b)
	for len(b) > 0 {
		n := min(len(b), portalChunk-w.buf.Len())
		w.buf.Write(b[:n])
		b = b[n:]
		if w.buf.Len() >= portalChunk {
			w.emit(true)
		}
		if w.failed != nil {
			return 0, w.failed
		}
	}
	return written, nil
}

// Flush sends what was written so far, which is what lets a streamed answer through.
func (w *frameWriter) Flush() {
	if w.buf.Len() > 0 {
		w.emit(true)
	}
}

func (w *frameWriter) finish() { w.emit(false) }

func (w *frameWriter) emit(more bool) {
	if w.failed != nil {
		return
	}
	msg := portalMessage{Type: "response_part", ID: w.id, More: more}
	if !w.started {
		w.started = true
		msg.Type, msg.Status = "response", w.status
		msg.Headers = map[string]string{}
		for _, name := range relayedResponseHeaders {
			if value := w.Header().Get(name); value != "" {
				msg.Headers[name] = value
			}
		}
	}
	msg.BodyB64 = base64.StdEncoding.EncodeToString(w.buf.Bytes())
	w.buf.Reset()
	w.failed = w.send(msg)
}

// portalRouter serves the root-compatible API to relayed requests, in-process.
func (c *Controller) portalRouter() *mux.Router {
	c.portal.mu.Lock()
	defer c.portal.mu.Unlock()
	if c.portal.router == nil {
		c.portal.router = mux.NewRouter().StrictSlash(true)
		c.apiRoutes(c.portal.router)
	}
	return c.portal.router
}

// answerPortal answers one relayed request: it is refused unless its token proves a
// user of this installation with a role that allows it, and otherwise handled exactly
// like the same request made with the CLI on this node.
func (c *Controller) answerPortal(verifier *tokenVerifier, req portalMessage) portalMessage {
	refuse := func(status int, reason string) portalMessage {
		body, _ := json.Marshal(map[string]string{"message": reason})
		return portalMessage{Type: "response", ID: req.ID, Status: status, Body: body}
	}
	if !strings.HasPrefix(req.Path, "/api/") {
		return refuse(http.StatusNotFound, "only paths under /api/ can be requested")
	}
	method := strings.ToUpper(req.Method)
	user, refusal := verifyPortal(verifier, req, method)
	if refusal != nil {
		return *refusal
	}

	target := req.Path
	if req.Query != "" {
		target += "?" + req.Query
	}
	httpReq, err := http.NewRequest(method, target, bytes.NewReader(req.Body))
	if err != nil {
		return refuse(http.StatusBadRequest, err.Error())
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Oakestra-User", user.Name)
	httpReq = httpReq.WithContext(context.WithValue(httpReq.Context(), portalUserKey{}, user))
	rec := &responseRecorder{status: http.StatusOK}
	c.portalRouter().ServeHTTP(rec, httpReq)
	logger.InfoLogger("p2p portal: %s %s %s -> %d", user.Name, method, req.Path, rec.status)

	if rec.body.Len() > portalMaxMessage-1024 {
		return refuse(http.StatusRequestEntityTooLarge, "the answer is too large to relay")
	}
	body := bytes.TrimSpace(rec.body.Bytes())
	switch {
	case len(body) == 0:
		body = nil
	case !json.Valid(body):
		// plain text (an error message, a log tail) travels as a JSON string
		body, _ = json.Marshal(string(body))
	}
	return portalMessage{Type: "response", ID: req.ID, Status: rec.status, Body: body}
}

// responseRecorder collects what a handler writes.
type responseRecorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (r *responseRecorder) Header() http.Header {
	if r.header == nil {
		r.header = http.Header{}
	}
	return r.header
}

func (r *responseRecorder) WriteHeader(status int)      { r.status = status }
func (r *responseRecorder) Write(b []byte) (int, error) { return r.body.Write(b) }
