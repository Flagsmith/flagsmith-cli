package telemetry

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"
)

var errLocked = errors.New("another telemetry send is in progress")

// senderLock is the lock a sender holds while it sends. It is an OS file lock,
// which the kernel releases when its process exits, so a sender that crashes
// holding it doesn't keep it. Releasing it leaves the file in place: removing
// it could let two processes lock different files at the same path.
func senderLock() (*flock.Flock, error) {
	dir, err := stateDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return flock.New(filepath.Join(dir, "telemetry.lock")), nil
}

// senderAlive reports whether a sender holds the lock. It answers yes when the
// lock can't be checked: a sender started then would fail the same way.
func senderAlive() bool {
	l, err := senderLock()
	if err != nil {
		return true
	}
	ok, err := l.TryLock()
	if ok {
		_ = l.Close()
	}
	return err != nil || !ok
}
