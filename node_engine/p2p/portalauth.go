package p2p

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// A request relayed by the portal is only as trustworthy as the user token it carries.
// The portal is a relay: it cannot make the node do anything by itself. What the node
// acts on is a token signed by the identity provider, saying who the user is, what
// roles they hold, and that the token is meant for this installation. The node checks
// all of that itself, against the provider's published keys.

// Roles a token can carry. They are the root orchestrator's.
const (
	RoleAdmin                  = "Admin"
	RoleOrganizationAdmin      = "Organization_Admin"
	RoleApplicationProvider    = "Application_Provider"
	RoleInfrastructureProvider = "Infrastructure_Provider"
)

// readRoles may look at the network; writeRoles may also change what runs on it.
var (
	readRoles  = []string{RoleAdmin, RoleOrganizationAdmin, RoleApplicationProvider, RoleInfrastructureProvider}
	writeRoles = []string{RoleAdmin, RoleApplicationProvider}
)

// tokenLeeway is how far the node's clock may be off from the identity provider's.
const tokenLeeway = 30 * time.Second

// jwksRefetchInterval bounds how often an unknown key id makes the node ask the
// provider for its keys again, so a stream of bad tokens cannot turn into a stream of
// requests.
const jwksRefetchInterval = time.Minute

// PortalUser is who a relayed request comes from, as the identity provider vouches.
type PortalUser struct {
	Name  string
	Roles []string
}

// portalClaims are the token claims the node reads.
type portalClaims struct {
	Roles []string `json:"roles"`
	jwt.RegisteredClaims
}

// tokenVerifier checks user tokens against one identity provider.
type tokenVerifier struct {
	issuer   string
	audience string
	jwksURI  string
	client   *http.Client

	mu      sync.Mutex
	keys    map[string]any // by key id
	fetched time.Time
	// fetchMu is held while the keys are read from the provider.
	fetchMu sync.Mutex
}

func newTokenVerifier(link PortalLink) *tokenVerifier {
	return &tokenVerifier{
		issuer:   link.Issuer,
		audience: link.audience(),
		jwksURI:  link.JWKSURI,
		client:   link.httpClient(10 * time.Second),
	}
}

// verify returns the user a token was issued to. It fails unless the token is signed
// by one of the provider's keys, comes from the provider, is meant for this
// installation, and is currently valid.
func (v *tokenVerifier) verify(token string) (PortalUser, error) {
	if token == "" {
		return PortalUser{}, errors.New("the request carries no user token")
	}
	var claims portalClaims
	_, err := jwt.ParseWithClaims(token, &claims, v.keyFor,
		// Asymmetric algorithms only: the node holds nothing but public keys, and a
		// token "signed" with one of those as a shared secret must not pass.
		jwt.WithValidMethods([]string{"RS256", "RS384", "RS512", "ES256", "ES384"}),
		jwt.WithIssuer(v.issuer),
		jwt.WithAudience(v.audience),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(tokenLeeway),
	)
	if err != nil {
		return PortalUser{}, fmt.Errorf("user token refused: %w", err)
	}
	if claims.Subject == "" {
		return PortalUser{}, errors.New("user token refused: it names no user")
	}
	return PortalUser{Name: claims.Subject, Roles: claims.Roles}, nil
}

// keyFor returns the provider key a token says it was signed with.
func (v *tokenVerifier) keyFor(token *jwt.Token) (any, error) {
	kid, _ := token.Header["kid"].(string)
	if key, known, _ := v.lookup(kid); known {
		return key, nil
	}
	// An unknown key id usually means the provider rotated its keys. One request reads
	// them again; the others wait for it here, without keeping tokens signed with a
	// known key from being checked meanwhile.
	v.fetchMu.Lock()
	defer v.fetchMu.Unlock()
	key, known, recent := v.lookup(kid)
	if known {
		return key, nil
	}
	if recent {
		return nil, fmt.Errorf("unknown signing key %q", kid)
	}
	keys, err := fetchJWKS(v.client, v.jwksURI)
	v.mu.Lock()
	v.fetched = time.Now()
	if err != nil {
		if v.keys == nil {
			v.keys = map[string]any{}
		}
		v.mu.Unlock()
		return nil, fmt.Errorf("cannot read the identity provider's keys: %w", err)
	}
	v.keys = keys
	v.mu.Unlock()
	if key, known := keys[kid]; known {
		return key, nil
	}
	return nil, fmt.Errorf("unknown signing key %q", kid)
}

// lookup returns the key with an id, if it is known, and whether the keys were read
// recently enough not to be read again.
func (v *tokenVerifier) lookup(kid string) (key any, known, recent bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	key, known = v.keys[kid]
	return key, known, v.keys != nil && time.Since(v.fetched) < jwksRefetchInterval
}

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// fetchJWKS reads a provider's key set. Keys it cannot use (other types, encryption
// keys) are skipped.
func fetchJWKS(client *http.Client, uri string) (map[string]any, error) {
	resp, err := client.Get(uri)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %d", uri, resp.StatusCode)
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<20)).Decode(&set); err != nil {
		return nil, err
	}
	keys := map[string]any{}
	for _, k := range set.Keys {
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		if key, err := k.publicKey(); err == nil {
			keys[k.Kid] = key
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("the key set holds no usable signing key")
	}
	return keys, nil
}

func (k jwk) publicKey() (any, error) {
	number := func(field string) (*big.Int, error) {
		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(field, "="))
		if err != nil || len(raw) == 0 {
			return nil, errors.New("malformed key")
		}
		return new(big.Int).SetBytes(raw), nil
	}
	switch k.Kty {
	case "RSA":
		n, err := number(k.N)
		if err != nil {
			return nil, err
		}
		e, err := number(k.E)
		if err != nil || !e.IsInt64() || n.BitLen() < 2048 {
			return nil, errors.New("malformed or too short RSA key")
		}
		return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
	case "EC":
		curves := map[string]elliptic.Curve{"P-256": elliptic.P256(), "P-384": elliptic.P384()}
		curve, supported := curves[k.Crv]
		if !supported {
			return nil, errors.New("unsupported curve")
		}
		x, err := number(k.X)
		if err != nil {
			return nil, err
		}
		y, err := number(k.Y)
		if err != nil || !curve.IsOnCurve(x, y) {
			return nil, errors.New("malformed EC key")
		}
		return &ecdsa.PublicKey{Curve: curve, X: x, Y: y}, nil
	}
	return nil, errors.New("unsupported key type")
}

// authorize reports whether a user may make a request. Reading needs any role;
// changing what runs needs one that manages applications.
func authorize(user PortalUser, method string) error {
	needed := writeRoles
	if method == http.MethodGet {
		needed = readRoles
	}
	for _, role := range user.Roles {
		if slices.Contains(needed, role) {
			return nil
		}
	}
	return fmt.Errorf("user %s holds none of the roles this needs (%s)", user.Name, strings.Join(needed, ", "))
}
