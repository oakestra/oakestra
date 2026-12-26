package p2p

import (
	"encoding/json"
	"errors"
	"fmt"
	"go_node_engine/logger"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"
)

// Invitations let new nodes join: single-use tokens, with what a joiner needs beside one.

const (
	// maxOpenTokens bounds the unused, unexpired tokens the API has handed out on one node.
	maxOpenTokens = 100

	maxInviteCount   = 10
	minInviteTTL     = 5 * time.Minute
	maxInviteTTL     = 7 * 24 * time.Hour
	defaultInviteTTL = time.Hour
	maxInviteBody    = 1 << 10
)

var (
	errTooManyTokens = fmt.Errorf("this node has handed out %d join tokens that are still unused: use them, "+
		"wait for them to expire, or ask another node", maxOpenTokens)
	errNoAddress = errors.New("the address this node announces to the others is not known: is the NetManager running?")
)

// Invitation is what new nodes need to join through the member that made it.
type Invitation struct {
	Address   string    `json:"address"` // the member's enrollment endpoint
	CaHash    string    `json:"ca_hash"`
	Tokens    []string  `json:"tokens"` // one per new node
	ExpiresAt time.Time `json:"expires_at"`
}

// invite mints count tokens for joining through this node. Nothing is minted unless the
// joiners can be told where to go.
func (c *Controller) invite(count int, ttl time.Duration) (Invitation, error) {
	if _, enrolled := LoadCreds(); !enrolled {
		return Invitation{}, errNotEnrolled
	}
	address, err := c.enrollAddress()
	if err != nil {
		return Invitation{}, err
	}
	_, fingerprint, err := EnsureIdentity(c.NodeUUID)
	if err != nil {
		return Invitation{}, err
	}
	tokens, expiry, err := mintTokens(count, ttl, true)
	if err != nil {
		return Invitation{}, err
	}
	return Invitation{Address: address, CaHash: fingerprint, Tokens: tokens, ExpiresAt: expiry}, nil
}

// enrollAddress is this node's enrollment endpoint at the address the other members
// reach it at: the one it announces in the gossip, which need not be the address of its
// first interface.
func (c *Controller) enrollAddress() (string, error) {
	members, err := c.nm.Members()
	if err != nil {
		return "", fmt.Errorf("%w (%v)", errNoAddress, err)
	}
	port := strconv.Itoa(EnrollPort(c.Conf.P2P.EnrollPort))
	for _, m := range members {
		if m.UUID != c.NodeUUID {
			continue
		}
		if address := net.JoinHostPort(m.IP(), port); dialableSeed(address) {
			return address, nil
		}
	}
	return "", errNoAddress
}

type inviteRequest struct {
	Count      *int   `json:"count"`
	TTLSeconds *int64 `json:"ttl_seconds"`
}

// readInviteRequest returns what is asked for. The body and both its fields are optional.
func readInviteRequest(body io.Reader) (count int, ttl time.Duration, err error) {
	var req inviteRequest
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		return 0, 0, fmt.Errorf("the body is not a valid request: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return 0, 0, errors.New("the body must hold one JSON object")
	}
	count, ttl = 1, defaultInviteTTL
	if req.Count != nil {
		count = *req.Count
	}
	if count < 1 || count > maxInviteCount {
		return 0, 0, fmt.Errorf("count must be 1 to %d", maxInviteCount)
	}
	if req.TTLSeconds != nil {
		// compared in seconds: a huge number would overflow a duration
		seconds := *req.TTLSeconds
		if seconds < int64(minInviteTTL/time.Second) || seconds > int64(maxInviteTTL/time.Second) {
			return 0, 0, fmt.Errorf("ttl_seconds must be %d to %d", int64(minInviteTTL/time.Second), int64(maxInviteTTL/time.Second))
		}
		ttl = time.Duration(seconds) * time.Second
	}
	return count, ttl, nil
}

// fromThisNode says whether the caller presented this node's own certificate, as the CLI
// does. The whole certificate is compared with the one on disk: any member can make one
// with this node's name, and can change the roster by a rotation.
func (c *Controller) fromThisNode(r *http.Request) bool {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return false
	}
	_, own, err := EnsureIdentity(c.NodeUUID)
	return err == nil && Fingerprint(r.TLS.PeerCertificates[0].Raw) == own
}

// apiInvitesHandler (POST /api/v1/invites) hands out join tokens. They admit machines to
// the network, so a portal user needs the Admin role and an addon never gets one. Without
// a portal only this node may ask: a token another member holds would outlive its
// revocation.
func (c *Controller) apiInvitesHandler(w http.ResponseWriter, r *http.Request) {
	if !mayAdminister(r) {
		http.Error(w, "inviting nodes needs the "+RoleAdmin+" role", http.StatusForbidden)
		return
	}
	if _, relayed := r.Context().Value(portalUserKey{}).(PortalUser); !relayed && !c.fromThisNode(r) {
		http.Error(w, "only this node's own CLI or an "+RoleAdmin+" of the portal can ask it for join tokens",
			http.StatusForbidden)
		return
	}
	count, ttl, err := readInviteRequest(http.MaxBytesReader(w, r.Body, maxInviteBody))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	invitation, err := c.invite(count, ttl)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, errNotEnrolled), errors.Is(err, errTooManyTokens):
			status = http.StatusConflict
		case errors.Is(err, errNoAddress):
			status = http.StatusServiceUnavailable
		}
		message := err.Error()
		if status == http.StatusInternalServerError {
			// the text may name files of this node
			logger.ErrorLogger("p2p: could not make join tokens: %v", err)
			message = "the join tokens could not be made: see the node's log"
		}
		http.Error(w, message, status)
		return
	}
	caller, _ := callerOf(r)
	logger.InfoLogger("p2p: %s asked for %d join token(s), valid %s", caller, count, ttl)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(invitation)
}
