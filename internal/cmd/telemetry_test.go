package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/envscope"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/featureflags"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/telemetry"
)

// fakeEventsAPI records the events it accepts.
type fakeEventsAPI struct {
	mu     sync.Mutex
	events []map[string]any
}

func (f *fakeEventsAPI) received() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.events...)
}

// enableTelemetry enables the CLI's own flags and telemetry against fakes,
// with an events API answering status. It returns the events API and the
// number of background senders spawned.
func enableTelemetry(t *testing.T, status int) (*fakeEventsAPI, *atomic.Int32) {
	t.Helper()
	enableSelfFlags(t, 200, "[]")
	api := &fakeEventsAPI{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var batch struct {
			Events []map[string]any `json:"events"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&batch))
		if status/100 == 2 {
			api.mu.Lock()
			api.events = append(api.events, batch.Events...)
			api.mu.Unlock()
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	t.Setenv(featureflags.EnvEventsAPIURL, srv.URL)
	t.Setenv(envscope.Name(featureflags.EnvEnvironmentKey, srv.URL), "test-key")
	spawned := &atomic.Int32{}
	prev := telemetry.Spawn
	telemetry.Spawn = func() error { spawned.Add(1); return nil }
	t.Cleanup(func() { telemetry.Spawn = prev })
	return api, spawned
}

func queueEvent(t *testing.T, command string, at time.Time) {
	t.Helper()
	require.NoError(t, telemetry.Record(telemetry.Event{
		Event:      "test.event",
		Identifier: "cli.test",
		Timestamp:  at.UnixMilli(),
		Metadata:   map[string]any{"flagsmith.cli.command": command, "process.exit.code": 2, "flagsmith.cli.duration": 0.004},
	}))
}

func queueLength(t *testing.T) int {
	t.Helper()
	events, err := telemetry.List()
	require.NoError(t, err)
	return len(events)
}

func TestSelfTelemetryInspect(t *testing.T) {
	// Given
	enableTelemetry(t, 202)

	// When
	out, err := run("", "self", "telemetry", "inspect")

	// Then
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(out, "{\n  \"events\": []\n}\n"), "an empty queue: %q", out)

	// Given
	at := time.Date(2026, 12, 18, 18, 2, 40, 0, time.Local)
	queueEvent(t, "flag get", at)

	// When
	out, err = run("", "self", "telemetry", "inspect")

	// Then
	require.NoError(t, err)
	var got struct {
		Events []map[string]any `json:"events"`
	}
	require.NoError(t, json.Unmarshal([]byte(jsonTail(out)), &got))
	require.Len(t, got.Events, 1)
	assert.Equal(t, map[string]any{
		"event":      "test.event",
		"identifier": "cli.test",
		"timestamp":  float64(at.UnixMilli()),
		"metadata":   map[string]any{"flagsmith.cli.command": "flag get", "process.exit.code": float64(2), "flagsmith.cli.duration": 0.004},
	}, got.Events[0])

	// When
	out, err = run("", "self", "telemetry", "inspect", "--jq", ".events[].metadata[\"flagsmith.cli.command\"]")

	// Then
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(out, "flag get\n"), "--jq filters it: %q", out)
}

func TestSelfTelemetrySend(t *testing.T) {
	// Given
	api, _ := enableTelemetry(t, 202)
	queueEvent(t, "flag list", time.Now())
	queueEvent(t, "flag get", time.Now())

	// When
	out, err := run("", "self", "telemetry", "send")

	// Then
	require.NoError(t, err)
	assert.Contains(t, out, "✓ Sent 2 events")
	assert.Len(t, api.received(), 2)
	assert.Equal(t, 0, queueLength(t))
}

func TestSelfTelemetrySendFails(t *testing.T) {
	// Given
	api, _ := enableTelemetry(t, 400)
	queueEvent(t, "flag list", time.Now())

	// When
	_, err := run("", "self", "telemetry", "send")

	// Then
	require.ErrorContains(t, err, "sending telemetry: the events API rejected 1 event")
	assert.Empty(t, api.received())
}

func TestSelfTelemetrySendDisabled(t *testing.T) {
	// Given
	enableTelemetry(t, 202)
	t.Setenv("DO_NOT_TRACK", "1")
	queueEvent(t, "flag list", time.Now())

	// When
	out, err := run("", "self", "telemetry", "send")

	// Then
	require.ErrorIs(t, err, telemetry.ErrDisabled)
	assert.Contains(t, out, "flagsmith self config")
	assert.Equal(t, 1, queueLength(t), "nothing is sent")
}

func TestSelfTelemetrySendBackground(t *testing.T) {
	// Given
	enableTelemetry(t, 400)
	prev := telemetry.Linger
	telemetry.Linger = 0
	t.Cleanup(func() { telemetry.Linger = prev })
	queueEvent(t, "flag list", time.Now())

	// When
	out, err := run("", "self", "telemetry", "send", "--background")

	// Then
	require.NoError(t, err, "a background send never fails")
	assert.Empty(t, out, "a background send is silent, notice included")
	assert.Equal(t, 0, queueLength(t), "rejected events are dropped")
}

func TestSelfFlagRefreshBackgroundSendsTelemetry(t *testing.T) {
	// Given
	api, _ := enableTelemetry(t, 202)
	queueEvent(t, "flag list", time.Now())

	// When
	_, err := run("", "self", "flag", "refresh", "--background")

	// Then
	require.NoError(t, err)
	assert.Len(t, api.received(), 1)
	assert.Equal(t, 0, queueLength(t))
}

func TestSendTelemetryLater(t *testing.T) {
	// Given
	_, spawned := enableTelemetry(t, 202)

	// When
	sendTelemetryLater(selfConfigCmd)

	// Then
	assert.Equal(t, int32(0), spawned.Load(), "nothing queued, nothing to send")

	// Given
	queueEvent(t, "flag list", time.Now())
	selfFlagBackground = true
	t.Cleanup(func() { selfFlagBackground = false })

	// When
	sendTelemetryLater(selfFlagRefreshCmd)
	// cobra adds its completion command only while executing.
	sendTelemetryLater(&cobra.Command{Use: cobra.ShellCompRequestCmd})

	// Then
	assert.Equal(t, int32(0), spawned.Load(), "background processes and completion leave it to others")

	// When
	sendTelemetryLater(selfConfigCmd)

	// Then
	assert.Equal(t, int32(1), spawned.Load())
}
