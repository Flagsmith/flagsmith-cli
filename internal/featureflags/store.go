package featureflags

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"time"
)

// TTL is how long a cached evaluation is used before a refresh is attempted.
const TTL = time.Hour

const (
	contextSchema = "https://raw.githubusercontent.com/Flagsmith/flagsmith/main/sdk/evaluation-context.json"
	resultSchema  = "https://raw.githubusercontent.com/Flagsmith/flagsmith/main/sdk/evaluation-result.json"
)

// Document is the cache: the evaluation context sent, the evaluation result
// received, and when. Context and Result follow the SDK schemas they reference.
type Document struct {
	Context EvaluationContext `json:"context"`
	Result  EvaluationResult  `json:"result"`
	Cache   CacheInfo         `json:"cache"`
}

// EvaluationContext is the subset of sdk/evaluation-context.json the CLI sends.
type EvaluationContext struct {
	Schema      string             `json:"$schema"`
	Environment EnvironmentContext `json:"environment"`
	Identity    *IdentityContext   `json:"identity"`
}

// EnvironmentContext identifies the environment evaluated against. Name is
// required by the schema, but a remote evaluation never learns it, so it is
// always empty.
type EnvironmentContext struct {
	Key  string `json:"key"`
	Name string `json:"name"`
}

// IdentityContext is the installation's identity and its traits.
type IdentityContext struct {
	Identifier string         `json:"identifier"`
	Traits     map[string]any `json:"traits,omitempty"`
}

// EvaluationResult follows sdk/evaluation-result.json.
type EvaluationResult struct {
	Schema   string                `json:"$schema"`
	Flags    map[string]FlagResult `json:"flags"`
	Segments []SegmentResult       `json:"segments"`
}

// FlagResult is one evaluated flag. Variant is null for a standard feature.
type FlagResult struct {
	Name    string  `json:"name"`
	Enabled bool    `json:"enabled"`
	Value   any     `json:"value"`
	Reason  string  `json:"reason"`
	Variant *string `json:"variant"`
}

// SegmentResult is a segment the identity belongs to. The SDK API doesn't
// report segments, so the cache never holds any.
type SegmentResult struct {
	Name string `json:"name"`
}

// CacheInfo is what the cache knows about itself.
type CacheInfo struct {
	FetchedAt time.Time `json:"fetchedAt"`
	SDKAPIURL string    `json:"sdkApiUrl"`
}

// matches reports whether doc was evaluated by the same Flagsmith environment for
// the same installation — and so may be used at all. A doc from another
// environment or instance says nothing about this one.
func (doc *Document) matches(s Settings, identifier string) bool {
	return doc != nil &&
		doc.Cache.SDKAPIURL == s.SDKAPIURL &&
		doc.Context.Environment.Key == s.EnvironmentKey &&
		doc.Context.Identity != nil &&
		doc.Context.Identity.Identifier == identifier
}

// fresh reports whether doc can stand until its TTL is up: it is young enough,
// and was evaluated for exactly the context the CLI would send now. A changed
// trait — an upgrade changes cli.version — may change the answer, so it makes
// the cache stale, though still usable until the refresh lands.
func (doc *Document) fresh(ctx EvaluationContext, sdkAPIURL string, now time.Time) bool {
	if doc == nil || doc.Cache.SDKAPIURL != sdkAPIURL {
		return false
	}
	if now.Sub(doc.Cache.FetchedAt) >= TTL || doc.Cache.FetchedAt.After(now) {
		return false
	}
	return reflect.DeepEqual(normalise(doc.Context), normalise(ctx))
}

// normalise round-trips a context through JSON, so one built in memory compares
// equal to one read from disk.
func normalise(ctx EvaluationContext) any {
	raw, err := json.Marshal(ctx)
	if err != nil {
		return nil
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

func cacheDir() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "flagsmith"), nil
}

// CachePath is where the cache document is kept.
func CachePath() (string, error) {
	dir, err := cacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "flagsmith-on-flagsmith.json"), nil
}

// readDocument returns the cached document, or nil on any miss or error: the
// cache is best-effort, and a broken one reads as never fetched.
func readDocument() *Document {
	path, err := CachePath()
	if err != nil {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	doc := &Document{}
	if err := json.Unmarshal(raw, doc); err != nil {
		return nil
	}
	return doc
}

// writeDocument writes the cache atomically: a temp file renamed into place, so
// a reader never sees a partial document.
func writeDocument(doc *Document) error {
	path, err := CachePath()
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(raw, '\n'))
}

// writeFileAtomic writes raw to path, owner-only: to a temp file renamed into
// place, so a reader sees the old content or the new, never a partial write.
func writeFileAtomic(path string, raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once the rename succeeds
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
