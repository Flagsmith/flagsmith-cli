package featureflags

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/envscope"
)

// Environment variables configuring Flagsmith on Flagsmith.
const (
	EnvEnabled        = "FLAGSMITH_ON_FLAGSMITH_ENABLED"
	EnvSDKAPIURL      = "FLAGSMITH_ON_FLAGSMITH_SDK_API_URL"
	EnvEnvironmentKey = "FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY"
	EnvEventsAPIURL   = "FLAGSMITH_ON_FLAGSMITH_EVENTS_API_URL"
	EnvOverrides      = "FLAGSMITH_ON_FLAGSMITH_OVERRIDES"
	EnvDoNotTrack     = "DO_NOT_TRACK"
)

// Defaults for where the CLI's flags come from. They're vars so a build can
// point its flags elsewhere — a staging build, a fork — without anyone setting
// environment variables:
//
//	go build -ldflags "-X github.com/Flagsmith/flagsmith-cli/v2/internal/featureflags.DefaultSDKAPIURL=https://flagsmith.acme.com/api/v1/ -X github.com/Flagsmith/flagsmith-cli/v2/internal/featureflags.DefaultEnvironmentKey=..."
//
// FLAGSMITH_ON_FLAGSMITH_SDK_API_URL, FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY
// and FLAGSMITH_ON_FLAGSMITH_EVENTS_API_URL still override them, and they're
// validated like those.
var (
	// DefaultSDKAPIURL is the SDK API the CLI's flags are evaluated against.
	DefaultSDKAPIURL = "https://edge.api.flagsmith.com/api/v1/"

	// DefaultEnvironmentKey is the client-side key of the environment the CLI's
	// flags live in. Client-side keys are public by design.
	DefaultEnvironmentKey = "4vfqhypYjcPoGGu8ByrBaj"

	// DefaultEventsAPIURL is the events API the CLI's usage telemetry is sent
	// to, with the same environment key.
	DefaultEventsAPIURL = "https://events.api.flagsmith.com/"
)

// saasSDKAPIURL is Flagsmith's own SDK API — the one place the organisation
// trait means anything. A var so tests can stand in for it.
var saasSDKAPIURL = "https://edge.api.flagsmith.com/api/v1/"

// Value sources, as `flagsmith config` names them.
const (
	SourceEnv     = "env"
	SourceDefault = "default"
)

// Settings is where the CLI's flags come from, where its usage telemetry goes,
// and whether either happens at all. Each value carries its source. An
// EventsAPIURL of "/" means a build left it empty: no telemetry is sent.
type Settings struct {
	Enabled              bool
	EnabledSource        string
	SDKAPIURL            string
	SDKAPIURLSource      string
	EnvironmentKey       string
	EnvironmentKeySource string
	EventsAPIURL         string
	EventsAPIURLSource   string
	// EventsEnvironmentKey is the key telemetry is sent with: like
	// EnvironmentKey, the one for its own host.
	EventsEnvironmentKey       string
	EventsEnvironmentKeySource string
}

// LoadSettings resolves Settings from the environment. An invalid value is an
// error; the caller decides whether that disables flags or fails a command.
func LoadSettings(getenv func(string) string) (Settings, error) {
	s := Settings{
		Enabled:            true,
		EnabledSource:      SourceDefault,
		SDKAPIURL:          normaliseURL(DefaultSDKAPIURL),
		SDKAPIURLSource:    SourceDefault,
		EventsAPIURL:       normaliseURL(DefaultEventsAPIURL),
		EventsAPIURLSource: SourceDefault,
	}
	if v := strings.TrimSpace(getenv(EnvSDKAPIURL)); v != "" {
		s.SDKAPIURL = normaliseURL(v)
		s.SDKAPIURLSource = SourceEnv
	}
	if v := strings.TrimSpace(getenv(EnvEventsAPIURL)); v != "" {
		s.EventsAPIURL = normaliseURL(v)
		s.EventsAPIURLSource = SourceEnv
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

	if err := validateURL(s.SDKAPIURL, s.SDKAPIURLSource, EnvSDKAPIURL, getenv, DefaultSDKAPIURL, "the built-in SDK API URL"); err != nil {
		return s, err
	}
	if err := validateURL(s.EventsAPIURL, s.EventsAPIURLSource, EnvEventsAPIURL, getenv, DefaultEventsAPIURL, "the built-in events API URL"); err != nil {
		return s, err
	}
	// A missing key only matters when something would be sent with it.
	var err error
	if s.EnvironmentKey, s.EnvironmentKeySource, err = environmentKey(getenv, s.SDKAPIURL, DefaultSDKAPIURL); err != nil && s.Enabled {
		return s, err
	}
	if s.EventsEnvironmentKey, s.EventsEnvironmentKeySource, err = environmentKey(getenv, s.EventsAPIURL, DefaultEventsAPIURL); err != nil && s.Enabled {
		return s, err
	}
	if s.Enabled && (s.SDKAPIURL == "/" || s.EnvironmentKey == "") {
		// Only a build can leave these empty; there is nothing to fetch from.
		s.Enabled, s.EnabledSource = false, SourceDefault
	}
	return s, nil
}

// environmentKey is the key for the API at rawURL, scoped to its host the way
// the CLI's credentials are: FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY_<host>
// wherever it's set, and FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY or the
// built-in key only for the default host.
func environmentKey(getenv func(string) string, rawURL, defaultURL string) (key, source string, err error) {
	if rawURL == "/" {
		return "", SourceDefault, nil
	}
	if _, v := envscope.Credential(getenv, EnvEnvironmentKey, rawURL, defaultURL); v != "" {
		return strings.TrimSpace(v), SourceEnv, nil
	}
	if envscope.Host(rawURL) == envscope.Host(defaultURL) {
		return strings.TrimSpace(DefaultEnvironmentKey), SourceDefault, nil
	}
	return "", "", fmt.Errorf("set %s for %s: %s is only sent to Flagsmith's own APIs", envscope.Name(EnvEnvironmentKey, rawURL), envscope.Host(rawURL), EnvEnvironmentKey)
}

// validateURL checks a URL setting is http(s). An empty one, which only a
// build can leave, normalises to "/": there is nowhere to send to, which isn't
// an error. The error quotes the value as it was given, not as normalised.
func validateURL(v, source, envName string, getenv func(string) string, builtInValue, builtIn string) error {
	if v == "/" {
		return nil
	}
	if u, err := url.Parse(v); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		if source == SourceDefault {
			return fmt.Errorf("%s=%q is not an http(s) URL", builtIn, builtInValue)
		}
		return fmt.Errorf("%s=%q is not an http(s) URL", envName, strings.TrimSpace(getenv(envName)))
	}
	return nil
}

// normaliseURL gives an API URL the trailing slash the SDK expects.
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
