package telemetry

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

const (
	// lockTTL is how long a sender's lock stands without being touched. A
	// live sender touches it every lockTouch; one untouched for longer died.
	lockTTL   = 15 * time.Second
	lockTouch = 2 * time.Second
)

var errLocked = errors.New("another telemetry send is in progress")

// lock is the sender's lock: a file created exclusively, holding a token only
// its owner knows, so an owner only ever touches or removes its own lock — never
// one another sender took over after presuming it dead.
type lock struct {
	path  string
	token string
}

func lockPath() (string, error) {
	dir, err := stateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "telemetry.lock"), nil
}

// senderAlive reports whether a sender holds the lock and touched it lately.
func senderAlive() bool {
	path, err := lockPath()
	if err != nil {
		return false
	}
	fi, err := os.Stat(path)
	return err == nil && time.Since(fi.ModTime()) < lockTTL
}

// acquire takes the lock, taking over one presumed dead.
func acquire() (*lock, error) {
	path, err := lockPath()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails: crypto/rand panics rather than return an error
	l := &lock{path: path, token: hex.EncodeToString(b)}
	for range 2 {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			_, werr := f.WriteString(l.token)
			if cerr := f.Close(); werr == nil {
				werr = cerr
			}
			if werr != nil {
				l.release()
				return nil, werr
			}
			return l, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		stale, err := os.ReadFile(path)
		if err != nil || senderAlive() {
			return nil, errLocked
		}
		// Presumed dead. Remove it only if it still holds the token just read:
		// another sender may have taken it over meanwhile. The window between
		// the check and the removal remains, but an owner that loses its lock
		// that way notices at its next touch, and stops.
		if now, err := os.ReadFile(path); err == nil && string(now) == string(stale) {
			_ = os.Remove(path)
		}
	}
	return nil, errLocked
}

// acquireWait takes the lock, waiting within ctx for a sender holding it.
func acquireWait(ctx context.Context) (*lock, error) {
	for {
		l, err := acquire()
		if !errors.Is(err, errLocked) {
			return l, err
		}
		select {
		case <-ctx.Done():
			return nil, errors.New("waiting for a background telemetry send to finish: " + ctx.Err().Error())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// owned reports whether the lock file still holds this lock's token.
func (l *lock) owned() bool {
	raw, err := os.ReadFile(l.path)
	return err == nil && string(raw) == l.token
}

// touch marks the lock as alive. It reports false once the lock is lost.
func (l *lock) touch() bool {
	if !l.owned() {
		return false
	}
	now := time.Now()
	return os.Chtimes(l.path, now, now) == nil
}

// keepAlive touches the lock every lockTouch until ctx ends, and cancels
// whatever the lock guards once it is lost.
func (l *lock) keepAlive(ctx context.Context, lost context.CancelFunc) {
	t := time.NewTicker(lockTouch)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if !l.touch() {
				lost()
				return
			}
		}
	}
}

// release removes the lock, if it is still this one.
func (l *lock) release() {
	if l.owned() {
		_ = os.Remove(l.path)
	}
}
