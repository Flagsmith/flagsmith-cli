package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/zalando/go-keyring"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/api"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/auth"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/bug"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/cache"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/config"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/version"
)

const (
	masterKey   = "AbCd1234.0123456789abcdefABCDEF01234567"
	bearerToken = "envBearerToken0000000000000000"
	oauthAccess = "cmd-access"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func isolateStorage(t *testing.T) {
	t.Helper()
	keyring.MockInit()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, ".config"))
	t.Setenv("AppData", tmp)
}

// resetFlags clears package-level flag state that would otherwise leak
// between Execute calls on the shared rootCmd.
func resetFlags() {
	reset := func(f *pflag.Flag) {
		_ = f.Value.Set(f.DefValue)
		f.Changed = false
	}
	// Reset local flags on every command too — cobra's --help is a local
	// flag and would otherwise stay sticky across Execute calls.
	var resetAll func(c *cobra.Command)
	resetAll = func(c *cobra.Command) {
		c.Flags().VisitAll(reset)
		for _, sub := range c.Commands() {
			resetAll(sub)
		}
	}
	resetAll(rootCmd)
	noBrowser = false
	// StringArray flags do not reset cleanly via Set(DefValue) — pflag appends
	// the "[]" default as a literal element — so clear them explicitly.
	apiHeaderFlags = nil
	apiFieldFlags = nil
	apiRawFields = nil
	evalTraitFlags = nil
	flagWeightFlags = nil
	selfFlagOverrides = nil
}

// setEnvCred exports a credential variable host-scoped to url, as a
// self-hosted user must: the unscoped variable is trusted only for the
// default SaaS host.
func setEnvCred(t *testing.T, base, url, value string) {
	t.Helper()
	t.Setenv(scopedEnvName(base, url), value)
}

func setMasterKey(t *testing.T, url string) {
	t.Helper()
	setEnvCred(t, envAPIKey, url, masterKey)
}

func run(stdin string, args ...string) (string, error) {
	return runWithStdin(strings.NewReader(stdin), args...)
}

func runWithStdin(stdin io.Reader, args ...string) (string, error) {
	resetFlags()
	if args == nil {
		args = []string{} // nil would make cobra fall back to os.Args
	}
	buf := &bytes.Buffer{}
	rootCmd.SetOut(buf)
	rootCmd.SetErr(buf)
	rootCmd.SetIn(stdin)
	rootCmd.SetArgs(args)
	_, _, err := execute()
	return buf.String(), err
}

// delayedReader stalls the first Read — a human thinking at a prompt.
type delayedReader struct {
	delay time.Duration
	r     io.Reader
	once  sync.Once
}

func (d *delayedReader) Read(p []byte) (int, error) {
	d.once.Do(func() { time.Sleep(d.delay) })
	return d.r.Read(p)
}

// fakeInstance is a Flagsmith instance stub covering the endpoints the auth
// slice touches. Organisations answers to the master key, the env bearer
// token, and the OAuth access token; users/me only to bearer credentials.
type fakeInstance struct {
	srv *httptest.Server

	mu             sync.Mutex
	revoked        []url.Values
	orgs           []map[string]any
	projects       map[string][]map[string]any // orgID -> projects
	envs           map[string][]map[string]any // projectID -> environments
	created        []string
	createdEnvs    []string
	features       map[string][]map[string]any // projectID -> features list; nil → default
	lastFeatEnv    string                      // last ?environment= seen by /features/
	lastFeatSeg    string                      // last ?segment= seen by /features/
	lastFeatArch   string                      // last ?is_archived= seen by /features/
	lastFeatSearch string                      // last ?search= seen by /features/
	featListCalls  int                         // count of GET /features/ list calls
	fsListCalls    int                         // count of GET /features/feature-segments/ calls
	fsDelay        time.Duration               // artificial latency for feature-segments
	fsInFlight     int                         // feature-segments requests currently being served
	fsPeak         int                         // high-water mark of fsInFlight
	segListCalls   int                         // count of GET /segments/ list calls
	stListCalls    int                         // count of GET /features/featurestates/ calls
	idLookupCalls  int                         // count of GET /identities/ (identifier lookups)
	edgeLookups    int                         // count of GET /edge-identities/ (uuid lookups)
	envGetCalls    int                         // count of GET /environments/{key}/ (retrieve)
	envListCalls   int                         // count of GET /environments/ list calls
	projGetCalls   int                         // count of GET /projects/{id}/ (retrieve)
	orgListCalls   int                         // count of GET /organisations/ list calls
	tokenPosts     int                         // count of POST /o/token/ (refresh) calls
	updateCalls    int                         // count of update-flag calls
	lastUpdate     map[string]any              // last update-flag request body
	lastUpdateVerb string                      // method of the last update-flag call
	lastUpdateFeat string                      // feature id in the last update-flag path
	deletedSegment int                         // segment id of the last override delete, 0 for none
	oldInstance    bool                        // when true, the update-flag routes are absent
	workflowGated  bool                        // when true, update-flag reports change requests

	useEdge           bool                       // GET /projects/{id}/ use_edge_identities
	coreIdentities    map[string]int             // identifier -> identity id
	coreOverrides     map[int]map[int]*fakeFS    // identity id -> feature id -> state
	edgeOverrides     map[string]map[int]*fakeFS // identifier -> feature id -> state
	nextFSID          int
	lastIdentityWrite map[string]any // last core identity FS create/update body
	lastEdgeWrite     map[string]any // last edge identifier PUT body
	lastEdgeDelete    map[string]any // last edge identifier DELETE body

	segments        map[int]map[string]any // segment id -> segment
	nextSegmentID   int
	lastSegmentBody map[string]any // last segment create/update body

	featureSegments map[string][]map[string]any // feature id -> feature-segment rows (priority order)
	featureStates   map[string][]map[string]any // feature id -> admin featurestates rows

	// The SDK API surface `flagsmith evaluate` reads. sdkEnvFlags is keyed by
	// environment key — an unrecognised key gets a 401, as the real SDK API
	// does; sdkIdentityFlags overrides it per identifier ("" is the anonymous
	// identity), so an identity evaluation can be told apart from the
	// environment defaults.
	sdkEnvFlags      map[string][]map[string]any
	sdkIdentityFlags map[string][]map[string]any
	lastIdentify     map[string]any // last POST /api/v1/identities/ body
	sdkUserAgents    []string       // User-Agent of every SDK API request
	sdkKeys          []string       // X-Environment-Key of every SDK API request
	sdkStatus        int            // when non-zero, the SDK endpoints answer with it
	sdkDelay         time.Duration  // artificial latency for the SDK endpoints

	nextFeatureID   int
	lastFeatureBody map[string]any // last feature create/update body
	nextMVID        int
	lastMVBody      map[string]any // last mv-options create/update body
	lastOrgBody     map[string]any // last organisation create/update body
	lastProjectBody map[string]any // last project create/update body
	nextOrgID       int
	lastEnvBody     map[string]any              // last environment create/update/clone body
	serverKeys      map[string][]map[string]any // env api_key -> server-side keys
	nextServerKeyID int
	lastServerKey   map[string]any // last api-keys create body
}

// envByAPIKey finds a stored environment by its client-side key, returning its
// project key too (caller holds the lock).
func (f *fakeInstance) envByAPIKey(key string) (string, map[string]any) {
	for proj, list := range f.envs {
		for _, e := range list {
			if e["api_key"] == key {
				return proj, e
			}
		}
	}
	return "", nil
}

func (f *fakeInstance) orgByID(id int) map[string]any {
	for _, o := range f.orgs {
		if o["id"] == id {
			return o
		}
	}
	return nil
}

// projectByID finds a stored project across all orgs (caller holds the lock).
func (f *fakeInstance) projectByID(id int) map[string]any {
	for _, list := range f.projects {
		for _, p := range list {
			if p["id"] == id {
				return p
			}
		}
	}
	return nil
}

// featureByID finds a stored feature item by id (caller holds the lock).
func (f *fakeInstance) featureByID(project string, id int) map[string]any {
	for _, it := range f.features[project] {
		if it["id"] == id {
			return it
		}
	}
	return nil
}

// fakeFS is a stored identity feature-state in the fake backend.
type fakeFS struct {
	id      int
	enabled bool
	value   any
}

func newFakeInstance(t *testing.T) *fakeInstance {
	t.Helper()
	f := &fakeInstance{
		orgs: []map[string]any{{"id": 3, "name": "Acme"}},
		projects: map[string][]map[string]any{
			"3": {{"id": 101, "name": "acme-api", "organisation": 3}},
		},
		envs: map[string][]map[string]any{
			"101": {
				{"id": 1, "name": "Development", "api_key": "WqXhZk8sVY3dGgTqZ9pJmN"},
				{"id": 2, "name": "Production", "api_key": "K2mVsGdXhZ8kQqZ9pJmNbJ"},
			},
			"12345": {
				{"id": 3, "name": "Development", "api_key": "WqXhZk8sVY3dGgTqZ9pJmN"},
			},
		},
		features:       map[string][]map[string]any{"101": defaultFeatures()},
		coreIdentities: map[string]int{"user-1": 501},
		coreOverrides:  map[int]map[int]*fakeFS{},
		edgeOverrides:  map[string]map[int]*fakeFS{},
		nextFSID:       9000,
		segments: map[int]map[string]any{
			42: {
				"id": 42, "name": "us-adults", "description": "Users in the US aged 18+", "feature": nil,
				"rules": []any{map[string]any{"type": "ALL", "rules": []any{
					map[string]any{"type": "ANY", "conditions": []any{
						map[string]any{"property": "country", "operator": "IN", "value": `["US","CA"]`},
						map[string]any{"property": "age", "operator": "GREATER_THAN_INCLUSIVE", "value": "18"},
					}},
				}}},
			},
			57: {
				"id": 57, "name": "beta-optin", "description": "Opted into the beta", "feature": nil,
				"rules": []any{map[string]any{"type": "ALL", "conditions": []any{
					map[string]any{"property": "beta", "operator": "IS_SET", "value": nil},
				}}},
			},
			58: {
				"id": 58, "name": "beta-cohort", "description": "Beta cohort for checkout-v2", "feature": 2,
				"rules": []any{map[string]any{"type": "ALL", "conditions": []any{
					map[string]any{"property": "beta", "operator": "IS_SET", "value": nil},
				}}},
			},
		},
		sdkEnvFlags: map[string][]map[string]any{
			"WqXhZk8sVY3dGgTqZ9pJmN": sdkFlagsFrom(defaultFeatures()),
		},
		sdkIdentityFlags: map[string][]map[string]any{},
		nextSegmentID:    100,
		nextFeatureID:    900,
		nextMVID:         300,
		nextOrgID:        20,
		serverKeys:       map[string][]map[string]any{},
		nextServerKeyID:  500,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{
			"issuer":                 f.srv.URL,
			"authorization_endpoint": f.srv.URL + "/oauth/authorize/",
			"token_endpoint":         f.srv.URL + "/o/token/",
			"revocation_endpoint":    f.srv.URL + "/o/revoke_token/",
		})
	})
	mux.HandleFunc("POST /o/token/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.tokenPosts++
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  oauthAccess,
			"refresh_token": "cmd-refresh",
			"expires_in":    900,
			"scope":         auth.Scope,
			"token_type":    "Bearer",
		})
	})
	mux.HandleFunc("POST /o/revoke_token/", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		f.mu.Lock()
		f.revoked = append(f.revoked, r.PostForm)
		f.mu.Unlock()
	})
	mux.HandleFunc("GET /api/v1/auth/users/me/", func(w http.ResponseWriter, r *http.Request) {
		a := r.Header.Get("Authorization")
		if a != "Bearer "+oauthAccess && a != "Bearer "+bearerToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"email": "kim@example.com", "uuid": "u-1"})
	})
	authorized := func(r *http.Request) bool {
		a := r.Header.Get("Authorization")
		return a == "Api-Key "+masterKey || a == "Bearer "+oauthAccess || a == "Bearer "+bearerToken
	}
	mux.HandleFunc("GET /api/v1/organisations/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.orgListCalls++
		orgs := f.orgs
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"count": len(orgs), "results": orgs})
	})
	mux.HandleFunc("GET /api/v1/projects/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		var projects []map[string]any
		if org := r.URL.Query().Get("organisation"); org != "" {
			projects = f.projects[org]
		} else {
			for _, list := range f.projects {
				projects = append(projects, list...)
			}
		}
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"count": len(projects), "results": projects})
	})
	mux.HandleFunc("POST /api/v1/projects/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		name, _ := body["name"].(string)
		f.mu.Lock()
		f.lastProjectBody = body
		f.created = append(f.created, name)
		proj := map[string]any{"id": 999, "name": name}
		if org, ok := body["organisation"].(float64); ok {
			proj["organisation"] = int(org)
			f.projects[strconv.Itoa(int(org))] = append(f.projects[strconv.Itoa(int(org))], proj)
		}
		if f.envs["999"] == nil {
			f.envs["999"] = []map[string]any{} // created projects start empty
		}
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(proj)
	})
	mux.HandleFunc("GET /api/v1/environments/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.envListCalls++
		f.mu.Unlock()
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		envs, known := f.envs[r.URL.Query().Get("project")]
		f.mu.Unlock()
		if !known {
			w.WriteHeader(http.StatusForbidden) // no access to this project
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"count": len(envs), "results": envs})
	})
	mux.HandleFunc("POST /api/v1/environments/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		name, _ := body["name"].(string)
		f.mu.Lock()
		f.lastEnvBody = body
		f.createdEnvs = append(f.createdEnvs, name)
		env := map[string]any{"id": 42, "name": name, "api_key": "createdEnvKey00000000"}
		for k, v := range body {
			env[k] = v
		}
		env["api_key"] = "createdEnvKey00000000"
		if proj, ok := body["project"].(float64); ok {
			key := strconv.Itoa(int(proj))
			f.envs[key] = append(f.envs[key], env)
		}
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(env)
	})
	mux.HandleFunc("GET /api/v1/environments/{api_key}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.envGetCalls++
		_, env := f.envByAPIKey(r.PathValue("api_key"))
		f.mu.Unlock()
		if env == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(env)
	})
	mux.HandleFunc("PATCH /api/v1/environments/{api_key}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.lastEnvBody = body
		_, env := f.envByAPIKey(r.PathValue("api_key"))
		if env != nil {
			for k, v := range body {
				env[k] = v
			}
		}
		f.mu.Unlock()
		json.NewEncoder(w).Encode(env)
	})
	mux.HandleFunc("DELETE /api/v1/environments/{api_key}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		key := r.PathValue("api_key")
		f.mu.Lock()
		for proj, list := range f.envs {
			kept := list[:0:0]
			for _, e := range list {
				if e["api_key"] != key {
					kept = append(kept, e)
				}
			}
			f.envs[proj] = kept
		}
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/v1/environments/{api_key}/document/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"api_key": r.PathValue("api_key"),
			"feature_states": []any{
				map[string]any{"feature": map[string]any{"name": "onboarding"}},
				map[string]any{"feature": map[string]any{"name": "checkout"}},
			},
		})
	})
	// Server-side SDK keys sub-resource.
	mux.HandleFunc("GET /api/v1/environments/{api_key}/api-keys/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		keys := f.serverKeys[r.PathValue("api_key")]
		f.mu.Unlock()
		json.NewEncoder(w).Encode(keys) // bare array (pagination_class = None)
	})
	mux.HandleFunc("POST /api/v1/environments/{api_key}/api-keys/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		env := r.PathValue("api_key")
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.lastServerKey = body
		f.nextServerKeyID++
		key := map[string]any{
			"id": f.nextServerKeyID, "name": body["name"], "active": true,
			"key": "ser.mintedKey000000000", "created_at": "2026-07-16T00:00:00Z",
		}
		f.serverKeys[env] = append(f.serverKeys[env], key)
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(key)
	})
	mux.HandleFunc("DELETE /api/v1/environments/{api_key}/api-keys/{id}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		env := r.PathValue("api_key")
		id, _ := strconv.Atoi(r.PathValue("id"))
		f.mu.Lock()
		kept := []map[string]any{}
		for _, k := range f.serverKeys[env] {
			if k["id"] != id {
				kept = append(kept, k)
			}
		}
		f.serverKeys[env] = kept
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/v1/environments/{api_key}/clone/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.lastEnvBody = body
		proj, src := f.envByAPIKey(r.PathValue("api_key"))
		name, _ := body["name"].(string)
		clone := map[string]any{"id": 77, "name": name, "api_key": "clonedEnvKey000000000"}
		if src != nil {
			clone["project"] = src["project"]
			f.envs[proj] = append(f.envs[proj], clone)
		}
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(clone)
	})
	mux.HandleFunc("GET /version/", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"image_tag": "2.262.0", "package_versions": map[string]string{".": "2.262.0"},
		})
	})
	mux.HandleFunc("GET /api/v1/projects/{project}/features/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.lastFeatEnv = r.URL.Query().Get("environment")
		f.lastFeatSeg = r.URL.Query().Get("segment")
		f.lastFeatArch = r.URL.Query().Get("is_archived")
		f.lastFeatSearch = r.URL.Query().Get("search")
		f.featListCalls++
		items := f.features[r.PathValue("project")]
		// Like the backend, search is a case-insensitive contains match on the
		// name — deliberately broader than the exact match the CLI wants, so
		// tests exercise the client-side narrowing.
		if search := r.URL.Query().Get("search"); search != "" {
			filtered := []map[string]any{}
			for _, it := range items {
				name, _ := it["name"].(string)
				if strings.Contains(strings.ToLower(name), strings.ToLower(search)) {
					filtered = append(filtered, it)
				}
			}
			items = filtered
		}
		if arch := r.URL.Query().Get("is_archived"); arch != "" {
			want := arch == "true"
			filtered := []map[string]any{}
			for _, it := range items {
				a, _ := it["is_archived"].(bool)
				if a == want {
					filtered = append(filtered, it)
				}
			}
			items = filtered
		}
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{
			"count": len(items), "next": nil, "previous": nil, "results": items,
		})
	})
	// Deleting one segment's override, which answers with the whole flag as the
	// writes do.
	mux.HandleFunc("DELETE /api/__future__/environments/{env}/features/{feature}/segment-overrides/{segment}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		old := f.oldInstance
		f.mu.Unlock()
		if old {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, "<h1>Not Found</h1>")
			return
		}
		f.mu.Lock()
		gated := f.workflowGated
		f.mu.Unlock()
		if gated {
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]any{
				"detail": "Cannot update flags in an environment with change requests enabled.",
				"code":   "change_requests_enabled",
			})
			return
		}
		featureKey, segment := r.PathValue("feature"), r.PathValue("segment")
		segmentID, _ := strconv.Atoi(segment)
		f.mu.Lock()
		defer f.mu.Unlock()
		item := f.featureItem(featureKey)
		if item == nil || f.overrideRow(featureKey, segmentID) == nil {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"detail": "Segment override not found."})
			return
		}
		f.deletedSegment = segmentID
		keep := map[int]bool{}
		for _, row := range f.featureSegments[featureKey] {
			if id, _ := row["segment"].(int); id != segmentID {
				keep[id] = true
			}
		}
		f.deleteOverridesExcept(featureKey, item, keep)
		json.NewEncoder(w).Encode(f.flagStateResponse(featureKey, item))
	})
	// update-flag: PATCH writes only the properties it carries.
	for _, method := range []string{http.MethodPatch} {
		mux.HandleFunc(method+" /api/__future__/environments/{env}/features/{feature}/", func(w http.ResponseWriter, r *http.Request) {
			if !authorized(r) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			f.mu.Lock()
			old := f.oldInstance
			f.mu.Unlock()
			if old {
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, "<h1>Not Found</h1>")
				return
			}
			f.mu.Lock()
			gated := f.workflowGated
			f.mu.Unlock()
			if gated {
				w.WriteHeader(http.StatusConflict)
				json.NewEncoder(w).Encode(map[string]any{
					"detail": "Cannot update flags in an environment with change requests enabled.",
					"code":   "change_requests_enabled",
				})
				return
			}
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			f.updateCalls++
			f.lastUpdate = body
			f.lastUpdateVerb = r.Method
			f.lastUpdateFeat = r.PathValue("feature")
			resp := f.applyFlagUpdate(r.PathValue("feature"), r.Method == http.MethodPut, body)
			f.mu.Unlock()
			json.NewEncoder(w).Encode(resp)
		})
	}
	// Project retrieve — carries use_edge_identities.
	mux.HandleFunc("GET /api/v1/projects/{project}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		id, _ := strconv.Atoi(r.PathValue("project"))
		f.mu.Lock()
		f.projGetCalls++
		resp := map[string]any{"id": id, "name": "acme-api", "organisation": 3}
		if p := f.projectByID(id); p != nil {
			resp = map[string]any{}
			for k, v := range p {
				resp[k] = v
			}
		}
		resp["use_edge_identities"] = f.useEdge
		f.mu.Unlock()
		json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("PATCH /api/v1/projects/{project}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		id, _ := strconv.Atoi(r.PathValue("project"))
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.lastProjectBody = body
		p := f.projectByID(id)
		if p != nil {
			for k, v := range body {
				p[k] = v
			}
		}
		f.mu.Unlock()
		json.NewEncoder(w).Encode(p)
	})
	mux.HandleFunc("DELETE /api/v1/projects/{project}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		id, _ := strconv.Atoi(r.PathValue("project"))
		f.mu.Lock()
		for org, list := range f.projects {
			kept := list[:0:0]
			for _, p := range list {
				if p["id"] != id {
					kept = append(kept, p)
				}
			}
			f.projects[org] = kept
		}
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	// Core identities: identifier lookup and create.
	mux.HandleFunc("GET /api/v1/environments/{env}/identities/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		q := strings.Trim(r.URL.Query().Get("q"), `"`)
		f.mu.Lock()
		f.idLookupCalls++
		var results []map[string]any
		if id, ok := f.coreIdentities[q]; ok {
			results = append(results, map[string]any{"id": id, "identifier": q})
		}
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"count": len(results), "results": results})
	})
	mux.HandleFunc("POST /api/v1/environments/{env}/identities/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		ident, _ := body["identifier"].(string)
		f.mu.Lock()
		id := 700 + len(f.coreIdentities)
		f.coreIdentities[ident] = id
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"id": id, "identifier": ident})
	})
	// Core identity feature-states: list, create, update, delete.
	mux.HandleFunc("GET /api/v1/environments/{env}/identities/{id}/featurestates/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		idID, _ := strconv.Atoi(r.PathValue("id"))
		fid, _ := strconv.Atoi(r.URL.Query().Get("feature"))
		f.mu.Lock()
		var results []map[string]any
		if fs := f.coreOverrides[idID][fid]; fs != nil {
			results = append(results, map[string]any{"id": fs.id, "enabled": fs.enabled, "feature_state_value": fs.value, "feature": fid})
		}
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"count": len(results), "results": results})
	})
	mux.HandleFunc("POST /api/v1/environments/{env}/identities/{id}/featurestates/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		idID, _ := strconv.Atoi(r.PathValue("id"))
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		fid := int(body["feature"].(float64))
		en, _ := body["enabled"].(bool)
		f.mu.Lock()
		f.lastIdentityWrite = body
		if f.coreOverrides[idID] == nil {
			f.coreOverrides[idID] = map[int]*fakeFS{}
		}
		f.nextFSID++
		f.coreOverrides[idID][fid] = &fakeFS{id: f.nextFSID, enabled: en, value: body["feature_state_value"]}
		id := f.nextFSID
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"id": id})
	})
	mux.HandleFunc("PUT /api/v1/environments/{env}/identities/{id}/featurestates/{fsid}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		idID, _ := strconv.Atoi(r.PathValue("id"))
		fsID, _ := strconv.Atoi(r.PathValue("fsid"))
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		en, _ := body["enabled"].(bool)
		f.mu.Lock()
		f.lastIdentityWrite = body
		for _, fs := range f.coreOverrides[idID] {
			if fs.id == fsID {
				fs.enabled = en
				fs.value = body["feature_state_value"]
			}
		}
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"id": fsID})
	})
	mux.HandleFunc("DELETE /api/v1/environments/{env}/identities/{id}/featurestates/{fsid}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		idID, _ := strconv.Atoi(r.PathValue("id"))
		fsID, _ := strconv.Atoi(r.PathValue("fsid"))
		f.mu.Lock()
		for fid, fs := range f.coreOverrides[idID] {
			if fs.id == fsID {
				delete(f.coreOverrides[idID], fid)
			}
		}
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	// Edge identities: uuid lookup and per-uuid feature-states (read).
	mux.HandleFunc("GET /api/v1/environments/{env}/edge-identities/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		q := strings.Trim(r.URL.Query().Get("q"), `"`)
		f.mu.Lock()
		f.edgeLookups++
		var results []map[string]any
		if _, ok := f.edgeOverrides[q]; ok {
			results = append(results, map[string]any{"identity_uuid": "uuid-" + q, "identifier": q})
		}
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"count": len(results), "results": results})
	})
	mux.HandleFunc("GET /api/v1/environments/{env}/edge-identities/{uuid}/edge-featurestates/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		identifier := strings.TrimPrefix(r.PathValue("uuid"), "uuid-")
		fid, _ := strconv.Atoi(r.URL.Query().Get("feature"))
		f.mu.Lock()
		var results []map[string]any
		if fs := f.edgeOverrides[identifier][fid]; fs != nil {
			results = append(results, map[string]any{"enabled": fs.enabled, "feature_state_value": fs.value, "feature": fid, "featurestate_uuid": "fsu"})
		}
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"count": len(results), "results": results})
	})
	// Edge identifier-based feature-states (note the double environments, no slash).
	mux.HandleFunc("PUT /api/v1/environments/environments/{env}/edge-identities-featurestates", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		ident, _ := body["identifier"].(string)
		fid := int(body["feature"].(float64))
		en, _ := body["enabled"].(bool)
		f.mu.Lock()
		f.lastEdgeWrite = body
		if f.edgeOverrides[ident] == nil {
			f.edgeOverrides[ident] = map[int]*fakeFS{}
		}
		f.edgeOverrides[ident][fid] = &fakeFS{enabled: en, value: body["feature_state_value"]}
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"feature": fid, "enabled": en, "feature_state_value": body["feature_state_value"]})
	})
	mux.HandleFunc("DELETE /api/v1/environments/environments/{env}/edge-identities-featurestates", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		ident, _ := body["identifier"].(string)
		f.mu.Lock()
		f.lastEdgeDelete = body
		if fv, ok := body["feature"].(float64); ok {
			delete(f.edgeOverrides[ident], int(fv))
		}
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	// Organisation CRUD (the list route handles GET /organisations/).
	mux.HandleFunc("GET /api/v1/organisations/{id}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		id, _ := strconv.Atoi(r.PathValue("id"))
		f.mu.Lock()
		o := f.orgByID(id)
		f.mu.Unlock()
		if o == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(o)
	})
	mux.HandleFunc("POST /api/v1/organisations/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.lastOrgBody = body
		f.nextOrgID++
		body["id"] = f.nextOrgID
		f.orgs = append(f.orgs, body)
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(body)
	})
	mux.HandleFunc("PATCH /api/v1/organisations/{id}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		id, _ := strconv.Atoi(r.PathValue("id"))
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.lastOrgBody = body
		o := f.orgByID(id)
		if o != nil {
			for k, v := range body {
				o[k] = v
			}
		}
		f.mu.Unlock()
		json.NewEncoder(w).Encode(o)
	})
	mux.HandleFunc("DELETE /api/v1/organisations/{id}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		id, _ := strconv.Atoi(r.PathValue("id"))
		f.mu.Lock()
		kept := f.orgs[:0:0]
		for _, o := range f.orgs {
			if o["id"] != id {
				kept = append(kept, o)
			}
		}
		f.orgs = kept
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	// Feature retrieve (feature CRUD; the list route is shared with flags).
	mux.HandleFunc("GET /api/v1/projects/{project}/features/{id}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		id, _ := strconv.Atoi(r.PathValue("id"))
		f.mu.Lock()
		var found map[string]any
		for _, it := range f.features[r.PathValue("project")] {
			if it["id"] == id {
				found = it
				break
			}
		}
		f.mu.Unlock()
		if found == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(found)
	})
	// Feature create/update/delete.
	mux.HandleFunc("POST /api/v1/projects/{project}/features/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		project := r.PathValue("project")
		f.mu.Lock()
		f.lastFeatureBody = body
		f.nextFeatureID++
		body["id"] = f.nextFeatureID
		f.features[project] = append(f.features[project], body)
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(body)
	})
	mux.HandleFunc("PATCH /api/v1/projects/{project}/features/{id}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		id, _ := strconv.Atoi(r.PathValue("id"))
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.lastFeatureBody = body
		var found map[string]any
		for _, it := range f.features[r.PathValue("project")] {
			if it["id"] == id {
				for k, v := range body {
					it[k] = v
				}
				found = it
			}
		}
		f.mu.Unlock()
		if found == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(found)
	})
	mux.HandleFunc("DELETE /api/v1/projects/{project}/features/{id}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		id, _ := strconv.Atoi(r.PathValue("id"))
		project := r.PathValue("project")
		f.mu.Lock()
		kept := f.features[project][:0:0]
		for _, it := range f.features[project] {
			if it["id"] != id {
				kept = append(kept, it)
			}
		}
		f.features[project] = kept
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	// Multivariate options sub-resource.
	mux.HandleFunc("POST /api/v1/projects/{project}/features/{feature}/mv-options/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fid, _ := strconv.Atoi(r.PathValue("feature"))
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.lastMVBody = body
		f.nextMVID++
		body["id"] = f.nextMVID
		if feat := f.featureByID(r.PathValue("project"), fid); feat != nil {
			opts, _ := feat["multivariate_options"].([]any)
			feat["multivariate_options"] = append(opts, body)
		}
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(body)
	})
	mux.HandleFunc("PATCH /api/v1/projects/{project}/features/{feature}/mv-options/{id}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fid, _ := strconv.Atoi(r.PathValue("feature"))
		oid, _ := strconv.Atoi(r.PathValue("id"))
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.lastMVBody = body
		var found map[string]any
		if feat := f.featureByID(r.PathValue("project"), fid); feat != nil {
			for _, o := range feat["multivariate_options"].([]any) {
				om := o.(map[string]any)
				if om["id"] == oid {
					for k, v := range body {
						om[k] = v
					}
					found = om
				}
			}
		}
		f.mu.Unlock()
		json.NewEncoder(w).Encode(found)
	})
	mux.HandleFunc("DELETE /api/v1/projects/{project}/features/{feature}/mv-options/{id}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fid, _ := strconv.Atoi(r.PathValue("feature"))
		oid, _ := strconv.Atoi(r.PathValue("id"))
		f.mu.Lock()
		if feat := f.featureByID(r.PathValue("project"), fid); feat != nil {
			opts, _ := feat["multivariate_options"].([]any)
			kept := []any{}
			for _, o := range opts {
				if o.(map[string]any)["id"] != oid {
					kept = append(kept, o)
				}
			}
			feat["multivariate_options"] = kept
		}
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	// Segments: list, retrieve, create, update, delete.
	mux.HandleFunc("GET /api/v1/projects/{project}/segments/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		include := r.URL.Query().Get("include_feature_specific") == "true"
		f.mu.Lock()
		f.segListCalls++
		results := []map[string]any{}
		for _, s := range f.segments {
			if !include && s["feature"] != nil {
				continue
			}
			results = append(results, s)
		}
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"count": len(results), "results": results})
	})
	mux.HandleFunc("POST /api/v1/projects/{project}/segments/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.lastSegmentBody = body
		f.nextSegmentID++
		id := f.nextSegmentID
		body["id"] = id
		f.segments[id] = body
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(body)
	})
	mux.HandleFunc("GET /api/v1/projects/{project}/segments/{id}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		id, _ := strconv.Atoi(r.PathValue("id"))
		f.mu.Lock()
		s := f.segments[id]
		f.mu.Unlock()
		if s == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(s)
	})
	mux.HandleFunc("PUT /api/v1/projects/{project}/segments/{id}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		id, _ := strconv.Atoi(r.PathValue("id"))
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.lastSegmentBody = body
		body["id"] = id
		f.segments[id] = body
		f.mu.Unlock()
		json.NewEncoder(w).Encode(body)
	})
	mux.HandleFunc("DELETE /api/v1/projects/{project}/segments/{id}/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		id, _ := strconv.Atoi(r.PathValue("id"))
		f.mu.Lock()
		delete(f.segments, id)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	// feature-segments lists a feature's segment overrides (priority + segment
	// name metadata), ordered by priority, for one environment.
	mux.HandleFunc("GET /api/v1/features/feature-segments/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("environment") == "" || r.URL.Query().Get("feature") == "" {
			w.WriteHeader(http.StatusBadRequest) // both are required upstream
			return
		}
		f.mu.Lock()
		f.fsListCalls++
		f.fsInFlight++
		if f.fsInFlight > f.fsPeak {
			f.fsPeak = f.fsInFlight
		}
		delay := f.fsDelay
		rows := f.featureSegments[r.URL.Query().Get("feature")]
		f.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		f.mu.Lock()
		f.fsInFlight--
		f.mu.Unlock()
		if rows == nil {
			rows = []map[string]any{}
		}
		json.NewEncoder(w).Encode(map[string]any{"count": len(rows), "results": rows})
	})
	// featurestates lists a feature's states in one environment (the default
	// plus one row per segment override), with the typed value wire form.
	mux.HandleFunc("GET /api/v1/features/featurestates/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("environment") == "" {
			w.WriteHeader(http.StatusBadRequest) // required upstream
			return
		}
		f.mu.Lock()
		f.stListCalls++
		rows := f.featureStates[r.URL.Query().Get("feature")]
		f.mu.Unlock()
		if rows == nil {
			rows = []map[string]any{}
		}
		json.NewEncoder(w).Encode(map[string]any{"count": len(rows), "results": rows})
	})
	// The environment featurestates list with ?anyIdentity= is how core
	// identity overrides for one feature are enumerated.
	mux.HandleFunc("GET /api/v1/environments/{env}/featurestates/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("anyIdentity") == "" {
			w.WriteHeader(http.StatusBadRequest) // the CLI only uses the identity mode
			return
		}
		featureID, _ := strconv.Atoi(r.URL.Query().Get("feature"))
		f.mu.Lock()
		identifiers := make([]string, 0, len(f.coreIdentities))
		for identifier := range f.coreIdentities {
			identifiers = append(identifiers, identifier)
		}
		sort.Strings(identifiers)
		results := []map[string]any{}
		for _, identifier := range identifiers {
			id := f.coreIdentities[identifier]
			if fs := f.coreOverrides[id][featureID]; fs != nil {
				results = append(results, map[string]any{
					"id": fs.id, "enabled": fs.enabled, "feature_state_value": fs.value,
					"identity": map[string]any{"id": id, "identifier": identifier},
					"feature":  featureID,
				})
			}
		}
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"count": len(results), "results": results})
	})
	// Edge identity overrides: no trailing slash, no pagination.
	mux.HandleFunc("GET /api/v1/environments/{env}/edge-identity-overrides", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		featureID, _ := strconv.Atoi(r.URL.Query().Get("feature"))
		f.mu.Lock()
		identifiers := make([]string, 0, len(f.edgeOverrides))
		for identifier := range f.edgeOverrides {
			identifiers = append(identifiers, identifier)
		}
		sort.Strings(identifiers)
		results := []map[string]any{}
		for _, identifier := range identifiers {
			if fs := f.edgeOverrides[identifier][featureID]; fs != nil {
				results = append(results, map[string]any{
					"identifier": identifier,
					"feature_state": map[string]any{
						"enabled": fs.enabled, "feature_state_value": fs.value, "feature": featureID,
					},
				})
			}
		}
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"results": results})
	})
	// The SDK API: the two endpoints the Flagsmith SDK evaluates flags over.
	mux.HandleFunc("GET /api/v1/flags/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.sdkUserAgents = append(f.sdkUserAgents, r.Header.Get("User-Agent"))
		f.sdkKeys = append(f.sdkKeys, r.Header.Get("X-Environment-Key"))
		status, flags, delay := f.sdkStatus, f.sdkEnvFlags[r.Header.Get("X-Environment-Key")], f.sdkDelay
		f.mu.Unlock()
		time.Sleep(delay)
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		if flags == nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode(flags)
	})
	mux.HandleFunc("POST /api/v1/identities/", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		identifier, _ := body["identifier"].(string)
		f.mu.Lock()
		f.sdkUserAgents = append(f.sdkUserAgents, r.Header.Get("User-Agent"))
		f.sdkKeys = append(f.sdkKeys, r.Header.Get("X-Environment-Key"))
		f.lastIdentify = body
		status, flags, delay := f.sdkStatus, f.sdkEnvFlags[r.Header.Get("X-Environment-Key")], f.sdkDelay
		if override, ok := f.sdkIdentityFlags[identifier]; ok {
			flags = override
		}
		f.mu.Unlock()
		time.Sleep(delay)
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		if flags == nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"identifier": identifier, "traits": body["traits"], "flags": flags,
		})
	})
	// echo reflects the request back, for exercising `flagsmith api`.
	mux.HandleFunc("/api/v1/echo/", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) && r.Header.Get("X-Environment-Key") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		json.NewEncoder(w).Encode(map[string]any{
			"method":        r.Method,
			"path":          r.URL.Path,
			"query":         r.URL.RawQuery,
			"authorization": r.Header.Get("Authorization"),
			"envkey":        r.Header.Get("X-Environment-Key"),
			"content_type":  r.Header.Get("Content-Type"),
			"custom":        r.Header.Get("X-Custom"),
			"body":          string(body),
		})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// applyFlagUpdate mutates the stored feature to reflect an update-flag body, so
// a re-fetch after the mutation sees the new state, and returns the flag's
// resulting state in the environment as the endpoint reports it. replace models
// PUT: a property the body carries is written in full, so anything it leaves
// out is reset, and an override missing from the list is deleted. Called under
// lock.
func (f *fakeInstance) applyFlagUpdate(featureKey string, replace bool, body map[string]any) map[string]any {
	item := f.featureItem(featureKey)
	if item == nil {
		return map[string]any{}
	}
	if def, ok := body["environment_default"].(map[string]any); ok {
		f.writeScope(ensureMap(item, "environment_feature_state"), f.stateRow(featureKey, 0), def, replace)
	}
	if overrides, ok := body["segment_overrides"].([]any); ok {
		written := map[int]bool{}
		for _, o := range overrides {
			ov, _ := o.(map[string]any)
			segment := wireSegmentID(ov)
			written[segment] = true
			row := f.ensureFeatureSegment(featureKey, segment)
			if priority, ok := ov["priority"].(float64); ok {
				row["priority"] = int(priority)
			}
			stateID, _ := row["id"].(int)
			// The fake keeps one segment_feature_state per feature: it is only
			// ever read back through the features list's ?segment= filter.
			f.writeScope(ensureMap(item, "segment_feature_state"), f.stateRow(featureKey, stateID), ov, replace)
		}
		if replace {
			f.deleteOverridesExcept(featureKey, item, written)
		}
		f.sortOverrides(featureKey)
	}
	return f.flagStateResponse(featureKey, item)
}

// writeScope applies one scope's requested state to the features-list view of
// it and, when the test registered one, to its featurestates row — the only
// place a scope's variant weights live.
func (f *fakeInstance) writeScope(view, row, in map[string]any, replace bool) {
	if enabled, ok := in["enabled"].(bool); ok {
		view["enabled"] = enabled
		if row != nil {
			row["enabled"] = enabled
		}
	} else if replace {
		view["enabled"] = false
		if row != nil {
			row["enabled"] = false
		}
	}
	if value, ok := in["value"].(map[string]any); ok {
		view["feature_state_value"] = scalarFromWire(value)
		if row != nil {
			row["feature_state_value"] = typedFromWire(value)
		}
	} else if replace {
		view["feature_state_value"] = nil
		if row != nil {
			row["feature_state_value"] = typedFromWire(nil)
		}
	}
	if row == nil {
		return
	}
	if variants, ok := in["variants"].([]any); ok {
		row["multivariate_feature_state_values"] = allocationsFromWire(variants)
	} else if replace {
		row["multivariate_feature_state_values"] = []map[string]any{}
	}
}

// flagStateResponse is the flag's whole state in the environment: the default,
// plus one entry per surviving segment override in priority order.
func (f *fakeInstance) flagStateResponse(featureKey string, item map[string]any) map[string]any {
	view, _ := item["environment_feature_state"].(map[string]any)
	enabled, _ := view["enabled"].(bool)
	overrides := []map[string]any{}
	for _, fs := range f.featureSegments[featureKey] {
		stateID, _ := fs["id"].(int)
		segment, _ := fs["segment"].(int)
		priority, _ := fs["priority"].(int)
		// Without a registered featurestates row the fake has only the single
		// segment_feature_state to report the override from.
		ovEnabled, ovValue := false, any(nil)
		if seg, ok := item["segment_feature_state"].(map[string]any); ok {
			ovEnabled, _ = seg["enabled"].(bool)
			ovValue = seg["feature_state_value"]
		}
		row := f.stateRow(featureKey, stateID)
		if row != nil {
			ovEnabled, _ = row["enabled"].(bool)
			typed, _ := row["feature_state_value"].(map[string]any)
			ovValue = scalarFromTyped(typed)
		}
		overrides = append(overrides, map[string]any{
			"segment":  map[string]any{"id": segment},
			"priority": priority,
			"enabled":  ovEnabled,
			"value":    wireValue(ovValue),
			"variants": wireVariants(row),
		})
	}
	return map[string]any{
		"environment_default": map[string]any{
			"enabled":  enabled,
			"value":    wireValue(view["feature_state_value"]),
			"variants": wireVariants(f.stateRow(featureKey, 0)),
		},
		"segment_overrides": overrides,
	}
}

// featureItem finds a stored feature item by its id, as a path parameter
// spells it, across every project (caller holds the lock).
func (f *fakeInstance) featureItem(featureKey string) map[string]any {
	id, err := strconv.Atoi(featureKey)
	if err != nil {
		return nil
	}
	for _, items := range f.features {
		for _, item := range items {
			if got, _ := item["id"].(int); got == id {
				return item
			}
		}
	}
	return nil
}

// overrideRow returns the feature-segment row for one segment, or nil.
func (f *fakeInstance) overrideRow(featureKey string, segmentID int) map[string]any {
	for _, row := range f.featureSegments[featureKey] {
		if id, _ := row["segment"].(int); id == segmentID {
			return row
		}
	}
	return nil
}

// stateRow returns the registered featurestates row for one scope — the
// environment default for stateID 0, otherwise the override linked by that
// feature-segment id — or nil when the test registered none.
func (f *fakeInstance) stateRow(featureKey string, stateID int) map[string]any {
	for _, row := range f.featureStates[featureKey] {
		link, ok := row["feature_segment"].(int)
		if !ok && stateID == 0 {
			return row
		}
		if ok && link == stateID {
			return row
		}
	}
	return nil
}

// ensureFeatureSegment returns the feature-segment row for a segment, adding
// one for an override that doesn't exist yet.
func (f *fakeInstance) ensureFeatureSegment(featureKey string, segment int) map[string]any {
	for _, row := range f.featureSegments[featureKey] {
		if got, _ := row["segment"].(int); got == segment {
			return row
		}
	}
	if f.featureSegments == nil {
		f.featureSegments = map[string][]map[string]any{}
	}
	row := map[string]any{
		"id": 9000 + segment, "segment": segment, "segment_name": "",
		"priority": len(f.featureSegments[featureKey]),
	}
	f.featureSegments[featureKey] = append(f.featureSegments[featureKey], row)
	return row
}

// deleteOverridesExcept drops the overrides a replacing write left out.
func (f *fakeInstance) deleteOverridesExcept(featureKey string, item map[string]any, keep map[int]bool) {
	kept := []map[string]any{}
	for _, row := range f.featureSegments[featureKey] {
		segment, _ := row["segment"].(int)
		if keep[segment] {
			kept = append(kept, row)
			continue
		}
		stateID, _ := row["id"].(int)
		f.deleteStateRow(featureKey, stateID)
	}
	f.featureSegments[featureKey] = kept
	if len(kept) == 0 {
		delete(item, "segment_feature_state")
	}
}

func (f *fakeInstance) deleteStateRow(featureKey string, stateID int) {
	if f.featureStates[featureKey] == nil {
		return
	}
	kept := []map[string]any{}
	for _, row := range f.featureStates[featureKey] {
		if link, ok := row["feature_segment"].(int); ok && link == stateID {
			continue
		}
		kept = append(kept, row)
	}
	f.featureStates[featureKey] = kept
}

// sortOverrides keeps the feature-segment rows in priority order, as the
// endpoint returns them.
func (f *fakeInstance) sortOverrides(featureKey string) {
	rows := f.featureSegments[featureKey]
	sort.SliceStable(rows, func(a, b int) bool {
		pa, _ := rows[a]["priority"].(int)
		pb, _ := rows[b]["priority"].(int)
		return pa < pb
	})
}

// ensureMap returns a nested map on item, creating it when absent.
func ensureMap(item map[string]any, key string) map[string]any {
	nested, _ := item[key].(map[string]any)
	if nested == nil {
		nested = map[string]any{}
		item[key] = nested
	}
	return nested
}

func wireSegmentID(override map[string]any) int {
	segment, _ := override["segment"].(map[string]any)
	id, _ := segment["id"].(float64)
	return int(id)
}

// scalarFromWire turns an update-flag {type,value} into the bare scalar the
// features list would report.
func scalarFromWire(val map[string]any) any {
	t, _ := val["type"].(string)
	v, _ := val["value"].(string)
	switch t {
	case "integer":
		n, _ := strconv.Atoi(v)
		return n
	case "boolean":
		return v == "true"
	default:
		return v
	}
}

// typedFromWire turns an update-flag {type,value} into the nested typed form
// the featurestates rows carry.
func typedFromWire(val map[string]any) map[string]any {
	switch scalar := scalarFromWire(val).(type) {
	case int:
		return map[string]any{"type": "int", "integer_value": scalar}
	case bool:
		return map[string]any{"type": "bool", "boolean_value": scalar}
	default:
		return map[string]any{"type": "unicode", "string_value": scalar}
	}
}

// scalarFromTyped reads a featurestates row's typed value back as a scalar.
func scalarFromTyped(typed map[string]any) any {
	switch typed["type"] {
	case "int":
		return typed["integer_value"]
	case "bool":
		return typed["boolean_value"]
	default:
		return typed["string_value"]
	}
}

// wireValue types a scalar for an update-flag response. A feature with no value
// at all reports null.
func wireValue(scalar any) any {
	switch v := scalar.(type) {
	case nil:
		return nil
	case int:
		return map[string]any{"type": "integer", "value": strconv.Itoa(v)}
	case float64:
		return map[string]any{"type": "integer", "value": strconv.Itoa(int(v))}
	case bool:
		return map[string]any{"type": "boolean", "value": strconv.FormatBool(v)}
	default:
		return map[string]any{"type": "string", "value": fmt.Sprint(v)}
	}
}

// allocationsFromWire turns requested variants into the featurestates row's
// per-scope allocations.
func allocationsFromWire(variants []any) []map[string]any {
	allocations := make([]map[string]any, 0, len(variants))
	for _, v := range variants {
		variant, _ := v.(map[string]any)
		id, _ := variant["id"].(float64)
		weight, _ := variant["weight"].(float64)
		allocations = append(allocations, map[string]any{
			"multivariate_feature_option": int(id), "percentage_allocation": weight,
		})
	}
	return allocations
}

// wireVariants reports a scope's allocations the way the update-flag response
// does. A scope with none — every standard feature — reports an empty list.
func wireVariants(row map[string]any) []map[string]any {
	variants := []map[string]any{}
	if row == nil {
		return variants
	}
	for _, a := range allocationRows(row) {
		variants = append(variants, map[string]any{
			"id":     int(number(a["multivariate_feature_option"])),
			"weight": number(a["percentage_allocation"]),
		})
	}
	return variants
}

// allocationRows reads a featurestates row's allocations, whether they were
// registered by a test or written by an update.
func allocationRows(row map[string]any) []map[string]any {
	switch allocations := row["multivariate_feature_state_values"].(type) {
	case []map[string]any:
		return allocations
	case []any:
		rows := make([]map[string]any, 0, len(allocations))
		for _, a := range allocations {
			if row, ok := a.(map[string]any); ok {
				rows = append(rows, row)
			}
		}
		return rows
	}
	return nil
}

// number reads a JSON-ish number written as any of Go's numeric types.
func number(v any) float64 {
	switch n := v.(type) {
	case int:
		return float64(n)
	case float64:
		return n
	}
	return 0
}

func (f *fakeInstance) revokeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.revoked)
}

// featuresEnv returns the ?environment= value the /features/ endpoint last saw.
func (f *fakeInstance) featuresEnv() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastFeatEnv
}

// featuresSeg returns the ?segment= value the /features/ endpoint last saw.
func (f *fakeInstance) featuresSeg() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastFeatSeg
}

// featuresSearch returns the ?search= value the /features/ endpoint last saw.
func (f *fakeInstance) featuresSearch() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastFeatSearch
}

// featuresCalls returns how many times the /features/ list endpoint was hit.
func (f *fakeInstance) featuresCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.featListCalls
}

// featureSegmentsCalls returns how many times feature-segments was hit.
func (f *fakeInstance) featureSegmentsCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fsListCalls
}

// featureSegmentsPeak returns the most feature-segments requests that were
// ever in flight at once.
func (f *fakeInstance) featureSegmentsPeak() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fsPeak
}

// segmentsCalls returns how many times the /segments/ list endpoint was hit.
func (f *fakeInstance) segmentsCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.segListCalls
}

// featureStatesCalls returns how many times featurestates was hit.
func (f *fakeInstance) featureStatesCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stListCalls
}

// identityLookups returns how many identifier→id lookups the core
// identities endpoint served.
func (f *fakeInstance) identityLookups() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.idLookupCalls
}

// edgeIdentityLookups returns how many identifier→uuid lookups the edge
// identities endpoint served.
func (f *fakeInstance) edgeIdentityLookups() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.edgeLookups
}

// environmentGets returns how many single-environment retrieves were served.
func (f *fakeInstance) environmentGets() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.envGetCalls
}

// projectGets returns how many single-project retrieves were served.
func (f *fakeInstance) projectGets() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.projGetCalls
}

// organisationLists returns how many organisation list calls were served.
func (f *fakeInstance) organisationLists() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.orgListCalls
}

// defaultFeatures is the stock project features list (with per-environment
// state embedded) returned by the fake /features/ endpoint.
func defaultFeatures() []map[string]any {
	return []map[string]any{
		{
			"id": 1, "name": "onboarding_banner", "type": "STANDARD",
			"description": "Welcome banner", "lifecycle_stage": "live",
			"num_segment_overrides": 0, "num_identity_overrides": 0,
			"code_references_counts":    []any{},
			"environment_feature_state": map[string]any{"enabled": true, "feature_state_value": nil},
		},
		{
			"id": 2, "name": "max_items", "type": "STANDARD",
			"num_segment_overrides": 1, "num_identity_overrides": 2,
			"code_references_counts":    []any{map[string]any{"count": 3}},
			"environment_feature_state": map[string]any{"enabled": false, "feature_state_value": 25},
		},
	}
}

// sdkFlagsFrom renders admin feature fixtures as the SDK API's flags payload —
// the shape `flagsmith evaluate` reads.
func sdkFlagsFrom(features []map[string]any) []map[string]any {
	flags := make([]map[string]any, 0, len(features))
	for _, item := range features {
		state, _ := item["environment_feature_state"].(map[string]any)
		flags = append(flags, map[string]any{
			"enabled":             state["enabled"],
			"feature_state_value": state["feature_state_value"],
			"feature":             map[string]any{"id": item["id"], "name": item["name"]},
		})
	}
	return flags
}

func (f *fakeInstance) identifyBody() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastIdentify
}

func (f *fakeInstance) sdkAgents() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sdkUserAgents...)
}

func (f *fakeInstance) sdkSentKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sdkKeys...)
}

func (f *fakeInstance) environmentLists() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.envListCalls
}

func (f *fakeInstance) refreshCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokenPosts
}

// A server-side key is a secret — and FLAGSMITH_ENVIRONMENT_KEY is exactly
// where hintServerSideKey tells users to put it. It can never resolve an
// environment over the Admin API (the list carries client-side keys only),
// and its value must never be echoed into an error: that lands it in CI logs.
func TestServerSideKeyNeverEchoed(t *testing.T) {
	t.Run("the FLAGSMITH_ENVIRONMENT_KEY fallback names the variable, not the value", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "apiUrl": "`+f.srv.URL+`"}`)
		setMasterKey(t, f.srv.URL)
		// sdkApiUrl follows the config's non-default apiUrl, so the SDK
		// credential is scoped to that host.
		setEnvCred(t, envEnvironmentKey, f.srv.URL, "ser.SuperSecret123")

		// When
		_, err := run("", "flag", "list")

		// Then
		if err == nil {
			t.Fatal("err = nil, want an error")
		}
		if strings.Contains(err.Error(), "SuperSecret123") || strings.Contains(hintFor(err), "SuperSecret123") {
			t.Errorf("err = %v — the server-side key leaked", err)
		}
		if !strings.Contains(err.Error(), "FLAGSMITH_ENVIRONMENT_KEY") {
			t.Errorf("err = %v, want it to name the variable", err)
		}
	})

	t.Run("a key the SDK API rejects is not echoed", func(t *testing.T) {
		// Given a key the SDK surface does not know, so evaluation gets a 401.
		isolateStorage(t)
		f := newFakeInstance(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"apiUrl": "`+f.srv.URL+`"}`)
		setEnvCred(t, envEnvironmentKey, f.srv.URL, "ser.SuperSecret123")

		// When
		out, err := run("", "evaluate")

		// Then
		if err == nil {
			t.Fatal("err = nil, want an error")
		}
		// out already carries the rendered error, but assert on the error itself
		// too rather than lean on cobra printing it into the same buffer.
		if strings.Contains(out, "SuperSecret123") ||
			strings.Contains(err.Error(), "SuperSecret123") ||
			strings.Contains(hintFor(err), "SuperSecret123") {
			t.Errorf("output = %q — the server-side key leaked", out)
		}
	})

	t.Run("a positional ser. ref is refused without echoing it", func(t *testing.T) {
		// Given
		flagUpdateEnv(t)

		// When
		_, err := run("", "environment", "get", "ser.SuperSecret123")

		// Then
		if err == nil {
			t.Fatal("err = nil, want an error")
		}
		if strings.Contains(err.Error(), "SuperSecret123") {
			t.Errorf("err = %v — the server-side key leaked", err)
		}
		if !strings.Contains(hintFor(err), "FLAGSMITH_ENVIRONMENT_KEY") {
			t.Errorf("hint = %q, want the server-side-key hint", hintFor(err))
		}
	})
}

func TestFlagListResolvesEnvironmentName(t *testing.T) {
	t.Run("name resolved to its id for the features query", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "environment": "Development", "apiUrl": "`+f.srv.URL+`"}`)
		setMasterKey(t, f.srv.URL)

		// When
		out, err := run("", "flag", "list")

		// Then
		if err != nil {
			t.Fatalf("flag list: %v\noutput: %s", err, out)
		}
		if got := f.featuresEnv(); got != "1" {
			t.Errorf("features environment = %q, want the resolved Development id (1)", got)
		}
	})

	t.Run("without credentials the command errors", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "environment": "Development", "apiUrl": "`+f.srv.URL+`"}`)

		// When / Then
		if _, err := run("", "flag", "list"); !errors.Is(err, auth.ErrNotLoggedIn) {
			t.Errorf("err = %v, want ErrNotLoggedIn", err)
		}
	})

	t.Run("ambiguous name exits 2 without a TTY", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		f.envs["101"] = []map[string]any{
			{"id": 1, "name": "Staging", "api_key": "stagingKeyA0000000000"},
			{"id": 2, "name": "Staging", "api_key": "stagingKeyB0000000000"},
		}
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "environment": "Staging", "apiUrl": "`+f.srv.URL+`"}`)
		setMasterKey(t, f.srv.URL)

		// When / Then
		_, err := run("", "flag", "list")
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "use its key instead") {
			t.Errorf("err = %v, want an ambiguity usage error offering the key (exit 2)", err)
		}
	})

	t.Run("unknown environment name hints at environment list", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "environment": "Nope", "apiUrl": "`+f.srv.URL+`"}`)
		setMasterKey(t, f.srv.URL)

		// When / Then
		_, err := run("", "flag", "list")
		if err == nil || !strings.Contains(hintFor(err), "flagsmith environment list") {
			t.Errorf("err = %v (hint %q), want a hint offering `flagsmith environment list`", err, hintFor(err))
		}
	})

	t.Run("a key reference resolves to its environment", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "environment": "K2mVsGdXhZ8kQqZ9pJmNbJ", "apiUrl": "`+f.srv.URL+`"}`)
		setMasterKey(t, f.srv.URL)

		// When
		if _, err := run("", "flag", "list"); err != nil {
			t.Fatalf("flag list: %v", err)
		}

		// Then
		if got := f.featuresEnv(); got != "2" {
			t.Errorf("features environment = %q, want the Production id (2)", got)
		}
	})
}

// commandShapes are the two supported spellings of login/logout:
// top-level and under `auth`.
var commandShapes = []struct {
	name   string
	prefix []string
}{
	{"top-level", nil},
	{"auth alias", []string{"auth"}},
}

// shapeArgs prepends a shape prefix to a command line.
func shapeArgs(prefix []string, args ...string) []string {
	return append(append([]string{}, prefix...), args...)
}

func TestBrowserLoginFlow(t *testing.T) {
	for _, shape := range commandShapes {
		t.Run(shape.name, func(t *testing.T) {
			testBrowserLoginFlow(t, shape.prefix)
		})
	}
}

func testBrowserLoginFlow(t *testing.T, prefix []string) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)

	// When
	resetFlags()
	out := &syncBuffer{}
	rootCmd.SetOut(out)
	rootCmd.SetErr(out)
	rootCmd.SetIn(strings.NewReader(""))
	rootCmd.SetArgs(shapeArgs(prefix, "login", "--api", f.srv.URL, "--no-browser"))
	done := make(chan error, 1)
	go func() { done <- rootCmd.Execute() }()

	authURLPattern := regexp.MustCompile(`https?://\S+/oauth/authorize/\?\S+`)
	var q url.Values
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && q == nil {
		if m := authURLPattern.FindString(out.String()); m != "" {
			u, err := url.Parse(m)
			if err != nil {
				t.Fatal(err)
			}
			q = u.Query()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if q == nil {
		t.Fatalf("login never printed an authorization URL; output: %q", out.String())
	}
	if _, err := http.Get(q.Get("redirect_uri") + "?code=c&state=" + url.QueryEscape(q.Get("state"))); err != nil {
		t.Fatal(err)
	}

	// Then
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("login: %v\noutput: %s", err, out.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("login did not return")
	}
	if got := out.String(); !strings.Contains(got, "✓ Logged in to "+f.srv.URL+" as kim@example.com") ||
		!strings.Contains(got, "keychain") {
		t.Errorf("login output = %q", got)
	}

	// When
	statusOut, err := run("", "auth", "status", "--api", f.srv.URL)

	// Then
	if err != nil {
		t.Fatalf("auth status: %v", err)
	}
	for _, want := range []string{"kim@example.com", "keychain", "Acme"} {
		if !strings.Contains(statusOut, want) {
			t.Errorf("auth status output = %q, want it to contain %q", statusOut, want)
		}
	}

	// When
	tokenOut, err := run("", "auth", "token", "--api", f.srv.URL)

	// Then
	if err != nil {
		t.Fatalf("auth token: %v", err)
	}
	if strings.TrimSpace(tokenOut) != oauthAccess {
		t.Errorf("auth token output = %q, want the access token", tokenOut)
	}

	// When
	logoutOut, err := run("", shapeArgs(prefix, "logout", "--api", f.srv.URL)...)

	// Then
	if err != nil {
		t.Fatalf("logout: %v", err)
	}
	if !strings.Contains(logoutOut, "Logged out of "+f.srv.URL) {
		t.Errorf("logout output = %q", logoutOut)
	}
	if f.revokeCount() != 1 {
		t.Errorf("revocations = %d, want 1", f.revokeCount())
	}

	// When / Then
	if _, err := run("", "auth", "status", "--api", f.srv.URL); !errors.Is(err, auth.ErrNotLoggedIn) {
		t.Errorf("auth status after logout = %v, want ErrNotLoggedIn", err)
	}

	// When / Then
	logoutOut, err = run("", shapeArgs(prefix, "logout", "--api", f.srv.URL)...)
	if err != nil || !strings.Contains(logoutOut, "Not logged in") {
		t.Errorf("second logout = (%q, %v), want a friendly no-op", logoutOut, err)
	}
}

func TestAPIFlagWorksInAnyPosition(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	setMasterKey(t, f.srv.URL)

	// When / Then
	var outputs []string
	for _, args := range [][]string{
		{"auth", "status", "--api", f.srv.URL}, // after the subcommand
		{"--api", f.srv.URL, "auth", "status"}, // before the subcommand
		{"auth", "--api", f.srv.URL, "status"}, // between nested subcommands
	} {
		out, err := run("", args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		outputs = append(outputs, out)
	}
	if outputs[0] != outputs[1] || outputs[1] != outputs[2] {
		t.Errorf("flag position changed behaviour:\n%q\n%q\n%q", outputs[0], outputs[1], outputs[2])
	}
	if !strings.Contains(outputs[0], "Acme") {
		t.Errorf("output = %q, want the fake instance to have been hit", outputs[0])
	}
}

func TestAPIURLFlagWithHiddenAlias(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	setMasterKey(t, f.srv.URL)

	// When
	canonical, err := run("", "auth", "status", "--api-url", f.srv.URL)

	// Then
	if err != nil {
		t.Fatalf("--api-url: %v", err)
	}
	if !strings.Contains(canonical, "Acme") {
		t.Errorf("output = %q, want the fake instance to have been hit", canonical)
	}

	// When
	alias, err := run("", "auth", "status", "--api", f.srv.URL)

	// Then
	if err != nil {
		t.Fatalf("--api alias: %v", err)
	}
	if alias != canonical {
		t.Errorf("alias output differs from canonical:\n%q\n%q", alias, canonical)
	}

	// When / Then
	helpOut, err := run("", "--help")
	if err != nil {
		t.Fatalf("--help: %v", err)
	}
	if !strings.Contains(helpOut, "--api-url") {
		t.Errorf("help = %q, want --api-url documented", helpOut)
	}
	if strings.Contains(helpOut, "--api ") {
		t.Errorf("help = %q, want the --api alias hidden", helpOut)
	}
}

// tempRepo creates a git repo dir, chdirs into it, and returns its path.
func tempRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	return root
}

func writeConfig(t *testing.T, dir, content string) string {
	t.Helper()
	path := filepath.Join(dir, "flagsmith.json")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func configJSON(t *testing.T, args ...string) map[string]map[string]any {
	t.Helper()
	out, err := run("", append([]string{"config", "--json"}, args...)...)
	if err != nil {
		t.Fatalf("config --json: %v\noutput: %s", err, out)
	}
	parsed := map[string]map[string]any{}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("parsing %q: %v", out, err)
	}
	return parsed
}

func TestConfigCommand(t *testing.T) {
	t.Run("defaults with no config file", func(t *testing.T) {
		// Given
		isolateStorage(t)
		tempRepo(t)

		// When
		got := configJSON(t)

		// Then
		if v := got["apiUrl"]; v["value"] != "https://api.flagsmith.com" || v["source"] != "default" {
			t.Errorf("apiUrl = %v", v)
		}
		if v := got["sdkApiUrl"]; v["value"] != "https://edge.api.flagsmith.com" || v["source"] != "default" {
			t.Errorf("sdkApiUrl = %v", v)
		}
		if v := got["configPath"]; v["value"] != nil {
			t.Errorf("configPath = %v, want null", v)
		}
		if v := got["project"]; v["value"] != nil {
			t.Errorf("project = %v, want null", v)
		}
	})

	t.Run("file, env, cli sources with cache names", func(t *testing.T) {
		// Given
		isolateStorage(t)
		root := tempRepo(t)
		path := writeConfig(t, root, `{
			"project": 12345,
			"organisation": 3,
			"environment": "K2mVsGdXhZ8kQqZ9pJmNbJ",
			"apiUrl": "https://acme.example"
		}`)
		if err := cache.Merge("https://acme.example", &cache.Names{
			Organisations: map[string]string{"3": "Acme"},
			Projects:      map[string]string{"12345": "my-app"},
			Environments:  map[string]string{"StagingKey123": "Staging"},
		}); err != nil {
			t.Fatal(err)
		}
		t.Setenv("FLAGSMITH_ENVIRONMENT", "StagingKey123")

		// When
		got := configJSON(t, "--sdk-api-url", "https://flags.example")

		// Then
		if v := got["configPath"]; v["value"] != path || v["source"] != "default" {
			t.Errorf("configPath = %v", v)
		}
		if v := got["project"]; v["value"] != float64(12345) || v["name"] != "my-app" || v["source"] != "config" {
			t.Errorf("project = %v", v)
		}
		if v := got["organisation"]; v["value"] != float64(3) || v["name"] != "Acme" || v["source"] != "config" {
			t.Errorf("organisation = %v", v)
		}
		if v := got["environment"]; v["value"] != "StagingKey123" || v["name"] != "Staging" || v["source"] != "env" {
			t.Errorf("environment = %v", v)
		}
		if v := got["apiUrl"]; v["value"] != "https://acme.example" || v["source"] != "config" {
			t.Errorf("apiUrl = %v", v)
		}
		if v := got["sdkApiUrl"]; v["value"] != "https://flags.example" || v["source"] != "cli" {
			t.Errorf("sdkApiUrl = %v", v)
		}
	})

	t.Run("sdk api url follows a set api url", func(t *testing.T) {
		// Given
		isolateStorage(t)
		tempRepo(t)

		// When
		got := configJSON(t, "--api-url", "https://self.example")

		// Then
		if v := got["apiUrl"]; v["source"] != "cli" {
			t.Errorf("apiUrl = %v", v)
		}
		if v := got["sdkApiUrl"]; v["value"] != "https://self.example" || v["source"] != "default" {
			t.Errorf("sdkApiUrl = %v, want it to follow apiUrl as default", v)
		}
	})

	t.Run("explicit config path via flag", func(t *testing.T) {
		// Given
		isolateStorage(t)
		tempRepo(t)
		elsewhere := t.TempDir()
		path := writeConfig(t, elsewhere, `{"project": 7}`)

		// When
		got := configJSON(t, "--config-path", path)

		// Then
		if v := got["configPath"]; v["value"] != path || v["source"] != "cli" {
			t.Errorf("configPath = %v", v)
		}
		if v := got["project"]; v["value"] != float64(7) {
			t.Errorf("project = %v", v)
		}
	})

	t.Run("human output shows values and sources", func(t *testing.T) {
		// Given
		isolateStorage(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 12345}`)

		// When
		out, err := run("", "config")

		// Then
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"12345", "config", "https://api.flagsmith.com", "default", "flagsmith.json"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want it to contain %q", out, want)
			}
		}
	})

	t.Run("unknown config fields warn on stderr", func(t *testing.T) {
		// Given
		isolateStorage(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 1, "enviroment": "typo"}`)

		// When
		out, err := run("", "config")

		// Then
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "unknown field") {
			t.Errorf("output = %q, want an unknown-field warning", out)
		}
	})

	t.Run("non-numeric FLAGSMITH_PROJECT is taken as a name", func(t *testing.T) {
		// Given
		isolateStorage(t)
		tempRepo(t)
		t.Setenv("FLAGSMITH_PROJECT", "my-app")

		// When
		got := configJSON(t)

		// Then
		if v := got["project"]; v["value"] != "my-app" || v["source"] != "env" {
			t.Errorf("project = %v, want the name carried through from the env var", v)
		}
	})

	t.Run("server-side key via -e is rejected", func(t *testing.T) {
		// Given
		isolateStorage(t)
		tempRepo(t)

		// When / Then
		if _, err := run("", "config", "-e", "ser.AbCd"); err == nil ||
			!strings.Contains(hintFor(err), "FLAGSMITH_ENVIRONMENT_KEY") {
			t.Errorf("err = %v (hint %q), want a hint pointing at FLAGSMITH_ENVIRONMENT_KEY", err, hintFor(err))
		}
	})

	// A bad config file fails resolveContext before it can publish either
	// surface URL, so the hint has no instance to scope a name to. Every test
	// in this process shares those globals, so clear them to model a real run,
	// which is one command in a process of its own.
	t.Run("a config that fails to load still names a usable variable", func(t *testing.T) {
		// Given
		isolateStorage(t)
		writeConfig(t, tempRepo(t), `{"environment": "ser.SuperSecret123"}`)
		defer func(a, s string) { apiURL, sdkAPIURL = a, s }(apiURL, sdkAPIURL)
		apiURL, sdkAPIURL = "", ""

		// When
		_, err := run("", "config")

		// Then
		hint := hintFor(err)
		if err == nil || !strings.Contains(hint, envEnvironmentKey+" ") {
			t.Errorf("err = %v (hint %q), want the plain %s named", err, hint, envEnvironmentKey)
		}
	})

	// The SDK credential is scoped to the SDK surface, so the variable to set
	// is only knowable once that URL is resolved.
	t.Run("server-side key rejection names the scoped variable", func(t *testing.T) {
		// Given
		isolateStorage(t)
		tempRepo(t)

		// When
		_, err := run("", "config", "-e", "ser.AbCd", "--sdk-api-url", "https://sdk.example.com")

		// Then
		want := "FLAGSMITH_ENVIRONMENT_KEY_sdk_example_com"
		if err == nil || !strings.Contains(hintFor(err), want) {
			t.Errorf("err = %v (hint %q), want a hint pointing at %s", err, hintFor(err), want)
		}
	})
}

// fakeTTY makes prompts believe stdin is a terminal for one test.
func fakeTTY(t *testing.T) {
	t.Helper()
	orig := stdinIsTTY
	stdinIsTTY = func() bool { return true }
	t.Cleanup(func() { stdinIsTTY = orig })
}

func loadWritten(t *testing.T, dir string) *config.File {
	t.Helper()
	f, _, err := config.Load(filepath.Join(dir, "flagsmith.json"))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// refID returns a config reference's ID, or 0 when unset — nil-safe for terse
// test assertions.
func refID(r *config.Ref) int {
	if r == nil {
		return 0
	}
	return r.ID
}

func TestInitNonInteractive(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	root := tempRepo(t)
	setMasterKey(t, f.srv.URL)

	// When
	out, err := run("", "init", "--api-url", f.srv.URL,
		"--project", "12345", "--environment", "WqXhZk8sVY3dGgTqZ9pJmN", "--yes")

	// Then
	if err != nil {
		t.Fatalf("init: %v\noutput: %s", err, out)
	}
	for _, want := range []string{"Verified access", "Wrote flagsmith.json"} {
		if !strings.Contains(out, want) {
			t.Errorf("output = %q, want it to contain %q", out, want)
		}
	}
	written := loadWritten(t, root)
	if refID(written.Project) != 12345 || written.Environment != "WqXhZk8sVY3dGgTqZ9pJmN" {
		t.Errorf("written = %+v", written)
	}
	if written.APIURL != f.srv.URL {
		t.Errorf("apiUrl = %q, want the non-SaaS instance recorded", written.APIURL)
	}
	if !strings.Contains(written.Schema, "schema/flagsmith.json") {
		t.Errorf("$schema = %q", written.Schema)
	}
	if got := cache.Load(f.srv.URL); got.Environments["WqXhZk8sVY3dGgTqZ9pJmN"] != "Development" {
		t.Errorf("cache = %+v, want environment names seeded", got)
	}
}

func TestInitNonInteractiveRequiresProject(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	tempRepo(t)
	setMasterKey(t, f.srv.URL)

	// When
	_, err := run("", "init", "--api-url", f.srv.URL, "--yes")

	// Then
	var ue *usageError
	if !errors.As(err, &ue) {
		t.Fatalf("err = %v, want a usage error (exit 2)", err)
	}
	if !strings.Contains(err.Error(), "--project") {
		t.Errorf("err = %v, want it to name --project", err)
	}
}

// An empty ref — e.g. --project "$PROJECT_ID" with the variable unset in CI —
// is absent input, not a decision: exit 2 or fall through, never a panic.
func TestInitEmptyRefExitsCleanly(t *testing.T) {
	t.Run("--project empty exits 2 non-interactively", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		tempRepo(t)
		setMasterKey(t, f.srv.URL)

		// When
		_, err := run("", "init", "--api-url", f.srv.URL, "--project", "", "--yes")

		// Then
		var ue *usageError
		if !errors.As(err, &ue) {
			t.Fatalf("err = %v, want a usage error (exit 2)", err)
		}
	})

	t.Run("--organisation empty falls back to the lone organisation", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		tempRepo(t)
		setMasterKey(t, f.srv.URL)

		// When
		out, err := run("", "init", "--organisation", "", "--api-url", f.srv.URL, "--create-project", "smoke", "--yes")

		// Then
		if err != nil {
			t.Fatalf("init --create-project: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "Created project smoke") {
			t.Errorf("output = %q, want the project created in the lone organisation", out)
		}
	})
}

// --version reports the resolved build version.
func TestVersionFlag(t *testing.T) {
	// When
	out, err := run("", "--version")

	// Then
	if err != nil {
		t.Fatalf("--version: %v\noutput: %s", err, out)
	}
	if !strings.Contains(out, version.Version) {
		t.Errorf("output = %q, want it to carry %q", out, version.Version)
	}
}

func TestSchemaURL(t *testing.T) {
	orig := version.Version
	t.Cleanup(func() { version.Version = orig })

	// Given
	version.Version = "v1.2.3"
	if got := schemaURL(); !strings.Contains(got, "/v1.2.3/schema/flagsmith.json") {
		t.Errorf("schemaURL() = %q, want pinned to the release tag", got)
	}

	// Given
	version.Version = "dev (2f71d6f)"
	if got := schemaURL(); !strings.Contains(got, "/main/schema/flagsmith.json") {
		t.Errorf("schemaURL() = %q, want main for a non-release build", got)
	}
}

func TestInitNoCredentials(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	tempRepo(t)

	// When
	_, err := run("", "init", "--api-url", f.srv.URL, "--project", "12345", "--yes")

	// Then
	if err == nil {
		t.Fatal("expected an error with no credentials")
	}
	for _, want := range []string{"FLAGSMITH_API_KEY", "flagsmith login"} {
		if !strings.Contains(hintFor(err), want) {
			t.Errorf("err = %v (hint %q), want the hint to mention %q", err, hintFor(err), want)
		}
	}
}

func TestInitRefusesOverwriteWithoutYes(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	root := tempRepo(t)
	writeConfig(t, root, `{"project": 1}`)
	setMasterKey(t, f.srv.URL)

	// When
	_, err := run("", "init", "--api-url", f.srv.URL, "--project", "12345")

	// Then
	var ue *usageError
	if !errors.As(err, &ue) || !strings.Contains(err.Error(), "--yes") {
		t.Errorf("err = %v, want a usage error (exit 2) naming --yes", err)
	}
}

func TestInitCreateProjectFlag(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	root := tempRepo(t)
	setMasterKey(t, f.srv.URL)

	// When
	out, err := run("", "init", "--api-url", f.srv.URL,
		"--create-project", "acme-new", "--create-environment", "Development", "--yes")

	// Then
	if err != nil {
		t.Fatalf("init: %v\noutput: %s", err, out)
	}
	f.mu.Lock()
	created, createdEnvs := append([]string{}, f.created...), append([]string{}, f.createdEnvs...)
	f.mu.Unlock()
	if len(created) != 1 || created[0] != "acme-new" {
		t.Errorf("created projects = %v", created)
	}
	if len(createdEnvs) != 1 || createdEnvs[0] != "Development" {
		t.Errorf("created envs = %v", createdEnvs)
	}
	if w := loadWritten(t, root); refID(w.Project) != 999 || w.Environment != "createdEnvKey00000000" {
		t.Errorf("written = %+v", w)
	}
}

func TestInitCreateProjectRequiresOrgWhenMultiOrg(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	f.orgs = []map[string]any{{"id": 3, "name": "Acme"}, {"id": 7, "name": "Beta"}}
	tempRepo(t)
	setMasterKey(t, f.srv.URL)

	// When
	_, err := run("", "init", "--api-url", f.srv.URL, "--create-project", "x", "--yes")

	// Then
	var ue *usageError
	if !errors.As(err, &ue) || !strings.Contains(err.Error(), "organisation") {
		t.Errorf("err = %v, want a usage error naming --organisation", err)
	}
}

func TestInitCreateProjectConflictsWithProject(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	tempRepo(t)
	setMasterKey(t, f.srv.URL)

	// When / Then
	_, err := run("", "init", "--api-url", f.srv.URL, "--project", "101", "--create-project", "x", "--yes")
	var ue *usageError
	if !errors.As(err, &ue) || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Errorf("err = %v, want a mutual-exclusion usage error", err)
	}
}

func TestInitCreateEnvironmentFlag(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	root := tempRepo(t)
	setMasterKey(t, f.srv.URL)

	// When
	out, err := run("", "init", "--api-url", f.srv.URL,
		"--project", "101", "--create-environment", "Staging", "--yes")

	// Then
	if err != nil {
		t.Fatalf("init: %v\noutput: %s", err, out)
	}
	f.mu.Lock()
	createdEnvs := append([]string{}, f.createdEnvs...)
	f.mu.Unlock()
	if len(createdEnvs) != 1 || createdEnvs[0] != "Staging" {
		t.Errorf("created envs = %v", createdEnvs)
	}
	if w := loadWritten(t, root); w.Environment != "createdEnvKey00000000" {
		t.Errorf("written = %+v", w)
	}
}

func TestInitCreateEnvironmentConflictsWithEnvironment(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	tempRepo(t)
	setMasterKey(t, f.srv.URL)

	// When / Then
	_, err := run("", "init", "--api-url", f.srv.URL,
		"--project", "101", "--environment", "WqXhZk8sVY3dGgTqZ9pJmN", "--create-environment", "x", "--yes")
	var ue *usageError
	if !errors.As(err, &ue) || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Errorf("err = %v, want a mutual-exclusion usage error", err)
	}
}

func TestPromptSelfGuardsWithoutTTY(t *testing.T) {
	// Given
	orig := stdinIsTTY
	stdinIsTTY = func() bool { return false }
	t.Cleanup(func() { stdinIsTTY = orig })
	yesFlag = false
	initPrompts(rootCmd)

	// When / Then
	if _, err := selectPrompt(rootCmd, "project", "Project", []string{"a"}, 0); err == nil {
		t.Error("selectPrompt should refuse without a TTY")
	} else {
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "--project") {
			t.Errorf("err = %v, want usage error naming --project", err)
		}
	}
}

func TestInteractivePromptsGoToStderr(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	f.orgs = []map[string]any{{"id": 3, "name": "Acme"}, {"id": 7, "name": "Beta"}}
	f.projects["7"] = []map[string]any{{"id": 202, "name": "beta-app"}}
	f.envs["202"] = []map[string]any{
		{"id": 9, "name": "Development", "api_key": "BetaDevKey00000000000"},
	}
	tempRepo(t)
	setMasterKey(t, f.srv.URL)
	fakeTTY(t)

	// When
	stdout, stderr, err := runSplit("2\n1\n1\n", "init", "--api-url", f.srv.URL)

	// Then
	if err != nil {
		t.Fatalf("init: %v\nstderr: %s", err, stderr)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty — prompt UI must not leak into the data stream", stdout)
	}
	for _, label := range []string{"Organisation", "Project", "Default environment"} {
		if !strings.Contains(stderr, label) {
			t.Errorf("stderr = %q, want prompt label %q", stderr, label)
		}
	}
}

func TestInitInteractiveMultiOrg(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	f.orgs = []map[string]any{{"id": 3, "name": "Acme"}, {"id": 7, "name": "Beta"}}
	f.projects["7"] = []map[string]any{{"id": 202, "name": "beta-app"}}
	f.envs["202"] = []map[string]any{
		{"id": 9, "name": "Development", "api_key": "BetaDevKey00000000000"},
	}
	root := tempRepo(t)
	setMasterKey(t, f.srv.URL)
	fakeTTY(t)

	// When
	out, err := run("2\n1\n1\n", "init", "--api-url", f.srv.URL)

	// Then
	if err != nil {
		t.Fatalf("init: %v\noutput: %s", err, out)
	}
	for _, want := range []string{"Organisation", "Project", "environment", "Wrote flagsmith.json"} {
		if !strings.Contains(out, want) {
			t.Errorf("output = %q, want it to contain %q", out, want)
		}
	}
	written := loadWritten(t, root)
	if refID(written.Project) != 202 || written.Environment != "BetaDevKey00000000000" {
		t.Errorf("written = %+v", written)
	}
	if refID(written.Organisation) != 7 {
		t.Errorf("organisation = %d, want 7 recorded for a multi-org user", refID(written.Organisation))
	}
}

func TestInitInteractiveCreateProject(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	root := tempRepo(t)
	setMasterKey(t, f.srv.URL)
	fakeTTY(t)

	// When
	out, err := run("2\n\n\n", "init", "--api-url", f.srv.URL)

	// Then
	if err != nil {
		t.Fatalf("init: %v\noutput: %s", err, out)
	}
	if !strings.Contains(out, "Created project") {
		t.Errorf("output = %q, want a created-project line", out)
	}
	f.mu.Lock()
	created := append([]string{}, f.created...)
	createdEnvs := append([]string{}, f.createdEnvs...)
	f.mu.Unlock()
	if len(created) != 1 || created[0] != filepath.Base(root) {
		t.Errorf("created = %v, want the cwd name as the default project name", created)
	}
	if len(createdEnvs) != 1 || createdEnvs[0] != "Development" {
		t.Errorf("createdEnvs = %v, want a Development environment created", createdEnvs)
	}
	if written := loadWritten(t, root); refID(written.Project) != 999 || written.Environment != "createdEnvKey00000000" {
		t.Errorf("written = %+v", written)
	}
}

func TestInitEmptyProjectPromptsEnvironmentCreation(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	f.envs["101"] = []map[string]any{}
	root := tempRepo(t)
	setMasterKey(t, f.srv.URL)
	fakeTTY(t)

	// When
	out, err := run("1\n\n", "init", "--api-url", f.srv.URL)

	// Then
	if err != nil {
		t.Fatalf("init: %v\noutput: %s", err, out)
	}
	if !strings.Contains(out, "environment") {
		t.Errorf("output = %q, want an environment-creation prompt", out)
	}
	f.mu.Lock()
	createdEnvs := append([]string{}, f.createdEnvs...)
	f.mu.Unlock()
	if len(createdEnvs) != 1 || createdEnvs[0] != "Development" {
		t.Errorf("createdEnvs = %v, want a Development environment created", createdEnvs)
	}
	if written := loadWritten(t, root); written.Environment != "createdEnvKey00000000" {
		t.Errorf("written = %+v", written)
	}
}

func TestInitEmptyProjectNonInteractiveSkipsEnvironment(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	f.envs["101"] = []map[string]any{}
	root := tempRepo(t)
	setMasterKey(t, f.srv.URL)

	// When
	out, err := run("", "init", "--api-url", f.srv.URL, "--project", "101", "--yes")

	// Then
	if err != nil {
		t.Fatalf("init: %v\noutput: %s", err, out)
	}
	f.mu.Lock()
	createdEnvs := append([]string{}, f.createdEnvs...)
	f.mu.Unlock()
	if len(createdEnvs) != 0 {
		t.Errorf("createdEnvs = %v, want none created without a TTY", createdEnvs)
	}
	if written := loadWritten(t, root); written.Environment != "" {
		t.Errorf("written = %+v, want no environment", written)
	}
}

func TestInitPreservesExistingOrganisation(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	root := tempRepo(t)
	writeConfig(t, root, `{"project": 12345, "organisation": 3, "environment": "WqXhZk8sVY3dGgTqZ9pJmN"}`)
	setMasterKey(t, f.srv.URL)

	// When
	out, err := run("", "init", "--api-url", f.srv.URL, "--project", "12345", "--yes")

	// Then
	if err != nil {
		t.Fatalf("init: %v\noutput: %s", err, out)
	}
	if written := loadWritten(t, root); refID(written.Organisation) != 3 {
		t.Errorf("organisation = %d, want 3 preserved", refID(written.Organisation))
	}
}

func TestInitPreservesSDKAPIURL(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	root := tempRepo(t)
	writeConfig(t, root, `{"project": 12345, "environment": "WqXhZk8sVY3dGgTqZ9pJmN", "sdkApiUrl": "https://sdk.acme.internal"}`)
	setMasterKey(t, f.srv.URL)

	// When
	out, err := run("", "init", "--api-url", f.srv.URL, "--project", "12345", "--yes")

	// Then
	if err != nil {
		t.Fatalf("init: %v\noutput: %s", err, out)
	}
	if written := loadWritten(t, root); written.SDKAPIURL != "https://sdk.acme.internal" {
		t.Errorf("sdkApiUrl = %q, want it preserved", written.SDKAPIURL)
	}
}

func TestInitRefusesToOverwriteMalformedFile(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	root := tempRepo(t)
	const malformed = "{ this is not valid json"
	writeConfig(t, root, malformed)
	valid := filepath.Join(t.TempDir(), "valid.json")
	if err := os.WriteFile(valid, []byte(`{"project": 12345}`), 0o644); err != nil {
		t.Fatal(err)
	}
	setMasterKey(t, f.srv.URL)

	// When
	_, err := run("", "init", "--api-url", f.srv.URL, "--config-path", valid, "--project", "12345", "--yes")

	// Then
	if err == nil {
		t.Fatal("expected init to refuse to overwrite a malformed file")
	}
	got, readErr := os.ReadFile(filepath.Join(root, "flagsmith.json"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) != malformed {
		t.Errorf("file was modified: %q, want it left untouched", got)
	}
}

func TestInitReinitReoffersOrgPicker(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	f.orgs = []map[string]any{{"id": 7, "name": "Beta"}, {"id": 3, "name": "Acme"}}
	f.projects["7"] = []map[string]any{{"id": 202, "name": "beta-app"}}
	f.envs["202"] = []map[string]any{{"id": 9, "name": "Development", "api_key": "BetaDevKey00000000000"}}
	root := tempRepo(t)
	writeConfig(t, root, `{"project": 101, "organisation": 3, "environment": "WqXhZk8sVY3dGgTqZ9pJmN"}`)
	setMasterKey(t, f.srv.URL)
	fakeTTY(t)

	// When
	out, err := run("\n1\n1\n", "init", "--api-url", f.srv.URL)

	// Then
	if err != nil {
		t.Fatalf("init: %v\noutput: %s", err, out)
	}
	if !strings.Contains(out, "Organisation") {
		t.Errorf("output = %q, want the org picker re-offered on re-init", out)
	}
	if written := loadWritten(t, root); refID(written.Organisation) != 3 {
		t.Errorf("organisation = %d, want the pre-selected current org (3)", refID(written.Organisation))
	}
}

func TestInitInvalidChoiceReprompts(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	root := tempRepo(t)
	setMasterKey(t, f.srv.URL)
	fakeTTY(t)

	// When
	out, err := run("99\n1\n1\n", "init", "--api-url", f.srv.URL)

	// Then
	if err != nil {
		t.Fatalf("init: %v\noutput: %s", err, out)
	}
	if !strings.Contains(out, "between 1 and") {
		t.Errorf("output = %q, want a re-prompt instead of a crash", out)
	}
	if written := loadWritten(t, root); refID(written.Project) != 101 {
		t.Errorf("written = %+v", written)
	}
}

func TestInitReinitShowsDiffAndConfirms(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	root := tempRepo(t)
	writeConfig(t, root, `{"project": 12345, "environment": "WqXhZk8sVY3dGgTqZ9pJmN"}`)
	setMasterKey(t, f.srv.URL)
	fakeTTY(t)

	// When
	out, err := run("1\n2\ny\n", "init", "--api-url", f.srv.URL)

	// Then
	if err != nil {
		t.Fatalf("init: %v\noutput: %s", err, out)
	}
	for _, want := range []string{`- "project": 12345`, `+ "project": 101`, "Write changes?"} {
		if !strings.Contains(out, want) {
			t.Errorf("output = %q, want it to contain %q", out, want)
		}
	}
	if written := loadWritten(t, root); refID(written.Project) != 101 || written.Environment != "K2mVsGdXhZ8kQqZ9pJmNbJ" {
		t.Errorf("written = %+v", written)
	}
}

func TestBareInvocationNudgesInit(t *testing.T) {
	// Given
	isolateStorage(t)
	tempRepo(t)

	// When
	out, err := run("")

	// Then
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "flagsmith init") {
		t.Errorf("output = %q, want a nudge towards flagsmith init", out)
	}
}

// runSplit is run with stdout and stderr captured separately.
func runSplit(stdin string, args ...string) (string, string, error) {
	resetFlags()
	if args == nil {
		args = []string{}
	}
	outBuf, errBuf := &bytes.Buffer{}, &bytes.Buffer{}
	rootCmd.SetOut(outBuf)
	rootCmd.SetErr(errBuf)
	rootCmd.SetIn(strings.NewReader(stdin))
	rootCmd.SetArgs(args)
	err := rootCmd.Execute()
	return outBuf.String(), errBuf.String(), err
}

func TestJSONIsGlobal(t *testing.T) {
	t.Run("auth status --json", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		setMasterKey(t, f.srv.URL)

		// When
		out, err := run("", "auth", "status", "--api-url", f.srv.URL, "--json")

		// Then
		if err != nil {
			t.Fatalf("auth status --json: %v", err)
		}
		var status struct {
			APIURL        string `json:"apiUrl"`
			Kind          string `json:"kind"`
			Organisations []struct {
				ID   int    `json:"id"`
				Name string `json:"name"`
			} `json:"organisations"`
			Source string `json:"credentialSource"`
		}
		if err := json.Unmarshal([]byte(out), &status); err != nil {
			t.Fatalf("parsing %q: %v", out, err)
		}
		// The source names the exact variable, host scope included.
		if status.Kind != "master" || status.Source != "$"+scopedEnvName(envAPIKey, f.srv.URL) ||
			len(status.Organisations) != 1 || status.Organisations[0].Name != "Acme" {
			t.Errorf("status = %+v", status)
		}
	})

	t.Run("auth token --json", func(t *testing.T) {
		// Given
		isolateStorage(t)
		newFakeInstance(t)
		t.Setenv(envAPIKey, masterKey)

		// When
		out, err := run("", "auth", "token", "--json")

		// Then
		if err != nil {
			t.Fatalf("auth token --json: %v", err)
		}
		var token struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal([]byte(out), &token); err != nil {
			t.Fatalf("parsing %q: %v", out, err)
		}
		if token.Token != masterKey {
			t.Errorf("token = %q", token.Token)
		}
	})

	t.Run("FLAGSMITH_JSON_OUTPUT enables JSON", func(t *testing.T) {
		// Given
		isolateStorage(t)
		tempRepo(t)
		t.Setenv("FLAGSMITH_JSON_OUTPUT", "1")

		// When
		out, err := run("", "config")

		// Then
		if err != nil {
			t.Fatal(err)
		}
		if !json.Valid([]byte(out)) {
			t.Errorf("output = %q, want JSON via env var", out)
		}
	})
}

func TestWarningsGoToStderr(t *testing.T) {
	// Given
	isolateStorage(t)
	root := tempRepo(t)
	writeConfig(t, root, `{"project": 1, "enviroment": "typo"}`)

	// When
	stdout, stderr, err := runSplit("", "config")

	// Then
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stdout, "unknown field") {
		t.Errorf("stdout = %q — warnings belong on stderr", stdout)
	}
	if !strings.Contains(stderr, "unknown field") {
		t.Errorf("stderr = %q, want the unknown-field warning", stderr)
	}
}

func TestLogoutRevokeWarningGoesToStderr(t *testing.T) {
	// Given
	isolateStorage(t)
	if err := auth.Save(&auth.Credentials{
		Kind: auth.KindOAuth, APIURL: "http://127.0.0.1:1",
		AccessToken: "x", RefreshToken: "y",
		ExpiresAt: time.Now().Add(10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	// When
	stdout, stderr, err := runSplit("", "logout", "--api-url", "http://127.0.0.1:1")

	// Then
	if err != nil {
		t.Fatalf("logout: %v", err)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty", stdout)
	}
	if !strings.Contains(stderr, "Logged out") {
		t.Errorf("stderr = %q, want the confirmation", stderr)
	}
	if !strings.Contains(stderr, "Warning") {
		t.Errorf("stderr = %q, want the revoke warning", stderr)
	}
}

func TestBrowserLoginWithoutTTYNeverOpensBrowser(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)

	// When
	resetFlags()
	out := &syncBuffer{}
	rootCmd.SetOut(out)
	rootCmd.SetErr(out)
	rootCmd.SetIn(strings.NewReader(""))
	rootCmd.SetArgs([]string{"login", "--api-url", f.srv.URL})
	done := make(chan error, 1)
	go func() { done <- rootCmd.Execute() }()

	authURLPattern := regexp.MustCompile(`https?://\S+/oauth/authorize/\?\S+`)
	var q url.Values
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && q == nil {
		if m := authURLPattern.FindString(out.String()); m != "" {
			u, err := url.Parse(m)
			if err != nil {
				t.Fatal(err)
			}
			q = u.Query()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if q == nil {
		t.Fatalf("no authorization URL printed; output: %q", out.String())
	}
	if _, err := http.Get(q.Get("redirect_uri") + "?code=c&state=" + url.QueryEscape(q.Get("state"))); err != nil {
		t.Fatal(err)
	}

	// Then
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("login: %v\noutput: %s", err, out.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("login did not return")
	}
}

func TestBrowserLoginRefusesNoInput(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)

	// When
	_, err := run("", "login", "--api-url", f.srv.URL, "--no-input")

	// Then
	if err == nil || !strings.Contains(hintFor(err), "FLAGSMITH_API_KEY") {
		t.Errorf("err = %v (hint %q), want a refusal hinting at FLAGSMITH_API_KEY", err, hintFor(err))
	}
}

// --yes is authorization, not a liveness switch, so it must NOT block a
// browser login the way --no-input does: with --yes the login proceeds to the
// OAuth callback flow rather than refusing up front.
func TestBrowserLoginNotBlockedByYes(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)

	// When
	resetFlags()
	out := &syncBuffer{}
	rootCmd.SetOut(out)
	rootCmd.SetErr(out)
	rootCmd.SetIn(strings.NewReader(""))
	rootCmd.SetArgs([]string{"login", "--api-url", f.srv.URL, "--yes"})
	done := make(chan error, 1)
	go func() { done <- rootCmd.Execute() }()

	authURLPattern := regexp.MustCompile(`https?://\S+/oauth/authorize/\?\S+`)
	var q url.Values
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && q == nil {
		if m := authURLPattern.FindString(out.String()); m != "" {
			u, err := url.Parse(m)
			if err != nil {
				t.Fatal(err)
			}
			q = u.Query()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if q == nil {
		t.Fatalf("--yes must not refuse login; no authorization URL printed; output: %q", out.String())
	}
	if _, err := http.Get(q.Get("redirect_uri") + "?code=c&state=" + url.QueryEscape(q.Get("state"))); err != nil {
		t.Fatal(err)
	}

	// Then
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("login: %v\noutput: %s", err, out.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("login did not return")
	}
}

func TestResolveCredentialRefreshesOnceUnderConcurrency(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	if err := auth.Save(&auth.Credentials{
		APIURL:       f.srv.URL,
		AccessToken:  "stale",
		RefreshToken: "cmd-refresh",
		ExpiresAt:    time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	apiURL = f.srv.URL
	resetCredentialCache()

	// When
	const n = 20
	var wg sync.WaitGroup
	results := make([]*activeCredential, n)
	errs := make([]error, n)
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = resolveCredential(context.Background())
		}(i)
	}
	close(start)
	wg.Wait()

	// Then
	if got := f.refreshCount(); got != 1 {
		t.Errorf("refresh POSTs = %d, want exactly 1 (herd collapsed)", got)
	}
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("caller %d: %v", i, errs[i])
		}
		if results[i].token != oauthAccess {
			t.Errorf("caller %d token = %q, want the refreshed access token", i, results[i].token)
		}
	}
}

func TestProjectNameResolvesForEnvironmentLookup(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	root := tempRepo(t)
	writeConfig(t, root, `{"project": "acme-api", "environment": "Development", "apiUrl": "`+f.srv.URL+`"}`)
	setMasterKey(t, f.srv.URL)

	// When
	out, err := run("", "flag", "list")

	// Then
	if err != nil {
		t.Fatalf("flag list: %v\noutput: %s", err, out)
	}
	if got := f.featuresEnv(); got != "1" {
		t.Errorf("features environment = %q, want env id resolved via the named project", got)
	}
}

func TestUnknownProjectNameErrors(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	root := tempRepo(t)
	writeConfig(t, root, `{"project": "ghost", "environment": "Development", "apiUrl": "`+f.srv.URL+`"}`)
	setMasterKey(t, f.srv.URL)

	// When / Then
	_, err := run("", "flag", "list")
	if err == nil || !strings.Contains(err.Error(), "ghost") {
		t.Errorf("err = %v, want a not-found error naming the project", err)
	}
}

func TestFlagsList(t *testing.T) {
	t.Run("human table with count", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "environment": "WqXhZk8sVY3dGgTqZ9pJmN", "apiUrl": "`+f.srv.URL+`"}`)
		setMasterKey(t, f.srv.URL)

		// When
		out, err := run("", "flag", "list")

		// Then
		if err != nil {
			t.Fatalf("flags list: %v\noutput: %s", err, out)
		}
		for _, want := range []string{
			"NAME", "TYPE", "STATE", "VALUE", "LIFECYCLE",
			"onboarding_banner", "standard", "on", "live",
			"max_items", "25", "2 flags",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want it to contain %q", out, want)
			}
		}
	})

	t.Run("json is a curated array with state hoisted", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "environment": "WqXhZk8sVY3dGgTqZ9pJmN", "apiUrl": "`+f.srv.URL+`"}`)
		setMasterKey(t, f.srv.URL)

		// When
		out, err := run("", "flag", "list", "--json")

		// Then
		if err != nil {
			t.Fatal(err)
		}
		var flags []map[string]any
		if err := json.Unmarshal([]byte(out), &flags); err != nil {
			t.Fatalf("parsing %q: %v", out, err)
		}
		if len(flags) != 2 {
			t.Fatalf("flags = %+v", flags)
		}
		if flags[0]["feature"] != "onboarding_banner" || flags[0]["enabled"] != true {
			t.Errorf("item = %+v, want curated fields at top level", flags[0])
		}
		if _, ok := flags[0]["environment_feature_state"]; ok {
			t.Errorf("item = %+v, want the raw nested state dropped", flags[0])
		}
		if _, ok := flags[0]["lifecycle_stage"]; !ok {
			t.Errorf("item = %+v, want lifecycle_stage present", flags[0])
		}
	})

	t.Run("empty", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		f.features["101"] = []map[string]any{}
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "environment": "WqXhZk8sVY3dGgTqZ9pJmN", "apiUrl": "`+f.srv.URL+`"}`)
		setMasterKey(t, f.srv.URL)

		// When
		out, err := run("", "flag", "list")

		// Then
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "No flags") {
			t.Errorf("output = %q, want a no-flags message", out)
		}
	})

	t.Run("environment from FLAGSMITH_ENVIRONMENT_KEY fallback", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "apiUrl": "`+f.srv.URL+`"}`)
		setMasterKey(t, f.srv.URL)
		setEnvCred(t, envEnvironmentKey, f.srv.URL, "WqXhZk8sVY3dGgTqZ9pJmN")

		// When
		out, err := run("", "flag", "list")

		// Then
		if err != nil {
			t.Fatalf("flags list: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "onboarding_banner") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("no environment errors", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "apiUrl": "`+f.srv.URL+`"}`)
		setMasterKey(t, f.srv.URL)

		// When
		_, err := run("", "flag", "list")

		// Then
		if err == nil || !strings.Contains(err.Error(), "environment") {
			t.Errorf("err = %v, want a missing-environment error", err)
		}
		if hint := hintFor(err); !strings.Contains(hint, "-e") || !strings.Contains(hint, "flagsmith init") {
			t.Errorf("hint = %q, want it to offer -e and `flagsmith init`", hint)
		}
	})

	t.Run("off state and a truncated long value", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		long := strings.Repeat("x", 200)
		f.features["101"] = []map[string]any{{
			"id": 1, "name": "blob", "type": "MULTIVARIATE",
			"environment_feature_state": map[string]any{"enabled": false, "feature_state_value": long},
		}}
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "environment": "WqXhZk8sVY3dGgTqZ9pJmN", "apiUrl": "`+f.srv.URL+`"}`)
		setMasterKey(t, f.srv.URL)

		// When
		out, err := run("", "flag", "list")

		// Then
		if err != nil {
			t.Fatalf("flags list: %v", err)
		}
		if !strings.Contains(out, "off") || !strings.Contains(out, "multivariate") || !strings.Contains(out, "…") {
			t.Errorf("output = %q, want off/multivariate/truncation", out)
		}
		if strings.Contains(out, long) {
			t.Errorf("output = %q, want the long value truncated", out)
		}
	})

	t.Run("multi-line JSON value stays on one row", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		f.features["101"] = []map[string]any{{
			"id": 1, "name": "blob", "type": "STANDARD",
			"environment_feature_state": map[string]any{
				"enabled": true, "feature_state_value": "[\n  {\n    \"value\": \"EQUAL\"\n  }\n]",
			},
		}}
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "environment": "WqXhZk8sVY3dGgTqZ9pJmN", "apiUrl": "`+f.srv.URL+`"}`)
		setMasterKey(t, f.srv.URL)

		// When
		out, err := run("", "flag", "list")

		// Then
		if err != nil {
			t.Fatalf("flags list: %v", err)
		}
		lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
		for _, l := range lines {
			// Any JSON fragment must sit on the blob row, not spill onto its own.
			if strings.Contains(l, `"value"`) && !strings.HasPrefix(l, "blob") {
				t.Errorf("value spilled onto its own row: %q", l)
			}
		}
		if !strings.Contains(out, `[ { "value": "EQUAL" } ]`) {
			t.Errorf("output = %q, want the value flattened to one line", out)
		}
	})
}

// The per-feature feature-segments reads behind flag list --segment fan out
// concurrently: the endpoint requires a feature filter, so one read per
// overridden feature is unavoidable, but the wall clock should pay for one.
func TestFlagListSegmentFansOut(t *testing.T) {
	// Given
	f := flagUpdateEnv(t)
	override := map[string]any{"enabled": true, "feature_state_value": "x"}
	f.features["101"] = []map[string]any{
		{"id": 1, "name": "alpha", "type": "STANDARD", "segment_feature_state": override,
			"environment_feature_state": map[string]any{"enabled": true, "feature_state_value": nil}},
		{"id": 2, "name": "bravo", "type": "STANDARD", "segment_feature_state": override,
			"environment_feature_state": map[string]any{"enabled": true, "feature_state_value": nil}},
		{"id": 3, "name": "charlie", "type": "STANDARD", "segment_feature_state": override,
			"environment_feature_state": map[string]any{"enabled": true, "feature_state_value": nil}},
	}
	for id := 1; id <= 3; id++ {
		withFeatureSegments(f, id, map[string]any{
			"id": 1200 + id, "segment": 12, "segment_name": "powerusers", "priority": id - 1, "environment": 1,
		})
	}
	withFeatureSegmentDelay(f, 30*time.Millisecond)

	// When
	out, err := run("", "flag", "list", "--segment", "12")

	// Then
	if err != nil {
		t.Fatalf("flag list --segment: %v\noutput: %s", err, out)
	}
	alpha, bravo, charlie := strings.Index(out, "alpha"), strings.Index(out, "bravo"), strings.Index(out, "charlie")
	if alpha == -1 || bravo == -1 || charlie == -1 || alpha > bravo || bravo > charlie {
		t.Errorf("output = %q, want alpha, bravo, charlie in order", out)
	}
	if got := f.featureSegmentsCalls(); got != 3 {
		t.Errorf("feature-segments calls = %d, want 3", got)
	}
	if got := f.featureSegmentsPeak(); got < 2 {
		t.Errorf("feature-segments peak concurrency = %d, want the reads fanned out (>= 2)", got)
	}
}

func TestFlagListSegment(t *testing.T) {
	t.Run("lists only the flags overridden for the segment", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true) // max_items with a segment override

		out, err := run("", "flag", "list", "--segment", "12")
		if err != nil {
			t.Fatalf("flag list --segment: %v\noutput: %s", err, out)
		}
		if f.featuresSeg() != "12" {
			t.Errorf("features segment = %q, want 12", f.featuresSeg())
		}
		for _, want := range []string{"NAME", "TYPE", "STATE", "VALUE", "max_items", "special", "on"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
		if strings.Contains(out, "LIFECYCLE") {
			t.Errorf("output = %q, segment list should drop LIFECYCLE", out)
		}
	})

	t.Run("--json is the segment-override shape", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)
		withFeatureSegments(f, 2, map[string]any{
			"id": 1200, "segment": 12, "segment_name": "powerusers", "priority": 1, "environment": 1,
		})

		out, err := run("", "flag", "list", "--segment", "12", "--json")
		if err != nil {
			t.Fatal(err)
		}
		var arr []map[string]any
		if err := json.Unmarshal([]byte(out), &arr); err != nil {
			t.Fatalf("parsing %q: %v", out, err)
		}
		if len(arr) != 1 || arr[0]["feature"] != "max_items" || arr[0]["enabled"] != true {
			t.Errorf("items = %+v", arr)
		}
		seg, _ := arr[0]["segment"].(map[string]any)
		if seg == nil || seg["id"] != float64(12) || seg["name"] != "powerusers" {
			t.Errorf("segment = %+v, want an {id, name} object", arr[0]["segment"])
		}
		if arr[0]["priority"] != float64(1) {
			t.Errorf("priority = %v, want 1", arr[0]["priority"])
		}
	})

	t.Run("no overrides for the segment", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, false) // max_items, no segment override

		out, err := run("", "flag", "list", "--segment", "99")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "No segment overrides") {
			t.Errorf("output = %q, want a no-overrides message", out)
		}
	})
}

func TestFlagGet(t *testing.T) {
	t.Run("detail view for a named feature", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "environment": "WqXhZk8sVY3dGgTqZ9pJmN", "apiUrl": "`+f.srv.URL+`"}`)
		setMasterKey(t, f.srv.URL)

		// When
		out, err := run("", "flag", "get", "max_items")

		// Then
		if err != nil {
			t.Fatalf("flag get: %v\noutput: %s", err, out)
		}
		for _, want := range []string{"max_items", "Value", "25", "Segment overrides", "Identity overrides", "Code references", "3"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want it to contain %q", out, want)
			}
		}
	})

	t.Run("json is the curated shape", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "environment": "WqXhZk8sVY3dGgTqZ9pJmN", "apiUrl": "`+f.srv.URL+`"}`)
		setMasterKey(t, f.srv.URL)

		// When
		out, err := run("", "flag", "get", "max_items", "--json")

		// Then
		if err != nil {
			t.Fatalf("flag get --json: %v", err)
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatalf("parsing %q: %v", out, err)
		}
		if v["feature"] != "max_items" || v["type"] != "standard" ||
			v["enabled"] != false || v["value"] != float64(25) ||
			v["segment_overrides"] != float64(1) || v["identity_overrides"] != float64(2) ||
			v["code_references"] != float64(3) {
			t.Errorf("curated view = %+v", v)
		}
		if _, ok := v["environment_feature_state"]; ok {
			t.Errorf("view = %+v, want no nested state", v)
		}
	})

	t.Run("case-insensitive exact match, not a contains match", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		f.features["101"] = []map[string]any{
			{"id": 1, "name": "checkout", "type": "STANDARD",
				"environment_feature_state": map[string]any{"enabled": true, "feature_state_value": "a"}},
			{"id": 2, "name": "checkout-v2", "type": "STANDARD",
				"environment_feature_state": map[string]any{"enabled": false, "feature_state_value": "b"}},
		}
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "environment": "WqXhZk8sVY3dGgTqZ9pJmN", "apiUrl": "`+f.srv.URL+`"}`)
		setMasterKey(t, f.srv.URL)

		// When
		out, err := run("", "flag", "get", "CheckOut")

		// Then
		if err != nil {
			t.Fatalf("flag get: %v", err)
		}
		if strings.Contains(out, "checkout-v2") {
			t.Errorf("output = %q, matched the contains sibling instead of the exact name", out)
		}
		if !strings.Contains(out, "a") {
			t.Errorf("output = %q, want checkout's value", out)
		}
	})

	t.Run("unknown feature errors", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "environment": "WqXhZk8sVY3dGgTqZ9pJmN", "apiUrl": "`+f.srv.URL+`"}`)
		setMasterKey(t, f.srv.URL)

		// When / Then
		_, err := run("", "flag", "get", "ghost")
		if err == nil || !strings.Contains(err.Error(), "ghost") {
			t.Errorf("err = %v, want a not-found error naming the feature", err)
		}
	})

	t.Run("a null identity-override count shows 0", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		f.features["101"] = []map[string]any{{
			"id": 1, "name": "edgeflag", "type": "STANDARD",
			"num_segment_overrides": 0, "num_identity_overrides": nil,
			"environment_feature_state": map[string]any{"enabled": true, "feature_state_value": "x"},
		}}
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "environment": "WqXhZk8sVY3dGgTqZ9pJmN", "apiUrl": "`+f.srv.URL+`"}`)
		setMasterKey(t, f.srv.URL)

		// When
		out, err := run("", "flag", "get", "edgeflag")

		// Then
		if err != nil {
			t.Fatalf("flag get: %v", err)
		}
		if !strings.Contains(out, "Identity overrides") || !strings.Contains(out, "0") {
			t.Errorf("output = %q, want Identity overrides 0", out)
		}
	})
}

// flagUpdateEnv writes a config bound to project 101 / Development and returns
// the fake instance with admin credentials set.
func flagUpdateEnv(t *testing.T) *fakeInstance {
	t.Helper()
	isolateStorage(t)
	f := newFakeInstance(t)
	root := tempRepo(t)
	writeConfig(t, root, `{"project": 101, "environment": "WqXhZk8sVY3dGgTqZ9pJmN", "apiUrl": "`+f.srv.URL+`"}`)
	setMasterKey(t, f.srv.URL)
	return f
}

func TestFlagUpdate(t *testing.T) {
	// A partial write is the point of the endpoint: --enable sends the state it
	// changes and nothing else, so the value is left alone rather than echoed.
	t.Run("--enable sends only the state, and reprints the value it left alone", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)

		// When
		out, err := run("", "flag", "update", "max_items", "--enable", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag update: %v\noutput: %s", err, out)
		}
		if f.lastUpdateVerb != http.MethodPatch || f.lastUpdateFeat != "2" {
			t.Errorf("request = %s feature %s, want PATCH feature 2", f.lastUpdateVerb, f.lastUpdateFeat)
		}
		def := f.lastUpdate["environment_default"].(map[string]any)
		if def["enabled"] != true || len(def) != 1 {
			t.Errorf("environment_default = %+v, want enabled alone", def)
		}
		if _, ok := f.lastUpdate["segment_overrides"]; ok {
			t.Errorf("body = %+v, want no segment_overrides key", f.lastUpdate)
		}
		if !strings.Contains(out, "Enabled max_items") {
			t.Errorf("output = %q, want an Enabled confirmation", out)
		}
		if !strings.Contains(out, "25") {
			t.Errorf("output = %q, want the untouched value reprinted", out)
		}
	})

	t.Run("--value infers integer", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)

		// When
		out, err := run("", "flag", "update", "onboarding_banner", "--value", "42", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag update: %v", err)
		}
		val := f.lastUpdate["environment_default"].(map[string]any)["value"].(map[string]any)
		if val["type"] != "integer" || val["value"] != "42" {
			t.Errorf("value = %+v, want inferred integer 42", val)
		}
		if !strings.Contains(out, "Set onboarding_banner to 42") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("--type string keeps a numeric literal as a string, quoted in message", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)

		// When
		out, err := run("", "flag", "update", "max_items", "--value", "25", "--type", "string", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag update: %v", err)
		}
		val := f.lastUpdate["environment_default"].(map[string]any)["value"].(map[string]any)
		if val["type"] != "string" || val["value"] != "25" {
			t.Errorf("value = %+v, want string \"25\"", val)
		}
		if !strings.Contains(out, `Set max_items to "25"`) {
			t.Errorf("output = %q, want the string value quoted", out)
		}
	})

	t.Run("--enable and --disable conflict", func(t *testing.T) {
		f := flagUpdateEnv(t)
		_, err := run("", "flag", "update", "max_items", "--enable", "--disable", "--yes")
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Errorf("err = %v, want a usage error", err)
		}
		_ = f
	})

	t.Run("nothing to update errors", func(t *testing.T) {
		f := flagUpdateEnv(t)
		_, err := run("", "flag", "update", "max_items", "--yes")
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "nothing to update") {
			t.Errorf("err = %v, want a usage error", err)
		}
		_ = f
	})

	t.Run("workflow-gated environment is reported clearly", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withWorkflowGating(f)
		_, err := run("", "flag", "update", "max_items", "--enable", "--yes")
		if !errors.Is(err, api.ErrWorkflowGated) {
			t.Errorf("err = %v, want ErrWorkflowGated", err)
		}
	})

	t.Run("unknown feature errors before any write", func(t *testing.T) {
		f := flagUpdateEnv(t)
		_, err := run("", "flag", "update", "ghost", "--enable", "--yes")
		if err == nil || !strings.Contains(err.Error(), "ghost") {
			t.Errorf("err = %v, want a not-found error", err)
		}
		if f.lastUpdate != nil {
			t.Errorf("lastUpdate = %+v, want no write attempted", f.lastUpdate)
		}
	})

	t.Run("without --yes and no TTY exits 2", func(t *testing.T) {
		f := flagUpdateEnv(t)
		_, err := run("", "flag", "update", "max_items", "--enable")
		var ue *usageError
		if !errors.As(err, &ue) {
			t.Errorf("err = %v, want a usage error (confirmation needed)", err)
		}
		if f.lastUpdate != nil {
			t.Errorf("lastUpdate = %+v, want no write without confirmation", f.lastUpdate)
		}
	})
}

// withFeatureSegments registers the feature-segment rows (segment name +
// priority metadata) the fake returns for one feature.
func withFeatureSegments(f *fakeInstance, featureID int, rows ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.featureSegments == nil {
		f.featureSegments = map[string][]map[string]any{}
	}
	f.featureSegments[strconv.Itoa(featureID)] = rows
}

// withFeatureStates registers the admin featurestates rows the fake returns
// for one feature.
func withFeatureStates(f *fakeInstance, featureID int, rows ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.featureStates == nil {
		f.featureStates = map[string][]map[string]any{}
	}
	f.featureStates[strconv.Itoa(featureID)] = rows
}

// The fake serves requests concurrently (see fsPeak), so every field a handler
// reads is set through a locked setter rather than assigned directly.

// withOldInstance makes the fake answer the update-flag routes the way an
// instance without them does: a 404 from outside the API, carrying no detail.
func withOldInstance(f *fakeInstance) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.oldInstance = true
}

// withWorkflowGating makes update-flag refuse the write, as it does for an
// environment with change requests enabled.
func withWorkflowGating(f *fakeInstance) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.workflowGated = true
}

// withEdgeIdentities makes the project report use_edge_identities.
func withEdgeIdentities(f *fakeInstance) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.useEdge = true
}

// withFeatureSegmentDelay adds latency to feature-segments, so overlapping
// requests are observable in fsPeak.
func withFeatureSegmentDelay(f *fakeInstance, d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fsDelay = d
}

// withSegmentOverride sets project 101's features to a single max_items
// feature carrying an environment default and, optionally, a segment override.
func withSegmentOverride(f *fakeInstance, withOverride bool) {
	item := map[string]any{
		"id": 2, "name": "max_items", "type": "STANDARD",
		"num_segment_overrides": 1, "num_identity_overrides": 0,
		"environment_feature_state": map[string]any{"enabled": false, "feature_state_value": 25},
	}
	if withOverride {
		item["segment_feature_state"] = map[string]any{"enabled": true, "feature_state_value": "special"}
	}
	f.features["101"] = []map[string]any{item}
}

func TestFlagGetSegment(t *testing.T) {
	t.Run("shows the segment override", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)

		// When
		out, err := run("", "flag", "get", "max_items", "--segment", "12")

		// Then
		if err != nil {
			t.Fatalf("flag get --segment: %v\noutput: %s", err, out)
		}
		if got := f.featuresSeg(); got != "12" {
			t.Errorf("features segment = %q, want 12", got)
		}
		for _, want := range []string{"Segment", "12", "special", "on"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
	})

	t.Run("no override errors", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withSegmentOverride(f, false)

		// When / Then
		_, err := run("", "flag", "get", "max_items", "--segment", "99")
		if err == nil || !strings.Contains(err.Error(), "segment 99") {
			t.Errorf("err = %v, want a no-override error naming the segment", err)
		}
	})
}

func TestSegmentOverridePriorityView(t *testing.T) {
	// The priority and the segment's {id, name} come from the feature-segments
	// endpoint.
	overrideMeta := func(f *fakeInstance) {
		withFeatureSegments(f, 2, map[string]any{
			"id": 1200, "segment": 12, "segment_name": "powerusers", "priority": 1, "environment": 1,
		})
	}

	t.Run("get --segment shows the priority and segment name", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)
		overrideMeta(f)

		out, err := run("", "flag", "get", "max_items", "--segment", "12")
		if err != nil {
			t.Fatalf("flag get --segment: %v\noutput: %s", err, out)
		}
		for _, want := range []string{"Priority", "1", "powerusers (12)"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
	})

	t.Run("get --segment --json carries segment {id,name} and priority", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)
		overrideMeta(f)

		out, err := run("", "flag", "get", "max_items", "--segment", "12", "--json")
		if err != nil {
			t.Fatal(err)
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatalf("parsing %q: %v", out, err)
		}
		seg, _ := v["segment"].(map[string]any)
		if seg == nil || seg["id"] != float64(12) || seg["name"] != "powerusers" {
			t.Errorf("segment = %+v, want an {id, name} object", v["segment"])
		}
		if v["priority"] != float64(1) {
			t.Errorf("priority = %v, want 1", v["priority"])
		}
	})

	t.Run("update --segment reprints the detail with priority", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)
		overrideMeta(f)

		out, err := run("", "flag", "update", "max_items", "--segment", "12", "--value", "new", "--yes")
		if err != nil {
			t.Fatalf("flag update --segment: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "Priority") || !strings.Contains(out, "powerusers (12)") {
			t.Errorf("output = %q, want the detail view with Priority and the segment name", out)
		}
	})

	t.Run("missing metadata degrades to the bare id", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true) // no feature-segments row registered

		out, err := run("", "flag", "get", "max_items", "--segment", "12")
		if err != nil {
			t.Fatalf("flag get --segment: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "12") || strings.Contains(out, "(12)") {
			t.Errorf("output = %q, want the bare segment id without a name", out)
		}
	})
}

func TestFlagEnableDisable(t *testing.T) {
	t.Run("enable turns the environment default on, leaving the value alone", func(t *testing.T) {
		f := flagUpdateEnv(t) // max_items is off, integer 25
		out, err := run("", "flag", "enable", "max_items", "--yes")
		if err != nil {
			t.Fatalf("flag enable: %v\noutput: %s", err, out)
		}
		def := f.lastUpdate["environment_default"].(map[string]any)
		if def["enabled"] != true || len(def) != 1 {
			t.Errorf("environment_default = %+v, want enabled alone", def)
		}
		if !strings.Contains(out, "Enabled max_items") || !strings.Contains(out, "25") {
			t.Errorf("output = %q, want an Enabled confirmation and the kept value", out)
		}
	})

	t.Run("disable turns it off", func(t *testing.T) {
		f := flagUpdateEnv(t)
		out, err := run("", "flag", "disable", "max_items", "--yes")
		if err != nil {
			t.Fatalf("flag disable: %v", err)
		}
		if f.lastUpdate["environment_default"].(map[string]any)["enabled"] != false {
			t.Errorf("environment_default = %+v, want disabled", f.lastUpdate["environment_default"])
		}
		if !strings.Contains(out, "Disabled max_items") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("enable targets a segment override", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, false)
		if _, err := run("", "flag", "enable", "max_items", "--segment", "7", "--yes"); err != nil {
			t.Fatalf("flag enable --segment: %v", err)
		}
		ov := f.lastUpdate["segment_overrides"].([]any)[0].(map[string]any)
		if wireSegmentID(ov) != 7 || ov["enabled"] != true {
			t.Errorf("segment override = %+v, want enabled for segment 7", ov)
		}
	})

	t.Run("--segment and --identifier are mutually exclusive", func(t *testing.T) {
		flagUpdateEnv(t)
		_, err := run("", "flag", "enable", "max_items", "--segment", "7", "--identifier", "u1", "--yes")
		var ue *usageError
		if !errors.As(err, &ue) {
			t.Errorf("err = %v, want a usageError", err)
		}
	})
}

func TestFlagUpdateSegment(t *testing.T) {
	t.Run("writes the override alone, touching neither the default nor the rest", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)

		// When
		out, err := run("", "flag", "update", "max_items", "--segment", "12", "--value", "new", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag update --segment: %v\noutput: %s", err, out)
		}
		if _, ok := f.lastUpdate["environment_default"]; ok {
			t.Errorf("body = %+v, want no environment_default — nothing about it changed", f.lastUpdate)
		}
		ovs := f.lastUpdate["segment_overrides"].([]any)
		ov := ovs[0].(map[string]any)
		ovVal := ov["value"].(map[string]any)
		if wireSegmentID(ov) != 12 || ovVal["type"] != "string" || ovVal["value"] != "new" {
			t.Errorf("segment override = %+v, want value \"new\" for segment 12", ov)
		}
		if _, ok := ov["enabled"]; ok {
			t.Errorf("segment override = %+v, want no enabled key — a value edit must not touch the state", ov)
		}
		if !strings.Contains(out, `Set max_items to "new" for segment 12 in environment`) {
			t.Errorf("output = %q", out)
		}
	})

	// A new override is the one case the CLI states the inherited parts of
	// outright, rather than leaving them to the server.
	t.Run("a new override states the env default's state and joins at the end", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t) // onboarding_banner is on, with no overrides

		// When
		out, err := run("", "flag", "update", "onboarding_banner", "--segment", "7", "--value", "yo", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag update --segment: %v\noutput: %s", err, out)
		}
		ov := f.lastUpdate["segment_overrides"].([]any)[0].(map[string]any)
		if ov["enabled"] != true {
			t.Errorf("segment override = %+v, want enabled inherited from the env default (on)", ov)
		}
		if ov["priority"] != float64(0) {
			t.Errorf("segment override = %+v, want priority 0 — the first override", ov)
		}
	})

	// A new override has no feature-segment row to read a name from, so the
	// name the user typed (cached when it was resolved) is what names it.
	t.Run("a new override is still named, not shown as a bare id", func(t *testing.T) {
		// Given
		flagUpdateEnv(t)

		// When
		out, err := run("", "flag", "update", "onboarding_banner", "--segment", "us-adults", "--value", "yo", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag update --segment: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "for segment us-adults (42)") {
			t.Errorf("output = %q, want the segment named in the confirmation", out)
		}
		// Anchored to the detail's own row: the confirmation names the segment
		// too, so counting occurrences would not say where they are.
		if !regexp.MustCompile(`(?m)^Segment\s+us-adults \(42\)$`).MatchString(out) {
			t.Errorf("output = %q, want the detail to name the segment too", out)
		}
	})

	// The server rejects two overrides sharing a priority, so a new one has to
	// clear every existing priority rather than count them.
	t.Run("a new override joins past sparse priorities, not at their count", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withSegmentOverride(f, false)
		withFeatureSegments(f, 2,
			map[string]any{"id": 1200, "segment": 12, "segment_name": "powerusers", "priority": 10},
			map[string]any{"id": 4200, "segment": 42, "segment_name": "us-adults", "priority": 20},
		)

		// When
		if _, err := run("", "flag", "update", "max_items", "--segment", "7", "--enable", "--yes"); err != nil {
			t.Fatalf("flag update --segment: %v", err)
		}

		// Then
		ov := f.lastUpdate["segment_overrides"].([]any)[0].(map[string]any)
		if ov["priority"] != float64(21) {
			t.Errorf("segment override = %+v, want priority 21 — past the highest, not the count", ov)
		}
	})

	t.Run("a new override leaves the value to the server, which inherits it", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t) // max_items has 1 override, integer 25, off
		withSegmentOverride(f, false)
		withFeatureSegments(f, 2, map[string]any{
			"id": 1200, "segment": 12, "segment_name": "powerusers", "priority": 0,
		})

		// When
		_, err := run("", "flag", "update", "max_items", "--segment", "7", "--enable", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag update --segment: %v", err)
		}
		ov := f.lastUpdate["segment_overrides"].([]any)[0].(map[string]any)
		if wireSegmentID(ov) != 7 || ov["enabled"] != true || ov["priority"] != float64(1) {
			t.Errorf("segment override = %+v, want segment 7 enabled at priority 1", ov)
		}
		if _, ok := ov["value"]; ok {
			t.Errorf("segment override = %+v, want no value key — the server inherits it", ov)
		}
	})
}

// A mutation's post-update detail renders from the state the command itself
// wrote — the request carried it in full — so the expensive features list is
// fetched exactly once per invocation.
func TestFlagUpdateRendersWithoutRefetch(t *testing.T) {
	t.Run("enable renders the new state from one features fetch", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)

		// When
		out, err := run("", "flag", "enable", "max_items", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag enable: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "on") || !strings.Contains(out, "25") {
			t.Errorf("output = %q, want the updated state (on, value 25)", out)
		}
		if got := f.featuresCalls(); got != 1 {
			t.Errorf("features list calls = %d, want 1", got)
		}
	})

	t.Run("segment update reads override metadata once", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)
		withFeatureSegments(f, 2, map[string]any{
			"id": 1200, "segment": 12, "segment_name": "powerusers", "priority": 1, "environment": 1,
		})

		// When
		out, err := run("", "flag", "update", "max_items", "--segment", "12", "--value", "new", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag update --segment: %v\noutput: %s", err, out)
		}
		for _, want := range []string{"Priority", "powerusers (12)", "new"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
		if got := f.featuresCalls(); got != 1 {
			t.Errorf("features list calls = %d, want 1", got)
		}
		if got := f.featureSegmentsCalls(); got != 1 {
			t.Errorf("feature-segments calls = %d, want 1", got)
		}
	})

	t.Run("a priority move reprints the target priority", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)
		f.features["101"][0]["num_segment_overrides"] = 2
		withFeatureSegments(f, 2,
			map[string]any{"id": 1199, "segment": 9, "segment_name": "beta", "priority": 0, "environment": 1},
			map[string]any{"id": 1200, "segment": 12, "segment_name": "powerusers", "priority": 1, "environment": 1},
		)

		// When
		out, err := run("", "flag", "update", "max_items", "--segment", "12", "--priority", "0", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag update --priority: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "Priority") || !strings.Contains(out, "0") {
			t.Errorf("output = %q, want priority 0 in the detail", out)
		}
	})

	t.Run("a new override reports the appended priority", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withSegmentOverride(f, false)
		withFeatureSegments(f, 2, map[string]any{
			"id": 1200, "segment": 12, "segment_name": "powerusers", "priority": 0,
		})

		// When
		out, err := run("", "flag", "update", "max_items", "--segment", "7", "--enable", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag update --segment: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "Priority") || !strings.Contains(out, "1") {
			t.Errorf("output = %q, want appended priority 1", out)
		}
	})
}

func TestFlagSegmentByName(t *testing.T) {
	// The fake project has segments 42 "us-adults" and 57 "beta-optin".
	t.Run("flag list --segment resolves a name", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)

		out, err := run("", "flag", "list", "--segment", "us-adults")
		if err != nil {
			t.Fatalf("flag list --segment us-adults: %v\noutput: %s", err, out)
		}
		if f.featuresSeg() != "42" {
			t.Errorf("features segment = %q, want 42 resolved from the name", f.featuresSeg())
		}
	})

	t.Run("flag get --segment resolves a name", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)

		out, err := run("", "flag", "get", "max_items", "--segment", "us-adults")
		if err != nil {
			t.Fatalf("flag get --segment us-adults: %v\noutput: %s", err, out)
		}
		if f.featuresSeg() != "42" {
			t.Errorf("features segment = %q, want 42 resolved from the name", f.featuresSeg())
		}
	})

	t.Run("flag update --segment resolves a name", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)

		_, err := run("", "flag", "update", "max_items", "--segment", "beta-optin", "--enable", "--yes")
		if err != nil {
			t.Fatalf("flag update --segment beta-optin: %v", err)
		}
		ov := f.lastUpdate["segment_overrides"].([]any)[0].(map[string]any)
		if wireSegmentID(ov) != 57 {
			t.Errorf("segment = %v, want 57 resolved from beta-optin", ov["segment"])
		}
	})

	t.Run("flag disable --segment resolves a name", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)

		_, err := run("", "flag", "disable", "max_items", "--segment", "us-adults", "--yes")
		if err != nil {
			t.Fatalf("flag disable --segment us-adults: %v", err)
		}
		ov := f.lastUpdate["segment_overrides"].([]any)[0].(map[string]any)
		if wireSegmentID(ov) != 42 || ov["enabled"] != false {
			t.Errorf("segment override = %+v, want segment 42 disabled", ov)
		}
	})

	t.Run("flag delete --segment resolves a name", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)
		withFeatureSegments(f, 2, map[string]any{
			"id": 4200, "segment": 42, "segment_name": "us-adults", "priority": 0,
		})

		_, err := run("", "flag", "delete", "max_items", "--segment", "us-adults", "--yes")
		if err != nil {
			t.Fatalf("flag delete --segment us-adults: %v", err)
		}
		if f.deletedSegment != 42 {
			t.Errorf("deleted segment = %d, want 42 resolved from the name", f.deletedSegment)
		}
	})

	t.Run("resolution seeds the segment name cache", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)

		if _, err := run("", "flag", "list", "--segment", "us-adults"); err != nil {
			t.Fatalf("flag list --segment us-adults: %v", err)
		}
		names := cache.Load(f.srv.URL)
		if names.Segments["42"] != "us-adults" || names.Segments["57"] != "beta-optin" {
			t.Errorf("cached segments = %+v, want the listed segments merged", names.Segments)
		}
	})

	t.Run("delete names the segment from the override it removes", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)
		withFeatureSegments(f, 2, map[string]any{
			"id": 4200, "segment": 42, "segment_name": "us-adults", "priority": 0,
		})

		out, err := run("", "flag", "delete", "max_items", "--segment", "us-adults", "--yes")
		if err != nil {
			t.Fatalf("flag delete --segment us-adults: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "Deleted max_items override for segment us-adults (42) in environment") {
			t.Errorf("output = %q, want the segment named from its override row", out)
		}
	})

	t.Run("unknown segment name errors with the segment list hint", func(t *testing.T) {
		f := flagUpdateEnv(t)

		_, err := run("", "flag", "list", "--segment", "ghost")
		if err == nil || !strings.Contains(err.Error(), "ghost") {
			t.Errorf("err = %v, want a not-found error naming the segment", err)
		}
		if hint := hintFor(err); !strings.Contains(hint, "segment list") {
			t.Errorf("hint = %q, want the segment list hint", hint)
		}
		_ = f
	})
}

// withFeatureOverridesFixture arranges max_items (feature 2) with two segment
// overrides: beta-optin (57) at priority 0 value "blue", us-adults (42) at
// priority 1 value 25 (disabled). Row 9000 is the environment default, which
// override listings must skip.
func withFeatureOverridesFixture(f *fakeInstance) {
	withSegmentOverride(f, true)
	withFeatureSegments(f, 2,
		map[string]any{"id": 1200, "segment": 57, "segment_name": "beta-optin", "priority": 0, "environment": 1},
		map[string]any{"id": 1201, "segment": 42, "segment_name": "us-adults", "priority": 1, "environment": 1},
	)
	str := func(s string) map[string]any { return map[string]any{"type": "unicode", "string_value": s} }
	withFeatureStates(f, 2,
		map[string]any{"id": 9000, "feature_segment": nil, "enabled": false, "feature_state_value": str("default")},
		map[string]any{"id": 9001, "feature_segment": 1200, "enabled": true, "feature_state_value": str("blue")},
		map[string]any{"id": 9002, "feature_segment": 1201, "enabled": false, "feature_state_value": map[string]any{"type": "int", "integer_value": 25}},
	)
}

func TestFlagListFeatureOverrides(t *testing.T) {
	t.Run("lists a feature's overrides in priority order", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatureOverridesFixture(f)

		out, err := run("", "flag", "list", "--feature", "max_items")
		if err != nil {
			t.Fatalf("flag list --feature: %v\noutput: %s", err, out)
		}
		for _, want := range []string{
			"PRIORITY", "SEGMENT", "STATE", "VALUE",
			"beta-optin (57)", "us-adults (42)", "blue", "25", "2 overrides",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
		if beta, us := strings.Index(out, "beta-optin"), strings.Index(out, "us-adults"); beta > us {
			t.Errorf("output = %q, want beta-optin (priority 0) before us-adults (priority 1)", out)
		}
		if strings.Contains(out, "default") {
			t.Errorf("output = %q, want the environment default row skipped", out)
		}
	})

	t.Run("--json is an array of the override shape in priority order", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatureOverridesFixture(f)

		out, err := run("", "flag", "list", "--feature", "max_items", "--json")
		if err != nil {
			t.Fatal(err)
		}
		var arr []map[string]any
		if err := json.Unmarshal([]byte(out), &arr); err != nil {
			t.Fatalf("parsing %q: %v", out, err)
		}
		if len(arr) != 2 {
			t.Fatalf("items = %+v, want 2 overrides", arr)
		}
		first := arr[0]
		seg, _ := first["segment"].(map[string]any)
		if first["feature"] != "max_items" || first["priority"] != float64(0) ||
			seg == nil || seg["id"] != float64(57) || seg["name"] != "beta-optin" ||
			first["enabled"] != true || first["value"] != "blue" {
			t.Errorf("first = %+v", first)
		}
		if arr[1]["value"] != float64(25) || arr[1]["enabled"] != false {
			t.Errorf("second = %+v, want the typed int value as a scalar", arr[1])
		}
	})

	t.Run("--feature accepts an id", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatureOverridesFixture(f)

		out, err := run("", "flag", "list", "--feature", "2")
		if err != nil {
			t.Fatalf("flag list --feature 2: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "beta-optin") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("--feature and --segment are mutually exclusive", func(t *testing.T) {
		f := flagUpdateEnv(t)
		_, err := run("", "flag", "list", "--feature", "max_items", "--segment", "12")
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Errorf("err = %v, want a usage error", err)
		}
		_ = f
	})

	t.Run("unknown feature errors with the flag list hint", func(t *testing.T) {
		f := flagUpdateEnv(t)
		_, err := run("", "flag", "list", "--feature", "ghost")
		if err == nil || !strings.Contains(err.Error(), "ghost") {
			t.Errorf("err = %v, want a not-found error", err)
		}
		if hint := hintFor(err); !strings.Contains(hint, "flag list") {
			t.Errorf("hint = %q, want the flag list hint", hint)
		}
		_ = f
	})

	t.Run("no overrides", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true) // feature exists; no feature-segment rows

		out, err := run("", "flag", "list", "--feature", "max_items")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "No segment overrides") {
			t.Errorf("output = %q, want a no-overrides message", out)
		}
	})
}

func TestFlagListIdentityOverrides(t *testing.T) {
	t.Run("lists core identity overrides", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)
		f.mu.Lock()
		f.coreIdentities = map[string]int{"id-123": 501, "id-456": 502}
		f.coreOverrides = map[int]map[int]*fakeFS{
			501: {2: {id: 9100, enabled: true, value: "hero"}},
			502: {2: {id: 9101, enabled: false, value: "hello"}},
		}
		f.mu.Unlock()

		out, err := run("", "flag", "list", "--feature", "max_items", "--identities")
		if err != nil {
			t.Fatalf("flag list --feature --identities: %v\noutput: %s", err, out)
		}
		for _, want := range []string{
			"IDENTIFIER", "STATE", "VALUE",
			"id-123", "hero", "id-456", "hello", "2 overrides",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
	})

	t.Run("--json is the identity override shape", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)
		f.mu.Lock()
		f.coreIdentities = map[string]int{"id-123": 501}
		f.coreOverrides = map[int]map[int]*fakeFS{501: {2: {id: 9100, enabled: true, value: "hero"}}}
		f.mu.Unlock()

		out, err := run("", "flag", "list", "--feature", "max_items", "--identities", "--json")
		if err != nil {
			t.Fatal(err)
		}
		var arr []map[string]any
		if err := json.Unmarshal([]byte(out), &arr); err != nil {
			t.Fatalf("parsing %q: %v", out, err)
		}
		if len(arr) != 1 || arr[0]["identifier"] != "id-123" ||
			arr[0]["enabled"] != true || arr[0]["value"] != "hero" ||
			arr[0]["feature"] != "max_items" {
			t.Errorf("items = %+v", arr)
		}
	})

	t.Run("edge projects use the edge endpoint", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)
		f.mu.Lock()
		f.useEdge = true
		f.edgeOverrides = map[string]map[int]*fakeFS{
			"edge-user": {2: {enabled: true, value: "x"}},
		}
		f.mu.Unlock()

		out, err := run("", "flag", "list", "--feature", "max_items", "--identities")
		if err != nil {
			t.Fatalf("flag list --identities (edge): %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "edge-user") || !strings.Contains(out, "1 override") {
			t.Errorf("output = %q, want the edge override listed", out)
		}
	})

	t.Run("--identities without --feature exits 2", func(t *testing.T) {
		f := flagUpdateEnv(t)
		_, err := run("", "flag", "list", "--identities")
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "--feature") {
			t.Errorf("err = %v, want a usage error naming --feature", err)
		}
		_ = f
	})
}

// withMultivariateFlag adds banner_copy (feature 3) to project 101: two
// variants whose project-level defaults (30/50) have already drifted from the
// weights in force — 25/75 in the environment, 100/0 for segment 12's override
// — so a test can tell the scopes apart.
func withMultivariateFlag(f *fakeInstance) {
	f.features["101"] = append(f.features["101"], map[string]any{
		"id": 3, "name": "banner_copy", "type": "MULTIVARIATE",
		"description": "A/B banner text", "lifecycle_stage": "live",
		"num_segment_overrides": 1, "num_identity_overrides": 0,
		"code_references_counts":    []any{},
		"environment_feature_state": map[string]any{"enabled": true, "feature_state_value": "hello"},
		"segment_feature_state":     map[string]any{"enabled": true, "feature_state_value": "hello"},
		"multivariate_options": []any{
			map[string]any{"id": 30011, "type": "unicode", "string_value": "headline", "default_percentage_allocation": 30, "key": "hero"},
			map[string]any{"id": 30010, "type": "unicode", "string_value": "subhead", "default_percentage_allocation": 50, "key": "sub"},
		},
	})
	withFeatureSegments(f, 3, map[string]any{
		"id": 3100, "segment": 12, "segment_name": "early-adopters", "priority": 0,
	})
	allocations := func(hero, sub float64) []map[string]any {
		return []map[string]any{
			{"multivariate_feature_option": 30011, "percentage_allocation": hero},
			{"multivariate_feature_option": 30010, "percentage_allocation": sub},
		}
	}
	hello := map[string]any{"type": "unicode", "string_value": "hello"}
	withFeatureStates(f, 3,
		map[string]any{"id": 30, "enabled": true, "feature_segment": nil,
			"feature_state_value": hello, "multivariate_feature_state_values": allocations(25, 75)},
		map[string]any{"id": 31, "enabled": true, "feature_segment": 3100,
			"feature_state_value": hello, "multivariate_feature_state_values": allocations(100, 0)},
	)
}

// wireWeights reads the variants of one scope in an update-flag request body.
func wireWeights(scope map[string]any) map[int]float64 {
	weights := map[int]float64{}
	variants, _ := scope["variants"].([]any)
	for _, v := range variants {
		variant, _ := v.(map[string]any)
		weights[int(number(variant["id"]))] = number(variant["weight"])
	}
	return weights
}

func TestFlagUpdateWeight(t *testing.T) {
	t.Run("sends every variant, merged onto the environment's own weights", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withMultivariateFlag(f)

		// When
		out, err := run("", "flag", "update", "banner_copy", "--weight", "hero=20", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag update --weight: %v\noutput: %s", err, out)
		}
		def := f.lastUpdate["environment_default"].(map[string]any)
		// The unnamed variant keeps the environment's 75, not its project
		// default of 50 — and is still sent, since a partial list is rejected.
		if got := wireWeights(def); got[30011] != 20 || got[30010] != 75 || len(got) != 2 {
			t.Errorf("variants = %+v, want hero re-weighted to 20 and sub kept at 75", got)
		}
		if !strings.Contains(out, "Set banner_copy weights to hero=20 in environment") {
			t.Errorf("output = %q, want a weights confirmation", out)
		}
		// The detail reprint grows a Variants block, showing the new weights.
		for _, want := range []string{"Variants", "VALUE", "WEIGHT", "KEY", "ID", "headline", "20%", "subhead", "75%", "30011"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
	})

	t.Run("one --weight can carry comma-separated pairs, by key or id", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withMultivariateFlag(f)

		// When
		_, err := run("", "flag", "update", "banner_copy", "--weight", "hero=10,30010=20", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag update --weight: %v", err)
		}
		def := f.lastUpdate["environment_default"].(map[string]any)
		if got := wireWeights(def); got[30011] != 10 || got[30010] != 20 {
			t.Errorf("variants = %+v, want hero=10 and the id-referenced sub=20", got)
		}
	})

	t.Run("re-weights a segment override from its own distribution", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withMultivariateFlag(f)

		// When
		out, err := run("", "flag", "update", "banner_copy", "--segment", "12", "--weight", "hero=70", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag update --segment --weight: %v\noutput: %s", err, out)
		}
		ov := f.lastUpdate["segment_overrides"].([]any)[0].(map[string]any)
		// sub keeps the override's own 0, not the environment's 75.
		if got := wireWeights(ov); got[30011] != 70 || got[30010] != 0 {
			t.Errorf("variants = %+v, want the override's own sub=0 kept", got)
		}
		if !strings.Contains(out, "Set banner_copy weights to hero=70 for segment early-adopters (12)") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("composes with a state and value change in one request", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withMultivariateFlag(f)

		// When
		out, err := run("", "flag", "update", "banner_copy",
			"--disable", "--value", "bye", "--weight", "hero=50,sub=50", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag update: %v\noutput: %s", err, out)
		}
		f.mu.Lock()
		calls := f.updateCalls
		f.mu.Unlock()
		if calls != 1 {
			t.Errorf("update calls = %d, want one request", calls)
		}
		def := f.lastUpdate["environment_default"].(map[string]any)
		if def["enabled"] != false || def["value"].(map[string]any)["value"] != "bye" {
			t.Errorf("environment_default = %+v, want disabled with the new value", def)
		}
		if got := wireWeights(def); got[30011] != 50 || got[30010] != 50 {
			t.Errorf("variants = %+v, want an even split", got)
		}
	})

	// Weights that overflow, name nothing, or aren't weights at all are caught
	// before the write: the endpoint would reject some of them, and take an
	// unknown key as a new variant.
	for _, tc := range []struct {
		name, arg, want string
	}{
		{"over 100 in total", "hero=40", ""}, // filled in below
		{"not a pair", "hero", "is not <key|id>=<percentage>"},
		{"not a percentage", "hero=lots", "is not a percentage"},
		{"not a number", "hero=NaN", "is not a percentage"},
		{"over 100 on its own", "hero=140", "is not a percentage"},
		{"negative", "hero=-1", "is not a percentage"},
		{"the same variant twice", "hero=10,hero=20", "given twice"},
		{"the same variant by key and by id", "hero=10,30011=20", "hero and 30011 are the same variant"},
		{"the same variant by id and by key", "30011=10,hero=20", "30011 and hero are the same variant"},
		{"an unknown key", "heroic=10", "is not a variant of banner_copy"},
		{"an unknown id", "99999=10", "is not a variant of banner_copy"},
		{"the control", "control=10", `"control" is not a variant`},
	} {
		t.Run(tc.name+" exits 2 without writing", func(t *testing.T) {
			// Given
			f := flagUpdateEnv(t)
			withMultivariateFlag(f)
			arg, want := tc.arg, tc.want
			if want == "" { // the environment's sub=75 makes hero=40 overflow
				want = "add up to 115%"
				arg = "hero=40,sub=75"
			}

			// When
			_, err := run("", "flag", "update", "banner_copy", "--weight", arg, "--yes")

			// Then
			var ue *usageError
			if !errors.As(err, &ue) || !strings.Contains(err.Error(), want) {
				t.Errorf("err = %v, want a usage error containing %q", err, want)
			}
			if f.lastUpdate != nil {
				t.Errorf("lastUpdate = %+v, want no write", f.lastUpdate)
			}
		})
	}

	t.Run("a feature with no variants exits 2, pointing at feature variant", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)

		// When
		_, err := run("", "flag", "update", "max_items", "--weight", "hero=10", "--yes")

		// Then
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "no variants to weight") {
			t.Errorf("err = %v, want a usage error", err)
		}
		if hint := hintFor(err); !strings.Contains(hint, "feature variant add") {
			t.Errorf("hint = %q, want a pointer to `feature variant add`", hint)
		}
		if f.lastUpdate != nil {
			t.Errorf("lastUpdate = %+v, want no write", f.lastUpdate)
		}
	})

	t.Run("an identity takes a value, not a distribution", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withMultivariateFlag(f)

		// When
		_, err := run("", "flag", "update", "banner_copy", "--identifier", "user-1", "--weight", "hero=10", "--yes")

		// Then
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Errorf("err = %v, want a usage error", err)
		}
		if f.lastUpdate != nil {
			t.Errorf("lastUpdate = %+v, want no write", f.lastUpdate)
		}
	})

	t.Run("bad syntax costs no request at all", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withMultivariateFlag(f)

		// When
		_, err := run("", "flag", "update", "banner_copy", "--weight", "=10", "--yes")

		// Then
		var ue *usageError
		if !errors.As(err, &ue) {
			t.Errorf("err = %v, want a usage error", err)
		}
		if got := f.featuresCalls(); got != 0 {
			t.Errorf("features calls = %d, want the flag parsed before any request", got)
		}
	})
}

func TestFlagGetVariants(t *testing.T) {
	t.Run("shows the environment's weights, not the variants' defaults", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withMultivariateFlag(f)

		// When
		out, err := run("", "flag", "get", "banner_copy")

		// Then
		if err != nil {
			t.Fatalf("flag get: %v\noutput: %s", err, out)
		}
		for _, want := range []string{"multivariate", "Variants", "headline", "25%", "subhead", "75%", "hero", "30011"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
		if strings.Contains(out, "30%") || strings.Contains(out, "50%") {
			t.Errorf("output = %q, want the environment's weights rather than the project defaults", out)
		}
		_ = f
	})

	t.Run("--json carries the variants", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withMultivariateFlag(f)

		// When
		out, err := run("", "flag", "get", "banner_copy", "--json")

		// Then
		if err != nil {
			t.Fatalf("flag get --json: %v", err)
		}
		var view struct {
			Type     string `json:"type"`
			Variants []struct {
				ID     int     `json:"id"`
				Key    string  `json:"key"`
				Value  any     `json:"value"`
				Weight float64 `json:"weight"`
			} `json:"variants"`
		}
		if err := json.Unmarshal([]byte(out), &view); err != nil {
			t.Fatalf("json: %v\noutput: %s", err, out)
		}
		if view.Type != "multivariate" || len(view.Variants) != 2 {
			t.Fatalf("view = %+v", view)
		}
		if v := view.Variants[0]; v.ID != 30011 || v.Key != "hero" || v.Value != "headline" || v.Weight != 25 {
			t.Errorf("first variant = %+v", v)
		}
		_ = f
	})

	t.Run("--segment shows the override's weights", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withMultivariateFlag(f)

		// When
		out, err := run("", "flag", "get", "banner_copy", "--segment", "12")

		// Then
		if err != nil {
			t.Fatalf("flag get --segment: %v\noutput: %s", err, out)
		}
		for _, want := range []string{"early-adopters (12)", "Variants", "headline", "100%", "subhead", "0%"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
		_ = f
	})

	t.Run("a flag without variants shows no Variants block, and costs no state read", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)

		// When
		out, err := run("", "flag", "get", "max_items")

		// Then
		if err != nil {
			t.Fatalf("flag get: %v\noutput: %s", err, out)
		}
		if strings.Contains(out, "Variants") {
			t.Errorf("output = %q, want no Variants block", out)
		}
		if got := f.featureStatesCalls(); got != 0 {
			t.Errorf("featurestates calls = %d, want 0 for a standard feature", got)
		}
	})
}

func TestFlagUpdatePriority(t *testing.T) {
	// max_items (feature 2) has one override, for segment 12 at priority 1.
	overrideMeta := func(f *fakeInstance) {
		withFeatureSegments(f, 2, map[string]any{
			"id": 1200, "segment": 12, "segment_name": "powerusers", "priority": 1, "environment": 1,
		})
	}

	t.Run("sends the priority in the segment override", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)
		overrideMeta(f)

		out, err := run("", "flag", "update", "max_items", "--segment", "12", "--priority", "0", "--yes")
		if err != nil {
			t.Fatalf("flag update --priority: %v\noutput: %s", err, out)
		}
		ov := f.lastUpdate["segment_overrides"].([]any)[0].(map[string]any)
		if ov["priority"] != float64(0) || len(ov) != 2 {
			t.Errorf("override = %+v, want the segment and priority 0 alone", ov)
		}
		if !strings.Contains(out, "Set max_items priority to 0 for segment powerusers (12) in environment") {
			t.Errorf("output = %q, want a priority confirmation naming the segment", out)
		}
		if !strings.Contains(out, "Priority") {
			t.Errorf("output = %q, want the detail reprint with Priority", out)
		}
	})

	t.Run("composes with --enable in the same request", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)
		overrideMeta(f)

		_, err := run("", "flag", "update", "max_items", "--segment", "12", "--disable", "--priority", "0", "--yes")
		if err != nil {
			t.Fatalf("flag update: %v", err)
		}
		ov := f.lastUpdate["segment_overrides"].([]any)[0].(map[string]any)
		if ov["priority"] != float64(0) || ov["enabled"] != false {
			t.Errorf("override = %+v, want priority 0 and disabled in one request", ov)
		}
	})

	t.Run("without --segment exits 2", func(t *testing.T) {
		f := flagUpdateEnv(t)
		_, err := run("", "flag", "update", "max_items", "--priority", "0", "--yes")
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "--segment") {
			t.Errorf("err = %v, want a usage error naming --segment", err)
		}
		if f.lastUpdate != nil {
			t.Errorf("lastUpdate = %+v, want no write", f.lastUpdate)
		}
	})

	// Priorities order the overrides but needn't be dense, so a number past
	// their count is a legitimate move, not a mistake to reject.
	t.Run("a sparse priority is sent as given", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)
		overrideMeta(f)

		if _, err := run("", "flag", "update", "max_items", "--segment", "12", "--priority", "50", "--yes"); err != nil {
			t.Fatalf("flag update --priority 50: %v", err)
		}
		ov := f.lastUpdate["segment_overrides"].([]any)[0].(map[string]any)
		if ov["priority"] != float64(50) {
			t.Errorf("override = %+v, want priority 50", ov)
		}
	})

	t.Run("a negative priority exits 2 before any write", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withSegmentOverride(f, true)
		overrideMeta(f)

		_, err := run("", "flag", "update", "max_items", "--segment", "12", "--priority", "-1", "--yes")
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "--priority") {
			t.Errorf("err = %v, want a usage error naming --priority", err)
		}
		if f.lastUpdate != nil {
			t.Errorf("lastUpdate = %+v, want no write", f.lastUpdate)
		}
	})
}

func TestFlagFeatureByID(t *testing.T) {
	// Default features: onboarding_banner (1), max_items (2).
	t.Run("get accepts a feature id", func(t *testing.T) {
		_ = flagUpdateEnv(t)

		out, err := run("", "flag", "get", "2")
		if err != nil {
			t.Fatalf("flag get 2: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "max_items") {
			t.Errorf("output = %q, want the feature resolved by id", out)
		}
	})

	t.Run("update by id sends and prints the canonical name", func(t *testing.T) {
		f := flagUpdateEnv(t)

		out, err := run("", "flag", "update", "2", "--enable", "--yes")
		if err != nil {
			t.Fatalf("flag update 2: %v\noutput: %s", err, out)
		}
		if f.lastUpdateFeat != "2" {
			t.Errorf("feature on the wire = %q, want id 2", f.lastUpdateFeat)
		}
		if !strings.Contains(out, "Enabled max_items") {
			t.Errorf("output = %q, want the canonical name in the message", out)
		}
	})

	t.Run("delete --segment by id resolves the feature", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatureSegments(f, 2, map[string]any{
			"id": 1200, "segment": 12, "segment_name": "powerusers", "priority": 0,
		})

		out, err := run("", "flag", "delete", "2", "--segment", "12", "--yes")
		if err != nil {
			t.Fatalf("flag delete 2: %v", err)
		}
		if f.deletedSegment != 12 {
			t.Errorf("deleted segment = %d, want 12", f.deletedSegment)
		}
		if !strings.Contains(out, "Deleted max_items override") {
			t.Errorf("output = %q, want the canonical name in the message", out)
		}
	})

	t.Run("reorder accepts a feature id", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatureOverridesFixture(f)

		_, err := run("", "flag", "reorder", "2", "us-adults", "beta-optin", "--yes")
		if err != nil {
			t.Fatalf("flag reorder 2: %v", err)
		}
		if f.lastUpdateFeat != "2" {
			t.Errorf("feature on the wire = %q, want id 2", f.lastUpdateFeat)
		}
	})
}

func TestFlagReorder(t *testing.T) {
	// Fixture: max_items has overrides beta-optin (57, priority 0, "blue",
	// on) and us-adults (42, priority 1, 25, off); env default off/25.

	t.Run("re-permutes every override in one request, writing priorities alone", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatureOverridesFixture(f)

		out, err := run("", "flag", "reorder", "max_items", "us-adults", "beta-optin", "--yes")
		if err != nil {
			t.Fatalf("flag reorder: %v\noutput: %s", err, out)
		}
		f.mu.Lock()
		calls := f.updateCalls
		f.mu.Unlock()
		if calls != 1 {
			t.Errorf("update calls = %d, want the whole reorder in one request", calls)
		}
		ovs := f.lastUpdate["segment_overrides"].([]any)
		if len(ovs) != 2 {
			t.Fatalf("segment_overrides = %+v, want both overrides", ovs)
		}
		first := ovs[0].(map[string]any)
		second := ovs[1].(map[string]any)
		if wireSegmentID(first) != 42 || first["priority"] != float64(0) {
			t.Errorf("first override = %+v, want us-adults at priority 0", first)
		}
		if wireSegmentID(second) != 57 || second["priority"] != float64(1) {
			t.Errorf("second override = %+v, want beta-optin at priority 1", second)
		}
		// Nothing but the priorities is sent, so no state can be disturbed by
		// a move — not the overrides', and not the environment default's.
		for _, ov := range []map[string]any{first, second} {
			if len(ov) != 2 {
				t.Errorf("override = %+v, want the segment and its priority alone", ov)
			}
		}
		if _, ok := f.lastUpdate["environment_default"]; ok {
			t.Errorf("body = %+v, want no environment_default", f.lastUpdate)
		}
		if !strings.Contains(out, "Reordered 2 segment overrides for max_items") {
			t.Errorf("output = %q, want a reorder confirmation", out)
		}
		// The resulting order is printed, us-adults now first, with each
		// override's untouched state read back from the response.
		if us, beta := strings.Index(out, "us-adults"), strings.Index(out, "beta-optin"); us == -1 || us > beta {
			t.Errorf("output = %q, want the resulting table with us-adults first", out)
		}
		for _, want := range []string{"25", "blue"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want each override's kept value (%s)", out, want)
			}
		}
	})

	t.Run("resolves refs and renders from data already in hand", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withFeatureOverridesFixture(f)

		// When
		out, err := run("", "flag", "reorder", "max_items", "us-adults", "beta-optin", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag reorder: %v\noutput: %s", err, out)
		}
		if got := f.segmentsCalls(); got != 0 {
			t.Errorf("segments list calls = %d, want 0 (names resolve from the override rows)", got)
		}
		if got := f.featureSegmentsCalls(); got != 1 {
			t.Errorf("feature-segments calls = %d, want 1", got)
		}
		if got := f.featureStatesCalls(); got != 0 {
			t.Errorf("featurestates calls = %d, want 0 (a priority move needs no state)", got)
		}
		if us, beta := strings.Index(out, "us-adults"), strings.Index(out, "beta-optin"); us == -1 || us > beta {
			t.Errorf("output = %q, want the resulting table with us-adults first", out)
		}
	})

	t.Run("an unknown name still gets the project-level error", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withFeatureOverridesFixture(f)

		// When
		_, err := run("", "flag", "reorder", "max_items", "beta-optin", "nope", "--yes")

		// Then
		if err == nil || !strings.Contains(err.Error(), `segment "nope" not found`) {
			t.Errorf("err = %v, want the segment-not-found error", err)
		}
		if f.lastUpdate != nil {
			t.Errorf("lastUpdate = %+v, want no write", f.lastUpdate)
		}
	})

	t.Run("a partial list exits 2 naming the missing segments", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatureOverridesFixture(f)

		_, err := run("", "flag", "reorder", "max_items", "beta-optin", "--yes")
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "us-adults") {
			t.Errorf("err = %v, want a usage error naming us-adults", err)
		}
		if f.lastUpdate != nil {
			t.Errorf("lastUpdate = %+v, want no write", f.lastUpdate)
		}
	})

	t.Run("a segment without an override exits 2", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatureOverridesFixture(f)

		_, err := run("", "flag", "reorder", "max_items", "beta-optin", "us-adults", "beta-cohort", "--yes")
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "beta-cohort") {
			t.Errorf("err = %v, want a usage error naming beta-cohort", err)
		}
		if f.lastUpdate != nil {
			t.Errorf("lastUpdate = %+v, want no write", f.lastUpdate)
		}
	})

	t.Run("a duplicate segment exits 2", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatureOverridesFixture(f)

		_, err := run("", "flag", "reorder", "max_items", "beta-optin", "beta-optin", "--yes")
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "beta-optin") {
			t.Errorf("err = %v, want a usage error naming the duplicate", err)
		}
		if f.lastUpdate != nil {
			t.Errorf("lastUpdate = %+v, want no write", f.lastUpdate)
		}
	})

	t.Run("without --yes and no TTY exits 2", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatureOverridesFixture(f)

		_, err := run("", "flag", "reorder", "max_items", "us-adults", "beta-optin")
		var ue *usageError
		if !errors.As(err, &ue) {
			t.Errorf("err = %v, want a usage error (confirmation needed)", err)
		}
		if f.lastUpdate != nil {
			t.Errorf("lastUpdate = %+v, want no write without confirmation", f.lastUpdate)
		}
	})
}

// withTwoSegmentOverrides gives max_items overrides for segments 12 and 42,
// each with its own state, so a write that must preserve one can be seen doing
// it.
func withTwoSegmentOverrides(f *fakeInstance) {
	withFeatureSegments(f, 2,
		map[string]any{"id": 1200, "segment": 12, "segment_name": "powerusers", "priority": 0},
		map[string]any{"id": 4200, "segment": 42, "segment_name": "us-adults", "priority": 1},
	)
	withFeatureStates(f, 2,
		map[string]any{"id": 10, "enabled": false, "feature_segment": nil,
			"feature_state_value": map[string]any{"type": "int", "integer_value": 25}},
		map[string]any{"id": 11, "enabled": true, "feature_segment": 1200,
			"feature_state_value": map[string]any{"type": "unicode", "string_value": "special"}},
		map[string]any{"id": 12, "enabled": false, "feature_segment": 4200,
			"feature_state_value": map[string]any{"type": "int", "integer_value": 99}},
	)
}

// An instance older than the update-flag endpoints has to say so: the 404 it
// answers with would otherwise read as a CLI bug worth reporting.
func TestFlagWritesNeedANewerInstance(t *testing.T) {
	for _, args := range [][]string{
		{"flag", "update", "max_items", "--enable"},
		{"flag", "enable", "max_items"},
		{"flag", "delete", "max_items", "--segment", "12"},
		{"flag", "reorder", "max_items", "powerusers"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			// Given
			f := flagUpdateEnv(t)
			withFeatureSegments(f, 2, map[string]any{
				"id": 1200, "segment": 12, "segment_name": "powerusers", "priority": 0,
			})
			withOldInstance(f)

			// When
			_, err := run("", append(args, "--yes")...)

			// Then
			if !errors.Is(err, api.ErrFlagWritesUnsupported) {
				t.Fatalf("err = %v, want ErrFlagWritesUnsupported", err)
			}
			// The instance's own version comes from /version, so "upgrade" can be
			// read against something.
			for _, want := range []string{"2.263.0", "2.262.0"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want it to mention %s", err, want)
				}
			}
			if hint := hintFor(err); !strings.Contains(hint, "Upgrade") {
				t.Errorf("hint = %q, want it to point at upgrading", hint)
			}
			if errors.Is(err, bug.ErrUnexpected) {
				t.Errorf("err = %v, want it not to read as a bug to report", err)
			}
		})
	}

	t.Run("reads keep working", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withOldInstance(f)

		// When / Then
		if out, err := run("", "flag", "get", "max_items"); err != nil {
			t.Errorf("flag get: %v\noutput: %s", err, out)
		}
		_ = f
	})
}

func TestFlagDelete(t *testing.T) {
	t.Run("deletes the one override, leaving the others alone", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withTwoSegmentOverrides(f)

		// When
		out, err := run("", "flag", "delete", "max_items", "--segment", "12", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag delete: %v\noutput: %s", err, out)
		}
		if f.deletedSegment != 12 {
			t.Errorf("deleted segment = %d, want 12", f.deletedSegment)
		}
		// Nothing is restated, so no write can touch the survivor.
		if f.lastUpdate != nil {
			t.Errorf("lastUpdate = %+v, want no update-flag write at all", f.lastUpdate)
		}
		if !strings.Contains(out, "Deleted max_items override for segment powerusers (12)") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("without --segment exits 2", func(t *testing.T) {
		f := flagUpdateEnv(t)
		_, err := run("", "flag", "delete", "max_items", "--yes")
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "--segment") {
			t.Errorf("err = %v, want a usage error naming --segment", err)
		}
		if f.deletedSegment != 0 {
			t.Errorf("deleted segment = %d, want no call", f.deletedSegment)
		}
	})

	t.Run("a segment with no override errors before any write", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withTwoSegmentOverrides(f)

		// When
		_, err := run("", "flag", "delete", "max_items", "--segment", "57", "--yes")

		// Then
		if err == nil || !strings.Contains(err.Error(), "segment 57") {
			t.Errorf("err = %v, want a not-found error naming the segment", err)
		}
		if f.deletedSegment != 0 {
			t.Errorf("deleted segment = %d, want no call", f.deletedSegment)
		}
	})
}

func TestUsageIsSingleLine(t *testing.T) {
	// Given / When
	out, err := run("", "--help")
	if err != nil {
		t.Fatal(err)
	}

	// Then
	if !strings.Contains(out, "flagsmith [command] [flags]") {
		t.Errorf("root usage = %q, want the single-line form", out)
	}
	if strings.Contains(out, "flagsmith [flags]\n") {
		t.Errorf("root usage still shows the two-line form:\n%s", out)
	}

	leaf, err := run("", "flag", "list", "--help")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(leaf, "flagsmith flag list [flags]") {
		t.Errorf("leaf usage = %q, want its own use line", leaf)
	}
}

func TestFlagIdentity(t *testing.T) {
	// max_items is feature id 2 in defaultFeatures; user-1 is core identity 501.

	// -i is the identity everywhere it appears, `eval` included.
	t.Run("-i is shorthand for --identifier", func(t *testing.T) {
		f := flagUpdateEnv(t)

		out, err := run("", "flag", "update", "max_items", "-i", "user-1", "--value", "42", "--yes")
		if err != nil {
			t.Fatalf("flag update -i: %v\noutput: %s", err, out)
		}
		if w := f.lastIdentityWrite; w["feature"] != float64(2) || w["feature_state_value"] != float64(42) {
			t.Errorf("core write = %+v, want -i to target the identity", w)
		}
	})

	t.Run("-i works for get and delete too", func(t *testing.T) {
		f := flagUpdateEnv(t)
		f.coreOverrides[501] = map[int]*fakeFS{2: {id: 9001, enabled: true, value: 7}}

		out, err := run("", "flag", "get", "max_items", "-i", "user-1")
		if err != nil {
			t.Fatalf("flag get -i: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "user-1") || !strings.Contains(out, "7") {
			t.Errorf("output = %q, want the identity's override", out)
		}
		if out, err = run("", "flag", "delete", "max_items", "-i", "user-1", "--yes"); err != nil {
			t.Fatalf("flag delete -i: %v\noutput: %s", err, out)
		}
	})

	t.Run("core: update creates an override via the core endpoint", func(t *testing.T) {
		f := flagUpdateEnv(t) // useEdge defaults to false

		out, err := run("", "flag", "update", "max_items", "--identifier", "user-1", "--value", "42", "--yes")
		if err != nil {
			t.Fatalf("flag update --identifier: %v\noutput: %s", err, out)
		}
		w := f.lastIdentityWrite
		if w["feature"] != float64(2) || w["enabled"] != false || w["feature_state_value"] != float64(42) {
			t.Errorf("core write = %+v", w)
		}
		if f.lastEdgeWrite != nil {
			t.Errorf("edge endpoint should not have been used: %+v", f.lastEdgeWrite)
		}
		if !strings.Contains(out, "Set max_items to 42 for identifier user-1") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("core: get shows the override", func(t *testing.T) {
		f := flagUpdateEnv(t)
		f.coreOverrides[501] = map[int]*fakeFS{2: {id: 9001, enabled: true, value: "custom"}}

		out, err := run("", "flag", "get", "max_items", "--identifier", "user-1")
		if err != nil {
			t.Fatalf("flag get --identifier: %v", err)
		}
		for _, want := range []string{"Identifier", "user-1", "custom", "on"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
	})

	t.Run("core: delete removes the override", func(t *testing.T) {
		f := flagUpdateEnv(t)
		f.coreOverrides[501] = map[int]*fakeFS{2: {id: 9001, enabled: true, value: "x"}}

		out, err := run("", "flag", "delete", "max_items", "--identifier", "user-1", "--yes")
		if err != nil {
			t.Fatalf("flag delete --identifier: %v", err)
		}
		if f.coreOverrides[501][2] != nil {
			t.Errorf("override still present: %+v", f.coreOverrides[501][2])
		}
		if !strings.Contains(out, "Deleted max_items override for identifier user-1") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("core: delete reports a missing identity before confirming", func(t *testing.T) {
		// Given an identifier the environment has never seen, and no --yes: the
		// confirmation would fail first if it came before the lookup.
		flagUpdateEnv(t)

		// When
		_, err := run("", "flag", "delete", "max_items", "--identifier", "ghost")

		// Then
		if err == nil || !strings.Contains(err.Error(), `identity "ghost" not found`) {
			t.Errorf("err = %v, want the missing identity", err)
		}
		if err != nil && strings.Contains(err.Error(), "--yes") {
			t.Error("asked to confirm deleting an override that does not exist")
		}
	})

	t.Run("edge: update via the identifier endpoint", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withEdgeIdentities(f)

		out, err := run("", "flag", "update", "max_items", "--identifier", "edge-user", "--enable", "--value", "7", "--yes")
		if err != nil {
			t.Fatalf("flag update --identifier (edge): %v\noutput: %s", err, out)
		}
		w := f.lastEdgeWrite
		if w["identifier"] != "edge-user" || w["feature"] != float64(2) || w["enabled"] != true || w["feature_state_value"] != float64(7) {
			t.Errorf("edge write = %+v", w)
		}
		if f.lastIdentityWrite != nil {
			t.Errorf("core endpoint should not have been used: %+v", f.lastIdentityWrite)
		}
		if !strings.Contains(out, "Set max_items to 7 for identifier edge-user") ||
			!strings.Contains(out, "Enabled max_items for identifier edge-user") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("edge: get resolves uuid then reads", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withEdgeIdentities(f)
		f.edgeOverrides["edge-user"] = map[int]*fakeFS{2: {enabled: false, value: "e"}}

		out, err := run("", "flag", "get", "max_items", "--identifier", "edge-user")
		if err != nil {
			t.Fatalf("flag get --identifier (edge): %v", err)
		}
		for _, want := range []string{"Identifier", "edge-user", "e", "off"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
	})

	t.Run("edge: delete via the identifier endpoint", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withEdgeIdentities(f)
		f.edgeOverrides["edge-user"] = map[int]*fakeFS{2: {enabled: true, value: "e"}}

		out, err := run("", "flag", "delete", "max_items", "--identifier", "edge-user", "--yes")
		if err != nil {
			t.Fatalf("flag delete --identifier (edge): %v", err)
		}
		if f.lastEdgeDelete["identifier"] != "edge-user" || f.lastEdgeDelete["feature"] != float64(2) {
			t.Errorf("edge delete body = %+v", f.lastEdgeDelete)
		}
		if f.edgeOverrides["edge-user"][2] != nil {
			t.Errorf("edge override still present")
		}
		if !strings.Contains(out, "Deleted max_items override for identifier edge-user") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("core: update resolves the identifier once", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		f.coreOverrides[501] = map[int]*fakeFS{2: {id: 9001, enabled: false, value: "x"}}

		// When
		out, err := run("", "flag", "update", "max_items", "--identifier", "user-1", "--enable", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag update --identifier: %v\noutput: %s", err, out)
		}
		if got := f.identityLookups(); got != 1 {
			t.Errorf("identifier lookups = %d, want 1", got)
		}
		if !strings.Contains(out, "on") || !strings.Contains(out, "x") {
			t.Errorf("output = %q, want the updated detail (on, value x)", out)
		}
	})

	t.Run("core: a new override inherits the env default state", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)

		// When
		out, err := run("", "flag", "update", "onboarding_banner", "--identifier", "user-1", "--value", "yo", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag update --identifier: %v\noutput: %s", err, out)
		}
		f.mu.Lock()
		w := f.lastIdentityWrite
		f.mu.Unlock()
		if w["enabled"] != true {
			t.Errorf("core write = %+v, want enabled inherited from the env default (on)", w)
		}
	})

	t.Run("core: a missing identity is created after one lookup", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)

		// When
		out, err := run("", "flag", "update", "max_items", "--identifier", "new-user", "--enable", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag update --identifier: %v\noutput: %s", err, out)
		}
		if got := f.identityLookups(); got != 1 {
			t.Errorf("identifier lookups = %d, want 1", got)
		}
		f.mu.Lock()
		_, created := f.coreIdentities["new-user"]
		w := f.lastIdentityWrite
		f.mu.Unlock()
		if !created {
			t.Errorf("identity new-user was not created")
		}
		if w["feature"] != float64(2) || w["enabled"] != true {
			t.Errorf("core write = %+v, want feature 2 enabled", w)
		}
	})

	t.Run("edge: update resolves the uuid once", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withEdgeIdentities(f)
		f.edgeOverrides["edge-user"] = map[int]*fakeFS{2: {enabled: false, value: "e"}}

		// When
		out, err := run("", "flag", "update", "max_items", "--identifier", "edge-user", "--enable", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag update --identifier (edge): %v\noutput: %s", err, out)
		}
		if got := f.edgeIdentityLookups(); got != 1 {
			t.Errorf("uuid lookups = %d, want 1", got)
		}
		if !strings.Contains(out, "on") {
			t.Errorf("output = %q, want the updated detail", out)
		}
	})

	t.Run("--segment and --identifier are mutually exclusive", func(t *testing.T) {
		flagUpdateEnv(t)
		_, err := run("", "flag", "update", "max_items", "--segment", "1", "--identifier", "user-1", "--yes")
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Errorf("err = %v, want a usage error", err)
		}
	})

	t.Run("delete demands a target", func(t *testing.T) {
		flagUpdateEnv(t)
		_, err := run("", "flag", "delete", "max_items", "--yes")
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "--identifier") {
			t.Errorf("err = %v, want a usage error naming --segment/--identifier", err)
		}
	})
}

func TestSegmentList(t *testing.T) {
	t.Run("hides feature-specific segments by default", func(t *testing.T) {
		flagUpdateEnv(t)
		out, err := run("", "segment", "list")
		if err != nil {
			t.Fatalf("segment list: %v\noutput: %s", err, out)
		}
		for _, want := range []string{"NAME", "ID", "CONDITIONS", "DESCRIPTION", "us-adults", "beta-optin", "2 segments"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
		if strings.Contains(out, "beta-cohort") {
			t.Errorf("output = %q, should hide feature-specific beta-cohort", out)
		}
	})

	t.Run("--include-feature-specific shows them", func(t *testing.T) {
		flagUpdateEnv(t)
		out, err := run("", "segment", "list", "--include-feature-specific")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "beta-cohort") || !strings.Contains(out, "3 segments") {
			t.Errorf("output = %q, want beta-cohort and 3 segments", out)
		}
	})

	t.Run("--json is an array of curated segments", func(t *testing.T) {
		flagUpdateEnv(t)
		out, err := run("", "segment", "list", "--json")
		if err != nil {
			t.Fatal(err)
		}
		var arr []map[string]any
		if err := json.Unmarshal([]byte(out), &arr); err != nil {
			t.Fatalf("parsing %q: %v", out, err)
		}
		if len(arr) != 2 {
			t.Errorf("segments = %+v, want 2", arr)
		}
	})
}

func TestSegmentGet(t *testing.T) {
	t.Run("renders the rule tree and a nudge", func(t *testing.T) {
		flagUpdateEnv(t)
		out, err := run("", "segment", "get", "us-adults") // by name
		if err != nil {
			t.Fatalf("segment get: %v\noutput: %s", err, out)
		}
		for _, want := range []string{
			"us-adults (42)", "All of the below:", "Any of the below:",
			"country", "IN", "US, CA", "age", "GREATER_THAN_INCLUSIVE",
			"flag list --segment 42",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
	})

	t.Run("--json decodes IN to an array and stamps $schema", func(t *testing.T) {
		flagUpdateEnv(t)
		out, err := run("", "segment", "get", "42", "--json") // by id
		if err != nil {
			t.Fatal(err)
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatalf("parsing %q: %v", out, err)
		}
		rules := v["rules"].(map[string]any)
		if rules["$schema"] == nil {
			t.Errorf("rules = %+v, want a $schema pointer", rules)
		}
		sub := rules["rules"].([]any)[0].(map[string]any)
		cond := sub["conditions"].([]any)[0].(map[string]any)
		arr, ok := cond["value"].([]any)
		if !ok || len(arr) != 2 || arr[0] != "US" || arr[1] != "CA" {
			t.Errorf("IN value = %v, want [\"US\",\"CA\"]", cond["value"])
		}
	})
}

func TestSegmentCreate(t *testing.T) {
	t.Run("encodes IN and wraps the rule", func(t *testing.T) {
		f := flagUpdateEnv(t)
		rule := `{"type":"ALL","rules":[{"type":"ANY","conditions":[{"property":"country","operator":"IN","value":["US","CA"]}]}]}`
		out, err := run("", "segment", "create", "newseg", "--rules", rule)
		if err != nil {
			t.Fatalf("segment create: %v\noutput: %s", err, out)
		}
		body := f.lastSegmentBody
		if body["name"] != "newseg" {
			t.Errorf("name = %v", body["name"])
		}
		top := body["rules"].([]any)[0].(map[string]any)
		sub := top["rules"].([]any)[0].(map[string]any)
		cond := sub["conditions"].([]any)[0].(map[string]any)
		if cond["value"] != `["US","CA"]` {
			t.Errorf("IN value on the wire = %v, want the JSON-array string", cond["value"])
		}
		if !strings.Contains(out, "Created segment newseg") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("sends a null property for a percentage split", func(t *testing.T) {
		f := flagUpdateEnv(t)
		rule := `{"type":"ALL","rules":[{"type":"ANY","conditions":[{"operator":"PERCENTAGE_SPLIT","value":"25"}]}]}`
		if out, err := run("", "segment", "create", "rollout", "--rules", rule); err != nil {
			t.Fatalf("segment create: %v\noutput: %s", err, out)
		}
		top := f.lastSegmentBody["rules"].([]any)[0].(map[string]any)
		cond := top["rules"].([]any)[0].(map[string]any)["conditions"].([]any)[0].(map[string]any)
		property, present := cond["property"]
		if !present || property != nil {
			t.Errorf("property = %v (present %v), want null on the wire", property, present)
		}
		if cond["operator"] != "PERCENTAGE_SPLIT" || cond["value"] != "25" {
			t.Errorf("condition = %v", cond)
		}
	})

	t.Run("requires --rules", func(t *testing.T) {
		flagUpdateEnv(t)
		_, err := run("", "segment", "create", "x")
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "--rules") {
			t.Errorf("err = %v, want a usage error naming --rules", err)
		}
	})

	t.Run("--feature resolves a name to an id", func(t *testing.T) {
		f := flagUpdateEnv(t)
		rule := `{"type":"ALL","conditions":[{"property":"beta","operator":"IS_SET"}]}`
		if _, err := run("", "segment", "create", "fs", "--rules", rule, "--feature", "max_items"); err != nil {
			t.Fatalf("segment create --feature: %v", err)
		}
		if f.lastSegmentBody["feature"] != float64(2) {
			t.Errorf("feature = %v, want 2 (max_items)", f.lastSegmentBody["feature"])
		}
	})

	t.Run("rejects a too-deep tree", func(t *testing.T) {
		flagUpdateEnv(t)
		deep := `{"type":"ALL","rules":[{"type":"ANY","rules":[{"type":"ALL","conditions":[]}]}]}`
		_, err := run("", "segment", "create", "deep", "--rules", deep)
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "two levels") {
			t.Errorf("err = %v, want a depth usage error", err)
		}
	})
}

func TestSegmentUpdate(t *testing.T) {
	t.Run("nothing to update errors without touching the segment", func(t *testing.T) {
		f := flagUpdateEnv(t)
		_, err := run("", "segment", "update", "us-adults")
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "nothing to update") {
			t.Errorf("err = %v, want a usage error", err)
		}
		if f.lastSegmentBody != nil {
			t.Errorf("segment was PUT despite no changes: %+v", f.lastSegmentBody)
		}
	})

	t.Run("keeps rules when only description changes", func(t *testing.T) {
		f := flagUpdateEnv(t)
		if _, err := run("", "segment", "update", "us-adults", "--description", "new desc"); err != nil {
			t.Fatalf("segment update: %v", err)
		}
		if f.lastSegmentBody["description"] != "new desc" || f.lastSegmentBody["rules"] == nil {
			t.Errorf("body = %+v, want new description with rules preserved", f.lastSegmentBody)
		}
	})

	t.Run("replaces the rule tree", func(t *testing.T) {
		f := flagUpdateEnv(t)
		rule := `{"type":"ALL","conditions":[{"property":"x","operator":"EQUAL","value":"1"}]}`
		if _, err := run("", "segment", "update", "42", "--rules", rule); err != nil {
			t.Fatalf("segment update --rules: %v", err)
		}
		top := f.lastSegmentBody["rules"].([]any)[0].(map[string]any)
		cond := top["conditions"].([]any)[0].(map[string]any)
		if cond["property"] != "x" {
			t.Errorf("body rules = %+v, want the replacement", f.lastSegmentBody["rules"])
		}
	})
}

func TestSegmentDelete(t *testing.T) {
	f := flagUpdateEnv(t)
	out, err := run("", "segment", "delete", "us-adults", "--yes")
	if err != nil {
		t.Fatalf("segment delete: %v", err)
	}
	if f.segments[42] != nil {
		t.Errorf("segment 42 still present")
	}
	if !strings.Contains(out, "Deleted segment us-adults (42)") {
		t.Errorf("output = %q", out)
	}
}

// withFeatures loads project 101 with feature-CRUD-shaped features (one
// multivariate, one archived), replacing the flag-oriented defaults.
func withFeatures(f *fakeInstance) {
	f.features["101"] = []map[string]any{
		{"id": 88, "name": "checkout-v2", "type": "STANDARD", "description": "New checkout flow",
			"initial_value": "green", "default_enabled": true, "is_archived": false,
			"multivariate_options": []any{}},
		{"id": 91, "name": "banner-copy", "type": "MULTIVARIATE", "description": "A/B banner text",
			"initial_value": "hello", "default_enabled": false, "is_archived": false,
			"multivariate_options": []any{
				map[string]any{"id": 201, "type": "unicode", "string_value": "headline", "default_percentage_allocation": 30, "key": "hero"},
				map[string]any{"id": 202, "type": "unicode", "string_value": "subhead", "default_percentage_allocation": 70, "key": "sub"},
			}},
		{"id": 40, "name": "legacy-copy", "type": "STANDARD", "description": "Retired",
			"initial_value": "old", "default_enabled": false, "is_archived": true,
			"multivariate_options": []any{}},
	}
}

func TestFeatureList(t *testing.T) {
	t.Run("hides archived by default", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatures(f)
		out, err := run("", "feature", "list")
		if err != nil {
			t.Fatalf("feature list: %v\noutput: %s", err, out)
		}
		if f.lastFeatArch != "false" {
			t.Errorf("is_archived param = %q, want false", f.lastFeatArch)
		}
		for _, want := range []string{"NAME", "ID", "TYPE", "DEFAULT VALUE", "DESCRIPTION", "checkout-v2", "banner-copy", "multivariate", "green", "2 features"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
		if strings.Contains(out, "legacy-copy") {
			t.Errorf("output = %q, should hide archived", out)
		}
	})

	t.Run("truncates a long value", func(t *testing.T) {
		f := flagUpdateEnv(t)
		long := strings.Repeat("x", 200)
		f.features["101"] = []map[string]any{{
			"id": 1, "name": "blob", "type": "STANDARD", "initial_value": long,
			"is_archived": false, "multivariate_options": []any{},
		}}
		out, err := run("", "feature", "list")
		if err != nil {
			t.Fatalf("feature list: %v", err)
		}
		if !strings.Contains(out, "…") || strings.Contains(out, long) {
			t.Errorf("output = %q, want the long value truncated", out)
		}
	})

	t.Run("--include-archived shows archived", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatures(f)
		out, err := run("", "feature", "list", "--include-archived")
		if err != nil {
			t.Fatal(err)
		}
		if f.lastFeatArch != "" {
			t.Errorf("is_archived param = %q, want unset", f.lastFeatArch)
		}
		if !strings.Contains(out, "legacy-copy") || !strings.Contains(out, "3 features") {
			t.Errorf("output = %q, want legacy-copy and 3 features", out)
		}
	})
}

func TestFeatureGet(t *testing.T) {
	t.Run("multivariate detail with variants", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatures(f)
		out, err := run("", "feature", "get", "banner-copy") // by name
		if err != nil {
			t.Fatalf("feature get: %v\noutput: %s", err, out)
		}
		// Human views mark every weight as the percentage it is.
		for _, want := range []string{"banner-copy (91)", "multivariate", "hello", "Variants", "headline", "30%", "hero", "subhead", "70%"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
	})

	t.Run("--json curated shape", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatures(f)
		out, err := run("", "feature", "get", "91", "--json") // by id
		if err != nil {
			t.Fatal(err)
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatalf("parsing %q: %v", out, err)
		}
		if v["type"] != "multivariate" || v["default_value"] != "hello" {
			t.Errorf("feature = %+v", v)
		}
		variants := v["variants"].([]any)
		v0 := variants[0].(map[string]any)
		if v0["value"] != "headline" || v0["weight"] != float64(30) || v0["key"] != "hero" {
			t.Errorf("variant = %+v", v0)
		}
	})
}

// Single-feature commands narrow the features fetch server-side with the
// search filter (a contains match on the name), keeping the exact-match
// narrowing client-side. An id ref can't match a name search, so it fetches
// unfiltered.
func TestFeatureSearchNarrowsFetch(t *testing.T) {
	t.Run("flag get by name sends search and matches exactly", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		f.features["101"] = []map[string]any{
			{"id": 7, "name": "checkout", "type": "STANDARD",
				"num_segment_overrides": 0, "num_identity_overrides": 0,
				"code_references_counts":    []any{},
				"environment_feature_state": map[string]any{"enabled": true, "feature_state_value": nil}},
			{"id": 8, "name": "checkout_v2", "type": "STANDARD",
				"num_segment_overrides": 0, "num_identity_overrides": 0,
				"code_references_counts":    []any{},
				"environment_feature_state": map[string]any{"enabled": false, "feature_state_value": nil}},
		}

		// When
		out, err := run("", "flag", "get", "checkout")

		// Then
		if err != nil {
			t.Fatalf("flag get: %v\noutput: %s", err, out)
		}
		if got := f.featuresSearch(); got != "checkout" {
			t.Errorf("search param = %q, want checkout", got)
		}
		if !strings.Contains(out, "checkout") || strings.Contains(out, "checkout_v2") {
			t.Errorf("output = %q, want exactly checkout", out)
		}
	})

	t.Run("an id ref sends no search", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)

		// When
		out, err := run("", "flag", "get", "2")

		// Then
		if err != nil {
			t.Fatalf("flag get: %v\noutput: %s", err, out)
		}
		if got := f.featuresSearch(); got != "" {
			t.Errorf("search param = %q, want empty", got)
		}
	})

	t.Run("feature get resolves a name via search", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withFeatures(f)

		// When
		out, err := run("", "feature", "get", "banner-copy")

		// Then
		if err != nil {
			t.Fatalf("feature get: %v\noutput: %s", err, out)
		}
		if got := f.featuresSearch(); got != "banner-copy" {
			t.Errorf("search param = %q, want banner-copy", got)
		}
	})

	t.Run("flag enable resolves a name via search", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)

		// When
		out, err := run("", "flag", "enable", "max_items", "--yes")

		// Then
		if err != nil {
			t.Fatalf("flag enable: %v\noutput: %s", err, out)
		}
		if got := f.featuresSearch(); got != "max_items" {
			t.Errorf("search param = %q, want max_items", got)
		}
	})
}

// A falsey value must switch the behaviour off, not merely be "set".
func TestFalseyEnvSwitches(t *testing.T) {
	t.Run("FLAGSMITH_JSON_OUTPUT=0 keeps human output", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		_ = f
		t.Setenv("FLAGSMITH_JSON_OUTPUT", "0")

		// When
		out, err := run("", "organisation", "list")

		// Then
		if err != nil {
			t.Fatalf("organisation list: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "NAME") || strings.HasPrefix(strings.TrimSpace(out), "[") {
			t.Errorf("output = %q, want the human table", out)
		}
	})

	t.Run("FLAGSMITH_NO_INPUT=false still prompts", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		_ = f
		fakeTTY(t)
		t.Setenv("FLAGSMITH_NO_INPUT", "false")

		// When
		out, err := run("n\n", "project", "delete", "101")

		// Then
		if err != nil {
			t.Fatalf("project delete: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "Aborted; nothing deleted.") {
			t.Errorf("output = %q, want the prompt to have run and been declined", out)
		}
	})
}

// A standard feature has no variants, and an empty list renders []. The slice is
// built in the command, so it never passes through getList's normalisation.
func TestFeatureVariantListEmptyIsArray(t *testing.T) {
	// Given
	f := flagUpdateEnv(t)
	withFeatures(f) // checkout-v2 is STANDARD

	// When
	out, err := run("", "feature", "variant", "list", "checkout-v2", "--json")

	// Then
	if err != nil {
		t.Fatalf("feature variant list --json: %v\noutput: %s", err, out)
	}
	if strings.TrimSpace(out) != "[]" {
		t.Errorf("output = %q, want []", out)
	}

	out, err = run("", "feature", "variant", "list", "checkout-v2", "--jq", ".[]")
	if err != nil {
		t.Fatalf("feature variant list --jq: %v\noutput: %s", err, out)
	}
	if strings.TrimSpace(out) != "" {
		t.Errorf("output = %q, want nothing", out)
	}
}

func TestFeatureCreate(t *testing.T) {
	t.Run("standard with a default value", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatures(f)
		out, err := run("", "feature", "create", "checkout-3", "--value", "blue", "--description", "d", "--enabled")
		if err != nil {
			t.Fatalf("feature create: %v\noutput: %s", err, out)
		}
		b := f.lastFeatureBody
		if b["name"] != "checkout-3" || b["initial_value"] != "blue" || b["description"] != "d" || b["default_enabled"] != true {
			t.Errorf("body = %+v", b)
		}
		if !strings.Contains(out, "Created feature checkout-3") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("--default-value is an alias for --value", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatures(f)
		if _, err := run("", "feature", "create", "aliased", "--default-value", "teal"); err != nil {
			t.Fatalf("feature create --default-value: %v", err)
		}
		if f.lastFeatureBody["initial_value"] != "teal" {
			t.Errorf("body = %+v, want initial_value teal", f.lastFeatureBody)
		}
	})

	t.Run("multivariate with inline variants types by JSON value", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatures(f)
		variants := `[{"value":"a","weight":30},{"value":42,"weight":70}]`
		if _, err := run("", "feature", "create", "banner-2", "--value", "hello", "--variants", variants); err != nil {
			t.Fatalf("feature create --variants: %v", err)
		}
		opts := f.lastFeatureBody["multivariate_options"].([]any)
		o0 := opts[0].(map[string]any)
		o1 := opts[1].(map[string]any)
		if o0["type"] != "unicode" || o0["string_value"] != "a" || o0["default_percentage_allocation"] != float64(30) {
			t.Errorf("variant 0 = %+v", o0)
		}
		if o1["type"] != "int" || o1["integer_value"] != float64(42) || o1["default_percentage_allocation"] != float64(70) {
			t.Errorf("variant 1 = %+v", o1)
		}
	})
}

func TestFeatureUpdate(t *testing.T) {
	t.Run("description", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatures(f)
		if _, err := run("", "feature", "update", "checkout-v2", "--description", "redesign"); err != nil {
			t.Fatalf("feature update: %v", err)
		}
		if f.lastFeatureBody["description"] != "redesign" {
			t.Errorf("body = %+v", f.lastFeatureBody)
		}
	})

	t.Run("archive and unarchive", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatures(f)
		if _, err := run("", "feature", "update", "checkout-v2", "--archive"); err != nil {
			t.Fatalf("archive: %v", err)
		}
		if f.lastFeatureBody["is_archived"] != true {
			t.Errorf("archive body = %+v", f.lastFeatureBody)
		}
		if _, err := run("", "feature", "update", "legacy-copy", "--unarchive"); err != nil {
			t.Fatalf("unarchive: %v", err)
		}
		if f.lastFeatureBody["is_archived"] != false {
			t.Errorf("unarchive body = %+v", f.lastFeatureBody)
		}
	})

	t.Run("archive and unarchive conflict", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatures(f)
		_, err := run("", "feature", "update", "checkout-v2", "--archive", "--unarchive")
		var ue *usageError
		if !errors.As(err, &ue) {
			t.Errorf("err = %v, want a usage error", err)
		}
	})
}

func TestFeatureDelete(t *testing.T) {
	t.Run("--yes authorizes the delete", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatures(f)
		out, err := run("", "feature", "delete", "checkout-v2", "--yes")
		if err != nil {
			t.Fatalf("feature delete: %v", err)
		}
		for _, it := range f.features["101"] {
			if it["id"] == 88 {
				t.Errorf("feature 88 still present")
			}
		}
		if !strings.Contains(out, "Deleted feature checkout-v2 (88)") {
			t.Errorf("output = %q", out)
		}
	})

	// The core of the --no-input / --yes decoupling: a liveness switch must
	// never authorize a destructive action. Without --yes, the delete refuses
	// (exit 2, naming --yes) and performs no write.
	assertRefused := func(t *testing.T, f *fakeInstance, err error) {
		t.Helper()
		var ue *usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "--yes") {
			t.Errorf("err = %v, want a usage error (exit 2) naming --yes", err)
		}
		if it := f.featureByID("101", 88); it == nil {
			t.Errorf("feature 88 was deleted without --yes")
		}
	}

	t.Run("FLAGSMITH_NO_INPUT does not authorize the delete", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatures(f)
		t.Setenv("FLAGSMITH_NO_INPUT", "1")
		_, err := run("", "feature", "delete", "checkout-v2")
		assertRefused(t, f, err)
	})

	t.Run("--no-input does not authorize the delete", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatures(f)
		_, err := run("", "feature", "delete", "checkout-v2", "--no-input")
		assertRefused(t, f, err)
	})
}

func TestFeatureVariant(t *testing.T) {
	t.Run("list", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatures(f)
		out, err := run("", "feature", "variant", "list", "banner-copy")
		if err != nil {
			t.Fatalf("variant list: %v\noutput: %s", err, out)
		}
		for _, want := range []string{"VALUE", "WEIGHT", "KEY", "ID", "headline", "30%", "hero", "201", "subhead", "70%"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
	})

	t.Run("add types the value and posts to mv-options", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatures(f)
		out, err := run("", "feature", "variant", "add", "banner-copy", "--value", "cta", "--weight", "20", "--key", "button")
		if err != nil {
			t.Fatalf("variant add: %v\noutput: %s", err, out)
		}
		b := f.lastMVBody
		if b["type"] != "unicode" || b["string_value"] != "cta" || b["default_percentage_allocation"] != float64(20) ||
			b["key"] != "button" || b["feature"] != float64(91) {
			t.Errorf("mv body = %+v", b)
		}
		if !strings.Contains(out, "Added variant cta") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("add infers an integer value", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatures(f)
		if _, err := run("", "feature", "variant", "add", "banner-copy", "--value", "42", "--weight", "10"); err != nil {
			t.Fatalf("variant add: %v", err)
		}
		if f.lastMVBody["type"] != "int" || f.lastMVBody["integer_value"] != float64(42) {
			t.Errorf("mv body = %+v", f.lastMVBody)
		}
	})

	t.Run("update a variant by key", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatures(f)
		if _, err := run("", "feature", "variant", "update", "banner-copy", "hero", "--weight", "40"); err != nil {
			t.Fatalf("variant update: %v", err)
		}
		if f.lastMVBody["default_percentage_allocation"] != float64(40) {
			t.Errorf("mv body = %+v", f.lastMVBody)
		}
		// value untouched (only weight sent)
		if _, ok := f.lastMVBody["string_value"]; ok {
			t.Errorf("mv body = %+v, want only the weight sent", f.lastMVBody)
		}
	})

	t.Run("delete a variant by id", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatures(f)
		out, err := run("", "feature", "variant", "delete", "banner-copy", "201", "--yes")
		if err != nil {
			t.Fatalf("variant delete: %v", err)
		}
		feat := f.featureByID("101", 91)
		if len(feat["multivariate_options"].([]any)) != 1 {
			t.Errorf("options = %+v, want variant 201 removed", feat["multivariate_options"])
		}
		if !strings.Contains(out, "Deleted variant") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("unknown variant errors", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withFeatures(f)
		_, err := run("", "feature", "variant", "delete", "banner-copy", "nope", "--yes")
		if err == nil || !strings.Contains(err.Error(), "nope") {
			t.Errorf("err = %v, want a not-found error", err)
		}
	})
}

// withEnvironments loads project 101 with full environment records.
func withEnvironments(f *fakeInstance) {
	f.envs["101"] = []map[string]any{
		{"id": 1, "name": "Development", "api_key": "WqXhZk8sVY3dGgTqZ9pJmN", "project": 101, "description": "Local dev"},
		{"id": 2, "name": "Production", "api_key": "K2mVsGdXhZ8kQqZ9pJmNbJ", "project": 101, "description": "Live", "use_v2_feature_versioning": true},
	}
}

func TestEnvironmentKeyWithoutProject(t *testing.T) {
	const key = "K2mVsGdXhZ8kQqZ9pJmNbJ"
	for _, tc := range []struct {
		name     string
		args     []string
		envKey   string
		want     string
		wantGets int
		wantList int
		wantErr  string
	}{
		{name: "flag list by key", args: []string{"flag", "list", "-e", key}, wantGets: 1},
		{name: "flag list by SDK key", args: []string{"flag", "list"}, envKey: key, wantGets: 1},
		{name: "get JSON by key", args: []string{"environment", "get", key, "--jq", ".project"}, want: "101", wantGets: 1},
		{name: "name requires project", args: []string{"environment", "get", "Production"}, wantErr: "no project"},
		{name: "unknown key requires project", args: []string{"environment", "get", strings.Repeat("a", 22)}, wantErr: "no project", wantGets: 1},
		{name: "wrong explicit project", args: []string{"flag", "list", "-e", key, "--project", "999"}, wantErr: "not found in project 999", wantList: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given
			isolateStorage(t)
			f := newFakeInstance(t)
			withEnvironments(f)
			f.envs["999"] = []map[string]any{}
			tempRepo(t)
			setMasterKey(t, f.srv.URL)
			t.Setenv("FLAGSMITH_API_URL", f.srv.URL)
			setEnvCred(t, envEnvironmentKey, f.srv.URL, tc.envKey)
			t.Setenv("FLAGSMITH_SDK_API_URL", f.srv.URL)

			// When
			out, err := run("", tc.args...)

			// Then
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatalf("command: %v\noutput: %s", err, out)
			}
			if tc.want != "" && strings.TrimSpace(out) != tc.want {
				t.Errorf("output = %q, want %q", out, tc.want)
			}
			if tc.wantErr == "" && tc.args[0] == "flag" && f.featuresEnv() != "2" {
				t.Errorf("features environment = %q, want 2", f.featuresEnv())
			}
			if got := f.environmentGets(); got != tc.wantGets {
				t.Errorf("environment retrieves = %d, want %d", got, tc.wantGets)
			}
			if got := f.environmentLists(); got != tc.wantList {
				t.Errorf("environment lists = %d, want %d", got, tc.wantList)
			}
		})
	}
}

func TestEnvironment(t *testing.T) {
	t.Run("list", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withEnvironments(f)
		out, err := run("", "environment", "list")
		if err != nil {
			t.Fatalf("environment list: %v\noutput: %s", err, out)
		}
		for _, want := range []string{"NAME", "KEY", "DESCRIPTION", "Development", "WqXhZk8sVY3dGgTqZ9pJmN", "Production", "2 environments"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
	})

	t.Run("env alias", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withEnvironments(f)
		out, err := run("", "env", "list")
		if err != nil || !strings.Contains(out, "Development") {
			t.Errorf("env alias: (%q, %v)", out, err)
		}
	})

	t.Run("get by name renders from the list row, project label from the cache", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		withEnvironments(f)
		root := tempRepo(t)
		writeConfig(t, root, `{"project": "acme-api", "environment": "WqXhZk8sVY3dGgTqZ9pJmN", "apiUrl": "`+f.srv.URL+`"}`)
		setMasterKey(t, f.srv.URL)

		// When
		out, err := run("", "environment", "get", "Production")

		// Then
		if err != nil {
			t.Fatalf("environment get: %v\noutput: %s", err, out)
		}
		for _, want := range []string{"Production (K2mVsGdXhZ8kQqZ9pJmNbJ)", "acme-api (101)", "Live"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
		if got := f.environmentGets(); got != 0 {
			t.Errorf("environment retrieves = %d, want 0 (the list row is enough)", got)
		}
		if got := f.projectGets(); got != 0 {
			t.Errorf("project retrieves = %d, want 0 (the label is cached)", got)
		}
	})

	t.Run("get with a cold name cache degrades to the bare project id", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withEnvironments(f)

		// When
		out, err := run("", "environment", "get", "Production")

		// Then
		if err != nil {
			t.Fatalf("environment get: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "101") || strings.Contains(out, "acme-api") {
			t.Errorf("output = %q, want the bare project id without a name", out)
		}
	})

	t.Run("--jq implies JSON and filters the retrieve payload", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		withEnvironments(f)

		// When
		out, err := run("", "environment", "get", "Production", "--jq", ".project")

		// Then
		if err != nil {
			t.Fatalf("environment get --jq: %v\noutput: %s", err, out)
		}
		if strings.TrimSpace(out) != "101" {
			t.Errorf("output = %q, want 101 (the retrieve payload's project)", out)
		}
		if got := f.environmentGets(); got != 1 {
			t.Errorf("environment retrieves = %d, want 1 under --jq", got)
		}
	})

	t.Run("--json mirrors the API fields via the retrieve payload", func(t *testing.T) {
		// The retrieve serializer is richer than the list row, so machine
		// output re-fetches for fidelity.
		f := flagUpdateEnv(t)
		withEnvironments(f)
		out, err := run("", "environment", "get", "Production", "--json")
		if err != nil {
			t.Fatal(err)
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatalf("parsing %q: %v", out, err)
		}
		if v["use_v2_feature_versioning"] != true || v["api_key"] != "K2mVsGdXhZ8kQqZ9pJmNbJ" {
			t.Errorf("env = %+v, want raw API fields", v)
		}
		if got := f.environmentGets(); got != 1 {
			t.Errorf("environment retrieves = %d, want 1 for --json fidelity", got)
		}
	})

	t.Run("create mints a key, project from context", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withEnvironments(f)
		out, err := run("", "environment", "create", "Staging")
		if err != nil {
			t.Fatalf("environment create: %v\noutput: %s", err, out)
		}
		if f.lastEnvBody["name"] != "Staging" || f.lastEnvBody["project"] != float64(101) {
			t.Errorf("body = %+v", f.lastEnvBody)
		}
		if !strings.Contains(out, "Created environment Staging") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("update by key", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withEnvironments(f)
		if _, err := run("", "environment", "update", "Production", "--description", "prod live"); err != nil {
			t.Fatalf("environment update: %v", err)
		}
		if f.lastEnvBody["description"] != "prod live" {
			t.Errorf("body = %+v", f.lastEnvBody)
		}
	})

	t.Run("delete", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withEnvironments(f)
		out, err := run("", "environment", "delete", "Development", "--yes")
		if err != nil {
			t.Fatalf("environment delete: %v", err)
		}
		if _, e := f.envByAPIKey("WqXhZk8sVY3dGgTqZ9pJmN"); e != nil {
			t.Errorf("Development still present")
		}
		if !strings.Contains(out, "Deleted environment Development") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("clone", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withEnvironments(f)
		out, err := run("", "environment", "clone", "Production", "Production Copy")
		if err != nil {
			t.Fatalf("environment clone: %v", err)
		}
		if f.lastEnvBody["name"] != "Production Copy" {
			t.Errorf("body = %+v", f.lastEnvBody)
		}
		if !strings.Contains(out, "Cloned Production into Production Copy") {
			t.Errorf("output = %q", out)
		}
	})
}

func TestEnvironmentDocument(t *testing.T) {
	t.Run("by name", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withEnvironments(f)
		out, err := run("", "environment", "document", "Production")
		if err != nil {
			t.Fatalf("environment document: %v\noutput: %s", err, out)
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("parsing %q: %v", out, err)
		}
		if doc["api_key"] != "K2mVsGdXhZ8kQqZ9pJmNbJ" || len(doc["feature_states"].([]any)) != 2 {
			t.Errorf("doc = %+v", doc)
		}
	})

	t.Run("no argument uses the context environment", func(t *testing.T) {
		f := flagUpdateEnv(t) // config environment = WqXhZk8sVY3dGgTqZ9pJmN (Development)
		withEnvironments(f)
		out, err := run("", "environment", "document")
		if err != nil {
			t.Fatalf("environment document: %v\noutput: %s", err, out)
		}
		var doc map[string]any
		json.Unmarshal([]byte(out), &doc)
		if doc["api_key"] != "WqXhZk8sVY3dGgTqZ9pJmN" {
			t.Errorf("doc api_key = %v, want the context environment", doc["api_key"])
		}
	})

	t.Run("--jq filters the document", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withEnvironments(f)
		out, err := run("", "environment", "document", "Production", "--jq", ".feature_states | length")
		if err != nil {
			t.Fatalf("environment document --jq: %v", err)
		}
		if strings.TrimSpace(out) != "2" {
			t.Errorf("out = %q, want 2", out)
		}
	})
}

func TestEnvironmentKey(t *testing.T) {
	t.Run("list", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withEnvironments(f)
		f.serverKeys["K2mVsGdXhZ8kQqZ9pJmNbJ"] = []map[string]any{
			{"id": 14, "name": "CI key", "active": true, "key": "ser.existing", "created_at": "2026-07-01T00:00:00Z"},
		}
		out, err := run("", "environment", "key", "list", "Production")
		if err != nil {
			t.Fatalf("key list: %v\noutput: %s", err, out)
		}
		for _, want := range []string{"NAME", "ID", "ACTIVE", "CI key", "14", "true"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
	})

	t.Run("create prints the secret once", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withEnvironments(f)
		out, err := run("", "environment", "key", "create", "Production", "--name", "backend")
		if err != nil {
			t.Fatalf("key create: %v\noutput: %s", err, out)
		}
		if f.lastServerKey["name"] != "backend" {
			t.Errorf("body = %+v", f.lastServerKey)
		}
		if !strings.Contains(out, "Created server-side key backend") || !strings.Contains(out, "ser.mintedKey000000000") {
			t.Errorf("output = %q, want the confirmation and the secret", out)
		}
	})

	t.Run("delete", func(t *testing.T) {
		f := flagUpdateEnv(t)
		withEnvironments(f)
		f.serverKeys["K2mVsGdXhZ8kQqZ9pJmNbJ"] = []map[string]any{{"id": 14, "name": "CI key", "active": true}}
		out, err := run("", "environment", "key", "delete", "Production", "14", "--yes")
		if err != nil {
			t.Fatalf("key delete: %v", err)
		}
		if len(f.serverKeys["K2mVsGdXhZ8kQqZ9pJmNbJ"]) != 0 {
			t.Errorf("key 14 still present")
		}
		if !strings.Contains(out, "Deleted server-side key 14") {
			t.Errorf("output = %q", out)
		}
	})
}

// evalEnv writes a config naming Development's client-side key, which doubles as
// the SDK credential. No Admin credential and no project are set: `evaluate`
// talks only to the SDK API, so every test here also proves it needs neither.
func evalEnv(t *testing.T) *fakeInstance {
	t.Helper()
	isolateStorage(t)
	f := newFakeInstance(t)
	root := tempRepo(t)
	writeConfig(t, root, `{"environment": "WqXhZk8sVY3dGgTqZ9pJmN", "apiUrl": "`+f.srv.URL+`"}`)
	return f
}

// evalDoc parses an evaluate command's machine-readable output.
func evalDoc(t *testing.T, out string) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("parsing %q: %v", out, err)
	}
	return doc
}

// captureOSStderr collects what run writes to the process's stderr — where a
// library's own logger lands, bypassing the command's writers entirely.
func captureOSStderr(t *testing.T, run func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = w
	// Deferred: run may not return — t.Fatal inside it would otherwise leave
	// os.Stderr pointing at the pipe, swallowing every later test's output.
	defer func() { os.Stderr = saved }()
	run()
	w.Close()
	logged, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	return string(logged)
}

func TestEvaluate(t *testing.T) {
	t.Run("human table with count", func(t *testing.T) {
		// Given
		evalEnv(t)

		// When
		out, err := run("", "evaluate")

		// Then
		if err != nil {
			t.Fatalf("evaluate: %v\noutput: %s", err, out)
		}
		for _, want := range []string{
			"FEATURE", "ENABLED", "VALUE",
			"onboarding_banner", "on", "-",
			"max_items", "off", "25", "2 flags",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want it to contain %q", out, want)
			}
		}
	})

	t.Run("the SDK's own logging never reaches stderr", func(t *testing.T) {
		// Given
		evalEnv(t)

		// When
		var err error
		logged := captureOSStderr(t, func() { _, err = run("", "evaluate") })

		// Then
		if err != nil {
			t.Fatalf("evaluate: %v", err)
		}
		if logged != "" {
			t.Errorf("stderr = %q, want the SDK's logger silenced", logged)
		}
	})

	t.Run("the invocation deadline bounds evaluation", func(t *testing.T) {
		// Given an SDK API slower than the deadline the user asked for.
		f := evalEnv(t)
		f.sdkDelay = 1200 * time.Millisecond
		t.Setenv("FLAGSMITH_TIMEOUT", "1")

		// When
		_, err := run("", "evaluate")

		// Then
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v, want the deadline to bound the SDK's request", err)
		}
	})

	t.Run("json is an EvaluationResult", func(t *testing.T) {
		// Given
		evalEnv(t)

		// When
		out, err := run("", "evaluate", "--json")

		// Then
		if err != nil {
			t.Fatalf("evaluate --json: %v\noutput: %s", err, out)
		}
		doc := evalDoc(t, out)
		if got, _ := doc["$schema"].(string); !strings.HasSuffix(got, "/sdk/evaluation-result.json") {
			t.Errorf("$schema = %q, want the SDK's evaluation-result schema", got)
		}
		flags, _ := doc["flags"].(map[string]any)
		if len(flags) != 2 {
			t.Fatalf("flags = %+v, want one entry per feature, keyed by name", flags)
		}
		banner, _ := flags["onboarding_banner"].(map[string]any)
		if banner["name"] != "onboarding_banner" || banner["enabled"] != true {
			t.Errorf("flag = %+v, want the resolved state", banner)
		}
		if v, ok := banner["value"]; !ok || v != nil {
			t.Errorf("flag = %+v, want an explicit null value — the schema requires the field", banner)
		}
		items, _ := flags["max_items"].(map[string]any)
		if items["value"] != float64(25) || items["enabled"] != false {
			t.Errorf("flag = %+v, want the resolved value", items)
		}
		for _, absent := range []string{"reason", "variant"} {
			if _, ok := items[absent]; ok {
				t.Errorf("flag = %+v, want %q omitted rather than invented", items, absent)
			}
		}
		if _, ok := doc["segments"]; ok {
			t.Errorf("doc = %+v, want segments omitted rather than invented", doc)
		}
	})

	t.Run("json carries the reason and variant the SDK API returned", func(t *testing.T) {
		// Given
		f := evalEnv(t)
		flags := sdkFlagsFrom(defaultFeatures())
		flags[0]["reason"] = "DEFAULT"
		flags[1]["reason"] = "SPLIT; weight=30"
		flags[1]["variant"] = "treatment"
		f.sdkEnvFlags["WqXhZk8sVY3dGgTqZ9pJmN"] = flags

		// When
		out, err := run("", "evaluate", "--json")

		// Then
		if err != nil {
			t.Fatalf("evaluate --json: %v\noutput: %s", err, out)
		}
		resolved, _ := evalDoc(t, out)["flags"].(map[string]any)
		items, _ := resolved["max_items"].(map[string]any)
		if items["reason"] != "SPLIT; weight=30" || items["variant"] != "treatment" {
			t.Errorf("flag = %+v, want the reason and variant it resolved by", items)
		}
		// A standard feature has no variant to report; the schema calls that null,
		// and an EvaluationResult that is already a subset omits it.
		banner, _ := resolved["onboarding_banner"].(map[string]any)
		if banner["reason"] != "DEFAULT" {
			t.Errorf("flag = %+v, want the reason it resolved by", banner)
		}
		if _, ok := banner["variant"]; ok {
			t.Errorf("flag = %+v, want no variant where none applied", banner)
		}
	})

	t.Run("the table adds VARIANT when SDK API returns a variant", func(t *testing.T) {
		// Given
		f := evalEnv(t)
		flags := sdkFlagsFrom(defaultFeatures())
		flags[0]["reason"] = "DEFAULT"
		flags[1]["reason"] = "TARGETING_MATCH; segment=power users"
		flags[1]["variant"] = "treatment"
		f.sdkEnvFlags["WqXhZk8sVY3dGgTqZ9pJmN"] = flags

		// When
		out, err := run("", "evaluate")

		// Then
		if err != nil {
			t.Fatalf("evaluate: %v\noutput: %s", err, out)
		}
		for _, want := range []string{
			"VARIANT", "REASON",
			"TARGETING_MATCH; segment=power users", "treatment", "DEFAULT",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want it to contain %q", out, want)
			}
		}
	})

	t.Run("the table drops the columns an SDK API left empty", func(t *testing.T) {
		// Given
		f := evalEnv(t)
		flags := sdkFlagsFrom(defaultFeatures())
		flags[0]["reason"], flags[1]["reason"] = "DEFAULT", "DEFAULT"
		f.sdkEnvFlags["WqXhZk8sVY3dGgTqZ9pJmN"] = flags

		// When
		out, err := run("", "evaluate")

		// Then
		if !strings.Contains(out, "REASON") {
			t.Errorf("output = %q, want the reason column", out)
		}
		if strings.Contains(out, "VARIANT") {
			t.Errorf("output = %q, want no variant column where nothing was bucketed", out)
		}
		if err != nil {
			t.Fatalf("evaluate: %v\noutput: %s", err, out)
		}
	})

	t.Run("--js is the frontend SDK's hydration state", func(t *testing.T) {
		// Given
		f := evalEnv(t)
		f.sdkEnvFlags["WqXhZk8sVY3dGgTqZ9pJmN"] = []map[string]any{
			{"enabled": true, "feature_state_value": "Welcome!",
				"feature": map[string]any{"id": 1, "name": "banner-text"}},
		}

		// When
		out, err := run("", "evaluate", "--js")

		// Then
		if err != nil {
			t.Fatalf("evaluate --js: %v\noutput: %s", err, out)
		}
		doc := evalDoc(t, out)
		api, _ := doc["api"].(string)
		if !strings.HasSuffix(api, "/api/v1/") {
			t.Errorf("api = %q, want the SDK API base with its trailing slash", api)
		}
		flags, _ := doc["flags"].(map[string]any)
		flag, ok := flags["banner-text"].(map[string]any)
		if !ok {
			t.Fatalf("flags = %+v, want the feature name as the key, verbatim", flags)
		}
		if flag["enabled"] != true || flag["value"] != "Welcome!" {
			t.Errorf("flag = %+v", flag)
		}
		if _, ok := flag["name"]; ok {
			t.Errorf("flag = %+v, want no name — the key is the name", flag)
		}
		if _, ok := doc["$schema"]; ok {
			t.Errorf("doc = %+v, want no $schema — this is not an EvaluationResult", doc)
		}
	})

	t.Run("--js and --json are mutually exclusive", func(t *testing.T) {
		// Given
		evalEnv(t)

		// When
		_, err := run("", "evaluate", "--js", "--json")

		// Then
		var usage *usageError
		if !errors.As(err, &usage) {
			t.Fatalf("err = %v, want a usage error", err)
		}
	})

	t.Run("--test makes a disabled flag a failure", func(t *testing.T) {
		// Given
		evalEnv(t)

		// When
		out, errOut, err := runSplit("", "evaluate", "max_items", "--test")

		// Then
		if err == nil {
			t.Fatal("err = nil, want the disabled flag to fail")
		}
		if !strings.Contains(err.Error(), "max_items is disabled") {
			t.Errorf("err = %v, want it to say the flag is disabled", err)
		}
		// A failure like any other: exit 1, reason on stderr
		if code := reportError(evaluateCmd, err); code != 1 {
			t.Errorf("exit code = %d, want 1", code)
		}
		if h := hintFor(err); h != "" {
			t.Errorf("hint = %q, want none", h)
		}
		// The environment is not named
		if strings.Contains(errOut, "WqXhZk8sVY3dGgTqZ9pJmN") {
			t.Errorf("stderr = %q, want no environment key", errOut)
		}
		// The flag itself still prints.
		if !strings.Contains(out, "max_items") || !strings.Contains(out, "off") {
			t.Errorf("stdout = %q, want the flag printed anyway", out)
		}
	})

	t.Run("--test passes an enabled flag through", func(t *testing.T) {
		// Given onboarding_banner is on.
		evalEnv(t)

		// When
		out, err := run("", "evaluate", "onboarding_banner", "--test")

		// Then
		if err != nil {
			t.Fatalf("evaluate --test: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "onboarding_banner") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("--test composes with --json", func(t *testing.T) {
		// Given
		evalEnv(t)

		// When
		out, _, err := runSplit("", "evaluate", "max_items", "--test", "--json")

		// Then
		if err == nil {
			t.Fatal("err = nil, want the disabled flag to fail")
		}
		if flag := evalDoc(t, out); flag["name"] != "max_items" || flag["enabled"] != false {
			t.Errorf("flag = %+v, want the entry printed as well", flag)
		}
	})

	t.Run("--test needs a named feature", func(t *testing.T) {
		// Given
		evalEnv(t)

		// When
		_, err := run("", "evaluate", "--test")

		// Then
		var usage *usageError
		if !errors.As(err, &usage) {
			t.Fatalf("err = %v, want a usage error", err)
		}
		if !strings.Contains(err.Error(), "--test") {
			t.Errorf("err = %v, want it to name the flag", err)
		}
	})

	t.Run("--js refuses a named feature", func(t *testing.T) {
		// Given
		evalEnv(t)

		// When
		_, err := run("", "evaluate", "max_items", "--js")

		// Then
		var usage *usageError
		if !errors.As(err, &usage) {
			t.Fatalf("err = %v, want a usage error — a one-flag state is a dud", err)
		}
	})

	t.Run("--jq filters whichever shape was asked for", func(t *testing.T) {
		// Given
		evalEnv(t)

		// When
		jsOut, err := run("", "evaluate", "--js", "--jq", ".flags.max_items.value")
		if err != nil {
			t.Fatalf("evaluate --js --jq: %v", err)
		}
		jsonOut, err := run("", "evaluate", "--jq", ".flags.max_items.name")
		if err != nil {
			t.Fatalf("evaluate --jq: %v", err)
		}

		// Then
		if strings.TrimSpace(jsOut) != "25" {
			t.Errorf("--js --jq = %q, want 25", jsOut)
		}
		if strings.TrimSpace(jsonOut) != "max_items" {
			t.Errorf("--jq = %q, want max_items", jsonOut)
		}
	})

	t.Run("--js warns rather than ship a state nothing can hydrate", func(t *testing.T) {
		// Given
		f := evalEnv(t)
		f.sdkEnvFlags["WqXhZk8sVY3dGgTqZ9pJmN"] = []map[string]any{}

		// When
		out, errOut, err := runSplit("", "evaluate", "--js")

		// Then
		if err != nil {
			t.Fatalf("evaluate --js: %v", err)
		}
		if !strings.Contains(errOut, "Warning:") {
			t.Errorf("stderr = %q, want a warning that the state is empty", errOut)
		}
		flags, _ := evalDoc(t, out)["flags"].(map[string]any)
		if len(flags) != 0 {
			t.Errorf("flags = %+v, want an empty map", flags)
		}
	})

	t.Run("eval is an accepted alias", func(t *testing.T) {
		// Given
		evalEnv(t)

		// When
		out, err := run("", "eval")

		// Then
		if err != nil {
			t.Fatalf("eval: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "2 flags") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("a single feature renders a detail view", func(t *testing.T) {
		// Given
		evalEnv(t)

		// When
		out, err := run("", "evaluate", "max_items")

		// Then
		if err != nil {
			t.Fatalf("evaluate max_items: %v\noutput: %s", err, out)
		}
		for _, want := range []string{"Feature", "max_items", "Enabled", "off", "Value", "25"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
		if strings.Contains(out, "onboarding_banner") {
			t.Errorf("output = %q, want only the named feature", out)
		}
		for _, absent := range []string{"Reason", "Variant"} {
			if strings.Contains(out, absent) {
				t.Errorf("output = %q, want no %q the SDK API never reported", out, absent)
			}
		}
	})

	t.Run("a single feature's detail view says why it resolved", func(t *testing.T) {
		// Given
		f := evalEnv(t)
		flags := sdkFlagsFrom(defaultFeatures())
		flags[1]["reason"], flags[1]["variant"] = "SPLIT; weight=30", "treatment"
		f.sdkEnvFlags["WqXhZk8sVY3dGgTqZ9pJmN"] = flags

		// When
		out, err := run("", "evaluate", "max_items")

		// Then
		if err != nil {
			t.Fatalf("evaluate max_items: %v\noutput: %s", err, out)
		}
		for _, want := range []string{"Variant", "treatment", "Reason", "SPLIT; weight=30"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
	})

	t.Run("an unknown feature errors with a hint", func(t *testing.T) {
		// Given
		evalEnv(t)

		// When
		_, err := run("", "evaluate", "nope")

		// Then
		if err == nil {
			t.Fatal("err = nil, want an error")
		}
		if !strings.Contains(err.Error(), `"nope"`) {
			t.Errorf("err = %v, want it to name the feature", err)
		}
		if !strings.Contains(hintFor(err), "flagsmith eval") {
			t.Errorf("hint = %q, want it to point at the listing", hintFor(err))
		}
	})

	t.Run("no flags", func(t *testing.T) {
		// Given
		f := evalEnv(t)
		f.sdkEnvFlags["WqXhZk8sVY3dGgTqZ9pJmN"] = []map[string]any{}

		// When
		out, err := run("", "evaluate")

		// Then
		if err != nil {
			t.Fatalf("evaluate: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "No flags.") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("without an environment key it names the way in", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"apiUrl": "`+f.srv.URL+`"}`)

		// When
		_, err := run("", "evaluate")

		// Then
		if err == nil {
			t.Fatal("err = nil, want an error")
		}
		if !strings.Contains(hintFor(err), "FLAGSMITH_ENVIRONMENT_KEY") {
			t.Errorf("hint = %q, want it to name the variable", hintFor(err))
		}
	})

	t.Run("FLAGSMITH_ENVIRONMENT_KEY evaluates on its own", func(t *testing.T) {
		// Given a config with no environment at all — the SDK credential is the
		// only environment reference, as it is in CI.
		isolateStorage(t)
		f := newFakeInstance(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"apiUrl": "`+f.srv.URL+`"}`)
		setEnvCred(t, envEnvironmentKey, f.srv.URL, "ser.serverSideSecret")
		f.sdkEnvFlags["ser.serverSideSecret"] = sdkFlagsFrom(defaultFeatures())

		// When
		out, err := run("", "evaluate")

		// Then
		if err != nil {
			t.Fatalf("evaluate: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "2 flags") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("the CLI's User-Agent replaces the SDK's", func(t *testing.T) {
		// Given
		f := evalEnv(t)

		// When
		if _, err := run("", "evaluate"); err != nil {
			t.Fatalf("evaluate: %v", err)
		}

		// Then
		agents := f.sdkAgents()
		if len(agents) != 1 || agents[0] != version.UserAgent() {
			t.Errorf("User-Agent = %q, want the CLI's %q", agents, version.UserAgent())
		}
	})

	t.Run("an unexpected status is reported without a stack of SDK prefixes", func(t *testing.T) {
		// Given
		f := evalEnv(t)
		f.sdkStatus = http.StatusInternalServerError

		// When
		_, err := run("", "evaluate")

		// Then
		if err == nil {
			t.Fatal("err = nil, want an error")
		}
		if strings.Contains(err.Error(), "flagsmith:") {
			t.Errorf("err = %v, want the SDK's own wording dropped", err)
		}
		if !strings.Contains(err.Error(), "500") {
			t.Errorf("err = %v, want it to carry the status", err)
		}
	})
}

// The environment context is a client-side key or a name, as it is everywhere
// else. Evaluation needs the key, and a name only costs an Admin lookup when the
// local name cache cannot answer — so the common case stays credential-free.
func TestEvaluateResolvesEnvironmentName(t *testing.T) {
	const productionKey = "K2mVsGdXhZ8kQqZ9pJmNbJ"

	// nameEnv points the context at an environment by name, with no Admin
	// credential; production is the only environment the SDK API answers for.
	nameEnv := func(t *testing.T, ref string) *fakeInstance {
		t.Helper()
		isolateStorage(t)
		f := newFakeInstance(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "environment": "`+ref+`", "apiUrl": "`+f.srv.URL+`"}`)
		delete(f.sdkEnvFlags, "WqXhZk8sVY3dGgTqZ9pJmN")
		f.sdkEnvFlags[productionKey] = sdkFlagsFrom(defaultFeatures())
		return f
	}

	t.Run("a cached name resolves without an Admin credential", func(t *testing.T) {
		// Given
		f := nameEnv(t, "Production")
		cache.Merge(f.srv.URL, &cache.Names{Environments: map[string]string{productionKey: "Production"}})

		// When
		out, err := run("", "evaluate")

		// Then
		if err != nil {
			t.Fatalf("evaluate: %v\noutput: %s", err, out)
		}
		if got := f.sdkSentKeys(); len(got) != 1 || got[0] != productionKey {
			t.Errorf("X-Environment-Key = %q, want the named environment's key", got)
		}
		if got := f.environmentLists(); got != 0 {
			t.Errorf("environment list calls = %d, want the cache to answer for free", got)
		}
	})

	t.Run("-e takes a name too", func(t *testing.T) {
		// Given
		f := nameEnv(t, "WqXhZk8sVY3dGgTqZ9pJmN")
		cache.Merge(f.srv.URL, &cache.Names{Environments: map[string]string{productionKey: "Production"}})

		// When
		out, err := run("", "evaluate", "-e", "Production")

		// Then
		if err != nil {
			t.Fatalf("evaluate -e: %v\noutput: %s", err, out)
		}
		if got := f.sdkSentKeys(); len(got) != 1 || got[0] != productionKey {
			t.Errorf("X-Environment-Key = %q, want the named environment's key", got)
		}
	})

	t.Run("an uncached name costs one Admin lookup, and is remembered", func(t *testing.T) {
		// Given
		f := nameEnv(t, "Production")
		setMasterKey(t, f.srv.URL)
		withEnvironments(f)

		// When
		out, err := run("", "evaluate")

		// Then
		if err != nil {
			t.Fatalf("evaluate: %v\noutput: %s", err, out)
		}
		if got := f.sdkSentKeys(); len(got) != 1 || got[0] != productionKey {
			t.Errorf("X-Environment-Key = %q, want the resolved key", got)
		}
		if got := f.environmentLists(); got != 1 {
			t.Errorf("environment list calls = %d, want exactly one", got)
		}
		if got := cache.Load(f.srv.URL).Environments[productionKey]; got != "Production" {
			t.Errorf("cache = %q, want the name remembered for next time", got)
		}
	})

	t.Run("an ambiguous cached name defers to the Admin API", func(t *testing.T) {
		// Given two projects' environments sharing a name in one instance-wide
		// cache. Only the Admin API can scope the name to this project.
		f := nameEnv(t, "Development")
		setMasterKey(t, f.srv.URL)
		withEnvironments(f)
		f.sdkEnvFlags["WqXhZk8sVY3dGgTqZ9pJmN"] = sdkFlagsFrom(defaultFeatures())
		cache.Merge(f.srv.URL, &cache.Names{Environments: map[string]string{
			"WqXhZk8sVY3dGgTqZ9pJmN": "Development",
			"OtherProjectDevKey1234": "Development",
		}})

		// When
		out, err := run("", "evaluate")

		// Then
		if err != nil {
			t.Fatalf("evaluate: %v\noutput: %s", err, out)
		}
		if got := f.sdkSentKeys(); len(got) != 1 || got[0] != "WqXhZk8sVY3dGgTqZ9pJmN" {
			t.Errorf("X-Environment-Key = %q, want this project's Development", got)
		}
	})

	t.Run("an uncached name without credentials says how to authenticate", func(t *testing.T) {
		// Given
		nameEnv(t, "Production")

		// When
		_, err := run("", "evaluate")

		// Then
		if !errors.Is(err, auth.ErrNotLoggedIn) {
			t.Errorf("err = %v, want the login error — a name cannot be resolved without one", err)
		}
	})

	t.Run("a key is never resolved, cache or no cache", func(t *testing.T) {
		// Given a key the cache has never seen and no credentials at all.
		f := nameEnv(t, productionKey)

		// When
		out, err := run("", "evaluate")

		// Then
		if err != nil {
			t.Fatalf("evaluate: %v\noutput: %s", err, out)
		}
		if got := f.environmentLists(); got != 0 {
			t.Errorf("environment list calls = %d, want a key used as-is", got)
		}
	})
}

func TestEvaluateIdentity(t *testing.T) {
	// The identity's own flags, distinguishable from the environment defaults.
	overridden := func() []map[string]any {
		flags := sdkFlagsFrom(defaultFeatures())
		flags[1]["enabled"], flags[1]["feature_state_value"] = true, 99
		return flags
	}

	t.Run("resolves for an identity, transiently by default", func(t *testing.T) {
		// Given
		f := evalEnv(t)
		f.sdkIdentityFlags["user-123"] = overridden()

		// When
		out, err := run("", "evaluate", "--identity", "user-123")

		// Then
		if err != nil {
			t.Fatalf("evaluate --identity: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "99") {
			t.Errorf("output = %q, want the identity's resolved value", out)
		}
		body := f.identifyBody()
		if body["identifier"] != "user-123" || body["transient"] != true {
			t.Errorf("body = %+v, want a transient identity", body)
		}
	})

	t.Run("an identity's variant and reason survive the identify call", func(t *testing.T) {
		// Given
		f := evalEnv(t)
		flags := overridden()
		flags[1]["reason"], flags[1]["variant"] = "SPLIT; weight=50", "treatment"
		f.sdkIdentityFlags["user-123"] = flags

		// When
		out, err := run("", "evaluate", "max_items", "--identity", "user-123", "--json")

		// Then
		if err != nil {
			t.Fatalf("evaluate --identity --json: %v\noutput: %s", err, out)
		}
		doc := evalDoc(t, out)
		if doc["reason"] != "SPLIT; weight=50" || doc["variant"] != "treatment" {
			t.Errorf("doc = %+v, want the identity's reason and variant", doc)
		}
	})

	// The flag commands name this --identifier; eval names it --identity. Both
	// spellings work here, so nobody has to remember which command uses which.
	for _, spelling := range []string{"--identity", "--identifier", "-i"} {
		t.Run("the identity is addressable as "+spelling, func(t *testing.T) {
			// Given
			f := evalEnv(t)
			f.sdkIdentityFlags["user-123"] = overridden()

			// When
			out, err := run("", "evaluate", spelling, "user-123")

			// Then
			if err != nil {
				t.Fatalf("evaluate %s: %v\noutput: %s", spelling, err, out)
			}
			if body := f.identifyBody(); body["identifier"] != "user-123" {
				t.Errorf("body = %+v, want the identity resolved", body)
			}
		})
	}

	t.Run("traits are typed by inference", func(t *testing.T) {
		// Given
		f := evalEnv(t)

		// When
		out, err := run("", "evaluate", "--identity", "user-123",
			"--trait", "plan=premium", "--trait", "age=42", "--trait", "score=1.5", "--trait", "beta=true")

		// Then
		if err != nil {
			t.Fatalf("evaluate --trait: %v\noutput: %s", err, out)
		}
		want := map[string]any{"plan": "premium", "age": float64(42), "score": 1.5, "beta": true}
		got := map[string]any{}
		for _, item := range f.identifyBody()["traits"].([]any) {
			trait := item.(map[string]any)
			got[trait["trait_key"].(string)] = trait["trait_value"]
		}
		if len(got) != len(want) {
			t.Fatalf("traits = %+v, want %+v", got, want)
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("trait %s = %#v, want %#v", k, got[k], v)
			}
		}
	})

	t.Run("--persist opts into persistence", func(t *testing.T) {
		// Given
		f := evalEnv(t)

		// When
		if _, err := run("", "eval", "--identity", "user-123", "--trait", "plan=premium", "--persist"); err != nil {
			t.Fatalf("evaluate --persist: %v", err)
		}

		// Then
		if body := f.identifyBody(); body["transient"] != false {
			t.Errorf("body = %+v, want transient dropped", body)
		}
	})

	t.Run("traits alone evaluate an anonymous identity", func(t *testing.T) {
		// Given
		f := evalEnv(t)
		f.sdkIdentityFlags[""] = overridden()

		// When
		out, err := run("", "evaluate", "--trait", "country=US")

		// Then
		if err != nil {
			t.Fatalf("evaluate --trait: %v\noutput: %s", err, out)
		}
		body := f.identifyBody()
		if body["identifier"] != "" || body["transient"] != true {
			t.Errorf("body = %+v, want an anonymous transient identity", body)
		}
		if !strings.Contains(out, "99") {
			t.Errorf("output = %q, want the anonymous identity's flags", out)
		}
	})

	t.Run("--persist without an identity is a usage error", func(t *testing.T) {
		// Given
		evalEnv(t)

		// When
		_, err := run("", "evaluate", "--trait", "country=US", "--persist")

		// Then
		var usage *usageError
		if !errors.As(err, &usage) {
			t.Fatalf("err = %v, want a usage error", err)
		}
		if !strings.Contains(err.Error(), "--identity") {
			t.Errorf("err = %v, want it to name the flag", err)
		}
	})

	// A trait needs a key to be a trait at all; both typos are caught here rather
	// than sent for the SDK API to reject.
	for _, malformed := range []string{"plan", "=premium"} {
		t.Run("a malformed trait is a usage error: "+malformed, func(t *testing.T) {
			// Given
			evalEnv(t)

			// When
			_, err := run("", "evaluate", "--trait", malformed)

			// Then
			var usage *usageError
			if !errors.As(err, &usage) {
				t.Fatalf("err = %v, want a usage error", err)
			}
			if !strings.Contains(err.Error(), malformed) {
				t.Errorf("err = %v, want it to quote the trait as passed", err)
			}
		})
	}

	// An empty value is a trait set to "", which is a what-if worth asking.
	t.Run("a trait with an empty value is sent as one", func(t *testing.T) {
		// Given
		f := evalEnv(t)

		// When
		out, err := run("", "evaluate", "--identity", "user-123", "--trait", "plan=")

		// Then
		if err != nil {
			t.Fatalf("evaluate --trait plan=: %v\noutput: %s", err, out)
		}
		traits := f.identifyBody()["traits"].([]any)
		if len(traits) != 1 {
			t.Fatalf("traits = %+v, want the one trait", traits)
		}
		trait := traits[0].(map[string]any)
		if trait["trait_key"] != "plan" || trait["trait_value"] != "" {
			t.Errorf("trait = %+v, want plan set to the empty string", trait)
		}
	})

	t.Run("a single feature resolves for the identity", func(t *testing.T) {
		// Given
		f := evalEnv(t)
		f.sdkIdentityFlags["user-123"] = overridden()

		// When
		out, err := run("", "evaluate", "max_items", "--identity", "user-123", "--json")

		// Then
		if err != nil {
			t.Fatalf("evaluate max_items --identity: %v\noutput: %s", err, out)
		}
		// Naming a feature prints the flag on its own, with no document around it,
		// so `--jq .value` reads it.
		flag := evalDoc(t, out)
		if flag["name"] != "max_items" || flag["enabled"] != true || flag["value"] != float64(99) {
			t.Errorf("flag = %+v", flag)
		}
		for _, absent := range []string{"$schema", "flags"} {
			if _, ok := flag[absent]; ok {
				t.Errorf("flag = %+v, want no %q — one flag is not an EvaluationResult", flag, absent)
			}
		}
	})
}

func TestProject(t *testing.T) {
	t.Run("list shows the organisation name", func(t *testing.T) {
		f := flagUpdateEnv(t)
		f.orgs = []map[string]any{{"id": 3, "name": "Acme"}}
		f.projects["3"] = []map[string]any{
			{"id": 101, "name": "acme-api", "organisation": 3},
			{"id": 102, "name": "acme-web", "organisation": 3},
		}
		out, err := run("", "project", "list")
		if err != nil {
			t.Fatalf("project list: %v\noutput: %s", err, out)
		}
		for _, want := range []string{"NAME", "ID", "ORGANISATION", "acme-api", "101", "Acme", "2 projects"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
	})

	t.Run("list scopes to an organisation from config", func(t *testing.T) {
		// Given a directory pinned to organisation 3, and a project elsewhere.
		// project get resolves within the pinned org, so list must agree.
		isolateStorage(t)
		f := newFakeInstance(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"organisation": 3, "project": 101, "apiUrl": "`+f.srv.URL+`"}`)
		setMasterKey(t, f.srv.URL)
		f.orgs = []map[string]any{{"id": 3, "name": "Acme"}, {"id": 4, "name": "Other"}}
		f.projects["3"] = []map[string]any{{"id": 101, "name": "acme-api", "organisation": 3}}
		f.projects["4"] = []map[string]any{{"id": 201, "name": "other-api", "organisation": 4}}

		// When
		out, err := run("", "project", "list")

		// Then
		if err != nil {
			t.Fatalf("project list: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "acme-api") {
			t.Errorf("output = %q, want the pinned organisation's project", out)
		}
		if strings.Contains(out, "other-api") {
			t.Errorf("output = %q, want no project from outside the pinned organisation", out)
		}
	})

	t.Run("get by name", func(t *testing.T) {
		flagUpdateEnv(t)
		out, err := run("", "project", "get", "acme-api")
		if err != nil {
			t.Fatalf("project get: %v", err)
		}
		if !strings.Contains(out, "acme-api (101)") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("list --organisation labels orgs from the one resolution fetch", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		f.orgs = []map[string]any{{"id": 3, "name": "Acme"}}
		f.projects["3"] = []map[string]any{
			{"id": 101, "name": "acme-api", "organisation": 3},
		}

		// When
		out, err := run("", "project", "list", "--organisation", "Acme")

		// Then
		if err != nil {
			t.Fatalf("project list --organisation: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "Acme (3)") {
			t.Errorf("output = %q, want the organisation labelled", out)
		}
		if got := f.organisationLists(); got != 1 {
			t.Errorf("organisation list calls = %d, want 1", got)
		}
	})

	t.Run("several projects in one organisation still label from the cache", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		f.orgs = []map[string]any{{"id": 3, "name": "Acme"}}
		f.projects["3"] = []map[string]any{
			{"id": 101, "name": "acme-api", "organisation": 3},
			{"id": 102, "name": "acme-web", "organisation": 3},
		}

		// When
		out, err := run("", "project", "list", "--organisation", "Acme")

		// Then
		if err != nil {
			t.Fatalf("project list: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "Acme (3)") {
			t.Errorf("output = %q, want the organisation labelled", out)
		}
		if got := f.organisationLists(); got != 1 {
			t.Errorf("organisation list calls = %d, want 1", got)
		}
	})

	t.Run("--organisation scopes name resolution", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		f.orgs = []map[string]any{{"id": 3, "name": "Acme"}, {"id": 7, "name": "Beta"}}
		f.projects["7"] = []map[string]any{{"id": 701, "name": "site", "organisation": 7}}

		// When / Then
		_, err := run("", "project", "get", "site", "--organisation", "Acme")
		if err == nil || !strings.Contains(err.Error(), `"site" not found in organisation 3`) {
			t.Errorf("err = %v, want not-found scoped to organisation 3", err)
		}

		out, err := run("", "project", "get", "site", "--organisation", "Beta")
		if err != nil {
			t.Fatalf("project get --organisation Beta: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "site (701)") {
			t.Errorf("output = %q, want site (701)", out)
		}
	})

	t.Run("a name still resolves across organisations without a scope", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		f.orgs = []map[string]any{{"id": 3, "name": "Acme"}, {"id": 7, "name": "Beta"}}
		f.projects["7"] = []map[string]any{{"id": 701, "name": "site", "organisation": 7}}

		// When
		out, err := run("", "project", "get", "site")

		// Then
		if err != nil {
			t.Fatalf("project get: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "site (701)") {
			t.Errorf("output = %q, want site (701)", out)
		}
	})

	t.Run("time at a confirmation does not count against the deadline", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		_ = f
		fakeTTY(t)
		t.Setenv("FLAGSMITH_TIMEOUT", "1")
		stdin := &delayedReader{delay: 1100 * time.Millisecond, r: strings.NewReader("y\n")}

		// When
		out, err := runWithStdin(stdin, "project", "delete", "101")

		// Then
		if err != nil {
			t.Fatalf("project delete after a slow confirm: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "Deleted project 101") {
			t.Errorf("output = %q, want the delete to succeed", out)
		}
	})

	t.Run("delete by id prints the id once, not duplicated", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)

		// When
		out, err := run("", "project", "delete", "101", "--yes")

		// Then
		if err != nil {
			t.Fatalf("project delete: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "Deleted project 101") || strings.Contains(out, "101 (101)") {
			t.Errorf("output = %q, want the bare id, not duplicated", out)
		}
		_ = f
	})

	t.Run("delete by name labels with the name and id", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)

		// When
		out, err := run("", "project", "delete", "acme-api", "--yes")

		// Then
		if err != nil {
			t.Fatalf("project delete: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "Deleted project acme-api (101)") {
			t.Errorf("output = %q, want the name and id", out)
		}
		_ = f
	})

	t.Run("get labels the organisation from a warm cache without a fetch", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		f.orgs = []map[string]any{{"id": 3, "name": "Acme"}}
		if _, err := run("", "project", "list", "--organisation", "Acme"); err != nil {
			t.Fatalf("warm-up project list: %v", err)
		}
		before := f.organisationLists()

		// When
		out, err := run("", "project", "get", "acme-api")

		// Then
		if err != nil {
			t.Fatalf("project get: %v\noutput: %s", err, out)
		}
		if !strings.Contains(out, "Acme (3)") {
			t.Errorf("output = %q, want the organisation labelled", out)
		}
		if got := f.organisationLists(); got != before {
			t.Errorf("organisation list calls = %d, want %d (no fetch on a warm cache)", got, before)
		}
	})

	t.Run("--json mirrors the API fields", func(t *testing.T) {
		f := flagUpdateEnv(t)
		f.projects["3"] = []map[string]any{
			{"id": 101, "name": "acme-api", "organisation": 3, "hide_disabled_flags": true},
		}
		out, err := run("", "project", "get", "101", "--json")
		if err != nil {
			t.Fatal(err)
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatalf("parsing %q: %v", out, err)
		}
		if v["hide_disabled_flags"] != true {
			t.Errorf("project = %+v, want the raw API fields preserved", v)
		}
	})

	t.Run("create requires an organisation", func(t *testing.T) {
		f := flagUpdateEnv(t)
		f.orgs = []map[string]any{{"id": 3, "name": "Acme"}}
		out, err := run("", "project", "create", "acme-mobile", "--organisation", "Acme")
		if err != nil {
			t.Fatalf("project create: %v", err)
		}
		if f.lastProjectBody["name"] != "acme-mobile" || f.lastProjectBody["organisation"] != float64(3) {
			t.Errorf("body = %+v", f.lastProjectBody)
		}
		if !strings.Contains(out, "Created project acme-mobile") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("update settings", func(t *testing.T) {
		f := flagUpdateEnv(t)
		if _, err := run("", "project", "update", "acme-api", "--hide-disabled-flags"); err != nil {
			t.Fatalf("project update: %v", err)
		}
		if f.lastProjectBody["hide_disabled_flags"] != true {
			t.Errorf("body = %+v", f.lastProjectBody)
		}
	})

	t.Run("delete", func(t *testing.T) {
		f := flagUpdateEnv(t)
		out, err := run("", "project", "delete", "acme-api", "--yes")
		if err != nil {
			t.Fatalf("project delete: %v", err)
		}
		if f.projectByID(101) != nil {
			t.Errorf("project 101 still present")
		}
		if !strings.Contains(out, "Deleted project acme-api (101)") {
			t.Errorf("output = %q", out)
		}
	})
}

func TestOrganisation(t *testing.T) {
	t.Run("list", func(t *testing.T) {
		f := flagUpdateEnv(t)
		f.orgs = []map[string]any{{"id": 3, "name": "Acme"}, {"id": 7, "name": "Beta"}}
		out, err := run("", "organisation", "list")
		if err != nil {
			t.Fatalf("organisation list: %v\noutput: %s", err, out)
		}
		for _, want := range []string{"NAME", "ID", "Acme", "3", "Beta", "7", "2 organisations"} {
			if !strings.Contains(out, want) {
				t.Errorf("output = %q, want %q", out, want)
			}
		}
	})

	t.Run("org alias", func(t *testing.T) {
		flagUpdateEnv(t)
		out, err := run("", "org", "list")
		if err != nil || !strings.Contains(out, "Acme") {
			t.Errorf("org alias: (%q, %v)", out, err)
		}
	})

	t.Run("an empty list renders [] not null, and --jq can iterate it", func(t *testing.T) {
		// Given
		f := flagUpdateEnv(t)
		f.orgs = nil

		// When / Then
		out, err := run("", "organisation", "list", "--json")
		if err != nil {
			t.Fatalf("organisation list --json: %v\noutput: %s", err, out)
		}
		if strings.TrimSpace(out) != "[]" {
			t.Errorf("output = %q, want []", out)
		}

		out, err = run("", "organisation", "list", "--jq", ".[]")
		if err != nil {
			t.Fatalf("organisation list --jq: %v\noutput: %s", err, out)
		}
		if strings.TrimSpace(out) != "" {
			t.Errorf("output = %q, want nothing", out)
		}
	})

	t.Run("get by name", func(t *testing.T) {
		flagUpdateEnv(t)
		out, err := run("", "organisation", "get", "Acme")
		if err != nil {
			t.Fatalf("organisation get: %v", err)
		}
		if !strings.Contains(out, "Acme (3)") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("--json mirrors the API fields", func(t *testing.T) {
		f := flagUpdateEnv(t)
		f.orgs = []map[string]any{{"id": 3, "name": "Acme", "force_2fa": true, "webhook_notification_email": "x@y.com"}}
		out, err := run("", "organisation", "get", "3", "--json")
		if err != nil {
			t.Fatal(err)
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatalf("parsing %q: %v", out, err)
		}
		if v["force_2fa"] != true || v["webhook_notification_email"] != "x@y.com" {
			t.Errorf("org = %+v, want the raw API fields preserved", v)
		}
	})

	t.Run("create", func(t *testing.T) {
		f := flagUpdateEnv(t)
		out, err := run("", "organisation", "create", "Acme Labs", "--force-2fa")
		if err != nil {
			t.Fatalf("organisation create: %v", err)
		}
		if f.lastOrgBody["name"] != "Acme Labs" || f.lastOrgBody["force_2fa"] != true {
			t.Errorf("body = %+v", f.lastOrgBody)
		}
		if !strings.Contains(out, "Created organisation Acme Labs") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("update", func(t *testing.T) {
		f := flagUpdateEnv(t)
		if _, err := run("", "organisation", "update", "Acme", "--webhook-email", "a@b.com"); err != nil {
			t.Fatalf("organisation update: %v", err)
		}
		if f.lastOrgBody["webhook_notification_email"] != "a@b.com" {
			t.Errorf("body = %+v", f.lastOrgBody)
		}
	})

	t.Run("delete", func(t *testing.T) {
		f := flagUpdateEnv(t)
		out, err := run("", "organisation", "delete", "Acme", "--yes")
		if err != nil {
			t.Fatalf("organisation delete: %v", err)
		}
		if f.orgByID(3) != nil {
			t.Errorf("org 3 still present")
		}
		if !strings.Contains(out, "Deleted organisation Acme (3)") {
			t.Errorf("output = %q", out)
		}
	})
}

func TestAPI(t *testing.T) {
	// echoJSON runs `flagsmith api api/v1/echo/ <args>` and returns the
	// decoded reflection of the request the fake saw.
	echoJSON := func(t *testing.T, stdin string, args ...string) map[string]any {
		t.Helper()
		out, err := run(stdin, append([]string{"api", "api/v1/echo/"}, args...)...)
		if err != nil {
			t.Fatalf("api: %v\noutput: %s", err, out)
		}
		var e map[string]any
		if err := json.Unmarshal([]byte(out), &e); err != nil {
			t.Fatalf("parsing %q: %v", out, err)
		}
		return e
	}

	t.Run("GET applies the admin credential automatically", func(t *testing.T) {
		flagUpdateEnv(t)
		e := echoJSON(t, "")
		if e["method"] != "GET" || e["authorization"] != "Api-Key "+masterKey {
			t.Errorf("echo = %+v", e)
		}
	})

	t.Run("--jq filters the response", func(t *testing.T) {
		flagUpdateEnv(t)
		out, err := run("", "api", "api/v1/organisations/", "--jq", ".results[].name")
		if err != nil {
			t.Fatalf("api: %v", err)
		}
		if strings.TrimSpace(out) != "Acme" {
			t.Errorf("out = %q, want Acme", out)
		}
	})

	t.Run("a field implies POST with a typed JSON body", func(t *testing.T) {
		flagUpdateEnv(t)
		e := echoJSON(t, "", "-F", "n=3", "-f", "s=3")
		if e["method"] != "POST" || e["content_type"] != "application/json" {
			t.Errorf("echo = %+v", e)
		}
		body, _ := e["body"].(string)
		if !strings.Contains(body, `"n":3`) || !strings.Contains(body, `"s":"3"`) {
			t.Errorf("body = %q, want typed n and raw s", body)
		}
	})

	t.Run("fields on an explicit GET become query params", func(t *testing.T) {
		flagUpdateEnv(t)
		e := echoJSON(t, "", "-X", "GET", "-F", "a=1")
		if e["method"] != "GET" || e["query"] != "a=1" {
			t.Errorf("echo = %+v", e)
		}
	})

	t.Run("fields join a path that already has a query string", func(t *testing.T) {
		// Given
		flagUpdateEnv(t)
		out, err := run("", "api", "api/v1/echo/?organisation=3", "-X", "GET", "-F", "page=2")
		if err != nil {
			t.Fatalf("api: %v\noutput: %s", err, out)
		}
		var e map[string]any
		if err := json.Unmarshal([]byte(out), &e); err != nil {
			t.Fatalf("parsing %q: %v", out, err)
		}
		if e["query"] != "organisation=3&page=2" {
			t.Errorf("query = %q, want organisation=3&page=2", e["query"])
		}
	})

	t.Run("raw body from stdin", func(t *testing.T) {
		flagUpdateEnv(t)
		e := echoJSON(t, `{"x":1}`, "-X", "POST", "--input", "-")
		if e["body"] != `{"x":1}` || e["content_type"] != "application/json" {
			t.Errorf("echo = %+v, want the raw body sent as JSON", e)
		}
	})

	t.Run("-H overrides the default content type", func(t *testing.T) {
		flagUpdateEnv(t)
		e := echoJSON(t, "x=1", "-X", "POST", "--input", "-", "-H", "Content-Type: application/x-www-form-urlencoded")
		if e["content_type"] != "application/x-www-form-urlencoded" {
			t.Errorf("content_type = %q, want the -H value", e["content_type"])
		}
	})

	t.Run("custom header", func(t *testing.T) {
		flagUpdateEnv(t)
		e := echoJSON(t, "", "-H", "X-Custom: hi")
		if e["custom"] != "hi" {
			t.Errorf("custom = %q", e["custom"])
		}
	})

	t.Run("--include shows the status line", func(t *testing.T) {
		flagUpdateEnv(t)
		out, err := run("", "api", "api/v1/echo/", "-i")
		if err != nil {
			t.Fatalf("api: %v", err)
		}
		if !strings.Contains(out, "HTTP/1.1 200") {
			t.Errorf("out = %q, want a status line", out)
		}
	})

	t.Run("non-2xx exits non-zero", func(t *testing.T) {
		flagUpdateEnv(t)
		_, err := run("", "api", "api/v1/nope/")
		if err == nil || !strings.Contains(err.Error(), "404") {
			t.Errorf("err = %v, want a 404 error", err)
		}
	})

	t.Run("--sdk uses the environment key, not the admin credential", func(t *testing.T) {
		f := flagUpdateEnv(t)
		setEnvCred(t, envEnvironmentKey, f.srv.URL, "someClientKey")
		e := echoJSON(t, "", "--sdk")
		if e["envkey"] != "someClientKey" || e["authorization"] != "" {
			t.Errorf("echo = %+v, want the SDK key and no admin auth", e)
		}
	})

	t.Run("--input with fields is a usage error", func(t *testing.T) {
		flagUpdateEnv(t)
		_, err := run("", "api", "api/v1/echo/", "--input", "-", "-F", "a=1")
		var ue *usageError
		if !errors.As(err, &ue) {
			t.Errorf("err = %v, want a usage error", err)
		}
	})
}

func TestFlagCreateIsNudge(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"with a feature name", []string{"flag", "create", "brand-new"}, "brand-new"},
		{"without a feature name", []string{"flag", "create"}, "<feature>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given
			flagUpdateEnv(t)

			// When
			out, err := run("", tc.args...)

			// Then
			var ue *usageError
			if !errors.As(err, &ue) {
				t.Fatalf("err = %v, want a usage error", err)
			}
			for _, want := range []string{"flags can only be changed, not created", "flagsmith feature create " + tc.want, "flagsmith flag update " + tc.want + " --enable"} {
				if !strings.Contains(out, want) {
					t.Errorf("output = %q, want %q", out, want)
				}
			}
			if strings.Contains(out, "Usage:") {
				t.Errorf("hidden redirect should not print a usage block:\n%s", out)
			}
		})
	}
}

func TestAuthStatusHonoursConfigAPIURL(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	root := tempRepo(t)
	writeConfig(t, root, `{"project": 1, "apiUrl": "`+f.srv.URL+`"}`)
	setMasterKey(t, f.srv.URL)

	// When
	out, err := run("", "auth", "status")

	// Then
	if err != nil {
		t.Fatalf("auth status: %v", err)
	}
	if !strings.Contains(out, "Acme") {
		t.Errorf("output = %q, want the config-file apiUrl to have been used", out)
	}
}

func TestAuthStatusSeedsNameCache(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	setMasterKey(t, f.srv.URL)

	// When
	if _, err := run("", "auth", "status", "--api-url", f.srv.URL); err != nil {
		t.Fatal(err)
	}

	// Then
	if got := cache.Load(f.srv.URL); got.Organisations["3"] != "Acme" {
		t.Errorf("cache = %+v, want the organisation name remembered", got)
	}
}

func TestEnvMasterKey(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	setMasterKey(t, f.srv.URL)

	// When
	statusOut, err := run("", "auth", "status", "--api", f.srv.URL)

	// Then
	if err != nil {
		t.Fatalf("auth status: %v", err)
	}
	for _, want := range []string{"Master API key", "Acme", "$FLAGSMITH_API_KEY"} {
		if !strings.Contains(statusOut, want) {
			t.Errorf("auth status output = %q, want it to contain %q", statusOut, want)
		}
	}

	// When
	tokenOut, err := run("", "auth", "token", "--api", f.srv.URL)

	// Then
	if err != nil {
		t.Fatalf("auth token: %v", err)
	}
	if strings.TrimSpace(tokenOut) != masterKey {
		t.Errorf("auth token output = %q, want the master key", tokenOut)
	}
}

// A discovered flagsmith.json can name any apiUrl, so an unscoped credential
// — which names no host — must not follow it there. The scoped form is how a
// self-hosted user opts in.
func TestUnscopedCredentialNotSentToRedirectedHost(t *testing.T) {
	setup := func(t *testing.T) *fakeInstance {
		t.Helper()
		isolateStorage(t)
		f := newFakeInstance(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "environment": "WqXhZk8sVY3dGgTqZ9pJmN", "apiUrl": "`+f.srv.URL+`"}`)
		return f
	}

	t.Run("withheld from a host the config named", func(t *testing.T) {
		// Given
		f := setup(t)
		t.Setenv(envAPIKey, masterKey)

		// When
		_, err := run("", "flag", "list")

		// Then
		if err == nil || !strings.Contains(err.Error(), envAPIKey) {
			t.Errorf("err = %v, want the credential withheld and said to be", err)
		}
		if got := f.featuresCalls(); got != 0 {
			t.Errorf("features calls = %d, want 0 — no request should carry the key", got)
		}
	})

	t.Run("sent when scoped to that host", func(t *testing.T) {
		// Given
		f := setup(t)
		setMasterKey(t, f.srv.URL)

		// When
		out, err := run("", "flag", "list")

		// Then
		if err != nil {
			t.Fatalf("flag list: %v\noutput: %s", err, out)
		}
		if got := f.featuresCalls(); got != 1 {
			t.Errorf("features calls = %d, want 1", got)
		}
	})
}

// The bearer variable is withheld from a redirected host like the master key.
func TestUnscopedAccessTokenNotSentToRedirectedHost(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	root := tempRepo(t)
	writeConfig(t, root, `{"project": 101, "apiUrl": "`+f.srv.URL+`"}`)
	t.Setenv(envAccessToken, bearerToken)

	// When
	_, err := run("", "auth", "status")

	// Then
	if err == nil || !strings.Contains(err.Error(), envAccessToken) {
		t.Errorf("err = %v, want the bearer withheld and said to be", err)
	}
	if got := f.organisationLists(); got != 0 {
		t.Errorf("organisation calls = %d, want 0 — no request should carry the bearer", got)
	}
}

// The SDK credential is scoped to the SDK surface: sdkApiUrl's host, which is
// where that key is sent — not the Admin host, which can differ.
func TestSDKKeyScopesToSDKSurface(t *testing.T) {
	// admin and SDK surfaces on deliberately different hosts
	setup := func(t *testing.T) (admin, sdk *fakeInstance) {
		t.Helper()
		isolateStorage(t)
		admin, sdk = newFakeInstance(t), newFakeInstance(t)
		root := tempRepo(t)
		writeConfig(t, root, `{"project": 101, "environment": "WqXhZk8sVY3dGgTqZ9pJmN", "apiUrl": "`+
			admin.srv.URL+`", "sdkApiUrl": "`+sdk.srv.URL+`"}`)
		return admin, sdk
	}
	sentKey := func(t *testing.T) string {
		t.Helper()
		out, err := run("", "api", "--sdk", "api/v1/echo/")
		if err != nil {
			t.Fatalf("api --sdk: %v\noutput: %s", err, out)
		}
		var e map[string]any
		if err := json.Unmarshal([]byte(out), &e); err != nil {
			t.Fatalf("parsing %q: %v", out, err)
		}
		key, _ := e["envkey"].(string)
		return key
	}

	t.Run("a key scoped to the SDK host is used", func(t *testing.T) {
		// Given
		_, sdk := setup(t)
		setEnvCred(t, envEnvironmentKey, sdk.srv.URL, "ser.sdkSurfaceSecret")

		// When / Then
		if got := sentKey(t); got != "ser.sdkSurfaceSecret" {
			t.Errorf("X-Environment-Key = %q, want the SDK-scoped key", got)
		}
	})

	t.Run("a key scoped to the admin host is not used here", func(t *testing.T) {
		// Given
		admin, _ := setup(t)
		setEnvCred(t, envEnvironmentKey, admin.srv.URL, "ser.wrongSurfaceSecret")

		// When / Then
		if got := sentKey(t); got == "ser.wrongSurfaceSecret" {
			t.Errorf("X-Environment-Key = %q — a key scoped to the Admin host must not reach the SDK surface", got)
		}
	})

	t.Run("an unscoped key is withheld from a non-default SDK host", func(t *testing.T) {
		// Given
		setup(t)
		t.Setenv(envEnvironmentKey, "ser.unscopedSecret")

		// When / Then
		if got := sentKey(t); got == "ser.unscopedSecret" {
			t.Errorf("X-Environment-Key = %q — an unscoped secret must not follow a redirected SDK host", got)
		}
	})
}

func TestEnvAccessToken(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	setEnvCred(t, envAccessToken, f.srv.URL, bearerToken)

	// When
	statusOut, err := run("", "auth", "status", "--api", f.srv.URL)

	// Then
	if err != nil {
		t.Fatalf("auth status: %v", err)
	}
	for _, want := range []string{"kim@example.com", "$" + scopedEnvName(envAccessToken, f.srv.URL)} {
		if !strings.Contains(statusOut, want) {
			t.Errorf("auth status output = %q, want it to contain %q", statusOut, want)
		}
	}
}

func TestEnvMasterKeyRejectsAccessToken(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	setEnvCred(t, envAPIKey, f.srv.URL, bearerToken)

	// When
	_, err := run("", "auth", "status", "--api", f.srv.URL)

	// Then
	if err == nil || !strings.Contains(hintFor(err), "FLAGSMITH_ACCESS_TOKEN") {
		t.Errorf("err = %v (hint %q), want a hint pointing at FLAGSMITH_ACCESS_TOKEN", err, hintFor(err))
	}
}

func TestEnvMasterKeyBeatsAccessToken(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	setMasterKey(t, f.srv.URL)
	setEnvCred(t, envAccessToken, f.srv.URL, bearerToken)

	// When
	statusOut, err := run("", "auth", "status", "--api", f.srv.URL)

	// Then
	if err != nil {
		t.Fatalf("auth status: %v", err)
	}
	if !strings.Contains(statusOut, "$FLAGSMITH_API_KEY") {
		t.Errorf("auth status output = %q, want FLAGSMITH_API_KEY to win", statusOut)
	}
}

func TestEnvServerKeyRejected(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	setEnvCred(t, envAPIKey, f.srv.URL, "ser.AbCdEf1234")

	// When
	_, err := run("", "auth", "status", "--api", f.srv.URL)

	// Then
	if err == nil || !strings.Contains(hintFor(err), "FLAGSMITH_ENVIRONMENT_KEY") {
		t.Errorf("err = %v (hint %q), want a hint pointing at FLAGSMITH_ENVIRONMENT_KEY", err, hintFor(err))
	}
	// The rejection must name the variable the value was read from, which off
	// the default host is never the unscoped one.
	if want := scopedEnvName(envAPIKey, f.srv.URL); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want it to name %s", err, want)
	}
}

func TestEnvBeatsKeychain(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	if err := auth.Save(&auth.Credentials{
		Kind: auth.KindOAuth, APIURL: f.srv.URL,
		AccessToken: oauthAccess, RefreshToken: "cmd-refresh",
		ExpiresAt: time.Now().Add(10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	setMasterKey(t, f.srv.URL)

	// When
	statusOut, err := run("", "auth", "status", "--api", f.srv.URL)

	// Then
	if err != nil {
		t.Fatalf("auth status: %v", err)
	}
	if !strings.Contains(statusOut, "$FLAGSMITH_API_KEY") {
		t.Errorf("auth status output = %q, want the env source to win over the keychain", statusOut)
	}
}

// A credential set in the unscoped variable is ignored off the default host.
// Reporting that as "not logged in" sends the user to do what they just did.
func TestUnscopedCredentialIsReportedAsIgnored(t *testing.T) {
	t.Run("names both the ignored variable and the one to set", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		t.Setenv(envAPIKey, masterKey)

		// When
		_, err := run("", "project", "list", "--api-url", f.srv.URL)

		// Then
		if err == nil {
			t.Fatal("err = nil, want the ignored credential reported")
		}
		if !strings.Contains(err.Error(), envAPIKey) || strings.Contains(err.Error(), "not logged in") {
			t.Errorf("err = %v, want it to name the ignored variable rather than report a login", err)
		}
		if want := scopedEnvName(envAPIKey, f.srv.URL); !strings.Contains(hintFor(err), want) {
			t.Errorf("hint = %q, want it to name %s", hintFor(err), want)
		}
	})

	t.Run("silent when the variable is scoped to this instance", func(t *testing.T) {
		// Given
		isolateStorage(t)
		f := newFakeInstance(t)
		setMasterKey(t, f.srv.URL)

		// When
		_, err := run("", "project", "list", "--api-url", f.srv.URL)

		// Then
		if err != nil {
			t.Fatalf("project list: %v", err)
		}
	})
}

func TestLoginIssuerMismatch(t *testing.T) {
	// Given
	isolateStorage(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/oauth-authorization-server" {
			t.Errorf("unexpected request: %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"issuer":"http://localhost:8000",
			"authorization_endpoint":"http://localhost:8080/oauth/authorize/",
			"token_endpoint":"http://localhost:8000/o/token/"}`)
	}))
	t.Cleanup(srv.Close)

	// When
	out, err := run("", "login", "--api-url", srv.URL, "--no-browser")

	// Then
	if err == nil {
		t.Fatal("login accepted metadata for a different issuer")
	}
	for _, want := range []string{"http://localhost:8000", srv.URL, "FLAGSMITH_API_URL", "FLAGSMITH_FRONTEND_URL", scopedEnvName(envAPIKey, srv.URL)} {
		if !strings.Contains(out, want) {
			t.Errorf("output = %q, want it to mention %q", out, want)
		}
	}
}

func TestLoginFailsClosedWithoutKeychain(t *testing.T) {
	// Given
	isolateStorage(t)
	keyring.MockInitWithError(errors.New("keychain locked"))
	f := newFakeInstance(t)

	// When
	out, err := run("", "login", "--api-url", f.srv.URL, "--no-browser")

	// Then
	if err == nil {
		t.Fatalf("expected fail-closed error, got success: %q", out)
	}
	if !strings.Contains(hintFor(err), "FLAGSMITH_API_KEY") {
		t.Errorf("err = %v (hint %q), want a hint pointing at FLAGSMITH_API_KEY", err, hintFor(err))
	}
	if strings.Contains(out, "oauth/authorize") {
		t.Errorf("output = %q — the OAuth flow started despite no keychain", out)
	}
}

// oldInstance serves a /version/ document reporting tag, and nothing else — in
// particular no OAuth metadata, like a Flagsmith predating the browser login.
// An empty tag serves no version endpoint at all.
func oldInstance(t *testing.T, tag string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	if tag != "" {
		mux.HandleFunc("GET /version/", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"image_tag":%q}`, tag)
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// A Flagsmith too old to serve OAuth metadata has a way forward — a Master API
// key — that the bare 404 from the discovery endpoint does not mention.
func TestLoginAgainstAnInstanceWithoutOAuth(t *testing.T) {
	t.Run("old version names the version and the key variable to set", func(t *testing.T) {
		// Given
		isolateStorage(t)
		srv := oldInstance(t, "2.180.3")

		// When
		_, err := run("", "login", "--api-url", srv.URL, "--no-browser")

		// Then
		hint := hintFor(err)
		if err == nil {
			t.Fatal("err = nil, want a login failure")
		}
		for _, want := range []string{"2.180.3", minOAuthVersion, scopedEnvName(envAPIKey, srv.URL)} {
			if !strings.Contains(hint, want) {
				t.Errorf("hint = %q, want it to mention %q", hint, want)
			}
		}
	})

	t.Run("unparseable image tag falls back to the generic hint", func(t *testing.T) {
		// Given: self-hosted images are routinely tagged like this
		isolateStorage(t)
		srv := oldInstance(t, "latest")

		// When
		_, err := run("", "login", "--api-url", srv.URL, "--no-browser")

		// Then
		if got := hintFor(err); got != hintAPIURL {
			t.Errorf("hint = %q, want the generic %q", got, hintAPIURL)
		}
	})

	t.Run("no version endpoint falls back to the generic hint", func(t *testing.T) {
		// Given
		isolateStorage(t)
		srv := oldInstance(t, "")

		// When
		_, err := run("", "login", "--api-url", srv.URL, "--no-browser")

		// Then
		if got := hintFor(err); got != hintAPIURL {
			t.Errorf("hint = %q, want the generic %q", got, hintAPIURL)
		}
	})

	t.Run("current version falls back to the generic hint", func(t *testing.T) {
		// Given: new enough for OAuth, so a missing document is not about age
		isolateStorage(t)
		srv := oldInstance(t, "2.262.0")

		// When
		_, err := run("", "login", "--api-url", srv.URL, "--no-browser")

		// Then
		if got := hintFor(err); got != hintAPIURL {
			t.Errorf("hint = %q, want the generic %q", got, hintAPIURL)
		}
	})
}

func TestRefreshPersistsToKeychain(t *testing.T) {
	// Given
	isolateStorage(t)
	f := newFakeInstance(t)
	if err := auth.Save(&auth.Credentials{
		Kind: auth.KindOAuth, APIURL: f.srv.URL,
		AccessToken: "stale-access", RefreshToken: "cmd-refresh",
		ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	// When
	if _, err := run("", "auth", "status", "--api-url", f.srv.URL); err != nil {
		t.Fatalf("auth status: %v", err)
	}

	// Then
	creds, err := auth.Load(f.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if creds.AccessToken != oauthAccess {
		t.Errorf("AccessToken = %q, want the refreshed token persisted", creds.AccessToken)
	}
}

func TestFlagUpdateUndoHint(t *testing.T) {
	// undoLine returns the hint from stderr, and checks it comes after the
	// confirmation (✓) lines and never on stdout, which carries the result.
	undoLine := func(t *testing.T, stdout, stderr string) string {
		t.Helper()
		if strings.Contains(stdout, "Undo: ") {
			t.Errorf("undo hint on stdout, want stderr only:\n%s", stdout)
		}
		hint, ticks := "", 0
		for _, line := range strings.Split(stderr, "\n") {
			line = strings.TrimSpace(line)
			switch {
			case strings.HasPrefix(line, "Undo: "):
				hint = strings.TrimPrefix(line, "Undo: ")
			case strings.HasPrefix(line, "✓"):
				ticks++
				if hint != "" {
					t.Errorf("confirmation %q printed after the undo hint", line)
				}
			}
		}
		if hint != "" && ticks == 0 {
			t.Errorf("undo hint without a confirmation line:\n%s", stderr)
		}
		return hint
	}
	cases := []struct {
		name  string
		setup func(f *fakeInstance)
		args  []string
		want  string // "" = no hint; "{api}" stands for the fake server's URL
	}{
		{
			name: "enable restores the previous enabled state",
			args: []string{"flag", "enable", "max_items"},
			want: "flagsmith flag update max_items --disable",
		},
		{
			name: "a value change restores the previous value",
			args: []string{"flag", "update", "max_items", "--value", "30"},
			want: "flagsmith flag update max_items --value 25",
		},
		{
			name: "no hint when the value is set to what it already is",
			args: []string{"flag", "update", "max_items", "--value", "25"},
			want: "",
		},
		{
			name: "an explicit environment is repeated",
			args: []string{"flag", "update", "max_items", "--enable", "--environment", "WqXhZk8sVY3dGgTqZ9pJmN"},
			want: "flagsmith flag update max_items --environment WqXhZk8sVY3dGgTqZ9pJmN --disable",
		},
		{
			name: "an explicit API host is repeated",
			args: []string{"flag", "update", "max_items", "--enable", "--api-url", "{api}"},
			want: "flagsmith flag update max_items --api-url {api} --disable",
		},
		{
			name: "no hint when the previous value was unset",
			args: []string{"flag", "update", "onboarding_banner", "--value", "hi"},
			want: "",
		},
		{
			name: "no hint when nothing changed",
			args: []string{"flag", "enable", "onboarding_banner"},
			want: "",
		},
		{
			name: "a segment override restores its previous value",
			setup: func(f *fakeInstance) {
				withSegmentOverride(f, true)
				withFeatureSegments(f, 2, map[string]any{"id": 1200, "segment": 12, "segment_name": "powerusers", "priority": 1, "environment": 1})
			},
			args: []string{"flag", "update", "max_items", "--segment", "12", "--value", "new"},
			want: "flagsmith flag update max_items --segment 12 --value special",
		},
		{
			name: "a priority move restores the previous priority",
			setup: func(f *fakeInstance) {
				withSegmentOverride(f, true)
				f.features["101"][0]["num_segment_overrides"] = 2
				withFeatureSegments(f, 2,
					map[string]any{"id": 1199, "segment": 9, "segment_name": "beta", "priority": 0, "environment": 1},
					map[string]any{"id": 1200, "segment": 12, "segment_name": "powerusers", "priority": 1, "environment": 1},
				)
			},
			args: []string{"flag", "update", "max_items", "--segment", "12", "--priority", "0"},
			want: "flagsmith flag update max_items --segment 12 --priority 1",
		},
		{
			name: "a new segment override is undone by deleting it",
			setup: func(f *fakeInstance) {
				withSegmentOverride(f, false)
				withFeatureSegments(f, 2, map[string]any{"id": 1200, "segment": 12, "segment_name": "powerusers", "priority": 0})
			},
			args: []string{"flag", "update", "max_items", "--segment", "7", "--enable"},
			want: "flagsmith flag delete max_items --segment 7",
		},
		{
			name: "an identity override restores its previous value",
			setup: func(f *fakeInstance) {
				f.coreOverrides[501] = map[int]*fakeFS{2: {id: 9001, enabled: true, value: 7}}
			},
			args: []string{"flag", "update", "max_items", "--identifier", "user-1", "--value", "42"},
			want: "flagsmith flag update max_items --identifier user-1 --value 7",
		},
		{
			name: "a new identity override is undone by deleting it",
			args: []string{"flag", "update", "max_items", "--identifier", "user-1", "--value", "42"},
			want: "flagsmith flag delete max_items --identifier user-1",
		},
		{
			name: "a new edge identity override is undone by deleting it",
			setup: func(f *fakeInstance) {
				withEdgeIdentities(f)
			},
			args: []string{"flag", "enable", "max_items", "--identifier", "edge-user"},
			want: "flagsmith flag delete max_items --identifier edge-user",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Given
			f := flagUpdateEnv(t)
			if tc.setup != nil {
				tc.setup(f)
			}
			args := make([]string, 0, len(tc.args)+1)
			for _, a := range tc.args {
				args = append(args, strings.ReplaceAll(a, "{api}", f.srv.URL))
			}
			want := strings.ReplaceAll(tc.want, "{api}", f.srv.URL)

			// When
			stdout, stderr, err := runSplit("", append(args, "--yes")...)

			// Then
			if err != nil {
				t.Fatalf("%v: %v\nstderr: %s", tc.args, err, stderr)
			}
			if got := undoLine(t, stdout, stderr); got != want {
				t.Errorf("undo = %q, want %q\nstderr: %s", got, want, stderr)
			}
		})
	}

	t.Run("no hint when the update fails", func(t *testing.T) {
		// Given
		flagUpdateEnv(t)

		// When
		stdout, stderr, err := runSplit("", "flag", "update", "no_such_feature", "--enable", "--yes")

		// Then
		if err == nil {
			t.Fatalf("want an error, got stderr %s", stderr)
		}
		if got := undoLine(t, stdout, stderr); got != "" {
			t.Errorf("undo = %q after a failed update, want none", got)
		}
	})
}

func TestUndoValueArgs(t *testing.T) {
	// Given stored values of each type, including ones a --value can't restate
	cases := []struct {
		in   any
		want string
		ok   bool
	}{
		{true, "--value true", true},
		{float64(25), "--value 25", true},
		{float64(2.5), "", false},
		{"hello", "--value hello", true},
		{"42", "--value 42 --type string", true},
		{"false", "--value false --type string", true},
		{"two words", "--value 'two words'", true},
		{"it's", `--value 'it'\''s'`, true},
		{nil, "", false},
	}
	for _, tc := range cases {
		// When
		args, ok := valueArgs(tc.in)

		// Then
		if got := strings.Join(args, " "); ok != tc.ok || got != tc.want {
			t.Errorf("valueArgs(%#v) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}
