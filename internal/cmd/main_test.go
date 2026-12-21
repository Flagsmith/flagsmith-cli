package cmd

import (
	"os"
	"testing"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/featureflags"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/telemetry"
)

// TestMain keeps the CLI's own feature flags and telemetry off the network and
// off the developer's machine: disabled unless a test enables them, never
// spawning a background refresh or sender — which would re-run the test
// binary — and independent of whatever the developer's environment says about
// them. It builds like a release, with defaults that resolve nowhere.
func TestMain(m *testing.M) {
	featureflags.DefaultSDKAPIURL = "https://sdk.invalid/api/v1/"
	featureflags.DefaultEventsAPIURL = "https://events.invalid/"
	featureflags.DefaultEnvironmentKey = "release-key"
	featureflags.DefaultEventsEnvironmentKey = "release-key"
	for _, name := range []string{
		featureflags.EnvDoNotTrack,
		featureflags.EnvOverrides,
		featureflags.EnvSDKAPIURL,
		featureflags.EnvEnvironmentKey,
		featureflags.EnvEventsAPIURL,
	} {
		os.Unsetenv(name)
	}
	os.Setenv(featureflags.EnvEnabled, "false")
	os.Setenv(featureflags.EnvEventsEnabled, "false")
	featureflags.Spawn = func() error { return nil }
	telemetry.Spawn = func() error { return nil }
	recordEvents = false
	os.Exit(m.Run())
}
