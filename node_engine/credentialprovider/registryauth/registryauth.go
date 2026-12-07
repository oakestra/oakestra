// Package registryauth builds containerd registry resolvers that present a
// credential provider's answer to its registry host and to no other host.
//
// It uses only containerd's client-side remotes/docker package, not a
// containerd daemon, so it is testable against an httptest registry.
package registryauth

import (
	"context"
	"errors"
	"fmt"
	"go_node_engine/credentialprovider"
	"net/http"
	"strings"

	"github.com/containerd/containerd/remotes"
	"github.com/containerd/containerd/remotes/docker"
	remoteerrors "github.com/containerd/containerd/remotes/errors"
)

// ErrTokenRefused is returned by the token authorizer when a registry
// answers 401: the token has expired or does not grant the repository.
// It also matches docker.ErrInvalidAuthorization.
var ErrTokenRefused = errors.New("registry refused the token")

// Options configure a resolver.
type Options struct {
	// PlainHTTP talks to every registry over http instead of https. It is
	// the fallback for registries in local infrastructures that do not
	// serve TLS.
	PlainHTTP bool
	// Client is the HTTP client for registry requests; nil means
	// http.DefaultClient. Tests pass the client of an httptest TLS server.
	Client *http.Client
}

// NewResolver returns a resolver that pulls with cred. A registryToken is
// sent as a bearer token without any token flow; a username and password
// go through containerd's usual basic or bearer token flow. Either way the
// credential is presented only to cred.Host (docker.io meaning
// registry-1.docker.io), and requests to any other host, such as a blob
// redirect to a CDN, carry no Authorization header.
func NewResolver(cred credentialprovider.Credential, opts Options) remotes.Resolver {
	return newResolver(NewAuthorizer(cred, opts.Client), opts)
}

// NewAnonymousResolver returns a resolver without credentials. It never
// reads a docker config or containerd's hosts directory.
func NewAnonymousResolver(opts Options) remotes.Resolver {
	return newResolver(nil, opts)
}

func newResolver(a docker.Authorizer, opts Options) remotes.Resolver {
	ropts := []docker.RegistryOpt{}
	if a != nil {
		ropts = append(ropts, docker.WithAuthorizer(a))
	}
	if opts.Client != nil {
		ropts = append(ropts, docker.WithClient(opts.Client))
	}
	if opts.PlainHTTP {
		ropts = append(ropts, docker.WithPlainHTTP(docker.MatchAllHosts))
	}
	return docker.NewResolver(docker.ResolverOptions{Hosts: docker.ConfigureDefaultRegistries(ropts...)})
}

// NewAuthorizer returns the authorizer for cred. client is used for the
// token flow of a username and password; nil means http.DefaultClient.
func NewAuthorizer(cred credentialprovider.Credential, client *http.Client) docker.Authorizer {
	host := credentialprovider.RequestHost(cred.Host)
	if cred.IsToken() {
		return &tokenAuthorizer{host: host, token: cred.RegistryToken}
	}
	username, password := cred.Username, cred.Password
	creds := func(h string) (string, string, error) {
		if sameHost(h, host) {
			return username, password, nil
		}
		return "", "", nil
	}
	aopts := []docker.AuthorizerOpt{docker.WithAuthCreds(creds)}
	if client != nil {
		aopts = append(aopts, docker.WithAuthClient(client))
	}
	return &hostGuard{host: host, next: docker.NewDockerAuthorizer(aopts...)}
}

// IsUnauthorized reports whether a pull failed because the registry
// refused the credential (HTTP 401). containerd reports this in several
// shapes: an authorizer error, a typed status error from resolving, and an
// untyped "401 Unauthorized" message from fetching a blob.
func IsUnauthorized(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrTokenRefused) || errors.Is(err, docker.ErrInvalidAuthorization) {
		return true
	}
	var status remoteerrors.ErrUnexpectedStatus
	if errors.As(err, &status) && status.StatusCode == http.StatusUnauthorized {
		return true
	}
	return strings.Contains(err.Error(), "401 Unauthorized")
}

func sameHost(a, b string) bool { return strings.EqualFold(a, b) }

// tokenAuthorizer presents a registry token handed out by the provider. It
// never starts a token flow: the provider's server has done the exchange,
// and the only answer to a 401 is a new token from the provider.
type tokenAuthorizer struct {
	host  string
	token string
}

func (a *tokenAuthorizer) Authorize(_ context.Context, req *http.Request) error {
	if !sameHost(req.URL.Host, a.host) {
		// Go keeps Authorization on a redirect to a subdomain; the token
		// is for the registry only.
		req.Header.Del("Authorization")
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	return nil
}

func (a *tokenAuthorizer) AddResponses(_ context.Context, responses []*http.Response) error {
	host := ""
	if n := len(responses); n > 0 && responses[n-1].Request != nil {
		host = responses[n-1].Request.URL.Host
	}
	if !sameHost(host, a.host) {
		return fmt.Errorf("%s asks for authorization but the credential is for %s: %w", host, a.host, docker.ErrInvalidAuthorization)
	}
	return fmt.Errorf("%s: %w: %w", host, ErrTokenRefused, docker.ErrInvalidAuthorization)
}

// hostGuard strips an Authorization header that Go carried over on a
// redirect to another host, which containerd's authorizer leaves alone
// when it has no handler for the host. Its credentials function already
// answers only for the registry, so any handler it has for another host is
// anonymous.
type hostGuard struct {
	host string
	next docker.Authorizer
}

func (g *hostGuard) Authorize(ctx context.Context, req *http.Request) error {
	if !sameHost(req.URL.Host, g.host) {
		req.Header.Del("Authorization")
	}
	return g.next.Authorize(ctx, req)
}

func (g *hostGuard) AddResponses(ctx context.Context, responses []*http.Response) error {
	return g.next.AddResponses(ctx, responses)
}
