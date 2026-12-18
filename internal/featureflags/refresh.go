package featureflags

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	flagsmith "github.com/Flagsmith/flagsmith-go-client/v5"
	"github.com/gofrs/flock"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/atomicfile"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/detach"
)

const (
	// Backoff is the least time between background refreshes, so an offline
	// machine or a failing API isn't asked again on every invocation.
	Backoff = 5 * time.Minute

	// backgroundTimeout bounds a background refresh, which nobody waits for.
	backgroundTimeout = 30 * time.Second
)

// ErrDisabled means Flagsmith on Flagsmith is disabled, so there is nothing to
// refresh.
var ErrDisabled = errors.New("the CLI's own feature flags are disabled")

// Spawn starts a detached `flagsmith self flag refresh --background`. Tests
// replace it.
var Spawn = func() error {
	return detach.Start("self", "flag", "refresh", "--background")
}

// maybeSpawnRefresh starts a background refresh for ctx unless one was
// attempted for the same context within the backoff: the backoff is per
// context, so a changed SDK API, environment or trait refreshes straight away.
// The attempt is recorded before spawning, so invocations started together
// spawn one refresh between them, near enough; the refresh's lock settles the
// rest.
func maybeSpawnRefresh(key string) {
	dir, err := cacheDir()
	if err != nil {
		return
	}
	marker := attemptMarker(dir)
	if fi, err := os.Stat(marker); err == nil && time.Since(fi.ModTime()) < Backoff {
		if raw, err := os.ReadFile(marker); err == nil && string(raw) == key {
			return
		}
	}
	if err := atomicfile.Write(marker, []byte(key)); err != nil {
		return
	}
	if err := Spawn(); err != nil {
		// Nothing was attempted, so nothing to back off from.
		_ = os.Remove(marker)
	}
}

// contextKey identifies an evaluation context and where it is sent, for the
// backoff.
func contextKey(ctx EvaluationContext, sdkAPIURL string) string {
	raw, _ := json.Marshal(struct {
		Context   any    `json:"context"`
		SDKAPIURL string `json:"sdkApiUrl"`
	}{normalise(ctx), sdkAPIURL})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// attemptMarker records the last background refresh attempted: its mtime is
// when, its content the context it was for. A successful refresh removes it:
// the backoff is for failures.
func attemptMarker(cacheDir string) string {
	return filepath.Join(cacheDir, "flagsmith-on-flagsmith.attempt")
}

// Refresh evaluates the CLI's flags against the SDK API, writes the cache and
// makes it this invocation's. httpClient carries the CLI's User-Agent.
func Refresh(ctx context.Context, httpClient *http.Client) error {
	if !current().settings.Enabled {
		return ErrDisabled
	}
	// Under the lock a background refresh takes too, so one that started
	// earlier can't finish later and overwrite this one's newer cache.
	unlock, err := lockWait(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return refresh(ctx, httpClient)
}

// refresh is Refresh, with the lock held.
func refresh(ctx context.Context, httpClient *http.Client) error {
	s := current()
	// Evaluate as the persisted installation ID, never one held in memory: a
	// first run that raced another may hold the ID that lost. And check it is
	// still the persisted one before caching, so the cache never records an
	// evaluation for an ID another first run replaced meanwhile.
	for range 2 {
		id, _, err := ensureInstallationID()
		if err != nil {
			return err
		}
		doc, err := evaluate(ctx, s.settings, id, httpClient)
		if err != nil {
			return err
		}
		if ReadInstallationID() != id {
			continue
		}
		if err := writeDocument(doc); err != nil {
			return err
		}
		if dir, err := cacheDir(); err == nil {
			_ = os.Remove(attemptMarker(dir))
		}
		next := *s
		next.installationID, next.doc = id, doc
		active.Store(&next)
		return nil
	}
	return errors.New("the installation ID changed while refreshing")
}

// evaluate fetches the CLI's flags for an installation from the SDK API.
func evaluate(ctx context.Context, settings Settings, id string, httpClient *http.Client) (*Document, error) {
	evalCtx := evaluationContext(settings, id)
	client := flagsmith.NewClient(settings.EnvironmentKey,
		flagsmith.WithBaseURL(settings.SDKAPIURL),
		flagsmith.WithHTTPClient(httpClient),
		flagsmith.WithSlogLogger(slog.New(slog.DiscardHandler)),
	)
	// NewClient caps a client without a Timeout at 10s; ctx is the bound.
	httpClient.Timeout = 0

	traits := make([]*flagsmith.Trait, 0, len(evalCtx.Identity.Traits))
	for _, k := range sortedKeys(evalCtx.Identity.Traits) {
		traits = append(traits, &flagsmith.Trait{TraitKey: k, TraitValue: evalCtx.Identity.Traits[k]})
	}
	flags, err := client.GetIdentityFlagsFromAPI(ctx, evalCtx.Identity.Identifier, traits)
	if err != nil {
		return nil, err
	}

	// Keep only the flags this CLI knows: the environment may hold many more,
	// and the cache is read on every invocation.
	result := EvaluationResult{Schema: resultSchema, Flags: map[string]FlagResult{}, Segments: []SegmentResult{}}
	for _, f := range flags.AllFlags() {
		if _, known := registry[f.FeatureName]; !known {
			continue
		}
		r := FlagResult{Name: f.FeatureName, Enabled: f.Enabled, Value: f.Value, Reason: f.Reason}
		if f.Variant != "" {
			variant := f.Variant
			r.Variant = &variant
		}
		result.Flags[f.FeatureName] = r
	}
	return &Document{
		Context: evalCtx,
		Result:  result,
		Cache:   CacheInfo{FetchedAt: time.Now().UTC().Truncate(time.Second), SDKAPIURL: settings.SDKAPIURL},
	}, nil
}

// RefreshInBackground is Refresh as the detached process runs it: under a lock,
// so concurrent refreshes don't race, and skipped when another refresh made the
// cache fresh in the meantime.
func RefreshInBackground(ctx context.Context, httpClient *http.Client) error {
	s := current()
	if !s.settings.Enabled {
		return nil
	}
	unlock, err := lock()
	if err != nil {
		return err
	}
	defer unlock()
	if doc := readDocument(); s.installationID != "" &&
		doc.fresh(evaluationContext(s.settings, s.installationID), s.settings.SDKAPIURL, time.Now()) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, backgroundTimeout)
	defer cancel()
	return refresh(ctx, httpClient)
}

var errLocked = errors.New("another refresh is in progress")

// lockWait takes the refresh lock, waiting for one in progress to finish —
// within ctx, which a background refresh bounds.
func lockWait(ctx context.Context) (func(), error) {
	l, err := refreshLock()
	if err != nil {
		return nil, err
	}
	if _, err := l.TryLockContext(ctx, 100*time.Millisecond); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("waiting for a background refresh to finish: %w", ctx.Err())
		}
		return nil, err
	}
	return func() { _ = l.Close() }, nil
}

// lock takes the refresh lock without waiting. It is an OS file lock, which
// the kernel releases when its process exits, so a refresh that crashes
// holding it doesn't keep it.
func lock() (func(), error) {
	l, err := refreshLock()
	if err != nil {
		return nil, err
	}
	ok, err := l.TryLock()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errLocked
	}
	return func() { _ = l.Close() }, nil
}

// refreshLock is the lock refreshes take. Releasing it leaves the file in
// place: removing it could let two processes lock different files at the same
// path.
func refreshLock() (*flock.Flock, error) {
	dir, err := cacheDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return flock.New(filepath.Join(dir, "flagsmith-on-flagsmith.lock")), nil
}

func sortedKeys(m map[string]any) []string {
	return slices.Sorted(maps.Keys(m))
}
