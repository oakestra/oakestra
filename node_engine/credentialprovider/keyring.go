package credentialprovider

import (
	"context"
	"fmt"
	"go_node_engine/config"
	"go_node_engine/logger"
	"sync"
	"time"
)

// Keyring holds the configured providers and the answers they gave, in
// memory only.
type Keyring struct {
	providers []config.ImageCredentialProvider
	run       runFunc
	now       func() time.Time

	mu    sync.Mutex
	cache map[cacheKey]cacheEntry
}

// cacheKey includes the instance although the token is the same for every
// instance of a job: the server authorizes a job instance on a worker, and
// keying by instance makes every new instance ask it, so its placement
// check and audit row exist per instance. A cached answer is thus only
// reused when the same instance pulls again (a restart or a retry).
// The provider is left out of the key because the image decides it, and
// changing the provider list builds a new Keyring anyway.
type cacheKey struct {
	jobID      string
	jobName    string
	instance   int
	image      string
	pullSecret string
}

type cacheEntry struct {
	cred  Credential
	until time.Time
}

// NewKeyring returns a keyring for the valid entries of providers, in their
// order, and the errors of the entries it skipped.
func NewKeyring(providers []config.ImageCredentialProvider) (*Keyring, []error) {
	k := &Keyring{run: runProvider, now: time.Now, cache: map[cacheKey]cacheEntry{}}
	var errs []error
	for _, p := range providers {
		if err := ValidateProvider(p); err != nil {
			errs = append(errs, err)
			continue
		}
		k.providers = append(k.providers, p)
	}
	return k, errs
}

var (
	defaultMu         sync.RWMutex
	defaultKeyring, _ = NewKeyring(nil)
)

// Init replaces the process-wide keyring with one for providers. Invalid
// entries are logged and left out, so a job that needs them fails with
// ErrNoProvider instead of pulling without a credential.
func Init(providers []config.ImageCredentialProvider) {
	k, errs := NewKeyring(providers)
	for _, err := range errs {
		logger.ErrorLogger("[credentialprovider] ignoring provider: %v", err)
	}
	for _, p := range k.providers {
		logger.InfoLogger("[credentialprovider] provider %s (%s) for %v", p.Name, p.APIVersion, p.MatchImages)
	}
	defaultMu.Lock()
	defaultKeyring = k
	defaultMu.Unlock()
}

// Default returns the process-wide keyring.
func Default() *Keyring {
	defaultMu.RLock()
	defer defaultMu.RUnlock()
	return defaultKeyring
}

// providerFor returns the first configured provider whose matchImages
// cover image. The kubelet asks every matching plugin and merges the
// answers; a job has one credential, so the first match is the one asked.
func (k *Keyring) providerFor(image string) (config.ImageCredentialProvider, bool) {
	for _, p := range k.providers {
		for _, pattern := range p.MatchImages {
			if MatchImage(pattern, image) {
				return p, true
			}
		}
	}
	return config.ImageCredentialProvider{}, false
}

func keyFor(t Target) cacheKey {
	return cacheKey{
		jobID: t.JobID, jobName: t.JobName, instance: t.Instance,
		image: t.Image, pullSecret: t.PullSecret,
	}
}

// Lookup returns the credential for t: a cached answer that is still
// within its cacheDuration and not expired, or else a fresh one from the
// provider whose matchImages cover t.Image.
func (k *Keyring) Lookup(ctx context.Context, t Target) (Credential, error) {
	p, ok := k.providerFor(t.Image)
	if !ok {
		return Credential{}, ErrNoProvider
	}
	key := keyFor(t)

	k.mu.Lock()
	entry, hit := k.cache[key]
	// until is capped at the token's expiry when stored, so this also
	// covers an expired token.
	if hit && !k.now().Before(entry.until) {
		delete(k.cache, key)
		hit = false
	}
	k.mu.Unlock()
	if hit {
		return entry.cred, nil
	}

	req, err := encodeRequest(p.APIVersion, t)
	if err != nil {
		return Credential{}, fmt.Errorf("%w: provider %q: %w", ErrProviderFailed, p.Name, err)
	}
	stdout, err := k.run(ctx, p, req)
	if err != nil {
		return Credential{}, err
	}
	cred, cacheFor, err := decodeResponse(p.APIVersion, t.Image, stdout)
	clear(stdout)
	if err != nil {
		return Credential{}, fmt.Errorf("%w: provider %q: %w", ErrProviderFailed, p.Name, err)
	}

	if cacheFor > 0 {
		now := k.now()
		until := now.Add(cacheFor)
		if !cred.ExpiresAt.IsZero() && cred.ExpiresAt.Before(until) {
			until = cred.ExpiresAt
		}
		k.mu.Lock()
		// Keys are per instance and nothing else removes them, so drop
		// expired ones here or the map grows with every instance ever
		// deployed. Cheap next to running the provider.
		for old, e := range k.cache {
			if !now.Before(e.until) {
				delete(k.cache, old)
			}
		}
		k.cache[key] = cacheEntry{cred: cred, until: until}
		k.mu.Unlock()
	}
	return cred, nil
}

// Forget drops the cached answer for t, if any.
func (k *Keyring) Forget(t Target) {
	k.mu.Lock()
	delete(k.cache, keyFor(t))
	k.mu.Unlock()
}

// Do runs pull with the credential for t. When the credential has expired
// before the pull starts, or pull fails and isUnauthorized says the
// registry refused the credential, it drops the cached answer, asks the
// provider again and runs pull once more. Tokens live for minutes, so a
// cached one can run out between two deployments.
func (k *Keyring) Do(ctx context.Context, t Target, isUnauthorized func(error) bool, pull func(Credential) error) error {
	cred, err := k.Lookup(ctx, t)
	if err != nil {
		return err
	}
	if !cred.Expired(k.now()) {
		err := pull(cred)
		if err == nil || !isUnauthorized(err) {
			return err
		}
		logger.InfoLogger("[credentialprovider] registry %s refused the credential for job %s instance %d, asking the provider again",
			cred.Host, t.JobName, t.Instance)
	}
	k.Forget(t)
	cred, err = k.Lookup(ctx, t)
	if err != nil {
		return err
	}
	return pull(cred)
}
