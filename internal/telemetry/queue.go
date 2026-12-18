// Package telemetry queues the CLI's usage events on disk and sends them to
// Flagsmith's events API in a detached background process, so recording an
// event never makes a network call on a command's path.
//
// Each event is one small JSON file in Dir. A sender, started when a command
// exits, sends every queued event through the Flagsmith Go SDK and deletes
// those delivered, or rejected; events that failed to send stay queued for the
// next sender.
package telemetry

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/atomicfile"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/featureflags"
)

const (
	// MaxEvents is the most events queued; recording another drops the oldest.
	MaxEvents = 1000

	// MaxAge is how old a queued event may get: the events API rejects older
	// ones, so they are dropped rather than sent.
	MaxAge = 10 * 24 * time.Hour
)

// ErrDisabled means telemetry is disabled, so nothing is recorded or sent.
var ErrDisabled = errors.New("the CLI's telemetry is disabled")

// Enabled reports whether s allows recording and sending events: telemetry
// shares Flagsmith on Flagsmith's opt-outs, and needs an events API to send to.
func Enabled(s featureflags.Settings) bool {
	return s.Enabled && s.EventsAPIURL != "/"
}

// Event is one queued event, as it is sent to the events API.
type Event struct {
	Event      string `json:"event"`
	Identifier string `json:"identifier"`
	// Timestamp is when the event happened, in milliseconds since the epoch;
	// it is sent later.
	Timestamp int64          `json:"timestamp"`
	Metadata  map[string]any `json:"metadata"`
}

// Time is when the event happened.
func (e Event) Time() time.Time { return time.UnixMilli(e.Timestamp) }

// Dir is where events are queued.
func Dir() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "flagsmith", "telemetry"), nil
}

// stateDir holds the sender's lock and backoff marker, beside the queue rather
// than in it, so the queue holds nothing but events.
func stateDir() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Dir(dir), nil
}

// Record queues e, dropping the oldest events beyond MaxEvents. It never
// touches the network.
func Record(e Event) error {
	dir, err := Dir()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	// Named by timestamp, so names sort oldest first, and a random suffix, so
	// invocations recording at once never collide.
	suffix := make([]byte, 6)
	_, _ = rand.Read(suffix) // never fails: crypto/rand panics rather than return an error
	name := fmt.Sprintf("%013d-%s.json", max(e.Timestamp, 0), hex.EncodeToString(suffix))
	if err := atomicfile.Write(filepath.Join(dir, name), append(raw, '\n')); err != nil {
		return err
	}
	names, err := queued(dir)
	if err != nil {
		return err
	}
	for _, name := range names[:max(len(names)-MaxEvents, 0)] {
		_ = os.Remove(filepath.Join(dir, name))
	}
	return nil
}

// queued lists the event files in dir, oldest first. A missing dir is an
// empty queue.
func queued(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		// Dot files are writes in progress.
		if name := e.Name(); e.Type().IsRegular() && !strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".json") {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// Queued is an event in the queue, and its file.
type Queued struct {
	Event
	path string
}

// List returns the events that will be sent, oldest first: those too old to
// send, or unreadable, are left out. It changes nothing.
func List() ([]Queued, error) {
	events, _, err := scan(time.Now())
	return events, err
}

// scan reads the queue, returning the events to send and the files to discard:
// events past MaxAge, and files that don't hold an event.
func scan(now time.Time) (events []Queued, discard []string, err error) {
	dir, err := Dir()
	if err != nil {
		return nil, nil, err
	}
	names, err := queued(dir)
	if err != nil {
		return nil, nil, err
	}
	for _, name := range names {
		path := filepath.Join(dir, name)
		raw, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue // sent and deleted meanwhile
		}
		if err != nil {
			return nil, nil, err
		}
		e, ok := decode(raw)
		if !ok || now.Sub(e.Time()) > MaxAge {
			discard = append(discard, path)
			continue
		}
		events = append(events, Queued{Event: e, path: path})
	}
	return events, discard, nil
}

// decode reads an event, keeping metadata numbers as they were written.
func decode(raw []byte) (Event, bool) {
	var e Event
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&e); err != nil || e.Event == "" {
		return Event{}, false
	}
	return e, true
}

// pending reports whether any event is queued, cheaply: it reads no events.
func pending() bool {
	dir, err := Dir()
	if err != nil {
		return false
	}
	names, err := queued(dir)
	return err == nil && len(names) > 0
}
