package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/envscope"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/featureflags"
)

// enableSelfFlags turns the CLI's own flags on against a fake SDK API serving
// flags, isolated from the developer's machine. It returns the number of
// identity evaluations served and of background refreshes spawned.
func enableSelfFlags(t *testing.T, status int, flags string) (served, spawned *atomic.Int32) {
	t.Helper()
	isolateStorage(t)
	cache := filepath.Join(t.TempDir(), "cache")
	t.Setenv("XDG_CACHE_HOME", cache) // Linux
	t.Setenv("LocalAppData", cache)   // Windows; macOS uses $HOME, isolated above
	served, spawned = &atomic.Int32{}, &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"flags": ` + flags + `, "traits": []}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv(featureflags.EnvEnabled, "true")
	t.Setenv(featureflags.EnvEventsEnabled, "true")
	t.Setenv(featureflags.EnvSDKAPIURL, srv.URL+"/api/v1/")
	t.Setenv(featureflags.EnvEnvironmentKey, "test-key")
	t.Setenv(envscope.Name(featureflags.EnvEnvironmentKey, srv.URL), "test-key")
	// Telemetry shares these settings: never let it reach the real events API.
	t.Setenv(featureflags.EnvEventsAPIURL, srv.URL+"/events/")
	prev := featureflags.Spawn
	featureflags.Spawn = func() error { spawned.Add(1); return nil }
	t.Cleanup(func() { featureflags.Spawn = prev })
	return served, spawned
}

const loadingAnimationOn = `[{"feature": {"id": 1, "name": "loading_animation", "type": "STANDARD"}, "enabled": true, "feature_state_value": null, "reason": "TARGETING_MATCH; segment=beta"}]`

func TestSelfConfig(t *testing.T) {
	_, spawned := enableSelfFlags(t, 200, "[]")

	out, err := run("", "self", "config")
	require.NoError(t, err)
	assert.Contains(t, out, featureflags.Notice, "the first run creates the installation ID, and says so")
	assert.Regexp(t, `Installation ID\s+[0-9a-f-]{36}\s+.*installation-id`, out)
	assert.Regexp(t, `SDK API\s+.*\n\s*Events API\s+http://127\.0\.0\.1:\d+/events/\s+env\s*\n\s*Environment key\s+test…\s+env FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY_127_0_0_1_\d+\s*\n\s*Events environment key\s+test…\s+env FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY_127_0_0_1_\d+`, out,
		"the events API follows the SDK API, keys are masked, and their source names the variable")
	assert.NotContains(t, out, "test-key")
	assert.Regexp(t, `Feature flags\s+enabled\s+env\s*\n\s*Telemetry\s+enabled\s+env`, out)
	assert.Equal(t, int32(1), spawned.Load(), "no cache yet: refresh in the background")

	out, err = run("", "self", "config", "--json")
	require.NoError(t, err)
	assert.NotContains(t, out, "anonymous", "the notice is shown once")
	var got map[string]resolved
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Regexp(t, `^[0-9a-f-]{36}$`, got["installationId"].Value)
	assert.Equal(t, resolved{Value: true, Source: "env"}, got["flagsEnabled"])
	assert.Equal(t, resolved{Value: true, Source: "env"}, got["telemetryEnabled"])
	keySource := "env " + envscope.Name(featureflags.EnvEnvironmentKey, os.Getenv(featureflags.EnvSDKAPIURL))
	assert.Equal(t, resolved{Value: "test…", Source: keySource}, got["environmentKey"])
	assert.Equal(t, resolved{Value: "test…", Source: keySource}, got["eventsEnvironmentKey"])

	t.Setenv(featureflags.EnvEventsAPIURL, "")
	out, err = run("", "self", "config", "--json")
	require.NoError(t, err)
	got = nil
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, resolved{Value: "https://events.api.flagsmith.com/", Source: "default"}, got["eventsApiUrl"])
	assert.Regexp(t, `"sdkApiUrl": \{[^}]*\},\s*"eventsApiUrl"`, out, "eventsApiUrl follows sdkApiUrl")
}

func TestSelfConfigDoNotTrack(t *testing.T) {
	enableSelfFlags(t, 200, "[]")
	t.Setenv(featureflags.EnvEnabled, "")
	t.Setenv(featureflags.EnvEventsEnabled, "")
	t.Setenv(featureflags.EnvSDKAPIURL, "")
	t.Setenv("DO_NOT_TRACK", "1")

	out, err := run("", "self", "config", "--json")
	require.NoError(t, err)
	var got map[string]resolved
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, resolved{Value: nil, Source: "default"}, got["installationId"])
	assert.Equal(t, resolved{Value: false, Source: "env"}, got["flagsEnabled"])
	assert.Equal(t, resolved{Value: false, Source: "env"}, got["telemetryEnabled"])

	out, err = run("", "self", "config")
	require.NoError(t, err)
	assert.Regexp(t, `Installation ID\s+-\s+default`, out, "a missing value reads as in flagsmith config")
}

func TestSelfConfigKeys(t *testing.T) {
	// Given
	enableSelfFlags(t, 200, "[]")
	t.Setenv(featureflags.EnvEventsAPIURL, "")
	t.Setenv(featureflags.EnvEnvironmentKey, "")
	t.Setenv(envscope.Name(featureflags.EnvEnvironmentKey, os.Getenv(featureflags.EnvSDKAPIURL)), "ser.abcdefghijklmnop")

	// When
	out, err := run("", "self", "config")

	// Then
	require.NoError(t, err)
	assert.Regexp(t, `Environment key\s+ser\.abcd…\s+env`, out, "a server-side key is masked")
	assert.NotContains(t, out, "ser.abcdefghijklmnop")
	assert.Regexp(t, `Events environment key\s+`+featureflags.DefaultEnvironmentKey[:4]+`…\s+default`, out, "telemetry keeps the built-in key")
}

func TestSelfConfigBadSetting(t *testing.T) {
	// Given
	enableSelfFlags(t, 200, "[]")
	t.Setenv(featureflags.EnvSDKAPIURL, "edge.example.com")

	// When
	out, err := run("", "self", "config")

	// Then
	require.ErrorContains(t, err, `FLAGSMITH_ON_FLAGSMITH_SDK_API_URL="edge.example.com" is not an http(s) URL`)
	assert.NotContains(t, out, "Warning:", "self config reports it once, as its error")

	// When
	out, err = run("", "self", "flag", "list")

	// Then
	require.NoError(t, err)
	assert.Contains(t, out, `Warning: FLAGSMITH_ON_FLAGSMITH_SDK_API_URL="edge.example.com" is not an http(s) URL; the CLI's own feature flags are disabled`)
}

func TestBadTelemetrySettingKeepsFlags(t *testing.T) {
	// Given
	enableSelfFlags(t, 200, "[]")
	t.Setenv(featureflags.EnvEventsAPIURL, "events.example.com")

	// When
	out, err := run("", "self", "flag", "refresh")

	// Then
	require.NoError(t, err, "flags are still fetched")
	assert.Contains(t, out, `Warning: FLAGSMITH_ON_FLAGSMITH_EVENTS_API_URL="events.example.com" is not an http(s) URL; telemetry is disabled`)
	assert.NotContains(t, out, "feature flags are disabled")
}

func TestSelfFlagListNeverFetched(t *testing.T) {
	enableSelfFlags(t, 200, "[]")
	t.Setenv(featureflags.EnvEnabled, "false")
	out, err := run("", "self", "flag", "list")
	require.NoError(t, err)
	assert.Regexp(t, `loading_animation\s+off\s+-\s+LOCAL_DEFAULT`, out)
	assert.Contains(t, out, "1 flag, never fetched")
}

func TestSelfFlagOverrides(t *testing.T) {
	enableSelfFlags(t, 200, "[]")
	t.Setenv(featureflags.EnvEnabled, "false")
	t.Setenv(featureflags.EnvOverrides, "loading_animation,unknown_flag")

	out, err := run("", "self", "flag", "list")
	require.NoError(t, err)
	assert.Contains(t, out, `Warning: ignoring override for unknown feature flag "unknown_flag"`)
	assert.Regexp(t, `loading_animation\s+on\s+-\s+USER_OVERRIDE`, out)

	// --self-flag comes after the environment, so it wins.
	out, err = run("", "--self-flag", "-loading_animation", "self", "flag", "list", "--json")
	require.NoError(t, err)
	var got featureflags.EvaluationResult
	require.NoError(t, json.Unmarshal([]byte(jsonTail(out)), &got))
	assert.Equal(t, featureflags.FlagResult{Name: "loading_animation", Reason: "USER_OVERRIDE"}, got.Flags["loading_animation"])
	assert.Equal(t, []featureflags.SegmentResult{}, got.Segments)
}

// jsonTail is out from its first line opening a JSON object: warnings share the
// test's single output buffer.
func jsonTail(out string) string {
	for i := 0; i < len(out); i++ {
		if out[i] == '{' && (i == 0 || out[i-1] == '\n') {
			return out[i:]
		}
	}
	return out
}

func TestSelfFlagRefresh(t *testing.T) {
	served, spawned := enableSelfFlags(t, 200, loadingAnimationOn)

	out, err := run("", "self", "flag", "refresh")
	require.NoError(t, err)
	assert.Contains(t, out, "✓ Refreshed feature flags")
	assert.Regexp(t, `loading_animation\s+on\s+-\s+TARGETING_MATCH; segment=beta`, out)
	assert.Contains(t, out, "1 flag, fetched just now")
	assert.Equal(t, int32(1), served.Load())
	assert.Equal(t, int32(0), spawned.Load(), "the refresh never spawns another")

	// The next invocation reads the cache, which is fresh.
	out, err = run("", "self", "flag", "list")
	require.NoError(t, err)
	assert.Regexp(t, `loading_animation\s+on`, out)
	assert.Equal(t, int32(1), served.Load())
	assert.Equal(t, int32(0), spawned.Load())
}

func TestSelfFlagRefreshFails(t *testing.T) {
	enableSelfFlags(t, 401, `{"detail": "nope"}`)
	_, err := run("", "self", "flag", "refresh")
	require.ErrorContains(t, err, "refreshing the CLI's own feature flags")
}

func TestSelfFlagRefreshDisabled(t *testing.T) {
	enableSelfFlags(t, 200, "[]")
	t.Setenv(featureflags.EnvEnabled, "false")
	out, err := run("", "self", "flag", "refresh")
	require.ErrorIs(t, err, featureflags.ErrDisabled)
	assert.Contains(t, out, "flagsmith self config")
}

func TestSelfFlagRefreshBackground(t *testing.T) {
	served, _ := enableSelfFlags(t, 500, "[]")
	out, err := run("", "self", "flag", "refresh", "--background")
	require.NoError(t, err, "a background refresh never fails")
	assert.Empty(t, out, "a background refresh is silent, notice included")
	assert.Equal(t, int32(1), served.Load())
}

func TestOrganisationIsNotedOnSaaSOnly(t *testing.T) {
	enableSelfFlags(t, 200, "[]")
	// Flags from Flagsmith's SaaS, the only place the organisation is sent.
	// Nothing is fetched: config never refreshes in the foreground, and the
	// background refresh is stubbed.
	t.Setenv(featureflags.EnvSDKAPIURL, "")
	cacheDir, err := os.UserCacheDir()
	require.NoError(t, err)
	path := filepath.Join(cacheDir, "flagsmith", "flagsmith-on-flagsmith-organisation")

	_, err = run("", "--api-url", "https://flagsmith.acme.com", "--organisation", "7", "config")
	require.NoError(t, err)
	assert.NoFileExists(t, path, "a self-hosted organisation means nothing to the CLI's own flags")

	_, err = run("", "--organisation", "13", "config")
	require.NoError(t, err)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "13\n", string(raw))
}

func TestOrganisationCommandsNoteTheirTarget(t *testing.T) {
	f := flagUpdateEnv(t)
	enableSelfFlags(t, 200, "[]")
	t.Setenv(featureflags.EnvSDKAPIURL, "") // flags from Flagsmith's SaaS; nothing is fetched
	prev := saasAPIURL
	saasAPIURL = f.srv.URL // the fake instance stands in for Flagsmith's SaaS
	t.Cleanup(func() { saasAPIURL = prev })
	cacheDir, err := os.UserCacheDir()
	require.NoError(t, err)
	path := filepath.Join(cacheDir, "flagsmith", "flagsmith-on-flagsmith-organisation")

	// The context names organisation 7; the command, organisation 3.
	_, err = run("", "--organisation", "7", "organisation", "get", "3")
	require.NoError(t, err)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "3\n", string(raw), "the organisation the command worked with, not the context's")

	_, err = run("", "--organisation", "7", "config")
	require.NoError(t, err)
	raw, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "7\n", string(raw), "other commands work with the context's")
}

func TestFetchedAgo(t *testing.T) {
	now := time.Now()
	assert.Equal(t, "never fetched", fetchedAgo(time.Time{}, now))
	assert.Equal(t, "fetched just now", fetchedAgo(now.Add(-10*time.Second), now))
	assert.Equal(t, "fetched 12m ago", fetchedAgo(now.Add(-12*time.Minute), now))
	assert.Equal(t, "fetched 3h ago", fetchedAgo(now.Add(-3*time.Hour), now))
	assert.Equal(t, "fetched 4d ago", fetchedAgo(now.Add(-96*time.Hour), now))
}
