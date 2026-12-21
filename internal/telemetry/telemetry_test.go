package telemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/envscope"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/featureflags"
)

// isolate points every per-user directory at a temp dir, and counts spawns.
func isolate(t *testing.T) *atomic.Int32 {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(tmp, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("LocalAppData", filepath.Join(tmp, "cache"))
	t.Setenv("AppData", filepath.Join(tmp, "config"))
	var spawns atomic.Int32
	prev := Spawn
	Spawn = func() error { spawns.Add(1); return nil }
	t.Cleanup(func() { Spawn = prev })
	return &spawns
}

// eventsAPI fakes the events API: it answers each request with the next of
// statuses (the last repeating) and body, and records the events it was sent.
type eventsAPI struct {
	*httptest.Server
	mu       sync.Mutex
	requests int
	events   []map[string]any
}

func newEventsAPI(t *testing.T, body string, statuses ...int) *eventsAPI {
	t.Helper()
	api := &eventsAPI{}
	api.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/events", r.URL.Path)
		assert.Equal(t, "events-key", r.Header.Get("X-Environment-Key"), "the events API's key, not the flags'")
		assert.Equal(t, "flagsmith-cli-test", r.Header.Get("User-Agent"))
		var batch struct {
			Events []map[string]any `json:"events"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&batch))
		api.mu.Lock()
		status := statuses[min(api.requests, len(statuses)-1)]
		api.requests++
		if status/100 == 2 {
			api.events = append(api.events, batch.Events...)
		}
		api.mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(api.Close)
	return api
}

func (api *eventsAPI) received() (int, []map[string]any) {
	api.mu.Lock()
	defer api.mu.Unlock()
	return api.requests, append([]map[string]any(nil), api.events...)
}

func settings(t *testing.T, eventsURL string) featureflags.Settings {
	t.Helper()
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(strings.ToUpper(k), "FLAGSMITH_ON_FLAGSMITH_") || k == featureflags.EnvDoNotTrack {
			t.Setenv(k, "")
		}
	}
	t.Setenv(featureflags.EnvEventsAPIURL, eventsURL)
	t.Setenv(featureflags.EnvEnvironmentKey, "test-key")
	t.Setenv(envscope.Name(featureflags.EnvEnvironmentKey, eventsURL), "events-key")
	s, err := featureflags.LoadSettings()
	require.NoError(t, err)
	return s
}

// userAgentTransport stands in for the CLI's httpx client.
type userAgentTransport struct{}

func (userAgentTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("User-Agent", "flagsmith-cli-test")
	return http.DefaultTransport.RoundTrip(r)
}

func httpClient() *http.Client { return &http.Client{Transport: userAgentTransport{}} }

func event(command string, at time.Time) Event {
	return Event{
		Event:      "test.event",
		Identifier: "cli.test",
		Timestamp:  at.UnixMilli(),
		Metadata:   map[string]any{"flagsmith.cli.command": command, "process.exit.code": 0, "flagsmith.cli.duration": 0.612},
	}
}

func record(t *testing.T, events ...Event) {
	t.Helper()
	for _, e := range events {
		require.NoError(t, Record(e))
	}
}

func queueLen(t *testing.T) int {
	t.Helper()
	dir, err := Dir()
	require.NoError(t, err)
	names, err := queued(dir)
	require.NoError(t, err)
	return len(names)
}

func TestRecordAndList(t *testing.T) {
	// Given
	isolate(t)
	now := time.Now()

	// When
	record(t, event("flag get", now), event("flag list", now.Add(-time.Minute)))

	got, err := List()

	// Then
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "flag list", got[0].Metadata["flagsmith.cli.command"], "oldest first")
	assert.Equal(t, now.Add(-time.Minute).UnixMilli(), got[0].Timestamp)
	assert.Equal(t, json.Number("0.612"), got[1].Metadata["flagsmith.cli.duration"], "numbers are kept as written")
}

func TestRecordDropsTheOldestBeyondTheCap(t *testing.T) {
	// Given
	isolate(t)
	dir, err := Dir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	start := time.Now().Add(-time.Hour)
	for i := range MaxEvents {
		raw, _ := json.Marshal(event(fmt.Sprint(i), start.Add(time.Duration(i)*time.Millisecond)))
		name := fmt.Sprintf("%013d-x.json", start.Add(time.Duration(i)*time.Millisecond).UnixMilli())
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), raw, 0o600))
	}

	// When
	record(t, event("newest", time.Now()))

	// Then
	got, err := List()
	require.NoError(t, err)
	require.Len(t, got, MaxEvents)
	assert.Equal(t, "1", got[0].Metadata["flagsmith.cli.command"], "the oldest was dropped")
	assert.Equal(t, "newest", got[len(got)-1].Metadata["flagsmith.cli.command"])
}

func TestSendDelivers(t *testing.T) {
	// Given
	isolate(t)
	api := newEventsAPI(t, `{}`, http.StatusAccepted)
	s := settings(t, api.URL)
	at := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	record(t, event("flag list", at), event("flag get", at.Add(time.Second)))
	setBackoff(true)

	// When
	n, err := Send(context.Background(), s, httpClient())

	// Then
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	_, events := api.received()
	require.Len(t, events, 2)
	assert.Equal(t, "test.event", events[0]["event"])
	assert.Equal(t, "cli.test", events[0]["identifier"])
	assert.Equal(t, float64(at.UnixMilli()), events[0]["timestamp"], "sent with when it happened")
	assert.Equal(t, "flag list", events[0]["metadata"].(map[string]any)["flagsmith.cli.command"])
	assert.Equal(t, 0.612, events[0]["metadata"].(map[string]any)["flagsmith.cli.duration"])
	assert.Equal(t, 0, queueLen(t), "delivered events are deleted")
	assert.False(t, backingOff(), "a success lifts the backoff")
}

func TestSendSettlesEachOutcome(t *testing.T) {
	cases := []struct {
		name     string
		statuses []int
		body     string
		wantErr  string
		wantKept bool
	}{
		{name: "events rejected in an accepted batch", statuses: []int{202}, body: `{"rejected": [{"index": 0}]}`},
		{name: "batch rejected", statuses: []int{400}, wantErr: "rejected 1 event"},
		{name: "environment key rejected", statuses: []int{401}, wantErr: "rejected 1 event"},
		{name: "server error, then success", statuses: []int{503, 202}},
		{name: "unavailable", statuses: []int{503}, wantErr: "503", wantKept: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Given
			isolate(t)
			api := newEventsAPI(t, tc.body, tc.statuses...)
			record(t, event("flag list", time.Now()))

			// When
			_, err := Send(context.Background(), settings(t, api.URL), httpClient())

			// Then
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantKept, queueLen(t) == 1)
			assert.Equal(t, tc.wantErr != "", backingOff(), "a failed send backs off")
		})
	}
}

func TestSendUnreachableKeepsEvents(t *testing.T) {
	// Given
	isolate(t)
	api := newEventsAPI(t, `{}`, http.StatusAccepted)
	api.Close()
	record(t, event("flag list", time.Now()))

	// When
	_, err := Send(context.Background(), settings(t, api.URL), httpClient())

	// Then
	require.Error(t, err)
	assert.Equal(t, 1, queueLen(t), "kept for the next sender")
	assert.True(t, backingOff())
}

func TestSendDropsExpiredAndUnreadableEvents(t *testing.T) {
	// Given
	isolate(t)
	api := newEventsAPI(t, `{}`, http.StatusAccepted)
	record(t, event("stale", time.Now().Add(-MaxAge-time.Hour)), event("fresh", time.Now()))
	dir, err := Dir()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "0000000000001-garbage.json"), []byte("{"), 0o600))

	// When
	listed, err := List()

	// Then
	require.NoError(t, err)
	require.Len(t, listed, 1, "only what will be sent is listed")

	// When
	n, err := Send(context.Background(), settings(t, api.URL), httpClient())

	// Then
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	_, events := api.received()
	require.Len(t, events, 1)
	assert.Equal(t, "fresh", events[0]["metadata"].(map[string]any)["flagsmith.cli.command"])
	assert.Equal(t, 0, queueLen(t))
}

func TestSendDisabled(t *testing.T) {
	// Given
	isolate(t)
	s := settings(t, "")
	s.EventsEnabled = false

	// When
	_, err := Send(context.Background(), s, httpClient())

	// Then
	require.ErrorIs(t, err, ErrDisabled)
	require.NoError(t, SendInBackground(context.Background(), s, httpClient(), 0))
}

func TestSendInBackgroundLingersForMoreEvents(t *testing.T) {
	// Given
	isolate(t)
	api := newEventsAPI(t, `{}`, http.StatusAccepted)
	prev := pollInterval
	pollInterval = 10 * time.Millisecond
	t.Cleanup(func() { pollInterval = prev })
	record(t, event("first", time.Now()))

	// When
	s := settings(t, api.URL)
	done := make(chan error)
	go func() {
		done <- SendInBackground(context.Background(), s, httpClient(), 500*time.Millisecond)
	}()

	// Then
	require.Eventually(t, func() bool { _, e := api.received(); return len(e) == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.True(t, senderAlive(), "a lingering sender holds the lock")

	// When
	record(t, event("second", time.Now()))

	// Then
	require.NoError(t, <-done)
	requests, events := api.received()
	assert.Equal(t, 2, requests)
	require.Len(t, events, 2, "the lingering sender sent the event that followed")
	assert.False(t, senderAlive(), "and released the lock")
}

func TestUnreadableEventsAreSkipped(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permissions don't stop this user reading the file")
	}
	// Given
	isolate(t)
	api := newEventsAPI(t, `{}`, http.StatusAccepted)
	record(t, event("unreadable", time.Now().Add(-time.Second)), event("readable", time.Now()))
	events, err := List()
	require.NoError(t, err)
	require.Len(t, events, 2)
	require.NoError(t, os.Chmod(events[0].path, 0o000))
	t.Cleanup(func() { _ = os.Chmod(events[0].path, 0o600) })

	// When
	listed, listErr := List()
	_, sendErr := Send(context.Background(), settings(t, api.URL), httpClient())

	// Then
	require.NoError(t, listErr)
	require.Len(t, listed, 1)
	assert.Equal(t, "readable", listed[0].Metadata["flagsmith.cli.command"])
	require.NoError(t, sendErr)
	_, sent := api.received()
	require.Len(t, sent, 1, "the rest of the queue still sends")
	assert.FileExists(t, events[0].path, "an unreadable event is left, not deleted")
}

func TestNoSpawnWhenTheLockCantBeChecked(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permissions don't stop this user opening the lock file")
	}
	// Given
	spawns := isolate(t)
	record(t, event("queued", time.Now()))
	l, err := senderLock()
	require.NoError(t, err)
	// A lock file this user can't open.
	require.NoError(t, os.WriteFile(l.Path(), nil, 0o000))

	// When
	MaybeSpawn(settings(t, "http://127.0.0.1:9/"))

	// Then
	assert.Zero(t, spawns.Load(), "a sender started now would fail the same way")
}

func TestSendInBackgroundHonoursBackoffAndLock(t *testing.T) {
	// Given
	isolate(t)
	api := newEventsAPI(t, `{}`, http.StatusAccepted)
	s := settings(t, api.URL)
	record(t, event("flag list", time.Now()))

	// Given
	setBackoff(true)

	// When, Then
	require.NoError(t, SendInBackground(context.Background(), s, httpClient(), 0))

	// Given
	setBackoff(false)
	l, err := senderLock()
	require.NoError(t, err)
	locked, err := l.TryLock()
	require.True(t, locked, err)

	// When, Then
	require.ErrorIs(t, SendInBackground(context.Background(), s, httpClient(), 0), errLocked)

	// When
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = Send(ctx, s, httpClient())

	// Then
	require.ErrorContains(t, err, "waiting for a background telemetry send to finish", "a foreground send waits for the lock")
	require.NoError(t, l.Close())
	assert.FileExists(t, l.Path(), "releasing leaves the lock file in place")

	// Then
	requests, _ := api.received()
	assert.Equal(t, 0, requests)

	// When, Then
	require.NoError(t, SendInBackground(context.Background(), s, httpClient(), 0))
	requests, _ = api.received()
	assert.Equal(t, 1, requests)
}

func TestMaybeSpawn(t *testing.T) {
	// Given
	spawns := isolate(t)
	s := settings(t, "")

	// When
	MaybeSpawn(s)

	// Then
	assert.Equal(t, int32(0), spawns.Load(), "nothing queued")

	// Given
	record(t, event("flag list", time.Now()))
	off := s
	off.EventsEnabled = false

	// When
	MaybeSpawn(off)

	// Then
	assert.Equal(t, int32(0), spawns.Load(), "disabled")

	// When
	MaybeSpawn(s)

	// Then
	assert.Equal(t, int32(1), spawns.Load())

	// Given
	l, err := senderLock()
	require.NoError(t, err)
	locked, err := l.TryLock()
	require.True(t, locked, err)

	// When
	MaybeSpawn(s)

	// Then
	assert.Equal(t, int32(1), spawns.Load(), "a sender is alive to pick it up")
	require.NoError(t, l.Close())

	// Given
	setBackoff(true)

	// When
	MaybeSpawn(s)

	// Then
	assert.Equal(t, int32(1), spawns.Load(), "backing off after a failure")
}

func TestCommandEvent(t *testing.T) {
	// Given
	start := time.UnixMilli(1797600131000)
	inv := Invocation{
		InstallationID: "3f2c8a1e-0000-4000-8000-00000000e91a",
		Start:          start,
		Duration:       612400*time.Microsecond + 900*time.Nanosecond,
		Command:        "flag list",
		Flags:          []string{"--jq", "--environment"},
		OutputFormat:   "jq",
		OutputSize:     4180,
		APIDeployment:  "saas",
		APIRequests:    2,
		ExitCode:       0,
	}

	t.Run("in an AI agent, in CI, with an organisation", func(t *testing.T) {
		// Given
		t.Setenv("AI_AGENT", "claude_code")
		t.Setenv("CI", "true")
		inv := inv
		inv.OrganisationID = 13
		inv.ErrorCode = "not_logged_in"

		// When
		e := CommandEvent(inv)

		// Then
		assert.Equal(t, "flagsmith.cli.command.executed", e.Event)
		assert.Equal(t, "cli.3f2c8a1e-0000-4000-8000-00000000e91a", e.Identifier)
		assert.Equal(t, int64(1797600131000), e.Timestamp)
		assert.Equal(t, "claude_code", e.Metadata["flagsmith.cli.agent.name"], "passed through unchanged")
		assert.Equal(t, true, e.Metadata["flagsmith.cli.ci"])
		assert.Equal(t, "--environment,--jq", e.Metadata["flagsmith.cli.flags"])
		assert.Equal(t, 0.6124, e.Metadata["flagsmith.cli.duration"], "seconds, to the microsecond")
		assert.Equal(t, 13, e.Metadata["flagsmith.organisation.id"])
		assert.Equal(t, "not_logged_in", e.Metadata["flagsmith.cli.error.code"])
		assert.Equal(t, "flagsmith-cli", e.Metadata["service.name"])
	})

	t.Run("neither, nor an organisation", func(t *testing.T) {
		// Given
		t.Setenv("CI", "")
		t.Setenv("AI_AGENT", "")

		// When
		e := CommandEvent(inv)

		// Then
		assert.Equal(t, false, e.Metadata["flagsmith.cli.ci"])
		assert.NotContains(t, e.Metadata, "flagsmith.organisation.id")
		assert.NotContains(t, e.Metadata, "flagsmith.cli.error.code", "omitted, not empty")
		assert.Contains(t, e.Metadata, "flagsmith.cli.agent.name")
	})
}
