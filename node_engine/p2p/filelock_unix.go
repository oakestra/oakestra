//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package p2p

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// lockTimeout bounds the wait for a lock: a process that stops while holding it must not
// stop every change to the credentials with it.
var lockTimeout = 3 * time.Second

// lockFile takes an exclusive lock on the file at path, waiting up to lockTimeout for
// whoever holds it, and returns what releases it. The lock goes with the process if it
// dies.
func lockFile(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(lockTimeout)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			break
		}
		if time.Now().After(deadline) {
			err = fmt.Errorf("%s is still locked by another process after %s", path, lockTimeout)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}
