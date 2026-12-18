package featureflags

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// organisationPath is where the last organisation the CLI worked with is kept.
func organisationPath() (string, error) {
	dir, err := cacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "flagsmith-on-flagsmith-organisation"), nil
}

// NoteOrganisation records the ID of the Flagsmith organisation a command worked
// with, so the next evaluation sends it as the organisation.id trait. Callers
// must only note organisations on Flagsmith's own SaaS: elsewhere, the ID means
// nothing to the CLI's flags, or names someone else's organisation.
func NoteOrganisation(id int) {
	if id <= 0 || !current().settings.Enabled || readOrganisation() == id {
		return
	}
	path, err := organisationPath()
	if err != nil {
		return
	}
	_ = writeFileAtomic(path, []byte(strconv.Itoa(id)+"\n"))
}

// readOrganisation returns the last organisation noted, or 0.
func readOrganisation() int {
	path, err := organisationPath()
	if err != nil {
		return 0
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	id, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || id <= 0 {
		return 0
	}
	return id
}
