package p2p

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// TestGenesisNodeLearnsSeeds: genesis hands the node no seed — the network it created had
// no member to point at — so without remembering its peers it restarts with nothing to
// dial and comes back alone.
func TestGenesisNodeLearnsSeeds(t *testing.T) {
	useTempCreds(t)

	creds, err := Genesis("node-genesis", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(creds.Seeds) != 0 {
		t.Fatalf("genesis stored seeds %v; the premise of this test is that it stores none", creds.Seeds)
	}

	if !RememberSeeds([]string{"10.21.0.8:50104", "10.21.0.9:50104"}) {
		t.Fatal("the live members were not stored as seeds")
	}
	stored, _ := LoadCreds()
	if len(stored.Seeds) != 2 || stored.Seeds[0] != "10.21.0.8:50104" || stored.Seeds[1] != "10.21.0.9:50104" {
		t.Fatalf("stored seeds %v; want both peers", stored.Seeds)
	}

	// The refresh runs every minute: an unchanged membership must not rewrite the file.
	if RememberSeeds([]string{"10.21.0.9:50104", "10.21.0.8:50104"}) {
		t.Error("an unchanged membership rewrote the credentials")
	}

	// A member that appears later is added to what is already there.
	if !RememberSeeds([]string{"10.21.0.10:50104"}) {
		t.Fatal("a new member was not added to the seeds")
	}
	stored, _ = LoadCreds()
	if len(stored.Seeds) != 3 {
		t.Fatalf("stored seeds %v; want all three peers", stored.Seeds)
	}
}

func TestRememberSeedsSkipsAddressesThatLeadNowhere(t *testing.T) {
	useTempCreds(t)
	if _, err := Genesis("node-genesis", ""); err != nil {
		t.Fatal(err)
	}

	for _, addr := range []string{
		"127.0.1.1:50104", // what a Debian/Ubuntu host's hostname resolves to
		"[::1]:50104",
		"0.0.0.0:50104",
		"10.21.0.8", // no port
		"",
		":50104", // no host
	} {
		if RememberSeeds([]string{addr}) {
			t.Errorf("stored %q as a seed", addr)
		}
	}
	if stored, _ := LoadCreds(); len(stored.Seeds) != 0 {
		t.Fatalf("stored seeds %v; want none", stored.Seeds)
	}
}

func TestRememberSeedsIsCapped(t *testing.T) {
	useTempCreds(t)
	if _, err := Genesis("node-genesis", ""); err != nil {
		t.Fatal(err)
	}

	addrs := make([]string, 0, MaxRememberedSeeds+10)
	for i := 0; i < MaxRememberedSeeds+10; i++ {
		addrs = append(addrs, "10.21."+strconv.Itoa(i/256)+"."+strconv.Itoa(i%256)+":50104")
	}
	RememberSeeds(addrs)

	stored, _ := LoadCreds()
	if len(stored.Seeds) != MaxRememberedSeeds {
		t.Fatalf("stored %d seeds; want the cap of %d", len(stored.Seeds), MaxRememberedSeeds)
	}
	for _, s := range stored.Seeds {
		if !strings.HasSuffix(s, ":50104") {
			t.Fatalf("stored a malformed seed %q", s)
		}
	}
}

// RememberSeeds on a node that is not enrolled must not create credentials.
func TestRememberSeedsNeedsCredentials(t *testing.T) {
	useTempCreds(t)
	if RememberSeeds([]string{"10.21.0.8:50104"}) {
		t.Error("stored seeds without credentials")
	}
	if _, ok := LoadCreds(); ok {
		t.Error("RememberSeeds created credentials")
	}
}

// TestSeedRefreshStoresTheLiveMembership covers the loop that keeps the seeds current:
// every other live member's gossip endpoint is stored, this node's own is not.
func TestSeedRefreshStoresTheLiveMembership(t *testing.T) {
	useTempCreds(t)
	if _, err := Genesis("nodeA", ""); err != nil {
		t.Fatal(err)
	}

	c := &Controller{NodeUUID: "nodeA", nm: fakeNetManager(t, []MemberInfo{
		{UUID: "nodeA", Addr: "10.21.0.7:50104"},
		{UUID: "nodeB", Addr: "10.21.0.8:50104"},
		{UUID: "nodeC", Addr: "10.21.0.9:50104"},
	}, nil)}

	c.rememberMemberSeeds()

	stored, _ := LoadCreds()
	want := map[string]bool{"10.21.0.8:50104": true, "10.21.0.9:50104": true}
	if len(stored.Seeds) != len(want) {
		t.Fatalf("stored seeds %v; want %v", stored.Seeds, want)
	}
	for _, s := range stored.Seeds {
		if !want[s] {
			t.Errorf("stored %q; its own endpoint is no way back in", s)
		}
	}
}

// A NetManager that is still starting up must not clear what is stored.
func TestSeedRefreshKeepsSeedsWhenTheNetManagerIsDown(t *testing.T) {
	useTempCreds(t)
	if _, err := Genesis("nodeA", ""); err != nil {
		t.Fatal(err)
	}
	RememberSeeds([]string{"10.21.0.8:50104"})

	c := &Controller{NodeUUID: "nodeA", nm: &NMClient{http: http.DefaultClient, base: "http://127.0.0.1:1"}}
	c.rememberMemberSeeds()

	if stored, _ := LoadCreds(); len(stored.Seeds) != 1 {
		t.Fatalf("stored seeds %v; want the one that was there", stored.Seeds)
	}
}

// A list that only grew would fill up with addresses of nodes long gone and then turn
// away every member that joined later.
func TestLiveMembersDisplaceStaleSeeds(t *testing.T) {
	useTempCreds(t)
	if _, err := Genesis("node-genesis", ""); err != nil {
		t.Fatal(err)
	}
	stale := make([]string, 0, MaxRememberedSeeds)
	for i := 0; i < MaxRememberedSeeds; i++ {
		stale = append(stale, "10.0.0."+strconv.Itoa(i+1)+":50104")
	}
	RememberSeeds(stale)

	// sorts after every stale address
	RememberSeeds([]string{"192.168.9.9:50104"})

	stored, _ := LoadCreds()
	if len(stored.Seeds) != MaxRememberedSeeds || stored.Seeds[0] != "192.168.9.9:50104" {
		t.Fatalf("the live member was not kept ahead of the stale ones: %v", stored.Seeds)
	}
}

func TestRevokedMemberIsNotRemembered(t *testing.T) {
	useTempCreds(t)
	if _, err := Genesis("nodeA", ""); err != nil {
		t.Fatal(err)
	}
	RememberSeeds([]string{"10.21.0.8:50104", "10.21.0.9:50104"})
	if _, err := UpdateCreds(func(c *Creds) error {
		c.Revoked = map[string]string{"nodeC": "sha256:x"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	c := &Controller{NodeUUID: "nodeA", nm: fakeNetManager(t, []MemberInfo{
		{UUID: "nodeA", Addr: "10.21.0.7:50104"},
		{UUID: "nodeB", Addr: "10.21.0.8:50104"},
		{UUID: "nodeC", Addr: "10.21.0.9:50104"}, // revoked, still gossiping
	}, nil)}
	addrs, ok := c.liveSeedAddrs()
	if !ok {
		t.Fatal("no membership")
	}
	ResetSeeds(addrs)

	stored, _ := LoadCreds()
	if len(stored.Seeds) != 1 || stored.Seeds[0] != "10.21.0.8:50104" {
		t.Fatalf("stored seeds %v; want only the member that is still trusted", stored.Seeds)
	}
}
