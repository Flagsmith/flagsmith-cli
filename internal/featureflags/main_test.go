package featureflags

import (
	"os"
	"testing"
)

// TestMain builds like a release, with defaults that resolve nowhere.
func TestMain(m *testing.M) {
	DefaultSDKAPIURL = "https://sdk.invalid/api/v1/"
	DefaultEventsAPIURL = "https://events.invalid/"
	DefaultEnvironmentKey = "release-key"
	DefaultEventsEnvironmentKey = "release-key"
	os.Exit(m.Run())
}
