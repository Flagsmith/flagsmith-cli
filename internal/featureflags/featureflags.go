package featureflags

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/atomicfile"
)

// Reasons for a flag resolved locally, alongside those the SDK API reports.
const (
	ReasonLocalDefault = "LOCAL_DEFAULT"
	ReasonUserOverride = "USER_OVERRIDE"
)

// Notice is printed once per installation, and again once whenever it says
// something new: see noticeVersion.
const Notice = `We roll out some of the CLI’s features with Flagsmith,
and use its events API for anonymised telemetry.
The CLI sends an anonymous installation ID (not a machine ID!)
along with general information on the CLI version, platform,
and command invoked.
Opt out with DO_NOT_TRACK=1, or FLAGSMITH_ON_FLAGSMITH_ENABLED=false.
Check details with these commands:

  flagsmith self config
  flagsmith self telemetry inspect
`

// state is what flags resolve against during one invocation.
type state struct {
	settings       Settings
	installationID string
	// doc is the cached evaluation, nil when there is none for this
	// environment and installation.
	doc       *Document
	overrides map[string]Override
}

var active atomic.Pointer[state]

// current is the active state; before Start, every flag is its default.
func current() *state {
	if s := active.Load(); s != nil {
		return s
	}
	return &state{}
}

// Options configure Start.
type Options struct {
	Settings  Settings
	Overrides map[string]Override
	// NoRefresh skips the background refresh — set by the refresh itself.
	NoRefresh bool
	// Notice receives the first-run notice; stderr.
	Notice io.Writer
}

// Start loads the CLI's flags for this invocation: from the cache, never the
// network. A missing or stale cache starts a background refresh for the next
// invocation. Every failure degrades to defaults: the CLI's own flags never
// fail a command.
func Start(opts Options) {
	s := &state{settings: opts.Settings, overrides: opts.Overrides}
	defer func() { active.Store(s) }()
	noted.Store(0)
	if !s.settings.Enabled {
		return
	}
	id, _, err := ensureInstallationID()
	if err != nil {
		return
	}
	if opts.Notice != nil && !noticeSeen() {
		fmt.Fprint(opts.Notice, Notice)
		markNoticeSeen()
	}
	s.installationID = id
	doc := readDocument()
	if doc.matches(s.settings, Identifier(id)) {
		s.doc = doc
	}
	evalCtx := evaluationContext(s.settings, id)
	if opts.NoRefresh || s.doc.fresh(evalCtx, s.settings.SDKAPIURL, time.Now()) {
		return
	}
	maybeSpawnRefresh(contextKey(evalCtx, s.settings.SDKAPIURL))
}

// Flag is a flag as resolved for this invocation.
type Flag struct {
	Name        string
	Description string
	Enabled     bool
	Value       any
	Reason      string
	Variant     string
}

func (s *state) resolve(name string) Flag {
	d := registry[name]
	if d == nil {
		return Flag{Name: name, Reason: ReasonLocalDefault}
	}
	f := Flag{Name: name, Description: d.description, Enabled: d.enabled, Value: d.value, Reason: ReasonLocalDefault}
	if s.doc != nil {
		if r, ok := s.doc.Result.Flags[name]; ok {
			f.Enabled, f.Value, f.Reason = r.Enabled, r.Value, r.Reason
			if r.Variant != nil {
				f.Variant = *r.Variant
			}
		}
	}
	if o, ok := s.overrides[name]; ok {
		f.Enabled, f.Reason, f.Variant = o.Enabled, ReasonUserOverride, ""
		if o.HasValue {
			f.Value = o.Value
		}
	}
	return f
}

// List resolves every flag the CLI knows, sorted by name.
func List() []Flag {
	s := current()
	out := make([]Flag, 0, len(registry))
	for _, name := range names() {
		out = append(out, s.resolve(name))
	}
	return out
}

// FetchedAt is when the cached evaluation in use was fetched; zero when none is.
func FetchedAt() time.Time {
	if doc := current().doc; doc != nil {
		return doc.Cache.FetchedAt
	}
	return time.Time{}
}

// InstallationID is this invocation's installation ID; "" when Flagsmith on
// Flagsmith is disabled.
func InstallationID() string { return current().installationID }

// noticeVersion is the version of Notice. Bump it whenever Notice says
// something new, so installations that saw an older one see it once more.
// Installations from before it was versioned saw version 1.
const noticeVersion = 2

// noticePath records the version of the notice this installation last saw. It
// lives with the installation ID, in the config directory, so clearing caches
// doesn't show the notice again.
func noticePath() (string, error) {
	path, err := InstallationIDPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(path), "notice"), nil
}

// noticeSeen reports whether this installation has seen the current notice.
func noticeSeen() bool {
	path, err := noticePath()
	if err != nil {
		return false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	return err == nil && v >= noticeVersion
}

// markNoticeSeen records that the current notice was shown. A failure shows it
// again next time, which beats not showing it at all.
func markNoticeSeen() {
	if path, err := noticePath(); err == nil {
		_ = atomicfile.Write(path, []byte(strconv.Itoa(noticeVersion)+"\n"))
	}
}
