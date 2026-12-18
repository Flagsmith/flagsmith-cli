package cmd

import (
	"os"
	"testing"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/featureflags"
)

// TestMain keeps the CLI's own feature flags off the network and off the
// developer's machine: disabled unless a test enables them, never spawning a
// background refresh — which would re-run the test binary — and independent of
// whatever the developer's environment says about them.
func TestMain(m *testing.M) {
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
	featureflags.Spawn = func() error { return nil }
	os.Exit(m.Run())
}
