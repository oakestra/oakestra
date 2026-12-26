//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package p2p

// lockFile does nothing where there is no flock: nodes run on Linux, the package only
// has to build elsewhere.
func lockFile(string) (unlock func(), err error) {
	return func() {}, nil
}
