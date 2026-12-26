package p2p

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func useTempCreds(t *testing.T) {
	t.Helper()
	old := credsDirPath
	credsDirPath = t.TempDir()
	t.Cleanup(func() { credsDirPath = old })
}

func TestGenesisCreatesIdentityAndPSK(t *testing.T) {
	useTempCreds(t)

	creds, err := Genesis("node-genesis", "")
	if err != nil {
		t.Fatal(err)
	}
	if creds.GossipKey == "" {
		t.Fatal("genesis did not mint a gossip PSK")
	}
	fp, ok := creds.Roster["node-genesis"]
	if !ok || !strings.HasPrefix(fp, "sha256:") {
		t.Fatalf("genesis did not roster self: %v", creds.Roster)
	}

	// Idempotent: a second genesis must not rotate the PSK or identity.
	again, err := Genesis("node-genesis", "")
	if err != nil {
		t.Fatal(err)
	}
	if again.GossipKey != creds.GossipKey {
		t.Error("second genesis rotated the PSK — must be idempotent")
	}

	loaded, ok := LoadCreds()
	if !ok || loaded.GossipKey != creds.GossipKey {
		t.Error("LoadCreds does not round-trip genesis creds")
	}
}

func TestIdentityStableFingerprint(t *testing.T) {
	useTempCreds(t)
	_, fp1, err := EnsureIdentity("node-x")
	if err != nil {
		t.Fatal(err)
	}
	_, fp2, err := EnsureIdentity("node-x")
	if err != nil {
		t.Fatal(err)
	}
	if fp1 != fp2 {
		t.Fatalf("identity not stable across loads: %s vs %s", fp1, fp2)
	}
}

func TestTokenSingleUseAndExpiry(t *testing.T) {
	useTempCreds(t)

	token, err := MintToken(time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := consumeToken(token); err != nil {
		t.Fatalf("valid token rejected: %v", err)
	}
	// single use
	if err := consumeToken(token); err == nil {
		t.Fatal("token accepted twice — must be single-use")
	}
	// unknown token
	if err := consumeToken("dead.beef"); err == nil {
		t.Fatal("unknown token accepted")
	}
	// expired token: stored directly, as saving would drop it
	expired, _ := MintToken(time.Hour)
	list := loadTokens()
	list[len(list)-1].Expiry = time.Now().Add(-time.Minute).Unix()
	data, _ := json.Marshal(list)
	if err := os.WriteFile(tokensPath(), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := consumeToken(expired); err == nil || err.Error() != "token expired" {
		t.Fatalf("expired token: %v", err)
	}
}

func TestRevokeRemovesFromRoster(t *testing.T) {
	useTempCreds(t)
	if _, err := Genesis("node-a", ""); err != nil {
		t.Fatal(err)
	}
	creds, _ := LoadCreds()
	creds.Roster["node-b"] = "sha256:feedface"
	_ = SaveCreds(creds)

	if err := Revoke("node-b"); err != nil {
		t.Fatal(err)
	}
	after, _ := LoadCreds()
	if _, present := after.Roster["node-b"]; present {
		t.Fatal("revoked node still in roster")
	}
	if err := Revoke("node-b"); err == nil {
		t.Fatal("revoking an absent node must error")
	}
}

// The range of network-wide unique addresses is fixed when the network is created and
// is what every later lookup returns, whatever the node's own configuration says.
func TestGenesisFixesTheGlobalIPRange(t *testing.T) {
	useTempCreds(t)
	if got := GlobalIPRange(); got != DefaultGlobalIPRange {
		t.Fatalf("an unenrolled node reports %s; want the default", got)
	}
	if _, err := Genesis("node-a", "not a range"); err == nil {
		t.Fatal("genesis accepted an invalid global IP range")
	}
	if _, err := Genesis("node-a", "172.20.0.0/16"); err != nil {
		t.Fatal(err)
	}
	if got := GlobalIPRange(); got != "172.20.0.0/16" {
		t.Errorf("global IP range = %s; want the one the network was created with", got)
	}
}
