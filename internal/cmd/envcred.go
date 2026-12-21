package cmd

import (
	"os"
	"strings"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/envscope"
)

// Credential env vars name no host, so on their own they cannot say which
// instance they belong to — and flagsmith.json is discovered by walking up from
// the working directory, so any checkout can name an apiUrl the user never
// chose. Every secret-bearing variable therefore has a host-scoped form, and the
// unscoped form is trusted only for the surface's default host.

// envBool reads a boolean switch from the environment. Presence alone is not
// truth: `FLAGSMITH_NO_INPUT=false` must leave prompting on, and
// `FLAGSMITH_JSON_OUTPUT=0` must leave human output on — a CI job that sets
// these from a template variable would otherwise get the opposite of what it
// wrote. Unset or empty is false; 0/false/no/off (any case) are false;
// anything else is true, so `=1` and `=anything` keep working.
func envBool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "", "0", "false", "no", "off":
		return false
	}
	return true
}

// scopedEnvName is the host-scoped form of a credential variable for an
// instance URL; see envscope.Name.
func scopedEnvName(base, rawURL string) string { return envscope.Name(base, rawURL) }

// urlHost is a URL's host and port, lowercased; see envscope.Host.
func urlHost(rawURL string) string { return envscope.Host(rawURL) }

// envCredential resolves a credential variable for the instance at rawURL; see
// envscope.Credential.
func envCredential(base, rawURL, defaultURL string) (name, value string) {
	return envscope.Credential(os.Getenv, base, rawURL, defaultURL)
}

// envVarFor names the variable a user should set to reach an instance — the
// one envCredential will actually read, which off the default host is only ever
// the host-scoped form. An instance that is not resolved yet gets the unscoped
// name: a hint can be rendered from an error raised before the surface URLs are
// known, and a scope suffixed to nothing names nothing.
func envVarFor(base, rawURL, defaultURL string) string {
	host := urlHost(rawURL)
	if host == "" || host == urlHost(defaultURL) {
		return base
	}
	return scopedEnvName(base, rawURL)
}

// ignoredUnscopedCredential names an unscoped credential variable that is set
// but cannot be read for this instance, together with the variable that would
// be. Both are "" when nothing is being ignored. It is only meaningful once
// scoped lookups have missed, which is the only place it is called from.
func ignoredUnscopedCredential() (set, use string) {
	if urlHost(apiURL) == urlHost(defaultAPIURL) {
		return "", ""
	}
	for _, base := range []string{envAPIKey, envAccessToken} {
		if os.Getenv(base) != "" {
			return base, scopedEnvName(base, apiURL)
		}
	}
	return "", ""
}

// apiKeyVar and accessTokenVar name the Admin API credential variables for the
// instance this invocation is talking to; environmentKeyVar names the SDK one,
// which scopes to the SDK surface — a host of its own, and by default not even
// the same one.
func apiKeyVar() string         { return envVarFor(envAPIKey, apiURL, defaultAPIURL) }
func accessTokenVar() string    { return envVarFor(envAccessToken, apiURL, defaultAPIURL) }
func environmentKeyVar() string { return envVarFor(envEnvironmentKey, sdkAPIURL, defaultSDKAPIURL) }
