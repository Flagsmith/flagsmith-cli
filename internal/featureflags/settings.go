package featureflags

import (
	"fmt"
	"net/url"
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

// Defaults for where the CLI's flags come from. They're vars so a build can
// point its flags elsewhere — a staging build, a fork — without anyone setting
// environment variables:
//
//	go build -ldflags "-X github.com/Flagsmith/flagsmith-cli/v2/internal/featureflags.DefaultSDKAPIURL=https://flagsmith.acme.com/api/v1/ -X github.com/Flagsmith/flagsmith-cli/v2/internal/featureflags.DefaultEnvironmentKey=..."
//
// FLAGSMITH_ON_FLAGSMITH_SDK_API_URL and FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY
// still override them, and they're validated like those.
var (
	// DefaultSDKAPIURL is the SDK API the CLI's flags are evaluated against.
	DefaultSDKAPIURL = "https://edge.api.flagsmith.com/api/v1/"

	// DefaultEnvironmentKey is the client-side key of the environment the CLI's
	// flags live in. Client-side keys are public by design.
	DefaultEnvironmentKey = "4vfqhypYjcPoGGu8ByrBaj"
)

// saasSDKAPIURL is Flagsmith's own SDK API — the one place the organisation
// trait means anything. A var so tests can stand in for it.
var saasSDKAPIURL = "https://edge.api.flagsmith.com/api/v1/"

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
		SDKAPIURL:            normaliseURL(DefaultSDKAPIURL),
		SDKAPIURLSource:      SourceDefault,
		EnvironmentKey:       strings.TrimSpace(DefaultEnvironmentKey),
		EnvironmentKeySource: SourceDefault,
	}
	if v := strings.TrimSpace(getenv(EnvSDKAPIURL)); v != "" {
		s.SDKAPIURL = normaliseURL(v)
		s.SDKAPIURLSource = SourceEnv
	}
	if v := strings.TrimSpace(getenv(EnvEnvironmentKey)); v != "" {
		s.EnvironmentKey = v
		s.EnvironmentKeySource = SourceEnv
	}

	// FLAGSMITH_ON_FLAGSMITH_ENABLED=false and DO_NOT_TRACK are the same kill
	// switch, wherever flags are fetched from. When both are set, an opt-out
	// from either wins.
	if v := strings.TrimSpace(getenv(EnvEnabled)); v != "" {
		enabled, ok := parseBool(v)
		if !ok {
			return s, fmt.Errorf("%s=%q is not a boolean", EnvEnabled, v)
		}
		s.Enabled, s.EnabledSource = enabled, SourceEnv
	}
	if doNotTrack(getenv(EnvDoNotTrack)) {
		s.Enabled, s.EnabledSource = false, SourceEnv
	}

	if s.SDKAPIURL != "/" {
		if u, err := url.Parse(s.SDKAPIURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			name := EnvSDKAPIURL
			if s.SDKAPIURLSource == SourceDefault {
				name = "the built-in SDK API URL"
			}
			return s, fmt.Errorf("%s=%q is not an http(s) URL", name, s.SDKAPIURL)
		}
	}
	switch {
	case s.SDKAPIURL == "/" || s.EnvironmentKey == "":
		// Only a build can leave these empty; there is nothing to fetch from.
		s.Enabled, s.EnabledSource = false, SourceDefault
	case strings.HasPrefix(s.EnvironmentKey, "ser."):
		name := EnvEnvironmentKey
		if s.EnvironmentKeySource == SourceDefault {
			name = "the built-in environment key"
		}
		return s, fmt.Errorf("%s holds a server-side key, which is a secret: use the environment's client-side key", name)
	}
	return s, nil
}

// normaliseURL gives an SDK API URL the trailing slash the SDK expects.
func normaliseURL(v string) string {
	return strings.TrimRight(strings.TrimSpace(v), "/") + "/"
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
