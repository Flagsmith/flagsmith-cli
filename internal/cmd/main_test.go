package cmd

import (
	"os"
	"testing"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/featureflags"
)

// TestMain keeps the CLI's own feature flags off the network and off the
// developer's machine: disabled unless a test enables them, and never spawning
// a background refresh — which would re-run the test binary.
func TestMain(m *testing.M) {
	os.Setenv(featureflags.EnvEnabled, "false")
	featureflags.Spawn = func() error { return nil }
	os.Exit(m.Run())
}
