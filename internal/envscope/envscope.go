// Package envscope reads credentials from environment variables scoped to the
// host they're for. A variable without a host suffix is trusted only for a
// surface's default host.
package envscope

import (
	"net/url"
	"os"
	"strings"
)

// Name is the host-scoped form of a variable for an instance URL: the host and
// port with `-` written `__` and `.` and `:` written `_`. The scheme is not
// part of the scope.
func Name(base, rawURL string) string {
	host := Host(rawURL)
	host = strings.NewReplacer("[", "", "]", "").Replace(host)
	host = strings.ReplaceAll(host, "-", "__")
	host = strings.ReplaceAll(host, ".", "_")
	host = strings.ReplaceAll(host, ":", "_")
	return base + "_" + host
}

// Host is a URL's host and port, lowercased. A value that does not parse as a
// URL is treated as a bare host.
func Host(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		return strings.ToLower(u.Host)
	}
	return strings.ToLower(strings.Trim(rawURL, "/"))
}

// Credential resolves a credential variable for the instance at rawURL,
// returning the exact variable it came from and its value. A blank value is
// unset.
func Credential(base, rawURL, defaultURL string) (name, value string) {
	if k, v := lookupFold(Name(base, rawURL)); v != "" {
		return k, v
	}
	if Host(rawURL) == Host(defaultURL) {
		if v := strings.TrimSpace(os.Getenv(base)); v != "" {
			return base, v
		}
	}
	return "", ""
}

// lookupFold finds a variable by case-insensitive name, returning the name as
// actually set: host-scoped names embed a hostname, which is itself
// case-insensitive.
func lookupFold(name string) (string, string) {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return name, v
	}
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if v = strings.TrimSpace(v); ok && v != "" && strings.EqualFold(k, name) {
			return k, v
		}
	}
	return "", ""
}
