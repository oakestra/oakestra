package store

import (
	"go_node_engine/model"
	"os"
	"path/filepath"
	"testing"
)

func TestUpsertRemoveLoad(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	if recs, err := Load(); err != nil || len(recs) != 0 {
		t.Fatalf("fresh store: got %v (err %v); want empty", recs, err)
	}

	svcA := model.Service{Sname: "app.ns.a.ns", Instance: 0, Runtime: "docker"}
	svcB := model.Service{Sname: "app.ns.a.ns", Instance: 1, Runtime: "docker"}

	if err := Upsert(Record{JobName: svcA.Sname, Service: svcA, DesiredState: DesiredRunning}); err != nil {
		t.Fatal(err)
	}
	if err := Upsert(Record{JobName: svcB.Sname, Service: svcB, DesiredState: DesiredRunning}); err != nil {
		t.Fatal(err)
	}

	recs, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 {
		t.Fatalf("after 2 upserts: got %d records; want 2", len(recs))
	}

	// Upsert same (name, instance) updates in place, not appends.
	if err := Upsert(Record{JobName: svcA.Sname, Service: svcA, DesiredState: DesiredRunning, Generation: 5}); err != nil {
		t.Fatal(err)
	}
	recs, _ = Load()
	if len(recs) != 2 {
		t.Fatalf("upsert of existing key changed count: got %d; want 2", len(recs))
	}

	// Remove one instance, the other survives.
	if err := Remove(svcA.Sname, 0); err != nil {
		t.Fatal(err)
	}
	recs, _ = Load()
	if len(recs) != 1 || recs[0].Service.Instance != 1 {
		t.Fatalf("after remove: got %v; want only instance 1", recs)
	}
}

// Marking an instance that was removed meanwhile must not bring it back.
func TestMarkCompletedOnlyChangesAnExistingRecord(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	svc := model.Service{Sname: "app.ns.a.ns", Instance: 0}
	if err := MarkCompleted(svc.Sname, 0, "exit 0"); err != nil {
		t.Fatal(err)
	}
	if recs, _ := Load(); len(recs) != 0 {
		t.Fatalf("a record appeared: %v", recs)
	}

	if err := Upsert(Record{JobName: svc.Sname, Service: svc, DesiredState: DesiredRunning}); err != nil {
		t.Fatal(err)
	}
	if err := MarkCompleted(svc.Sname, 0, "exit 0"); err != nil {
		t.Fatal(err)
	}
	if recs, _ := Load(); len(recs) != 1 || !recs[0].Completed || recs[0].StatusDetail != "exit 0" {
		t.Fatalf("got %+v", recs)
	}
}

// A store that cannot be parsed is kept, not overwritten by the next write.
func TestCorruptStoreIsMovedAside(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path, err := storePath()
	if err != nil {
		t.Fatal(err)
	}
	const corrupt = `[{"job_name": "a.b.c.d", "serv`
	if err := os.WriteFile(path, []byte(corrupt), 0o600); err != nil {
		t.Fatal(err)
	}

	records, err := Load()
	if err != nil || len(records) != 0 {
		t.Fatalf("Load = %v, %v; want an empty store", records, err)
	}
	if err := Upsert(Record{JobName: "e.f.g.h", Service: model.Service{Sname: "e.f.g.h"}}); err != nil {
		t.Fatal(err)
	}
	kept, _ := filepath.Glob(path + ".corrupt-*")
	if len(kept) != 1 {
		t.Fatalf("copies of the corrupt store: %v; want one", kept)
	}
	if data, _ := os.ReadFile(kept[0]); string(data) != corrupt {
		t.Errorf("the copy holds %q", data)
	}
}
