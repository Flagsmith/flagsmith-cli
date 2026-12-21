package featureflags

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/envscope"
)

// Environment variables configuring Flagsmith on Flagsmith.
const (
	EnvEnabled        = "FLAGSMITH_ON_FLAGSMITH_ENABLED"
	EnvEventsEnabled  = "FLAGSMITH_ON_FLAGSMITH_EVENTS_ENABLED"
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
// and whether either happens at all. Each value carries its source.
type Settings struct {
	// Enabled is whether the CLI's feature flags are fetched.
	Enabled              bool
	EnabledSource        string
	SDKAPIURL            string
	SDKAPIURLSource      string
	EnvironmentKey       string
	EnvironmentKeySource string
	// EventsEnabled is whether usage telemetry is recorded and sent.
	EventsEnabled       bool
	EventsEnabledSource string
	EventsAPIURL        string
	EventsAPIURLSource  string
	// EventsEnvironmentKey is the key telemetry is sent with: like
	// EnvironmentKey, the one for its own host.
	EventsEnvironmentKey       string
	EventsEnvironmentKeySource string
}

// LoadSettings resolves Settings from the environment. A bad setting turns off
// the half it configures, feature flags or telemetry, and is returned as an
// error saying so; the other half is unaffected.
func LoadSettings(getenv func(string) string) (Settings, error) {
	s := Settings{
		Enabled:                    true,
		EnabledSource:              SourceDefault,
		SDKAPIURL:                  normaliseURL(DefaultSDKAPIURL),
		SDKAPIURLSource:            SourceDefault,
		EnvironmentKeySource:       SourceDefault,
		EventsEnabled:              true,
		EventsEnabledSource:        SourceDefault,
		EventsAPIURL:               normaliseURL(DefaultEventsAPIURL),
		EventsAPIURLSource:         SourceDefault,
		EventsEnvironmentKeySource: SourceDefault,
	}
	if v := strings.TrimSpace(getenv(EnvSDKAPIURL)); v != "" {
		s.SDKAPIURL = normaliseURL(v)
		s.SDKAPIURLSource = SourceEnv
	}
	if v := strings.TrimSpace(getenv(EnvEventsAPIURL)); v != "" {
		s.EventsAPIURL = normaliseURL(v)
		s.EventsAPIURLSource = SourceEnv
	}

	flagsErr := readSwitch(getenv, EnvEnabled, &s.Enabled, &s.EnabledSource)
	eventsErr := readSwitch(getenv, EnvEventsEnabled, &s.EventsEnabled, &s.EventsEnabledSource)
	// DO_NOT_TRACK turns off both, whatever else is set.
	if doNotTrack(getenv(EnvDoNotTrack)) {
		s.Enabled, s.EnabledSource = false, SourceEnv
		s.EventsEnabled, s.EventsEnabledSource = false, SourceEnv
	}

	if flagsErr == nil {
		flagsErr = validateURL(s.SDKAPIURL, s.SDKAPIURLSource, EnvSDKAPIURL, getenv, DefaultSDKAPIURL, "the built-in SDK API URL")
	}
	if flagsErr == nil {
		var err error
		s.EnvironmentKey, s.EnvironmentKeySource, err = environmentKey(getenv, s.SDKAPIURL, DefaultSDKAPIURL)
		if s.Enabled {
			flagsErr = err
		}
	}
	if eventsErr == nil {
		eventsErr = validateURL(s.EventsAPIURL, s.EventsAPIURLSource, EnvEventsAPIURL, getenv, DefaultEventsAPIURL, "the built-in events API URL")
	}
	if eventsErr == nil {
		var err error
		s.EventsEnvironmentKey, s.EventsEnvironmentKeySource, err = environmentKey(getenv, s.EventsAPIURL, DefaultEventsAPIURL)
		if s.EventsEnabled {
			eventsErr = err
		}
	}

	if flagsErr != nil {
		s.Enabled = false
		flagsErr = fmt.Errorf("%w; the CLI's own feature flags are disabled", flagsErr)
	}
	if eventsErr != nil {
		s.EventsEnabled = false
		eventsErr = fmt.Errorf("%w; telemetry is disabled", eventsErr)
	}
	return s, errors.Join(flagsErr, eventsErr)
}

// readSwitch reads a boolean setting into enabled, when it's set.
func readSwitch(getenv func(string) string, name string, enabled *bool, source *string) error {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return nil
	}
	b, ok := parseBool(v)
	if !ok {
		return fmt.Errorf("%s=%q is not a boolean", name, v)
	}
	*enabled, *source = b, SourceEnv
	return nil
}

// environmentKey is the key for the API at rawURL, scoped to its host the way
// the CLI's credentials are: FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY_<host>
// wherever it's set, and FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY or the
// built-in key only for the default host. Its source names the variable it
// came from, or would come from when it's missing; it is "default" only for
// the built-in key.
func environmentKey(getenv func(string) string, rawURL, defaultURL string) (key, source string, err error) {
	if name, v := envscope.Credential(getenv, EnvEnvironmentKey, rawURL, defaultURL); v != "" {
		return strings.TrimSpace(v), SourceEnv + " " + name, nil
	}
	if envscope.Host(rawURL) == envscope.Host(defaultURL) {
		if key := strings.TrimSpace(DefaultEnvironmentKey); key != "" {
			return key, SourceDefault, nil
		}
		return "", SourceEnv + " " + EnvEnvironmentKey, fmt.Errorf("set %s: the built-in environment key is empty", EnvEnvironmentKey)
	}
	name := envscope.Name(EnvEnvironmentKey, rawURL)
	return "", SourceEnv + " " + name, fmt.Errorf("set %s for %s: %s is only sent to Flagsmith's own APIs", name, envscope.Host(rawURL), EnvEnvironmentKey)
}

// validateURL checks a URL setting is http(s). The error quotes the value as
// it was given, not as normalised.
func validateURL(v, source, envName string, getenv func(string) string, builtInValue, builtIn string) error {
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
