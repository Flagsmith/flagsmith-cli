package featureflags

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/envscope"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/atomicfile"
)

var (
	testValue = NewValue("test_page_size", 100, "a remote config flag, for tests")
	testBool  = NewBool("test_bool", true, "a boolean flag on by default, for tests")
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
	t.Cleanup(func() { Spawn = prev; active.Store(nil) })
	return &spawns
}

// setenv sets env as the whole Flagsmith on Flagsmith environment.
func setenv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(strings.ToUpper(k), "FLAGSMITH_ON_FLAGSMITH_") || k == EnvDoNotTrack {
			t.Setenv(k, "")
		}
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
}

func settings(t *testing.T, env map[string]string) Settings {
	t.Helper()
	setenv(t, env)
	s, err := LoadSettings()
	require.NoError(t, err)
	return s
}

// sdkAPI fakes the SDK API's identities endpoint, recording each request body.
func sdkAPI(t *testing.T, flags string) (*httptest.Server, *[]map[string]any) {
	t.Helper()
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v1/identities/", r.URL.Path)
		require.Equal(t, "test-key", r.Header.Get("X-Environment-Key"))
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"flags": ` + flags + `, "traits": []}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &bodies
}

func flagJSON(name string, enabled bool, value string) string {
	return `{"feature": {"id": 1, "name": "` + name + `", "type": "STANDARD"}, "enabled": ` +
		map[bool]string{true: "true", false: "false"}[enabled] + `, "feature_state_value": ` + value + `, "reason": "TARGETING_MATCH; segment=beta"}`
}

func TestLoadSettings(t *testing.T) {
	const acmeKey = "FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY_flagsmith_acme_com"
	defaults := func() Settings {
		return Settings{
			Enabled: true, EnabledSource: "default",
			SDKAPIURL: DefaultSDKAPIURL, SDKAPIURLSource: "default",
			EnvironmentKey: DefaultEnvironmentKey, EnvironmentKeySource: "default",
			EventsEnabled: true, EventsEnabledSource: "default",
			EventsAPIURL: DefaultEventsAPIURL, EventsAPIURLSource: "default",
			EventsEnvironmentKey: DefaultEventsEnvironmentKey, EventsEnvironmentKeySource: "default",
		}
	}
	cases := []struct {
		name    string
		env     map[string]string
		want    func(*Settings)
		wantErr string
	}{
		{name: "defaults", want: func(*Settings) {}},
		{
			name: "a key for Flagsmith's own APIs",
			env:  map[string]string{EnvEnvironmentKey: "mine"},
			want: func(s *Settings) {
				s.EnvironmentKey, s.EnvironmentKeySource = "mine", "env FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY"
				s.EventsEnvironmentKey, s.EventsEnvironmentKeySource = "mine", "env FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY"
			},
		},
		{
			name: "flags from an instance of one's own, telemetry to Flagsmith's",
			env:  map[string]string{EnvSDKAPIURL: "https://flagsmith.acme.com/api/v1", acmeKey: "acme"},
			want: func(s *Settings) {
				s.SDKAPIURL, s.SDKAPIURLSource = "https://flagsmith.acme.com/api/v1/", "env"
				s.EnvironmentKey, s.EnvironmentKeySource = "acme", "env "+acmeKey
			},
		},
		{
			name: "an unscoped key isn't sent to an instance of one's own",
			env:  map[string]string{EnvSDKAPIURL: "https://flagsmith.acme.com/api/v1", EnvEnvironmentKey: "acme"},
			want: func(s *Settings) {
				s.Enabled = false
				s.SDKAPIURL, s.SDKAPIURLSource = "https://flagsmith.acme.com/api/v1/", "env"
				s.EnvironmentKey, s.EnvironmentKeySource = "", "env "+acmeKey
				s.EventsEnvironmentKey, s.EventsEnvironmentKeySource = "acme", "env FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY"
			},
			wantErr: "set FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY_flagsmith_acme_com for flagsmith.acme.com: FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY is only sent to Flagsmith's own APIs; the CLI's own feature flags are disabled",
		},
		{
			name: "everything at an instance of one's own",
			env: map[string]string{
				EnvSDKAPIURL: "https://flagsmith.acme.com/api/v1", EnvEventsAPIURL: "https://events.acme.com",
				acmeKey: "acme", "FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY_events_acme_com": "acme-events",
			},
			want: func(s *Settings) {
				s.SDKAPIURL, s.SDKAPIURLSource = "https://flagsmith.acme.com/api/v1/", "env"
				s.EnvironmentKey, s.EnvironmentKeySource = "acme", "env "+acmeKey
				s.EventsAPIURL, s.EventsAPIURLSource = "https://events.acme.com/", "env"
				s.EventsEnvironmentKey, s.EventsEnvironmentKeySource = "acme-events", "env FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY_events_acme_com"
			},
		},
		{
			name: "an events API of one's own without its key turns off telemetry only",
			env:  map[string]string{EnvEventsAPIURL: "http://localhost:8080"},
			want: func(s *Settings) {
				s.EventsEnabled = false
				s.EventsAPIURL, s.EventsAPIURLSource = "http://localhost:8080/", "env"
				s.EventsEnvironmentKey, s.EventsEnvironmentKeySource = "", "env FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY_localhost_8080"
			},
			wantErr: "set FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY_localhost_8080 for localhost:8080",
		},
		{
			name: "a blank key is unset",
			env:  map[string]string{EnvEnvironmentKey: "  "},
			want: func(*Settings) {},
		},
		{
			name: "flags off",
			env:  map[string]string{EnvEnabled: "false"},
			want: func(s *Settings) { s.Enabled, s.EnabledSource = false, "env" },
		},
		{
			name: "telemetry off",
			env:  map[string]string{EnvEventsEnabled: "false"},
			want: func(s *Settings) { s.EventsEnabled, s.EventsEnabledSource = false, "env" },
		},
		{
			name: "DO_NOT_TRACK turns off both",
			env:  map[string]string{EnvDoNotTrack: "1", EnvEnabled: "true", EnvEventsEnabled: "true"},
			want: func(s *Settings) {
				s.Enabled, s.EnabledSource = false, "env"
				s.EventsEnabled, s.EventsEnabledSource = false, "env"
			},
		},
		{
			name: "DO_NOT_TRACK=0",
			env:  map[string]string{EnvDoNotTrack: "0"},
			want: func(*Settings) {},
		},
		{
			name: "DO_NOT_TRACK with an instance of one's own, and no key for it",
			env:  map[string]string{EnvDoNotTrack: "1", EnvSDKAPIURL: "https://flagsmith.acme.com/api/v1/"},
			want: func(s *Settings) {
				s.Enabled, s.EnabledSource = false, "env"
				s.EventsEnabled, s.EventsEnabledSource = false, "env"
				s.SDKAPIURL, s.SDKAPIURLSource = "https://flagsmith.acme.com/api/v1/", "env"
				s.EnvironmentKey, s.EnvironmentKeySource = "", "env "+acmeKey
			},
		},
		{
			name: "not a boolean turns off its half",
			env:  map[string]string{EnvEnabled: "maybe"},
			want: func(s *Settings) {
				s.Enabled = false
				s.EnvironmentKey, s.EnvironmentKeySource = "", "default"
			},
			wantErr: `FLAGSMITH_ON_FLAGSMITH_ENABLED="maybe" is not a boolean; the CLI's own feature flags are disabled`,
		},
		{
			name: "not a URL",
			env:  map[string]string{EnvSDKAPIURL: "edge.api.flagsmith.com"},
			want: func(s *Settings) {
				s.Enabled = false
				s.SDKAPIURL, s.SDKAPIURLSource = "edge.api.flagsmith.com/", "env"
				s.EnvironmentKey, s.EnvironmentKeySource = "", "default"
			},
			wantErr: `FLAGSMITH_ON_FLAGSMITH_SDK_API_URL="edge.api.flagsmith.com" is not an http(s) URL; the CLI's own feature flags are disabled`,
		},
		{
			name: "/ is not a URL",
			env:  map[string]string{EnvEventsAPIURL: "/"},
			want: func(s *Settings) {
				s.EventsEnabled = false
				s.EventsAPIURL, s.EventsAPIURLSource = "/", "env"
				s.EventsEnvironmentKey, s.EventsEnvironmentKeySource = "", "default"
			},
			wantErr: `FLAGSMITH_ON_FLAGSMITH_EVENTS_API_URL="/" is not an http(s) URL; telemetry is disabled`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Given
			want := defaults()
			tc.want(&want)

			// When
			setenv(t, tc.env)
			got, err := LoadSettings()

			// Then
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, want, got)
		})
	}
}

func TestBuildDefaults(t *testing.T) {
	build := func(t *testing.T, sdkURL, key, eventsURL, eventsKey string) {
		prev := [4]string{DefaultSDKAPIURL, DefaultEnvironmentKey, DefaultEventsAPIURL, DefaultEventsEnvironmentKey}
		t.Cleanup(func() {
			DefaultSDKAPIURL, DefaultEnvironmentKey, DefaultEventsAPIURL, DefaultEventsEnvironmentKey = prev[0], prev[1], prev[2], prev[3]
		})
		DefaultSDKAPIURL, DefaultEnvironmentKey, DefaultEventsAPIURL, DefaultEventsEnvironmentKey = sdkURL, key, eventsURL, eventsKey
	}

	t.Run("flags of one's own keep telemetry on its own key", func(t *testing.T) {
		// Given
		build(t, "https://flagsmith.acme.com/api/v1", "acme", DefaultEventsAPIURL, DefaultEventsEnvironmentKey)

		// When
		got := settings(t, nil)

		// Then
		assert.Equal(t, "https://flagsmith.acme.com/api/v1/", got.SDKAPIURL)
		assert.Equal(t, "acme", got.EnvironmentKey)
		assert.Equal(t, "release-key", got.EventsEnvironmentKey, "a build's flags key isn't sent to its events API")
		assert.Equal(t, "env-key", settings(t, map[string]string{EnvEnvironmentKey: "env-key"}).EnvironmentKey,
			"the environment still overrides a build's default")
	})

	t.Run("a build without defaults has neither, quietly", func(t *testing.T) {
		// Given
		build(t, "", "", "", "")

		// When
		setenv(t, nil)
		got, err := LoadSettings()

		// Then
		require.NoError(t, err)
		assert.False(t, got.Enabled)
		assert.False(t, got.EventsEnabled)
		assert.Equal(t, SourceDefault, got.EnabledSource)
		assert.Equal(t, SourceDefault, got.EventsEnabledSource)
	})

	t.Run("a build without defaults takes them from the environment", func(t *testing.T) {
		// Given
		build(t, "", "", "", "")

		// When
		got := settings(t, map[string]string{
			EnvSDKAPIURL: "https://flagsmith.acme.com/api/v1",
			"FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY_flagsmith_acme_com": "acme",
			EnvEnvironmentKey: "unscoped",
		})

		// Then
		assert.True(t, got.Enabled)
		assert.Equal(t, "acme", got.EnvironmentKey, "only the scoped key: there are no default APIs")
		assert.False(t, got.EventsEnabled)
	})
}

func TestParseOverrides(t *testing.T) {
	got, warnings := ParseOverrides("test_bool, -test_page_size,nope", "test_page_size=50,-,=1", "")
	assert.Equal(t, map[string]Override{
		"test_bool":      {Name: "test_bool", Enabled: true},
		"test_page_size": {Name: "test_page_size", Enabled: true, Value: float64(50), HasValue: true},
	}, got)
	assert.Equal(t, []string{
		`ignoring override for unknown feature flag "nope" (see ` + "`flagsmith self flag list`)",
		`ignoring malformed feature flag override "-" (want name, -name or name=value)`,
		`ignoring malformed feature flag override "=1" (want name, -name or name=value)`,
	}, warnings)
}

func TestNullOverride(t *testing.T) {
	isolate(t)
	overrides, warnings := ParseOverrides("test_page_size=null")
	require.Empty(t, warnings)
	Start(Options{Settings: settings(t, map[string]string{EnvEnabled: "false"}), Overrides: overrides})
	byName := map[string]Flag{}
	for _, f := range List() {
		byName[f.Name] = f
	}
	assert.Nil(t, byName["test_page_size"].Value, "an explicit null is a value")
	assert.Equal(t, 100, testValue.Get(), "which doesn't fit an int, so Get falls back to the default")
}

func TestParseValue(t *testing.T) {
	assert.Equal(t, float64(50), parseValue("50"))
	assert.Equal(t, true, parseValue("true"))
	assert.Equal(t, "50", parseValue(`"50"`))
	assert.Equal(t, "hello", parseValue("hello"))
	assert.Equal(t, `{"a":1}`, parseValue(`{"a":1}`))
}

func TestDefaultsBeforeStart(t *testing.T) {
	isolate(t)
	assert.True(t, testBool.Enabled())
	assert.Equal(t, 100, testValue.Get())
	assert.False(t, LoadingAnimation.Enabled())
}

func TestFailedSpawnDoesNotBackOff(t *testing.T) {
	isolate(t)
	var spawns atomic.Int32
	Spawn = func() error { spawns.Add(1); return errors.New("no executable") }
	s := settings(t, nil)
	Start(Options{Settings: s})
	Start(Options{Settings: s})
	assert.Equal(t, int32(2), spawns.Load(), "a spawn that failed is retried next time")
}

func TestSuccessfulRefreshLiftsTheBackoff(t *testing.T) {
	spawns := isolate(t)
	srv, _ := sdkAPI(t, "[]")
	s := settings(t, map[string]string{EnvSDKAPIURL: srv.URL + "/api/v1/", envscope.Name(EnvEnvironmentKey, srv.URL): "test-key"})
	Start(Options{Settings: s})
	require.Equal(t, int32(1), spawns.Load())
	require.NoError(t, Refresh(context.Background(), &http.Client{}))

	// The context changes straight after: another key, say.
	s.EnvironmentKey = "other-key"
	Start(Options{Settings: s})
	assert.Equal(t, int32(2), spawns.Load(), "no backoff after a success")
}

func TestBackoffIsPerContext(t *testing.T) {
	spawns := isolate(t)
	s := settings(t, nil)
	Start(Options{Settings: s})
	Start(Options{Settings: s})
	require.Equal(t, int32(1), spawns.Load(), "the same context backs off")

	// The refresh failed, say, and then the context changes.
	s.EnvironmentKey = "other-key"
	Start(Options{Settings: s})
	assert.Equal(t, int32(2), spawns.Load(), "another context doesn't wait out the backoff")
	Start(Options{Settings: s})
	assert.Equal(t, int32(2), spawns.Load(), "and backs off in turn")
}

func TestStartDisabled(t *testing.T) {
	// Given
	spawns := isolate(t)

	// When
	Start(Options{Settings: settings(t, map[string]string{EnvDoNotTrack: "1"})})

	// Then
	assert.Equal(t, "", InstallationID())
	assert.Equal(t, int32(0), spawns.Load())
	path, err := InstallationIDPath()
	require.NoError(t, err)
	assert.NoFileExists(t, path, "a disabled CLI must not mint an installation ID")
}

func TestStartWithTelemetryOnly(t *testing.T) {
	// Given
	spawns := isolate(t)

	// When
	Start(Options{Settings: settings(t, map[string]string{EnvEnabled: "false"})})

	// Then
	assert.NotEmpty(t, InstallationID(), "telemetry needs the installation ID")
	assert.Zero(t, spawns.Load(), "no flags to refresh")
}

func TestStartFirstRun(t *testing.T) {
	spawns := isolate(t)
	var notice strings.Builder
	s := settings(t, nil)

	Start(Options{Settings: s, Notice: &notice})
	id := InstallationID()
	assert.Regexp(t, uuidPattern, id)
	assert.Equal(t, Notice, notice.String())
	assert.Equal(t, int32(1), spawns.Load(), "no cache: refresh in the background")

	notice.Reset()
	Start(Options{Settings: s, Notice: &notice})
	assert.Equal(t, id, InstallationID(), "the installation ID is kept")
	assert.Empty(t, notice.String(), "the notice is shown once")
	assert.Equal(t, int32(1), spawns.Load(), "within the backoff: no second refresh")
}

func TestRefreshAndResolve(t *testing.T) {
	spawns := isolate(t)
	srv, bodies := sdkAPI(t, "["+flagJSON("test_page_size", true, "50")+","+
		flagJSON("test_bool", false, "null")+","+flagJSON("someone_elses", true, `"x"`)+"]")
	s := settings(t, map[string]string{EnvSDKAPIURL: srv.URL + "/api/v1/", envscope.Name(EnvEnvironmentKey, srv.URL): "test-key"})

	Start(Options{Settings: s, NoRefresh: true})
	require.NoError(t, Refresh(context.Background(), &http.Client{}))

	require.Len(t, *bodies, 1)
	body := (*bodies)[0]
	assert.Equal(t, "cli."+InstallationID(), body["identifier"])
	assert.Nil(t, body["transient"], "traits are persisted")
	assert.ElementsMatch(t, []any{
		map[string]any{"trait_key": "cli.version", "trait_value": traits(s)["cli.version"]},
		map[string]any{"trait_key": "cli.os.type", "trait_value": traits(s)["cli.os.type"]},
		map[string]any{"trait_key": "cli.host.arch", "trait_value": traits(s)["cli.host.arch"]},
	}, body["traits"])

	assert.Equal(t, 50, testValue.Get())
	assert.False(t, testBool.Enabled())

	doc := readDocument()
	require.NotNil(t, doc)
	assert.NotContains(t, doc.Result.Flags, "someone_elses", "only the CLI's own flags are cached")
	assert.Equal(t, "TARGETING_MATCH; segment=beta", doc.Result.Flags["test_page_size"].Reason)
	assert.Equal(t, []SegmentResult{}, doc.Result.Segments)

	// The next invocation reads the cache, and doesn't refresh a fresh one.
	Start(Options{Settings: s, Overrides: map[string]Override{"test_bool": {Name: "test_bool", Enabled: true}}})
	assert.Equal(t, int32(0), spawns.Load())
	assert.Equal(t, 50, testValue.Get())
	assert.True(t, testBool.Enabled(), "an override wins over the cache")

	byName := map[string]Flag{}
	for _, f := range List() {
		byName[f.Name] = f
	}
	assert.Equal(t, ReasonUserOverride, byName["test_bool"].Reason)
	assert.Equal(t, "TARGETING_MATCH; segment=beta", byName["test_page_size"].Reason)
	assert.Equal(t, ReasonLocalDefault, byName["loading_animation"].Reason)
	assert.False(t, FetchedAt().IsZero())
}

func TestCacheOfAnotherEnvironmentIsIgnored(t *testing.T) {
	spawns := isolate(t)
	srv, _ := sdkAPI(t, "["+flagJSON("test_page_size", true, "50")+"]")
	s := settings(t, map[string]string{EnvSDKAPIURL: srv.URL + "/api/v1/", envscope.Name(EnvEnvironmentKey, srv.URL): "test-key"})
	Start(Options{Settings: s, NoRefresh: true})
	require.NoError(t, Refresh(context.Background(), &http.Client{}))

	other := s
	other.EnvironmentKey = "other-key"
	Start(Options{Settings: other})
	assert.Equal(t, 100, testValue.Get(), "another environment's evaluation doesn't apply")
	assert.True(t, FetchedAt().IsZero())
	assert.Equal(t, int32(1), spawns.Load())
}

func TestStaleCacheIsUsedAndRefreshed(t *testing.T) {
	spawns := isolate(t)
	srv, _ := sdkAPI(t, "["+flagJSON("test_page_size", true, "50")+"]")
	s := settings(t, map[string]string{EnvSDKAPIURL: srv.URL + "/api/v1/", envscope.Name(EnvEnvironmentKey, srv.URL): "test-key"})
	Start(Options{Settings: s, NoRefresh: true})
	require.NoError(t, Refresh(context.Background(), &http.Client{}))

	// An upgrade changes the cli.version trait.
	doc := readDocument()
	doc.Context.Identity.Traits["cli.version"] = "v0.0.1"
	require.NoError(t, writeDocument(doc))

	Start(Options{Settings: s})
	assert.Equal(t, 50, testValue.Get(), "a stale evaluation still applies until the refresh lands")
	assert.Equal(t, int32(1), spawns.Load())
}

func TestFresh(t *testing.T) {
	s := Settings{Enabled: true, SDKAPIURL: "https://sdk/", EnvironmentKey: "k"}
	ctx := evaluationContext(s, "id")
	now := time.Now()
	doc := &Document{Context: ctx, Cache: CacheInfo{FetchedAt: now.Add(-time.Minute), SDKAPIURL: "https://sdk/"}}
	assert.True(t, doc.fresh(ctx, "https://sdk/", now))
	assert.False(t, doc.fresh(ctx, "https://other/", now))
	assert.False(t, doc.fresh(ctx, "https://sdk/", now.Add(TTL)))
	assert.False(t, doc.fresh(ctx, "https://sdk/", now.Add(-time.Hour)), "fetched in the future: the clock moved")
	var missing *Document
	assert.False(t, missing.fresh(ctx, "https://sdk/", now))
}

func TestRefreshInBackgroundHonoursLock(t *testing.T) {
	isolate(t)
	srv, bodies := sdkAPI(t, "[]")
	s := settings(t, map[string]string{EnvSDKAPIURL: srv.URL + "/api/v1/", envscope.Name(EnvEnvironmentKey, srv.URL): "test-key"})
	Start(Options{Settings: s, NoRefresh: true})

	unlock, err := lock()
	require.NoError(t, err)
	assert.ErrorIs(t, RefreshInBackground(context.Background(), &http.Client{}), errLocked)
	assert.Empty(t, *bodies)
	unlock()

	require.NoError(t, RefreshInBackground(context.Background(), &http.Client{}))
	assert.Len(t, *bodies, 1)
	require.NoError(t, RefreshInBackground(context.Background(), &http.Client{}))
	assert.Len(t, *bodies, 1, "fresh by now: nothing to do")
}

func TestRefreshWaitsForABackgroundRefresh(t *testing.T) {
	isolate(t)
	var served atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"flags": [], "traits": []}`))
	}))
	t.Cleanup(srv.Close)
	s := settings(t, map[string]string{EnvSDKAPIURL: srv.URL + "/api/v1/", envscope.Name(EnvEnvironmentKey, srv.URL): "test-key"})
	Start(Options{Settings: s, NoRefresh: true})

	unlock, err := lock() // a background refresh in flight
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- Refresh(context.Background(), &http.Client{}) }()
	select {
	case <-done:
		t.Fatal("Refresh didn't wait for the lock")
	case <-time.After(300 * time.Millisecond):
	}
	assert.Zero(t, served.Load())
	unlock()
	require.NoError(t, <-done)
	assert.Equal(t, int32(1), served.Load())

	unlock, err = lock()
	require.NoError(t, err)
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	assert.ErrorIs(t, Refresh(ctx, &http.Client{}), context.DeadlineExceeded, "gives up with ctx")
}

func TestRefreshDisabled(t *testing.T) {
	isolate(t)
	Start(Options{Settings: settings(t, map[string]string{EnvEnabled: "0"})})
	assert.ErrorIs(t, Refresh(context.Background(), &http.Client{}), ErrDisabled)
	assert.NoError(t, RefreshInBackground(context.Background(), &http.Client{}))
}

func TestInstallationIDReplacesGarbage(t *testing.T) {
	isolate(t)
	path, err := InstallationIDPath()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("not a uuid"), 0o600))
	id, created, err := ensureInstallationID()
	require.NoError(t, err)
	assert.True(t, created)
	assert.Regexp(t, uuidPattern, id)
}

func TestConcurrentFirstRuns(t *testing.T) {
	isolate(t)
	const n = 16
	ids := make(chan string, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, _, err := ensureInstallationID()
			assert.NoError(t, err)
			ids <- id
		}()
	}
	wg.Wait()
	close(ids)
	written := map[string]bool{}
	for id := range ids {
		assert.Regexp(t, uuidPattern, id)
		written[id] = true
	}
	final := ReadInstallationID()
	assert.True(t, written[final], "one racer's ID is kept, whole")
	id, created, err := ensureInstallationID()
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, final, id, "and every later run reads it")
}

func TestOrganisationTrait(t *testing.T) {
	isolate(t)
	srv, bodies := sdkAPI(t, "[]")
	s := settings(t, map[string]string{EnvSDKAPIURL: srv.URL + "/api/v1/", envscope.Name(EnvEnvironmentKey, srv.URL): "test-key"})
	prev := DefaultSDKAPIURL
	DefaultSDKAPIURL = s.SDKAPIURL // the fake stands in for Flagsmith's SaaS
	t.Cleanup(func() { DefaultSDKAPIURL = prev })

	NoteOrganisation(13)
	assert.Zero(t, readOrganisation(), "nothing is noted before Start: flags may be disabled")

	Start(Options{Settings: s, NoRefresh: true})
	assert.NotContains(t, traits(s), "organisation.id", "no organisation worked with yet")
	assert.Zero(t, NotedOrganisation())
	NoteOrganisation(13)
	assert.Equal(t, 13, traits(s)["organisation.id"])
	assert.Equal(t, 13, NotedOrganisation(), "this invocation's organisation")

	Start(Options{Settings: s, NoRefresh: true})
	assert.Zero(t, NotedOrganisation(), "the next invocation hasn't noted one yet")
	NoteOrganisation(13)
	assert.Equal(t, 13, NotedOrganisation(), "even when it is the one noted before")

	other := s
	other.SDKAPIURL = "https://flagsmith.acme.com/api/v1/"
	assert.NotContains(t, traits(other), "organisation.id", "a SaaS organisation means nothing to another instance")

	require.NoError(t, Refresh(context.Background(), &http.Client{}))
	assert.Contains(t, (*bodies)[0]["traits"], map[string]any{"trait_key": "organisation.id", "trait_value": float64(13)})
	assert.True(t, readDocument().fresh(evaluationContext(s, InstallationID()), s.SDKAPIURL, time.Now()),
		"an int trait read back from the cache still compares equal")

	NoteOrganisation(42)
	assert.False(t, readDocument().fresh(evaluationContext(s, InstallationID()), s.SDKAPIURL, time.Now()),
		"another organisation makes the cache stale")
}

func TestNoteOrganisationWithACustomSDKAPI(t *testing.T) {
	isolate(t)
	Start(Options{Settings: settings(t, map[string]string{
		EnvSDKAPIURL: "https://flagsmith.acme.com/api/v1/", "FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY_flagsmith_acme_com": "acme",
	}), NoRefresh: true})
	NoteOrganisation(13)
	assert.Zero(t, readOrganisation(), "an organisation is never sent to another instance, so it isn't noted either")
}

func TestNoteOrganisationDisabled(t *testing.T) {
	isolate(t)
	Start(Options{Settings: settings(t, map[string]string{EnvDoNotTrack: "1"})})
	NoteOrganisation(13)
	assert.Zero(t, readOrganisation())
}

func TestRefreshUsesThePersistedID(t *testing.T) {
	isolate(t)
	srv, bodies := sdkAPI(t, "[]")
	s := settings(t, map[string]string{EnvSDKAPIURL: srv.URL + "/api/v1/", envscope.Name(EnvEnvironmentKey, srv.URL): "test-key"})
	Start(Options{Settings: s, NoRefresh: true})

	// Another first run won the race after this one started.
	path, err := InstallationIDPath()
	require.NoError(t, err)
	winner := newUUID()
	require.NoError(t, atomicfile.Write(path, []byte(winner+"\n")))

	require.NoError(t, Refresh(context.Background(), &http.Client{}))
	assert.Equal(t, "cli."+winner, (*bodies)[0]["identifier"])
	assert.Equal(t, winner, InstallationID())
}

func TestRefreshWhileAnotherFirstRunReplacesTheID(t *testing.T) {
	isolate(t)
	path, err := InstallationIDPath()
	require.NoError(t, err)
	var identifiers []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		identifiers = append(identifiers, body["identifier"].(string))
		if len(identifiers) == 1 {
			// Another first run replaces the ID while this evaluation is in flight.
			require.NoError(t, atomicfile.Write(path, []byte(newUUID()+"\n")))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"flags": [], "traits": []}`))
	}))
	t.Cleanup(srv.Close)
	s := settings(t, map[string]string{EnvSDKAPIURL: srv.URL + "/api/v1/", envscope.Name(EnvEnvironmentKey, srv.URL): "test-key"})
	Start(Options{Settings: s, NoRefresh: true})

	require.NoError(t, Refresh(context.Background(), &http.Client{}))
	require.Len(t, identifiers, 2, "the evaluation for the replaced ID is discarded, and redone")
	persisted := ReadInstallationID()
	assert.Equal(t, "cli."+persisted, identifiers[1])
	assert.Equal(t, "cli."+persisted, readDocument().Context.Identity.Identifier, "the cache is for the persisted ID")
}

func TestNewUUID(t *testing.T) {
	id := newUUID()
	assert.Regexp(t, uuidPattern, id)
	assert.Equal(t, byte('4'), id[14], "version 4")
	assert.Contains(t, "89ab", string(id[19]), "RFC 4122 variant")
}

func TestOpenTelemetryNames(t *testing.T) {
	assert.Equal(t, "x86", HostArch("386"))
	assert.Equal(t, "arm32", HostArch("arm"))
	assert.Equal(t, "amd64", HostArch("amd64"))
	assert.Equal(t, "dragonflybsd", OSType("dragonfly"))
	assert.Equal(t, "darwin", OSType("darwin"))
}

func TestCoerce(t *testing.T) {
	i, ok := coerce[int](float64(3))
	assert.True(t, ok)
	assert.Equal(t, 3, i)
	_, ok = coerce[int](3.5)
	assert.False(t, ok)
	_, ok = coerce[int]("3")
	assert.False(t, ok)
	s, ok := coerce[string]("x")
	assert.True(t, ok)
	assert.Equal(t, "x", s)
}
