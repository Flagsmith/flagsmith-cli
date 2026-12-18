package featureflags

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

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
// Invocations racing to be first must agree on which ID won, or they would
// evaluate as two installations. Each publishes a complete ID exclusively, and
// the losers read back the winner's.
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
	for range 2 {
		id = newUUID()
		atomic, err := publishID(path, id)
		if err == nil {
			return id, true, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", false, err
		}
		if existing := readID(path); existing != "" {
			return existing, false, nil
		}
		if !atomic {
			// Possibly another invocation's file, not yet written.
			return "", false, errors.New("the installation ID is being created by another invocation")
		}
		// Published complete, so an invalid ID is a corrupt one, never one
		// half-written: replace it.
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", false, err
		}
	}
	return "", false, errors.New("could not create the installation ID")
}

// publishID creates path holding id, failing with fs.ErrExist when it exists.
// The file appears complete: id is written to a temp file, then hard-linked
// into place. Where hard links aren't supported, the file is created
// exclusively and written after — atomic is false, and a concurrent reader
// may find it empty.
func publishID(path, id string) (atomic bool, err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".installation-id-*.tmp")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(id + "\n"); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	err = os.Link(tmp.Name(), path)
	if err == nil || errors.Is(err, fs.ErrExist) {
		return true, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, err
	}
	defer f.Close()
	_, err = f.WriteString(id + "\n")
	return false, err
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
// conventions (service.version, os.type, host.arch) under a cli. namespace.
// They are persisted on the identity, so segments can target them.
func traits() map[string]any {
	return map[string]any{
		"cli.version":   version.Version,
		"cli.os.type":   osType(runtime.GOOS),
		"cli.host.arch": hostArch(runtime.GOARCH),
	}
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
			Traits:     traits(),
		},
	}
}
