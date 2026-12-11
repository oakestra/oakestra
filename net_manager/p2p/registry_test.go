package p2p

import "testing"

func TestEntriesOfANodeThatLeftAreNotMergedBackIn(t *testing.T) {
	stale := mustJSON([]RegistryEntry{{JobName: "a.b.c.d", NodeUUID: "dead", Version: 7}})
	reg := NewRegistry()
	reg.Merge(stale)
	if lost := reg.DeleteByNode("dead"); len(lost) != 1 {
		t.Fatalf("DeleteByNode removed %d entries; want 1", len(lost))
	}

	// a peer that has not noticed yet still gossips the entry
	if changed := reg.Merge(stale); changed != 0 || len(reg.FindByJob("a.b.c.d")) != 0 {
		t.Fatal("the entry of a node that left was merged back in")
	}

	// the node is back: its entries count again
	reg.NodeBack("dead")
	if reg.Merge(stale); len(reg.FindByJob("a.b.c.d")) != 1 {
		t.Fatal("the entry of a node that came back was refused")
	}
}

func TestDropOrphansWaitsForASecondSweep(t *testing.T) {
	reg := NewRegistry()
	reg.Merge(mustJSON([]RegistryEntry{
		{JobName: "a.b.c.d", NodeUUID: "member", Version: 1},
		{JobName: "a.b.c.d", NodeUUID: "unknown", Version: 1},
	}))
	members := []string{"member"}
	if dropped := reg.DropOrphans(members); len(dropped) != 0 {
		t.Fatalf("first sweep dropped %d entries; a node's entries can arrive before the node is known", len(dropped))
	}
	if dropped := reg.DropOrphans(members); len(dropped) != 1 || dropped[0].NodeUUID != "unknown" {
		t.Fatalf("second sweep dropped %+v; want the entry of the unknown node", dropped)
	}
	if left := reg.FindByJob("a.b.c.d"); len(left) != 1 || left[0].NodeUUID != "member" {
		t.Fatalf("entries left: %+v", left)
	}

	// a node that turned up between two sweeps keeps its entries
	reg.Merge(mustJSON([]RegistryEntry{{JobName: "e.f.g.h", NodeUUID: "late", Version: 1}}))
	reg.DropOrphans(members)
	if dropped := reg.DropOrphans(append(members, "late")); len(dropped) != 0 {
		t.Fatalf("dropped %+v of a node that became a member", dropped)
	}
}
