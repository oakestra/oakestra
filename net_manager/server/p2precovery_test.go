package server

import "testing"

func TestDialablePeersDropsWhatLeadsBackHere(t *testing.T) {
	self := "10.21.0.7:50104"
	got := dialablePeers([]string{
		"10.21.0.7:50104", // ourselves
		"127.0.1.1:50104", // a peer publishing what its hostname resolves to
		"[::1]:50104",     // the same, over IPv6
		"0.0.0.0:50104",   // never dialable
		"10.21.0.8:50104", // a real peer
		"10.21.0.8:50104", // seen twice (seeds and mDNS)
		"127.0.0.1:57422", // another process on this host, on its own port
	}, self)

	want := []string{"10.21.0.8:50104", "127.0.0.1:57422"}
	if len(got) != len(want) {
		t.Fatalf("got %v; want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v; want %v", got, want)
		}
	}
}

// TestDialablePeersKeepsEverythingWithoutASelfAddress: before gossip is up there is no
// own endpoint to compare against, and dropping candidates then would leave the node
// with nothing to dial.
func TestDialablePeersKeepsEverythingWithoutASelfAddress(t *testing.T) {
	got := dialablePeers([]string{"127.0.1.1:50104", "10.21.0.8:50104"}, "")
	if len(got) != 2 {
		t.Fatalf("got %v; want both candidates", got)
	}
}
