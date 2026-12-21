package telemetry

import (
	"os"
	"testing"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/featureflags"
)

// TestMain builds like a release, with defaults that resolve nowhere.
func TestMain(m *testing.M) {
	featureflags.DefaultSDKAPIURL = "https://sdk.invalid/api/v1/"
	featureflags.DefaultEventsAPIURL = "https://events.invalid/"
	featureflags.DefaultEnvironmentKey = "release-key"
	featureflags.DefaultEventsEnvironmentKey = "release-key"
	os.Exit(m.Run())
}
