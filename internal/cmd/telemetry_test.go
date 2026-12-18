package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	enableTelemetry(t, 202)
	out, err := run("", "self", "telemetry", "inspect")
	require.NoError(t, err)
	assert.Regexp(t, `0 events queued in \S`, out)
	assert.NotContains(t, out, "TIME")

	at := time.Date(2026, 12, 18, 18, 2, 40, 0, time.Local)
	queueEvent(t, "flag get", at)
	out, err = run("", "self", "telemetry", "inspect")
	require.NoError(t, err)
	assert.Regexp(t, `TIME\s+COMMAND\s+EXIT\s+DURATION`, out)
	assert.Regexp(t, `2026-12-18 18:02:40\s+flag get\s+2\s+0.004s`, out)
	assert.Contains(t, out, "1 event queued in ")

	out, err = run("", "self", "telemetry", "inspect", "--json")
	require.NoError(t, err)
	var got []map[string]any
	require.NoError(t, json.Unmarshal([]byte(jsonArrayTail(out)), &got))
	require.Len(t, got, 1)
	assert.Equal(t, "test.event", got[0]["event"])
	assert.Equal(t, "cli.test", got[0]["identifier"])
	assert.Equal(t, float64(at.UnixMilli()), got[0]["timestamp"])
	assert.Equal(t, map[string]any{"flagsmith.cli.command": "flag get", "process.exit.code": float64(2), "flagsmith.cli.duration": 0.004}, got[0]["metadata"])
}

// jsonArrayTail is out from its first line opening a JSON array: the notice
// shares the test's single output buffer.
func jsonArrayTail(out string) string {
	for i := 0; i < len(out); i++ {
		if out[i] == '[' && (i == 0 || out[i-1] == '\n') {
			return out[i:]
		}
	}
	return out
}

func TestSelfTelemetrySend(t *testing.T) {
	api, _ := enableTelemetry(t, 202)
	queueEvent(t, "flag list", time.Now())
	queueEvent(t, "flag get", time.Now())

	out, err := run("", "self", "telemetry", "send")
	require.NoError(t, err)
	assert.Contains(t, out, "✓ Sent 2 events")
	assert.Len(t, api.received(), 2)
	assert.Equal(t, 0, queueLength(t))
}

func TestSelfTelemetrySendFails(t *testing.T) {
	api, _ := enableTelemetry(t, 400)
	queueEvent(t, "flag list", time.Now())

	_, err := run("", "self", "telemetry", "send")
	require.ErrorContains(t, err, "sending telemetry: the events API rejected 1 event")
	assert.Empty(t, api.received())
}

func TestSelfTelemetrySendDisabled(t *testing.T) {
	enableTelemetry(t, 202)
	t.Setenv("DO_NOT_TRACK", "1")
	queueEvent(t, "flag list", time.Now())

	out, err := run("", "self", "telemetry", "send")
	require.ErrorIs(t, err, telemetry.ErrDisabled)
	assert.Contains(t, out, "flagsmith self config")
	assert.Equal(t, 1, queueLength(t), "nothing is sent")
}

func TestSelfTelemetrySendBackground(t *testing.T) {
	enableTelemetry(t, 400)
	prev := telemetry.Linger
	telemetry.Linger = 0
	t.Cleanup(func() { telemetry.Linger = prev })
	queueEvent(t, "flag list", time.Now())

	out, err := run("", "self", "telemetry", "send", "--background")
	require.NoError(t, err, "a background send never fails")
	assert.Empty(t, out, "a background send is silent, notice included")
	assert.Equal(t, 0, queueLength(t), "rejected events are dropped")
}

func TestSelfFlagRefreshBackgroundSendsTelemetry(t *testing.T) {
	api, _ := enableTelemetry(t, 202)
	queueEvent(t, "flag list", time.Now())

	_, err := run("", "self", "flag", "refresh", "--background")
	require.NoError(t, err)
	assert.Len(t, api.received(), 1)
	assert.Equal(t, 0, queueLength(t))
}

func TestSendTelemetryLater(t *testing.T) {
	_, spawned := enableTelemetry(t, 202)
	sendTelemetryLater(selfConfigCmd)
	assert.Equal(t, int32(0), spawned.Load(), "nothing queued, nothing to send")

	queueEvent(t, "flag list", time.Now())
	selfFlagBackground = true
	t.Cleanup(func() { selfFlagBackground = false })
	sendTelemetryLater(selfFlagRefreshCmd)
	// cobra adds its completion command only while executing.
	sendTelemetryLater(&cobra.Command{Use: cobra.ShellCompRequestCmd})
	assert.Equal(t, int32(0), spawned.Load(), "background processes and completion leave it to others")

	sendTelemetryLater(selfConfigCmd)
	assert.Equal(t, int32(1), spawned.Load())
}
