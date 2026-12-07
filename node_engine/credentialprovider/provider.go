// Package credentialprovider runs exec image credential providers for jobs
// that name an image_pull_secret, and keeps their answers in memory.
//
// Two request formats are supported, chosen by a provider's apiVersion:
//
//   - credentialprovider.oakestra.io/v1 (the Oakestra Credentials Manager's
//     ocm-agent image-credential) sends the image together with the job
//     instance and the worker it runs on, because the server authorizes the
//     job, not the image, and may answer with a short-lived registry token.
//   - credentialprovider.kubelet.k8s.io/v1 sends only the image and accepts
//     only a username and password, so the kubelet plugins for ECR, Artifact
//     Registry or ACR run unchanged.
//
// Exit 0 with one auth entry is an answer. Exit 0 with no entry, a non-zero
// exit, or no answer within ProviderTimeout fail the deployment: a job with
// an image_pull_secret never falls back to a host docker config or an
// anonymous pull.
//
// A credential never goes to disk, into a log line or into an error: errors
// carry at most the provider's own one-line reason from stderr.
//
// The package does not import containerd, so its logic is testable on any
// OS; the registryauth subpackage turns a Credential into a resolver.
package credentialprovider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go_node_engine/config"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
)

// Supported provider API versions.
const (
	OakestraAPIVersion = "credentialprovider.oakestra.io/v1"
	KubeletAPIVersion  = "credentialprovider.kubelet.k8s.io/v1"

	requestKind  = "CredentialProviderRequest"
	responseKind = "CredentialProviderResponse"
)

// ProviderTimeout bounds one provider run, including the time the provider
// spends asking its server.
const ProviderTimeout = 30 * time.Second

// providerTimeout is ProviderTimeout; tests shorten it.
var providerTimeout = ProviderTimeout

const (
	// maxResponseBytes caps what is kept of a provider's stdout. An answer
	// is a few hundred bytes; anything near this size is not one.
	maxResponseBytes = 1 << 20
	// maxReasonLen caps the stderr line that becomes a status detail.
	maxReasonLen = 256
)

var (
	// ErrNoProvider means no configured provider's matchImages cover the
	// image of a job that needs a credential.
	ErrNoProvider = errors.New("no image credential provider is configured for the image")
	// ErrNoCredential means a provider exited 0 without a credential. Only
	// an addon engine may continue without one; for a job it signals a
	// misconfiguration.
	ErrNoCredential = errors.New("the image credential provider returned no credential for the image")
	// ErrProviderFailed wraps every failure of a provider run.
	ErrProviderFailed = errors.New("image credential provider failed")
)

// Target names the image a job instance is about to pull.
type Target struct {
	// Image is sent unchanged: the server compares it byte for byte with the
	// job it has stored.
	Image    string
	JobName  string
	Instance int
	WorkerID string
	// JobID and PullSecret are never sent; they only keep cached answers
	// apart, so an answer is not reused for a redeployed job of the same
	// name or after its secret reference changed.
	JobID      string
	PullSecret string
}

// Credential is a provider's answer for one registry host. It holds either
// a RegistryToken or a Username and Password. It formats as a redacted
// summary with %v, %+v, %s and %#v, so it is safe to pass to a logger by
// mistake; never log its fields.
type Credential struct {
	// Host is the registry host as written in image references.
	Host          string
	RegistryToken string
	Repository    string
	// ExpiresAt is when RegistryToken stops working; zero when unknown.
	ExpiresAt time.Time
	Username  string
	Password  string
}

// IsToken reports whether c carries a bearer token rather than a password.
func (c Credential) IsToken() bool { return c.RegistryToken != "" }

// Expired reports whether the token's expiry has passed at now.
func (c Credential) Expired(now time.Time) bool {
	return !c.ExpiresAt.IsZero() && !now.Before(c.ExpiresAt)
}

func (c Credential) String() string {
	kind := "password"
	if c.IsToken() {
		kind = "token"
	}
	return fmt.Sprintf("credential{host: %s, kind: %s}", c.Host, kind)
}

func (c Credential) GoString() string { return c.String() }

type oakestraRequest struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Image      string `json:"image"`
	JobName    string `json:"jobName"`
	Instance   int    `json:"instance"`
	WorkerID   string `json:"workerId"`
}

type kubeletRequest struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Image      string `json:"image"`
}

type response struct {
	APIVersion    string               `json:"apiVersion"`
	Kind          string               `json:"kind"`
	CacheKeyType  string               `json:"cacheKeyType"`
	CacheDuration string               `json:"cacheDuration"`
	Auth          map[string]authEntry `json:"auth"`
}

type authEntry struct {
	RegistryToken string     `json:"registryToken"`
	Repository    string     `json:"repository"`
	ExpiresAt     *time.Time `json:"expiresAt"`
	Username      string     `json:"username"`
	Password      string     `json:"password"`
}

// ValidateProvider checks a configured provider entry.
func ValidateProvider(p config.ImageCredentialProvider) error {
	if strings.TrimSpace(p.Name) == "" {
		return errors.New("provider has no name")
	}
	if !filepath.IsAbs(p.Path) {
		return fmt.Errorf("provider %q: path %q is not absolute", p.Name, p.Path)
	}
	switch p.APIVersion {
	case OakestraAPIVersion, KubeletAPIVersion:
	default:
		return fmt.Errorf("provider %q: unsupported apiVersion %q (want %s or %s)",
			p.Name, p.APIVersion, OakestraAPIVersion, KubeletAPIVersion)
	}
	if len(p.MatchImages) == 0 {
		return fmt.Errorf("provider %q: matchImages is empty", p.Name)
	}
	for _, pattern := range p.MatchImages {
		if err := ValidatePattern(pattern); err != nil {
			return fmt.Errorf("provider %q: %w", p.Name, err)
		}
	}
	return nil
}

// encodeRequest builds the provider's stdin. The Oakestra provider refuses
// a request with fields it does not know, and a kubelet plugin has no use
// for the job, so each version gets exactly its own fields.
func encodeRequest(apiVersion string, t Target) ([]byte, error) {
	switch apiVersion {
	case OakestraAPIVersion:
		return json.Marshal(oakestraRequest{
			APIVersion: apiVersion, Kind: requestKind, Image: t.Image,
			JobName: t.JobName, Instance: t.Instance, WorkerID: t.WorkerID,
		})
	case KubeletAPIVersion:
		return json.Marshal(kubeletRequest{APIVersion: apiVersion, Kind: requestKind, Image: t.Image})
	default:
		return nil, fmt.Errorf("unsupported apiVersion %q", apiVersion)
	}
}

// decodeResponse turns a provider's stdout into the credential for image
// and how long it may be kept. Its errors never quote stdout.
func decodeResponse(apiVersion, image string, stdout []byte) (Credential, time.Duration, error) {
	var resp response
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return Credential{}, 0, errors.New("the response is not valid JSON")
	}
	if resp.APIVersion != apiVersion || resp.Kind != responseKind {
		return Credential{}, 0, fmt.Errorf("the response must have apiVersion %q and kind %q", apiVersion, responseKind)
	}
	if len(resp.Auth) == 0 {
		return Credential{}, 0, ErrNoCredential
	}
	if apiVersion == OakestraAPIVersion && len(resp.Auth) != 1 {
		return Credential{}, 0, fmt.Errorf("the response has %d auth entries, want one", len(resp.Auth))
	}
	key, ok := pickAuthKey(resp.Auth, image)
	if !ok {
		return Credential{}, 0, errors.New("no auth entry of the response covers the image")
	}
	entry := resp.Auth[key]

	cred := Credential{Host: RegistryHost(image)}
	hasToken := entry.RegistryToken != "" || entry.Repository != "" || entry.ExpiresAt != nil
	hasPassword := entry.Username != "" || entry.Password != ""
	switch {
	case hasToken && apiVersion != OakestraAPIVersion:
		return Credential{}, 0, fmt.Errorf("a registryToken is not part of %s", apiVersion)
	case hasToken && hasPassword:
		return Credential{}, 0, errors.New("the auth entry has both a registryToken and a password")
	case hasToken:
		if entry.RegistryToken == "" {
			return Credential{}, 0, errors.New("the auth entry has an empty registryToken")
		}
		cred.RegistryToken = entry.RegistryToken
		cred.Repository = entry.Repository
		if entry.ExpiresAt != nil {
			cred.ExpiresAt = *entry.ExpiresAt
		}
	case entry.Username == "" || entry.Password == "":
		return Credential{}, 0, errors.New("the auth entry needs a username and a password")
	default:
		cred.Username = entry.Username
		cred.Password = entry.Password
	}

	var cacheFor time.Duration
	if resp.CacheDuration != "" {
		d, err := time.ParseDuration(resp.CacheDuration)
		if err != nil {
			return Credential{}, 0, fmt.Errorf("invalid cacheDuration %q", resp.CacheDuration)
		}
		cacheFor = max(d, 0)
	}
	return cred, cacheFor, nil
}

// pickAuthKey chooses the auth entry for image. Keys are hosts or, from a
// kubelet plugin, matchImages-style patterns. Like the kubelet's keyring it
// tries them in reverse lexical order, so the more specific of two
// overlapping patterns wins and the choice does not depend on map order.
func pickAuthKey(auth map[string]authEntry, image string) (string, bool) {
	keys := make([]string, 0, len(auth))
	for k := range auth {
		keys = append(keys, k)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(keys)))
	host := RegistryHost(image)
	for _, k := range keys {
		if RequestHost(k) == RequestHost(host) {
			return k, true
		}
	}
	for _, k := range keys {
		if MatchImage(k, image) {
			return k, true
		}
	}
	return "", false
}

// runFunc runs a provider with req on stdin and returns its stdout.
type runFunc func(ctx context.Context, p config.ImageCredentialProvider, req []byte) ([]byte, error)

// runProvider executes p. The request goes to stdin from a reader, so
// os/exec closes stdin once it is written; the provider reads to EOF.
func runProvider(ctx context.Context, p config.ImageCredentialProvider, req []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, providerTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, p.Path, p.Args...)
	cmd.Stdin = bytes.NewReader(req)
	stdout := &cappedBuffer{limit: maxResponseBytes}
	stderr := &cappedBuffer{limit: 64 << 10}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// A provider that leaves a child holding its pipes must not hold the
	// deployment past the deadline.
	cmd.WaitDelay = 2 * time.Second

	err := cmd.Run()
	if ctx.Err() != nil {
		clear(stdout.buf)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w: provider %q gave no answer within %s", ErrProviderFailed, p.Name, providerTimeout)
		}
		return nil, fmt.Errorf("%w: provider %q: %w", ErrProviderFailed, p.Name, ctx.Err())
	}
	if err != nil {
		clear(stdout.buf)
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return nil, fmt.Errorf("%w: provider %q exited with code %d: %s",
				ErrProviderFailed, p.Name, exitErr.ExitCode(), reasonLine(stderr.buf))
		}
		return nil, fmt.Errorf("%w: provider %q could not be run: %w", ErrProviderFailed, p.Name, err)
	}
	if stdout.overflow {
		clear(stdout.buf)
		return nil, fmt.Errorf("%w: provider %q wrote more than %d bytes", ErrProviderFailed, p.Name, maxResponseBytes)
	}
	return stdout.buf, nil
}

// reasonLine returns the provider's reason for a failure: its last
// non-empty stderr line, without control characters and capped in length,
// because it ends up in the job's status detail.
func reasonLine(stderr []byte) string {
	lines := strings.Split(string(stderr), "\n")
	line := ""
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			line = l
			break
		}
	}
	line = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, line)
	if line == "" {
		return "no reason given on stderr"
	}
	if r := []rune(line); len(r) > maxReasonLen {
		line = string(r[:maxReasonLen]) + "..."
	}
	return line
}

// cappedBuffer keeps the first limit bytes written to it and drops the
// rest without failing the write, so the provider is not killed by a
// broken pipe before its exit code is known.
type cappedBuffer struct {
	buf      []byte
	limit    int
	overflow bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	room := max(b.limit-len(b.buf), 0)
	if len(p) > room {
		b.overflow = true
	}
	b.buf = append(b.buf, p[:min(room, len(p))]...)
	return len(p), nil
}
