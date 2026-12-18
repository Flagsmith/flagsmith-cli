package featureflags

import (
	"fmt"
	"strings"
)

// Environment variables configuring Flagsmith on Flagsmith.
const (
	EnvEnabled        = "FLAGSMITH_ON_FLAGSMITH_ENABLED"
	EnvSDKAPIURL      = "FLAGSMITH_ON_FLAGSMITH_SDK_API_URL"
	EnvEnvironmentKey = "FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY"
	EnvOverrides      = "FLAGSMITH_ON_FLAGSMITH_OVERRIDES"
	EnvDoNotTrack     = "DO_NOT_TRACK"
)

const (
	// DefaultSDKAPIURL is the SDK API the CLI's flags are evaluated against.
	DefaultSDKAPIURL = "https://edge.api.flagsmith.com/api/v1/"

	// DefaultEnvironmentKey is the client-side key of the environment the CLI's
	// flags live in. Client-side keys are public by design.
	DefaultEnvironmentKey = "4vfqhypYjcPoGGu8ByrBaj"
)

// Value sources, as `flagsmith config` names them.
const (
	SourceEnv     = "env"
	SourceDefault = "default"
)

// Settings is where the CLI's flags come from, and whether they are fetched at
// all. Each value carries its source.
type Settings struct {
	Enabled              bool
	EnabledSource        string
	SDKAPIURL            string
	SDKAPIURLSource      string
	EnvironmentKey       string
	EnvironmentKeySource string
}

// LoadSettings resolves Settings from the environment. An invalid value is an
// error; the caller decides whether that disables flags or fails a command.
func LoadSettings(getenv func(string) string) (Settings, error) {
	s := Settings{
		Enabled:              true,
		EnabledSource:        SourceDefault,
		SDKAPIURL:            DefaultSDKAPIURL,
		SDKAPIURLSource:      SourceDefault,
		EnvironmentKey:       DefaultEnvironmentKey,
		EnvironmentKeySource: SourceDefault,
	}
	if v := strings.TrimSpace(getenv(EnvSDKAPIURL)); v != "" {
		s.SDKAPIURL = strings.TrimRight(v, "/") + "/"
		s.SDKAPIURLSource = SourceEnv
	}
	if v := strings.TrimSpace(getenv(EnvEnvironmentKey)); v != "" {
		s.EnvironmentKey = v
		s.EnvironmentKeySource = SourceEnv
	}

	switch v := strings.TrimSpace(getenv(EnvEnabled)); {
	case v != "":
		enabled, ok := parseBool(v)
		if !ok {
			return s, fmt.Errorf("%s=%q is not a boolean", EnvEnabled, v)
		}
		s.Enabled, s.EnabledSource = enabled, SourceEnv
	case doNotTrack(getenv(EnvDoNotTrack)) && s.SDKAPIURLSource == SourceDefault:
		// Pointed at an instance of one's own, nothing reaches Flagsmith, so
		// there is nothing for DO_NOT_TRACK to prevent.
		s.Enabled, s.EnabledSource = false, SourceEnv
	}

	if strings.HasPrefix(s.EnvironmentKey, "ser.") {
		return s, fmt.Errorf("%s holds a server-side key, which is a secret: use the environment's client-side key", EnvEnvironmentKey)
	}
	return s, nil
}

// doNotTrack follows the DO_NOT_TRACK convention: set to anything but empty or
// 0 opts out.
func doNotTrack(v string) bool {
	v = strings.TrimSpace(v)
	return v != "" && v != "0"
}

func parseBool(v string) (bool, bool) {
	switch strings.ToLower(v) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	}
	return false, false
}
