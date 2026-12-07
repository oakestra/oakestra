package registryauth

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"go_node_engine/credentialprovider"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/containerd/containerd/remotes/docker"
	remoteerrors "github.com/containerd/containerd/remotes/errors"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

var (
	manifestBody   = []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a","size":2},"layers":[]}`)
	manifestDigest = digest.FromBytes(manifestBody)
	blobBody       = []byte("layer data")
	blobDigest     = digest.FromBytes(blobBody)
)

// fakeRegistry serves one image, demo/api:1.0, and one blob. Every request
// must pass authorized, or it gets a 401 with challenge.
type fakeRegistry struct {
	authorized func(header string) bool
	challenge  string
	// blobsAt, when set, is where blob requests are redirected to.
	blobsAt string

	mu   sync.Mutex
	seen []string // Authorization headers received, "" for none
}

func (f *fakeRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := r.Header.Get("Authorization")
	f.mu.Lock()
	f.seen = append(f.seen, header)
	f.mu.Unlock()

	if f.blobsAt != "" && strings.Contains(r.URL.Path, "/blobs/") {
		http.Redirect(w, r, f.blobsAt+r.URL.Path, http.StatusTemporaryRedirect)
		return
	}
	if f.authorized != nil && !f.authorized(header) {
		w.Header().Set("WWW-Authenticate", f.challenge)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case r.URL.Path == "/v2/demo/api/manifests/1.0" || r.URL.Path == "/v2/demo/api/manifests/"+manifestDigest.String():
		w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		w.Header().Set("Docker-Content-Digest", manifestDigest.String())
		w.Header().Set("Content-Length", strconv.Itoa(len(manifestBody)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(manifestBody)
		}
	case strings.HasSuffix(r.URL.Path, "/blobs/"+blobDigest.String()):
		w.Header().Set("Content-Length", strconv.Itoa(len(blobBody)))
		_, _ = w.Write(blobBody)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeRegistry) headers() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.seen...)
}

func bearerOnly(token string) func(string) bool {
	return func(h string) bool { return h == "Bearer "+token }
}

func basicOnly(user, pass string) func(string) bool {
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	return func(h string) bool { return h == want }
}

func startTLS(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func hostOf(srv *httptest.Server) string {
	return strings.TrimPrefix(strings.TrimPrefix(srv.URL, "https://"), "http://")
}

func TestTokenResolverSendsTokenToItsRegistry(t *testing.T) {
	reg := &fakeRegistry{authorized: bearerOnly("good-token"), challenge: `Bearer realm="https://auth.invalid/token",service="registry"`}
	srv := startTLS(t, reg)
	host := hostOf(srv)

	cred := credentialprovider.Credential{Host: host, RegistryToken: "good-token", Repository: "demo/api"}
	resolver := NewResolver(cred, Options{Client: srv.Client()})
	name, desc, err := resolver.Resolve(context.Background(), host+"/demo/api:1.0")
	if err != nil {
		t.Fatalf("Resolve() = %v", err)
	}
	if desc.Digest != manifestDigest || name != host+"/demo/api:1.0" {
		t.Fatalf("Resolve() = %s %s", name, desc.Digest)
	}
}

func TestTokenResolverRefusedTokenIsUnauthorized(t *testing.T) {
	reg := &fakeRegistry{authorized: bearerOnly("good-token"), challenge: `Bearer realm="https://auth.invalid/token",service="registry",error="invalid_token"`}
	srv := startTLS(t, reg)
	host := hostOf(srv)

	cred := credentialprovider.Credential{Host: host, RegistryToken: "expired-token"}
	_, _, err := NewResolver(cred, Options{Client: srv.Client()}).Resolve(context.Background(), host+"/demo/api:1.0")
	if err == nil {
		t.Fatal("Resolve() = nil, want an error")
	}
	if !errors.Is(err, ErrTokenRefused) || !IsUnauthorized(err) {
		t.Fatalf("Resolve() = %v, want ErrTokenRefused and IsUnauthorized", err)
	}
	if strings.Contains(err.Error(), "expired-token") {
		t.Fatalf("error %q contains the token", err)
	}
	// No token flow: the only requests went to the registry, none to the realm.
	for _, h := range reg.headers() {
		if h != "Bearer expired-token" {
			t.Fatalf("registry saw Authorization %q", h)
		}
	}
}

func TestTokenNotSentToBlobRedirectTarget(t *testing.T) {
	cdn := &fakeRegistry{}
	cdnSrv := startTLS(t, cdn)
	reg := &fakeRegistry{authorized: bearerOnly("good-token"), challenge: `Bearer realm="x"`, blobsAt: cdnSrv.URL}
	srv := startTLS(t, reg)
	host := hostOf(srv)

	cred := credentialprovider.Credential{Host: host, RegistryToken: "good-token"}
	resolver := NewResolver(cred, Options{Client: srv.Client()})
	ctx := context.Background()
	fetcher, err := resolver.Fetcher(ctx, host+"/demo/api:1.0")
	if err != nil {
		t.Fatal(err)
	}
	rc, err := fetcher.Fetch(ctx, ocispec.Descriptor{MediaType: "application/octet-stream", Digest: blobDigest, Size: int64(len(blobBody))})
	if err != nil {
		t.Fatalf("Fetch() = %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != string(blobBody) {
		t.Fatalf("blob = %q", got)
	}
	if h := reg.headers(); len(h) == 0 || h[0] != "Bearer good-token" {
		t.Fatalf("registry saw %q, want the token", h)
	}
	for _, h := range cdn.headers() {
		if h != "" {
			t.Fatalf("redirect target saw Authorization %q", h)
		}
	}
}

func TestTokenNotSentToAnotherRegistry(t *testing.T) {
	other := &fakeRegistry{authorized: func(string) bool { return false }, challenge: `Bearer realm="x"`}
	otherSrv := startTLS(t, other)

	cred := credentialprovider.Credential{Host: "registry.example.com", RegistryToken: "good-token"}
	_, _, err := NewResolver(cred, Options{Client: otherSrv.Client()}).Resolve(context.Background(), hostOf(otherSrv)+"/demo/api:1.0")
	if !IsUnauthorized(err) {
		t.Fatalf("Resolve() = %v, want an authorization error", err)
	}
	for _, h := range other.headers() {
		if h != "" {
			t.Fatalf("other registry saw Authorization %q", h)
		}
	}
}

func TestPasswordResolverBasicAuth(t *testing.T) {
	reg := &fakeRegistry{authorized: basicOnly("robot", "s3cret"), challenge: `Basic realm="registry"`}
	srv := startTLS(t, reg)
	host := hostOf(srv)

	cred := credentialprovider.Credential{Host: host, Username: "robot", Password: "s3cret"}
	_, desc, err := NewResolver(cred, Options{Client: srv.Client()}).Resolve(context.Background(), host+"/demo/api:1.0")
	if err != nil {
		t.Fatalf("Resolve() = %v", err)
	}
	if desc.Digest != manifestDigest {
		t.Fatalf("digest = %s", desc.Digest)
	}
}

func TestPasswordResolverWrongPasswordIsUnauthorized(t *testing.T) {
	reg := &fakeRegistry{authorized: basicOnly("robot", "s3cret"), challenge: `Basic realm="registry"`}
	srv := startTLS(t, reg)
	host := hostOf(srv)

	cred := credentialprovider.Credential{Host: host, Username: "robot", Password: "wrong-password"}
	_, _, err := NewResolver(cred, Options{Client: srv.Client()}).Resolve(context.Background(), host+"/demo/api:1.0")
	if !IsUnauthorized(err) {
		t.Fatalf("Resolve() = %v, want IsUnauthorized", err)
	}
	if strings.Contains(err.Error(), "wrong-password") {
		t.Fatalf("error %q contains the password", err)
	}
}

func TestPasswordNotSentToAnotherRegistry(t *testing.T) {
	other := &fakeRegistry{authorized: func(string) bool { return false }, challenge: `Basic realm="other"`}
	otherSrv := startTLS(t, other)

	cred := credentialprovider.Credential{Host: "registry.example.com", Username: "robot", Password: "s3cret"}
	_, _, err := NewResolver(cred, Options{Client: otherSrv.Client()}).Resolve(context.Background(), hostOf(otherSrv)+"/demo/api:1.0")
	if err == nil {
		t.Fatal("Resolve() = nil, want an error")
	}
	for _, h := range other.headers() {
		if h != "" {
			t.Fatalf("other registry saw Authorization %q", h)
		}
	}
}

func TestPasswordNotSentToBlobRedirectTarget(t *testing.T) {
	cdn := &fakeRegistry{}
	cdnSrv := startTLS(t, cdn)
	reg := &fakeRegistry{authorized: basicOnly("robot", "s3cret"), challenge: `Basic realm="registry"`, blobsAt: cdnSrv.URL}
	srv := startTLS(t, reg)
	host := hostOf(srv)

	cred := credentialprovider.Credential{Host: host, Username: "robot", Password: "s3cret"}
	resolver := NewResolver(cred, Options{Client: srv.Client()})
	ctx := context.Background()
	// Resolve first so the authorizer has seen the Basic challenge and
	// sends credentials up front, also on the redirected blob request.
	if _, _, err := resolver.Resolve(ctx, host+"/demo/api:1.0"); err != nil {
		t.Fatal(err)
	}
	fetcher, err := resolver.Fetcher(ctx, host+"/demo/api:1.0")
	if err != nil {
		t.Fatal(err)
	}
	rc, err := fetcher.Fetch(ctx, ocispec.Descriptor{MediaType: "application/octet-stream", Digest: blobDigest, Size: int64(len(blobBody))})
	if err != nil {
		t.Fatalf("Fetch() = %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != string(blobBody) {
		t.Fatalf("blob = %q", got)
	}
	if h := cdn.headers(); len(h) == 0 {
		t.Fatal("the blob request was not redirected")
	}
	for _, h := range cdn.headers() {
		if h != "" {
			t.Fatalf("redirect target saw Authorization %q", h)
		}
	}
}

func TestPlainHTTPResolver(t *testing.T) {
	reg := &fakeRegistry{authorized: bearerOnly("good-token"), challenge: `Bearer realm="x"`}
	srv := httptest.NewServer(reg)
	t.Cleanup(srv.Close)
	host := hostOf(srv)

	cred := credentialprovider.Credential{Host: host, RegistryToken: "good-token"}
	if _, _, err := NewResolver(cred, Options{PlainHTTP: true}).Resolve(context.Background(), host+"/demo/api:1.0"); err != nil {
		t.Fatalf("Resolve() over plain HTTP = %v", err)
	}
	if _, _, err := NewAnonymousResolver(Options{PlainHTTP: true}).Resolve(context.Background(), host+"/demo/api:1.0"); !IsUnauthorized(err) {
		t.Fatalf("anonymous Resolve() = %v, want IsUnauthorized", err)
	}
	for _, h := range reg.headers() {
		if h != "" && h != "Bearer good-token" {
			t.Fatalf("registry saw Authorization %q", h)
		}
	}
}

func TestTokenAuthorizerDockerHub(t *testing.T) {
	a := NewAuthorizer(credentialprovider.Credential{Host: "docker.io", RegistryToken: "hub-token"}, nil)
	cases := map[string]string{
		"https://registry-1.docker.io/v2/acme/app/manifests/1.0":       "Bearer hub-token",
		"https://docker.io/v2/acme/app/manifests/1.0":                  "",
		"https://production.cloudflare.docker.com/registry-v2/blobs/x": "",
	}
	for url, want := range cases {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Header.Set("Authorization", "Bearer carried-over")
		if err := a.Authorize(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		if got := req.Header.Get("Authorization"); got != want {
			t.Errorf("Authorize(%s) set %q, want %q", url, got, want)
		}
	}
}

func TestPasswordAuthorizerDockerHub(t *testing.T) {
	a := NewAuthorizer(credentialprovider.Credential{Host: "docker.io", Username: "robot", Password: "s3cret"}, nil)
	challenge := func(url string) []*http.Response {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		return []*http.Response{{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{"Www-Authenticate": []string{`Basic realm="hub"`}},
			Request:    req,
		}}
	}
	ctx := context.Background()

	if err := a.AddResponses(ctx, challenge("https://registry-1.docker.io/v2/")); err != nil {
		t.Fatalf("AddResponses(registry-1.docker.io) = %v", err)
	}
	req, _ := http.NewRequest(http.MethodGet, "https://registry-1.docker.io/v2/acme/app/manifests/1.0", nil)
	if err := a.Authorize(ctx, req); err != nil {
		t.Fatal(err)
	}
	if want := "Basic " + base64.StdEncoding.EncodeToString([]byte("robot:s3cret")); req.Header.Get("Authorization") != want {
		t.Fatalf("Authorization = %q, want basic credentials", req.Header.Get("Authorization"))
	}

	// Another host gets no credentials: containerd refuses Basic without them.
	err := a.AddResponses(ctx, challenge("https://registry.example.com/v2/"))
	if !errors.Is(err, docker.ErrInvalidAuthorization) {
		t.Fatalf("AddResponses(other host) = %v, want ErrInvalidAuthorization", err)
	}
	req, _ = http.NewRequest(http.MethodGet, "https://registry.example.com/v2/x/manifests/1", nil)
	if err := a.Authorize(ctx, req); err != nil {
		t.Fatal(err)
	}
	if h := req.Header.Get("Authorization"); h != "" {
		t.Fatalf("other host got Authorization %q", h)
	}
}

func TestTokenAuthorizerAddResponsesErrors(t *testing.T) {
	a := NewAuthorizer(credentialprovider.Credential{Host: "registry.example.com", RegistryToken: "t"}, nil)
	for _, url := range []string{"https://registry.example.com/v2/x/manifests/1", "https://other.example.com/v2/x/manifests/1"} {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		resp := &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{"Www-Authenticate": []string{`Bearer realm="https://auth.example.com/token"`}},
			Request:    req,
		}
		err := a.AddResponses(context.Background(), []*http.Response{resp})
		if err == nil || !errors.Is(err, docker.ErrInvalidAuthorization) {
			t.Errorf("AddResponses(%s) = %v, want ErrInvalidAuthorization", url, err)
		}
	}
}

func TestIsUnauthorized(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("no space left on device"), false},
		{remoteerrors.ErrUnexpectedStatus{StatusCode: http.StatusForbidden, Status: "403 Forbidden"}, false},
		{remoteerrors.ErrUnexpectedStatus{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized"}, true},
		{fmt.Errorf("pull: %w", remoteerrors.ErrUnexpectedStatus{StatusCode: http.StatusUnauthorized}), true},
		{fmt.Errorf("pull access denied: %w", docker.ErrInvalidAuthorization), true},
		{fmt.Errorf("x: %w", ErrTokenRefused), true},
		{errors.New("unexpected status code https://r/v2/x/blobs/sha256:0: 401 Unauthorized"), true},
	}
	for _, c := range cases {
		if got := IsUnauthorized(c.err); got != c.want {
			t.Errorf("IsUnauthorized(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}
