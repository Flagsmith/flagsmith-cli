package featureflags

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/gofrs/flock"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/atomicfile"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/version"
)

// identifierPrefix namespaces CLI installations among the environment's
// identities.
const identifierPrefix = "cli."

// InstallationIDPath is where the installation ID is kept: the config
// directory, not the cache, so clearing caches doesn't mint a new identity.
func InstallationIDPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "flagsmith", "installation-id"), nil
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ReadInstallationID returns the installation ID, or "" when there is none yet.
func ReadInstallationID() string {
	path, err := InstallationIDPath()
	if err != nil {
		return ""
	}
	return readID(path)
}

func readID(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	id := strings.TrimSpace(string(raw))
	if !uuidPattern.MatchString(id) {
		return ""
	}
	return id
}

// ensureInstallationID returns the installation ID, creating it on first use.
// created reports whether this call created it.
//
// First runs racing each other agree on one ID: the one that takes the lock
// writes it, and the others read it once they get the lock. Without the lock,
// each would write its own, and Windows refuses a rename onto a file another
// is renaming into place.
func ensureInstallationID() (id string, created bool, err error) {
	path, err := InstallationIDPath()
	if err != nil {
		return "", false, err
	}
	if id := readID(path); id != "" {
		return id, false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", false, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lock := flock.New(path + ".lock")
	if _, err := lock.TryLockContext(ctx, 10*time.Millisecond); err != nil {
		return "", false, err
	}
	defer lock.Close() // releases; the lock file stays so every racer locks the same file
	if id := readID(path); id != "" {
		return id, false, nil
	}
	id = newUUID()
	if err := atomicfile.Write(path, []byte(id+"\n")); err != nil {
		return "", false, err
	}
	return id, true, nil
}

// newUUID returns a random (version 4) UUID.
func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails: crypto/rand panics rather than return an error
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Identifier is the identity an installation is evaluated as.
func Identifier(installationID string) string {
	return identifierPrefix + installationID
}

// traits describe the installation, named after OpenTelemetry's semantic
// conventions (service.version, os.type, host.arch) under a cli. namespace, and
// the last Flagsmith organisation it worked with. They are persisted on the
// identity, so segments can target them.
//
// The organisation's ID is only sent to the build's default SDK API, which a
// release build points at Flagsmith's SaaS: another instance has no use for it.
func traits(s Settings) map[string]any {
	t := map[string]any{
		"cli.version":   version.Version,
		"cli.os.type":   osType(runtime.GOOS),
		"cli.host.arch": hostArch(runtime.GOARCH),
	}
	if id := readOrganisation(); id != 0 && onDefaultSDKAPI(s) {
		t["organisation.id"] = id
	}
	return t
}

// osType maps GOOS to OpenTelemetry's os.type values.
func osType(goos string) string {
	if goos == "dragonfly" {
		return "dragonflybsd"
	}
	return goos // darwin, linux, windows, freebsd, netbsd, openbsd, solaris, aix…
}

// hostArch maps GOARCH to OpenTelemetry's host.arch values.
func hostArch(goarch string) string {
	switch goarch {
	case "386":
		return "x86"
	case "arm":
		return "arm32"
	case "ppc64le":
		return "ppc64"
	}
	return goarch // amd64, arm64, ppc64, s390x…
}

// evaluationContext is the context the CLI sends for an installation.
func evaluationContext(s Settings, installationID string) EvaluationContext {
	return EvaluationContext{
		Schema:      contextSchema,
		Environment: EnvironmentContext{Key: s.EnvironmentKey},
		Identity: &IdentityContext{
			Identifier: Identifier(installationID),
			Traits:     traits(s),
		},
	}
}
