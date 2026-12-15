package main

import (
	"bufio"
	"errors"
	"os"
	"strings"
	"syscall"
)

// isMountPoint checks if a given path is an active mount point by reading /proc/mounts.
// This provides a kernel-level verification independent of our tracking.
func isMountPoint(path string) (bool, error) {
	file, err := os.Open("/proc/mounts")
	if err != nil {
		return false, err
	}
	defer func() {
		_ = file.Close()
	}()

	// Normalize the path (remove trailing slash for comparison)
	path = strings.TrimRight(path, "/")

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		mountPoint := strings.TrimRight(fields[1], "/")
		if mountPoint == path {
			return true, nil
		}
	}

	return false, scanner.Err()
}

// detachMount undoes the mount at targetPath and removes the directory it
// hung on. Only the source of that mount holds the volume's data, and it is
// never touched: a published volume outlives the container that used it, and
// the next publish of the same volume binds the same source again.
//
// os.Remove, not os.RemoveAll: after a real unmount the directory is empty
// and goes, and when the unmount found nothing to undo the removal fails
// instead of deleting what is below. A target with files in it is one that
// nothing was mounted on, so those files may be the only copy.
func detachMount(targetPath string, unmount func(string) error) error {
	if err := unmount(targetPath); err != nil && !carriesNoMount(err) {
		return err
	}
	if err := os.Remove(targetPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// carriesNoMount reports whether an error from umount(2) means the target has
// no mount left to undo: EINVAL for a path that is not a mount point, ENOENT
// for one that is gone. Both are the outcome a teardown is after. Treating
// EINVAL as a failure is what kept the record of a mount that vanished
// without the plugin's knowledge, after a reboot or a manual umount, and a
// record is never revalidated: every later publish of that volume became a
// no-op, and the container got an empty directory for its volume.
func carriesNoMount(err error) bool {
	return errors.Is(err, syscall.EINVAL) || os.IsNotExist(err)
}

// unmountSyscall is detachMount's unmount outside tests.
func unmountSyscall(targetPath string) error { return syscall.Unmount(targetPath, 0) }
