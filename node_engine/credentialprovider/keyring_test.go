package credentialprovider

import (
	"context"
	"errors"
	"fmt"
	"go_node_engine/config"
	"testing"
	"time"
)

// scriptedKeyring returns a keyring whose provider answers come from
// answer, called with the number of the call (from 1), and a fake clock.
func scriptedKeyring(t *testing.T, answer func(call int) ([]byte, error)) (*Keyring, *int, *time.Time) {
	t.Helper()
	k, errs := NewKeyring([]config.ImageCredentialProvider{{
		Name: "ocm", Path: "/usr/local/bin/ocm-agent", APIVersion: OakestraAPIVersion,
		MatchImages: []string{"registry.example.com"},
	}})
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	calls := 0
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	k.now = func() time.Time { return now }
	k.run = func(_ context.Context, _ config.ImageCredentialProvider, _ []byte) ([]byte, error) {
		calls++
		return answer(calls)
	}
	return k, &calls, &now
}

func tokenAnswer(token, cacheDuration string, expiresAt time.Time) []byte {
	return []byte(fmt.Sprintf(`{"apiVersion":"credentialprovider.oakestra.io/v1","kind":"CredentialProviderResponse","cacheKeyType":"Image","cacheDuration":%q,
		"auth":{"registry.example.com":{"registryToken":%q,"repository":"team/app","expiresAt":%q}}}`,
		cacheDuration, token, expiresAt.Format(time.RFC3339)))
}

func TestLookupNoProvider(t *testing.T) {
	k, calls, _ := scriptedKeyring(t, func(int) ([]byte, error) { return nil, errors.New("not called") })
	target := testTarget
	target.Image = "other.example.com/app:1"
	if _, err := k.Lookup(context.Background(), target); !errors.Is(err, ErrNoProvider) {
		t.Fatalf("err = %v, want ErrNoProvider", err)
	}
	if *calls != 0 {
		t.Fatalf("provider called %d times", *calls)
	}
}

func TestNewKeyringSkipsInvalidEntries(t *testing.T) {
	k, errs := NewKeyring([]config.ImageCredentialProvider{
		{Name: "bad", Path: "relative", APIVersion: OakestraAPIVersion, MatchImages: []string{"registry.example.com"}},
		{Name: "good", Path: "/bin/good", APIVersion: KubeletAPIVersion, MatchImages: []string{"registry.example.com"}},
	})
	if len(errs) != 1 {
		t.Fatalf("errs = %v, want one", errs)
	}
	p, ok := k.providerFor("registry.example.com/app")
	if !ok || p.Name != "good" {
		t.Fatalf("providerFor() = %v %v, want the valid entry", p.Name, ok)
	}
}

func TestProviderForFirstMatchWins(t *testing.T) {
	k, _ := NewKeyring([]config.ImageCredentialProvider{
		{Name: "team", Path: "/bin/a", APIVersion: OakestraAPIVersion, MatchImages: []string{"registry.example.com/team"}},
		{Name: "all", Path: "/bin/b", APIVersion: OakestraAPIVersion, MatchImages: []string{"*.example.com"}},
	})
	for image, want := range map[string]string{
		"registry.example.com/team/app": "team",
		"registry.example.com/other/x":  "all",
	} {
		if p, _ := k.providerFor(image); p.Name != want {
			t.Errorf("providerFor(%q) = %q, want %q", image, p.Name, want)
		}
	}
}

func TestLookupCachesForCacheDuration(t *testing.T) {
	k, calls, now := scriptedKeyring(t, func(call int) ([]byte, error) {
		return tokenAnswer(fmt.Sprintf("tok-%d", call), "4m", time.Date(2026, 12, 7, 12, 5, 0, 0, time.UTC)), nil
	})
	ctx := context.Background()

	c1, err := k.Lookup(ctx, testTarget)
	if err != nil {
		t.Fatal(err)
	}
	*now = now.Add(3 * time.Minute)
	c2, err := k.Lookup(ctx, testTarget)
	if err != nil {
		t.Fatal(err)
	}
	if *calls != 1 || c1.RegistryToken != c2.RegistryToken {
		t.Fatalf("calls = %d, want the cached answer within cacheDuration", *calls)
	}

	*now = now.Add(time.Minute)
	c3, err := k.Lookup(ctx, testTarget)
	if err != nil {
		t.Fatal(err)
	}
	if *calls != 2 || c3.RegistryToken != "tok-2" {
		t.Fatalf("calls = %d, want a new answer once cacheDuration has passed", *calls)
	}
}

func TestLookupNeverCachesPastExpiresAt(t *testing.T) {
	// cacheDuration says 10m but the token expires in 2m.
	k, calls, now := scriptedKeyring(t, func(call int) ([]byte, error) {
		return tokenAnswer("tok", "10m", time.Date(2026, 12, 7, 12, 2, 0, 0, time.UTC)), nil
	})
	ctx := context.Background()
	if _, err := k.Lookup(ctx, testTarget); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(2 * time.Minute)
	if _, err := k.Lookup(ctx, testTarget); err != nil {
		t.Fatal(err)
	}
	if *calls != 2 {
		t.Fatalf("calls = %d, want the provider asked again at expiresAt", *calls)
	}
}

func TestLookupZeroCacheDurationAsksEveryTime(t *testing.T) {
	k, calls, _ := scriptedKeyring(t, func(int) ([]byte, error) {
		return []byte(`{"apiVersion":"credentialprovider.oakestra.io/v1","kind":"CredentialProviderResponse","cacheDuration":"0s",
			"auth":{"registry.example.com":{"username":"u","password":"p"}}}`), nil
	})
	for range 3 {
		if _, err := k.Lookup(context.Background(), testTarget); err != nil {
			t.Fatal(err)
		}
	}
	if *calls != 3 {
		t.Fatalf("calls = %d, want 3", *calls)
	}
}

func TestLookupCacheKey(t *testing.T) {
	k, calls, _ := scriptedKeyring(t, func(int) ([]byte, error) {
		return tokenAnswer("tok", "4m", time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)), nil
	})
	ctx := context.Background()
	variants := []func(*Target){
		func(*Target) {},
		func(t *Target) { t.Instance = 1 },
		func(t *Target) { t.JobName = "other.ns.svc.ns" },
		func(t *Target) { t.JobID = "other-id" },
		func(t *Target) { t.PullSecret = "org:acme/login" },
		func(t *Target) { t.Image = "registry.example.com/team/app:2.0" },
	}
	for _, mutate := range variants {
		target := testTarget
		mutate(&target)
		if _, err := k.Lookup(ctx, target); err != nil {
			t.Fatal(err)
		}
	}
	if *calls != len(variants) {
		t.Fatalf("calls = %d, want %d: every variant is its own cache entry", *calls, len(variants))
	}
	if _, err := k.Lookup(ctx, testTarget); err != nil {
		t.Fatal(err)
	}
	if *calls != len(variants) {
		t.Fatalf("calls = %d, want the first answer reused", *calls)
	}
}

func TestLookupFailureIsNotCached(t *testing.T) {
	k, calls, _ := scriptedKeyring(t, func(call int) ([]byte, error) {
		if call == 1 {
			return nil, fmt.Errorf("%w: provider %q exited with code 1: refused", ErrProviderFailed, "ocm")
		}
		return tokenAnswer("tok", "4m", time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)), nil
	})
	if _, err := k.Lookup(context.Background(), testTarget); !errors.Is(err, ErrProviderFailed) {
		t.Fatalf("err = %v", err)
	}
	if _, err := k.Lookup(context.Background(), testTarget); err != nil {
		t.Fatalf("err = %v", err)
	}
	if *calls != 2 {
		t.Fatalf("calls = %d, want 2", *calls)
	}
}

func isUnauthorizedErr(err error) bool { return errors.Is(err, errUnauthorized) }

var errUnauthorized = errors.New("401 Unauthorized")

func TestDoRetriesOnceOnUnauthorized(t *testing.T) {
	k, calls, _ := scriptedKeyring(t, func(call int) ([]byte, error) {
		return tokenAnswer(fmt.Sprintf("tok-%d", call), "4m", time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)), nil
	})
	var used []string
	err := k.Do(context.Background(), testTarget, isUnauthorizedErr, func(c Credential) error {
		used = append(used, c.RegistryToken)
		if c.RegistryToken == "tok-1" {
			return errUnauthorized
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Do() = %v", err)
	}
	if *calls != 2 || len(used) != 2 || used[1] != "tok-2" {
		t.Fatalf("calls = %d, pulls = %d (second with the new token: %v)", *calls, len(used), len(used) == 2 && used[1] == "tok-2")
	}
	// The new answer replaced the refused one in the cache.
	c, _ := k.Lookup(context.Background(), testTarget)
	if c.RegistryToken != "tok-2" || *calls != 2 {
		t.Fatalf("cache holds the refused token or was not refilled")
	}
}

func TestDoRetriesOnlyOnce(t *testing.T) {
	k, calls, _ := scriptedKeyring(t, func(call int) ([]byte, error) {
		return tokenAnswer("tok", "4m", time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)), nil
	})
	pulls := 0
	err := k.Do(context.Background(), testTarget, isUnauthorizedErr, func(Credential) error {
		pulls++
		return errUnauthorized
	})
	if !errors.Is(err, errUnauthorized) || pulls != 2 || *calls != 2 {
		t.Fatalf("err = %v, pulls = %d, calls = %d; want the second 401 returned after one retry", err, pulls, *calls)
	}
}

func TestDoDoesNotRetryOtherErrors(t *testing.T) {
	k, calls, _ := scriptedKeyring(t, func(call int) ([]byte, error) {
		return tokenAnswer("tok", "4m", time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)), nil
	})
	other := errors.New("no space left on device")
	pulls := 0
	err := k.Do(context.Background(), testTarget, isUnauthorizedErr, func(Credential) error {
		pulls++
		return other
	})
	if !errors.Is(err, other) || pulls != 1 || *calls != 1 {
		t.Fatalf("err = %v, pulls = %d, calls = %d", err, pulls, *calls)
	}
}

func TestDoRefreshesExpiredTokenBeforePulling(t *testing.T) {
	// The first answer is already expired by the server's clock; Do must
	// not try a pull with it.
	k, calls, _ := scriptedKeyring(t, func(call int) ([]byte, error) {
		if call == 1 {
			return tokenAnswer("stale", "0s", time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)), nil
		}
		return tokenAnswer("fresh", "0s", time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)), nil
	})
	var used []string
	err := k.Do(context.Background(), testTarget, isUnauthorizedErr, func(c Credential) error {
		used = append(used, c.RegistryToken)
		return nil
	})
	if err != nil || *calls != 2 || len(used) != 1 || used[0] != "fresh" {
		t.Fatalf("err = %v, calls = %d, pulls = %d", err, *calls, len(used))
	}
}

func TestDoPropagatesProviderRefusal(t *testing.T) {
	k, _, _ := scriptedKeyring(t, func(int) ([]byte, error) {
		return nil, fmt.Errorf("%w: provider %q exited with code 1: fetch denied", ErrProviderFailed, "ocm")
	})
	pulled := false
	err := k.Do(context.Background(), testTarget, isUnauthorizedErr, func(Credential) error {
		pulled = true
		return nil
	})
	if !errors.Is(err, ErrProviderFailed) || pulled {
		t.Fatalf("err = %v, pulled = %v; want a refusal and no pull", err, pulled)
	}
}

func TestPlanPull(t *testing.T) {
	cases := []struct {
		secret, present, marked bool
		want                    PullPlan
	}{
		// A job with a secret always goes to the registry with its credential.
		{true, false, false, PullWithCredential},
		{true, true, false, PullWithCredential},
		{true, true, true, PullWithCredential},
		// A job without one pulls anonymously when the image is missing...
		{false, false, false, PullAnonymously},
		// ...or when the local copy came with a credential.
		{false, true, true, PullAnonymously},
		// An anonymous or pre-existing local image is used as it is.
		{false, true, false, UseLocalImage},
	}
	for _, c := range cases {
		if got := PlanPull(c.secret, c.present, c.marked); got != c.want {
			t.Errorf("PlanPull(secret=%v, present=%v, marked=%v) = %v, want %v", c.secret, c.present, c.marked, got, c.want)
		}
	}
}
