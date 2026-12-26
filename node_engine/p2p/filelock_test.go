//go:build linux || darwin

package p2p

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// A process that stops while it holds the lock must not stop this one for good: the
// rest of the credentials wait behind the token lock.
func TestTokenLockGivesUp(t *testing.T) {
	c, _ := newPortalNode(t, newFakePortal(t), 1, "self", "other")
	old := lockTimeout
	lockTimeout = 100 * time.Millisecond
	t.Cleanup(func() { lockTimeout = old })
	unlock, err := lockFile(credsDirPath + "/tokens.lock")
	if err != nil {
		t.Fatal(err)
	}
	release := time.AfterFunc(5*time.Second, unlock)
	defer func() {
		if release.Stop() {
			unlock()
		}
	}()

	start := time.Now()
	if _, err := MintToken(time.Hour); err == nil {
		t.Fatal("minted although the lock is held")
	}
	// a revocation does not depend on the tokens
	if _, err := UpdateCreds(func(creds *Creds) error { creds.Roster["other"] = "sha256:x"; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := c.RevokeAndRotate("other"); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(start); waited > 3*time.Second {
		t.Fatalf("waited %s", waited)
	}
}

// The daemon and the CLI are separate processes on one token file: here several use it
// at once. A token must still be spent only once, and no mint may get lost.
func TestTokensAreSharedSafelyBetweenProcesses(t *testing.T) {
	const children, mints = 4, 25
	if dir := os.Getenv("TOKEN_LOCK_DIR"); dir != "" {
		credsDirPath = dir
		credsMu.Lock()
		err := consumeToken(os.Getenv("TOKEN_LOCK_TOKEN"))
		credsMu.Unlock()
		if err == nil {
			_, _ = os.Stdout.WriteString("admitted\n")
		}
		for range mints {
			if _, err := MintToken(time.Hour); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	useTempCreds(t)
	token, err := MintToken(time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// the children queue up behind this lock and start together
	unlock, err := lockFile(credsDirPath + "/tokens.lock")
	if err != nil {
		t.Fatal(err)
	}
	var running []*exec.Cmd
	var outputs []*strings.Builder
	for range children {
		child := exec.Command(os.Args[0], "-test.run=^TestTokensAreSharedSafelyBetweenProcesses$")
		child.Env = append(os.Environ(), "TOKEN_LOCK_DIR="+credsDirPath, "TOKEN_LOCK_TOKEN="+token)
		output := &strings.Builder{}
		child.Stdout, child.Stderr = output, output
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		running, outputs = append(running, child), append(outputs, output)
	}
	time.Sleep(500 * time.Millisecond)
	if n := len(loadTokens()); n != 1 || loadTokens()[0].Used {
		t.Errorf("the lock did not hold the other processes back: %d tokens", n)
	}
	unlock()
	admitted := 0
	for i, child := range running {
		if err := child.Wait(); err != nil {
			t.Fatalf("%v: %s", err, outputs[i])
		}
		admitted += strings.Count(outputs[i].String(), "admitted\n")
	}
	if admitted != 1 {
		t.Errorf("the token was spent %d times", admitted)
	}
	if n := len(loadTokens()); n != 1+children*mints {
		t.Errorf("%d tokens stored, want %d", n, 1+children*mints)
	}
}
