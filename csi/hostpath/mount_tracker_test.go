package main

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// tracker returns a tracker whose state file is in the test's own directory
// and whose unmount answers with err, since unmounting needs CAP_SYS_ADMIN.
func tracker(t *testing.T, err error) *MountTracker {
	t.Helper()
	mt := NewMountTracker(filepath.Join(t.TempDir(), "mounts.json"))
	mt.unmount = func(string) error { return err }
	t.Cleanup(func() { _ = mt.Close() })
	return mt
}

// target is an existing publish directory, with a file in it when content is
// true.
func target(t *testing.T, content bool) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "publish")
	if err := os.MkdirAll(dir, 0750); err != nil {
		t.Fatal(err)
	}
	if content {
		if err := os.WriteFile(filepath.Join(dir, "ooa.db"), []byte("data"), 0640); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestCarriesNoMount(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"not a mount point", syscall.EINVAL, true},
		{"target is gone", syscall.ENOENT, true},
		{"wrapped", os.NewSyscallError("umount", syscall.EINVAL), true},
		{"still busy", syscall.EBUSY, false},
		{"not permitted", syscall.EPERM, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := carriesNoMount(c.err); got != c.want {
				t.Errorf("carriesNoMount(%v) = %v, want %v", c.err, got, c.want)
			}
		})
	}
}

// A mount that is already gone is what the record exists for: it has to be
// dropped, not kept for good.
func TestRemoveMountForgetsATargetThatIsNoLongerMounted(t *testing.T) {
	mt := tracker(t, syscall.EINVAL)
	dir := target(t, false)
	if err := mt.AddMount("vol-1", "/src", dir); err != nil {
		t.Fatal(err)
	}
	if err := mt.RemoveMount(dir); err != nil {
		t.Fatalf("RemoveMount = %v, want nil for a target with no mount on it", err)
	}
	if mt.IsMounted(dir) {
		t.Error("the record survived")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the empty target survived: %v", err)
	}
}

// The one case a recursive delete would destroy: no mount to undo and real
// files below the target. It must fail instead, and keep the record.
func TestRemoveMountKeepsDataAndRecordWhenTheTargetIsNotEmpty(t *testing.T) {
	mt := tracker(t, syscall.EINVAL)
	dir := target(t, true)
	if err := mt.AddMount("vol-1", "/src", dir); err != nil {
		t.Fatal(err)
	}
	if err := mt.RemoveMount(dir); err == nil {
		t.Fatal("RemoveMount = nil, want an error for a target that still holds files")
	}
	if !mt.IsMounted(dir) {
		t.Error("the record was dropped although the target is still there")
	}
	if _, err := os.Stat(filepath.Join(dir, "ooa.db")); err != nil {
		t.Errorf("the data was removed: %v", err)
	}
}

// A busy mount is a real failure: nothing is removed and the retry worker
// gets it.
func TestRemoveMountKeepsABusyMount(t *testing.T) {
	mt := tracker(t, syscall.EBUSY)
	dir := target(t, false)
	if err := mt.AddMount("vol-1", "/src", dir); err != nil {
		t.Fatal(err)
	}
	if err := mt.RemoveMount(dir); !errors.Is(err, syscall.EBUSY) {
		t.Fatalf("RemoveMount = %v, want EBUSY", err)
	}
	if !mt.IsMounted(dir) {
		t.Error("the record was dropped for a mount that is still there")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("the target of a busy mount was removed: %v", err)
	}
}

func TestForgetDropsOnlyTheRecord(t *testing.T) {
	mt := tracker(t, syscall.EINVAL)
	dir := target(t, true)
	if err := mt.AddMount("vol-1", "/src", dir); err != nil {
		t.Fatal(err)
	}
	mt.Forget(dir)
	if mt.IsMounted(dir) {
		t.Error("the record survived")
	}
	if _, err := os.Stat(filepath.Join(dir, "ooa.db")); err != nil {
		t.Errorf("Forget touched the host: %v", err)
	}
	mt.Forget(dir) // a second one is a no-op
}

// The publish path asks this instead of the tracker, so it has to answer
// for a path that carries no mount.
func TestIsMountPoint(t *testing.T) {
	mounted, err := isMountPoint("/")
	if err != nil || !mounted {
		t.Errorf("isMountPoint(/) = %v, %v; want true", mounted, err)
	}
	dir := target(t, false)
	mounted, err = isMountPoint(dir)
	if err != nil || mounted {
		t.Errorf("isMountPoint(%s) = %v, %v; want false", dir, mounted, err)
	}
	mounted, err = isMountPoint(filepath.Join(dir, "gone"))
	if err != nil || mounted {
		t.Errorf("isMountPoint of a missing path = %v, %v; want false", mounted, err)
	}
}

func TestUnmountBackoff(t *testing.T) {
	for attempts, want := range map[int]time.Duration{
		1: 2 * time.Second,
		2: 4 * time.Second,
		6: 64 * time.Second,
		7: 64 * time.Second,
		// The cap holds however often it failed; 1<<attempts alone would
		// overflow the duration.
		19: 64 * time.Second,
	} {
		if got := unmountBackoff(attempts); got != want {
			t.Errorf("unmountBackoff(%d) = %s, want %s", attempts, got, want)
		}
	}
}
