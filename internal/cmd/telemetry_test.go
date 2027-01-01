package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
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
	"github.com/Flagsmith/flagsmith-cli/v2/internal/version"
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
	// Recent: the queue drops events older than 10 days.
	at := time.UnixMilli(time.Now().UnixMilli())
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

// enableRecording opts a test in to recording command events, against the
// fakes of enableTelemetry.
func enableRecording(t *testing.T) {
	t.Helper()
	enableTelemetry(t, 202)
	recordEvents = true
	t.Cleanup(func() { recordEvents = false })
	t.Setenv("CI", "")
	t.Setenv("AI_AGENT", "")
}

// recorded returns the metadata of every queued event, oldest first.
func recorded(t *testing.T) []map[string]any {
	t.Helper()
	events, err := telemetry.List()
	require.NoError(t, err)
	out := make([]map[string]any, len(events))
	for i, e := range events {
		assert.Equal(t, telemetry.CommandExecuted, e.Event.Event)
		assert.Equal(t, "cli."+e.Metadata["app.installation.id"].(string), e.Identifier)
		raw, err := json.Marshal(e.Metadata)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, &out[i]))
		out[i]["timestamp"] = e.Timestamp
	}
	return out
}

func TestRecordsTheCommand(t *testing.T) {
	// Given
	enableRecording(t)
	t.Setenv("CI", "true")
	t.Setenv("AI_AGENT", "test-agent")
	before := time.Now()

	// When
	out, err := run("", "self", "config", "--json")

	// Then
	require.NoError(t, err)
	events := recorded(t)
	require.Len(t, events, 1)
	e := events[0]
	assert.GreaterOrEqual(t, e["timestamp"], before.UnixMilli(), "when the command started")
	delete(e, "timestamp")
	assert.Regexp(t, `^[0-9a-f-]{36}$`, e["app.installation.id"])
	delete(e, "app.installation.id")
	assert.Equal(t, float64(len(jsonTail(out))), e["flagsmith.cli.output.size"], "stdout only: the notice is on stderr")
	assert.Equal(t, float64(len(featureflags.Notice)), e["flagsmith.cli.output.stderr.size"])
	delete(e, "flagsmith.cli.output.size")
	delete(e, "flagsmith.cli.output.stderr.size")
	d := e["flagsmith.cli.duration"].(float64)
	assert.Greater(t, d, 0.0, "a fast command still takes some time")
	assert.Regexp(t, `^\d+\.\d{1,6}$`, strconv.FormatFloat(d, 'f', -1, 64), "in seconds, to the microsecond")
	delete(e, "flagsmith.cli.duration")
	assert.Equal(t, map[string]any{
		"service.name":                    "flagsmith-cli",
		"service.version":                 version.Version,
		"os.type":                         featureflags.OSType(runtime.GOOS),
		"host.arch":                       featureflags.HostArch(runtime.GOARCH),
		"flagsmith.cli.agent.name":        "test-agent",
		"flagsmith.cli.command":           "self config",
		"flagsmith.cli.ci":                true,
		"flagsmith.cli.flags":             "--json",
		"flagsmith.cli.output.format":     "json",
		"flagsmith.cli.api.deployment":    "saas",
		"flagsmith.cli.api.request.count": 0.0,
		"process.interactive":             false,
		"process.exit.code":               0.0,
	}, e)
}

func TestRecordsUsageErrors(t *testing.T) {
	// Given
	enableRecording(t)

	// When
	out, err := run("", "--api-url", "https://flagsmith.acme.com", "--jq", ".", "self", "config", "--nope")

	// Then
	require.Error(t, err)
	assert.Contains(t, out, featureflags.Notice, "an invocation ending before it runs still shows the notice")
	events := recorded(t)
	require.Len(t, events, 1, "an invocation ending before it runs is recorded too")
	e := events[0]
	assert.Equal(t, "self config", e["flagsmith.cli.command"])
	assert.Equal(t, "--api-url,--jq", e["flagsmith.cli.flags"], "flag names only, sorted; never values")
	assert.Equal(t, "jq", e["flagsmith.cli.output.format"])
	assert.Equal(t, "self-hosted", e["flagsmith.cli.api.deployment"])
	assert.Equal(t, "unknown_flag", e["flagsmith.cli.error.code"])
	assert.Equal(t, 2.0, e["process.exit.code"])
	assert.NotContains(t, e, "flagsmith.organisation.id")
}

func TestRecordsUnknownCommands(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"nope", "extra"}, "nope"},
		{[]string{"flag", "nope", "extra"}, "flag nope"},
		{[]string{"ser.abc"}, "(unrecognised)"},
		{[]string{"flag", "abc123"}, "flag (unrecognised)"},
		{[]string{"flag", ""}, "flag (unrecognised)"},
		{[]string{"flag", "Not_A-word"}, "flag Not_A-word"},
	} {
		t.Run(fmt.Sprintf("%q", tc.args), func(t *testing.T) {
			// Given
			enableRecording(t)

			// When
			_, err := run("", tc.args...)

			// Then
			require.Error(t, err)
			events := recorded(t)
			require.Len(t, events, 1)
			assert.Equal(t, tc.want, events[0]["flagsmith.cli.command"], "the first command it doesn't have, if it looks like one")
			assert.Equal(t, "unknown_command", events[0]["flagsmith.cli.error.code"])
			assert.Equal(t, 2.0, events[0]["process.exit.code"])
		})
	}
}

func TestRecordsAConfiguredAPI(t *testing.T) {
	// Given
	enableRecording(t)
	writeConfig(t, tempRepo(t), `{"apiUrl": "https://flagsmith.acme.com"}`)

	// When
	_, err := run("", "self", "config")

	// Then
	require.NoError(t, err)
	events := recorded(t)
	require.Len(t, events, 1)
	assert.Equal(t, "self-hosted", events[0]["flagsmith.cli.api.deployment"], "flagsmith.json counts, though self config resolves no context")
}

func TestRecordsTheOrganisationAndRequests(t *testing.T) {
	// Given
	f := flagUpdateEnv(t)
	enableRecording(t)
	t.Setenv(featureflags.EnvSDKAPIURL, "") // flags from Flagsmith's SaaS; nothing is fetched
	prev := saasAPIURL
	saasAPIURL = f.srv.URL // the fake instance stands in for Flagsmith's SaaS
	t.Cleanup(func() { saasAPIURL = prev })

	// When
	_, err := run("", "organisation", "get", "3")
	require.NoError(t, err)
	_, err = run("", "self", "config")

	// Then
	require.NoError(t, err)
	// Both may be recorded in the same millisecond, so find them by command
	// rather than by queue order.
	events := map[string]map[string]any{}
	for _, e := range recorded(t) {
		events[e["flagsmith.cli.command"].(string)] = e
	}
	require.Len(t, events, 2)
	get, config := events["organisation get"], events["self config"]
	assert.Equal(t, "saas", get["flagsmith.cli.api.deployment"])
	assert.Equal(t, 3.0, get["flagsmith.organisation.id"])
	assert.Greater(t, get["flagsmith.cli.api.request.count"], 0.0)
	assert.NotContains(t, config, "flagsmith.organisation.id", "only an organisation this invocation worked with")
	assert.Equal(t, 0.0, config["flagsmith.cli.api.request.count"])
}

func TestRecordsNothing(t *testing.T) {
	cases := map[string]struct {
		env  map[string]string
		args []string
	}{
		"DO_NOT_TRACK": {map[string]string{"DO_NOT_TRACK": "1"}, []string{"self", "config"}},
		"FLAGSMITH_ON_FLAGSMITH_EVENTS_ENABLED=false": {map[string]string{featureflags.EnvEventsEnabled: "false"}, []string{"self", "config", "--nope"}},
		"background refresh":                          {nil, []string{"self", "flag", "refresh", "--background"}},
		"background send":                             {nil, []string{"self", "telemetry", "send", "--background"}},
		"shell completion":                            {nil, []string{"__complete", "self", ""}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Given
			enableRecording(t)
			prev := telemetry.Linger
			telemetry.Linger = 0
			t.Cleanup(func() { telemetry.Linger = prev })
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			// When
			_, _ = run("", tc.args...)

			// Then
			assert.Empty(t, recorded(t))
		})
	}
}

func TestRecordingSpawnsASender(t *testing.T) {
	// Given
	enableRecording(t)
	_, spawned := enableTelemetry(t, 202)
	recordEvents = true

	// When
	_, err := run("", "self", "config")

	// Then
	require.NoError(t, err)
	assert.Len(t, recorded(t), 1)
	assert.Equal(t, int32(1), spawned.Load(), "a sender is started for the event")
}

// runProcess runs args as a process would, with cobra writing to the real
// os.Stdout and os.Stderr, and returns what reached each.
func runProcess(t *testing.T, args ...string) (stdout, stderr string) {
	t.Helper()
	read := func(f **os.File) func() string {
		r, w, err := os.Pipe()
		require.NoError(t, err)
		prev := *f
		*f = w
		done := make(chan string)
		go func() {
			b, _ := io.ReadAll(r)
			done <- string(b)
		}()
		return func() string {
			*f = prev
			w.Close()
			return <-done
		}
	}
	readOut, readErr := read(&os.Stdout), read(&os.Stderr)
	resetFlags()
	rootCmd.SetOut(nil)
	rootCmd.SetErr(nil)
	rootCmd.SetIn(strings.NewReader(""))
	rootCmd.SetArgs(args)
	_, _, _ = execute()
	return readOut(), readErr()
}

func TestOutputStreamsAndSizes(t *testing.T) {
	// Given
	enableRecording(t)
	old := &cobra.Command{Use: "old", Deprecated: "use new instead", Run: func(cmd *cobra.Command, args []string) {
		fmt.Fprint(cmd.OutOrStdout(), "old output\n")
	}}
	old.Flags().Bool("legacy", false, "")
	require.NoError(t, old.Flags().MarkDeprecated("legacy", "drop it"))
	rootCmd.AddCommand(old)
	t.Cleanup(func() { rootCmd.RemoveCommand(old) })
	runProcess(t, "self", "config") // the notice, out of the way

	cases := []struct {
		name             string
		args             []string
		wantOut, wantErr string
		// cobra writes some messages with OutOrStderr, which falls back to
		// os.Stderr itself rather than the err writer, so they aren't counted.
		uncountedErr bool
	}{
		{"deprecated command", []string{"old"}, "old output", `Command "old" is deprecated`, true},
		{"deprecated flag", []string{"old", "--legacy"}, "old output", "Flag --legacy has been deprecated", true},
		{"unknown help topic", []string{"help", "nope"}, "", "Unknown help topic", true},
		{"--help", []string{"self", "config", "--help"}, "Usage:", "", false},
		{"help <topic>", []string{"help", "self"}, "Usage:", "", false},
		{"a command's output", []string{"self", "config", "--json"}, `"sdkApiUrl"`, "", false},
		{"an error", []string{"self", "config", "--nope"}, "", "unknown flag: --nope", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Given
			dir, err := telemetry.Dir()
			require.NoError(t, err)
			require.NoError(t, os.RemoveAll(dir))

			// When
			out, errOut := runProcess(t, tc.args...)

			// Then
			if tc.wantOut == "" {
				assert.Empty(t, out)
			} else {
				assert.Contains(t, out, tc.wantOut)
			}
			if tc.wantErr != "" {
				assert.Contains(t, errOut, tc.wantErr)
				assert.NotContains(t, out, tc.wantErr, "never on stdout")
			}
			events := recorded(t)
			require.Len(t, events, 1)
			e := events[0]
			assert.Equal(t, float64(len(out)), e["flagsmith.cli.output.size"])
			if !tc.uncountedErr {
				assert.Equal(t, float64(len(errOut)), e["flagsmith.cli.output.stderr.size"])
			}
		})
	}
}
