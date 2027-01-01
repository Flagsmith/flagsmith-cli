package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	flagsmith "github.com/Flagsmith/flagsmith-go-client/v5"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/api"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/auth"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/bug"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/config"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/errcode"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/prompt"
)

// parseErr is the error pflag reports for args.
func parseErr(t *testing.T, args ...string) error {
	t.Helper()
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	fs.Int("count", 0, "")
	err := fs.Parse(args)
	require.Error(t, err)
	return err
}

func TestErrorCodes(t *testing.T) {
	leaf := &cobra.Command{Use: "leaf"}
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"no error", nil, ""},
		{"unknown flag", flagUsageError(parseErr(t, "--nope")), "unknown_flag"},
		{"unknown shorthand", flagUsageError(parseErr(t, "-x")), "unknown_flag"},
		{"flag without its value", flagUsageError(parseErr(t, "--count")), "missing_flag_value"},
		{"flag with an invalid value", flagUsageError(parseErr(t, "--count=many")), "invalid_value"},
		{"extra argument", argsUsageError(cobra.NoArgs(leaf, []string{"x"})), "invalid_args"},
		{"wrong number of arguments", argsUsageError(cobra.ExactArgs(1)(leaf, nil)), "invalid_args"},
		{"conflicting flags", usageErrorf("--a and --b are mutually exclusive"), "invalid_args"},
		{"invalid value", hintf(invalidValueErrorf("--value %q is not an integer", "x"), "hint"), "invalid_value"},
		{"missing input", missingInputErrorf("nothing to update"), "missing_input"},
		{"cancelled prompt", prompt.ErrCancelled, "cancelled"},
		{"not logged in", withHint(auth.ErrNotLoggedIn, "log in"), "not_logged_in"},
		{"session expired", fmt.Errorf("loading: %w", auth.ErrSessionExpired), "session_expired"},
		{"refresh failed", auth.ErrRefreshFailed, "refresh_failed"},
		{"keychain unavailable", auth.ErrKeychainUnavailable, "keychain_unavailable"},
		{"server-side key", config.ErrServerSideKey, "server_side_key"},
		{"plan gated", fmt.Errorf("creating: %w", api.ErrPlanGated), "plan_gated"},
		{"quota exceeded", api.ErrQuotaExceeded, "quota_exceeded"},
		{"auth server-side key", auth.ErrServerSideKey, "server_side_key"},
		{"legacy authtoken", fmt.Errorf("FLAGSMITH_API_KEY %w", auth.ErrLegacyAuthtoken), "legacy_authtoken"},
		{"not a Master API key", auth.ErrNotMasterKey, "not_master_key"},
		{"no discovery", auth.ErrNoDiscovery, "no_discovery"},
		{"workflow gated", api.ErrWorkflowGated, "workflow_gated"},
		{"flag writes unsupported", api.ErrFlagWritesUnsupported, "flag_writes_unsupported"},
		{"no such override", api.ErrNoSuchOverride, "no_such_override"},
		// No code was assigned to these, so none is guessed.
		{"cobra's unknown command", fmt.Errorf("unknown command %q for %q", "nope", "flagsmith"), ""},
		{"SDK API status", &flagsmith.FlagsmithAPIError{Msg: "x", ResponseStatusCode: 401}, ""},
		{"deadline", fmt.Errorf("GET /: %w", context.DeadlineExceeded), ""},
		{"unexpected", bug.Mark(errors.New("corrupt")), ""},
		{"anything else", errors.New("no project"), ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// When / Then
			assert.Equal(t, tc.want, errcode.Of(tc.err))
		})
	}
}

func TestErrorCodeOfAdminAPIErrors(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
		want   string
	}{
		"the API's own code":   {http.StatusConflict, `{"code": "change_requests_enabled", "detail": "nope"}`, "change_requests_enabled"},
		"no code from the API": {http.StatusInternalServerError, `{"detail": "boom"}`, ""},
		"a plan limit":         {http.StatusBadRequest, `{"detail": "The maximum allowed features has been reached."}`, "quota_exceeded"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Given
			isolateStorage(t)
			t.Setenv("FLAGSMITH_TIMEOUT", "5")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)
			setMasterKey(t, srv.URL)

			// When
			_, err := run("", "--api-url", srv.URL, "organisation", "list")

			// Then
			require.Error(t, err)
			assert.Equal(t, tc.want, errcode.Of(err))
		})
	}
}

func TestErrorCodeOfParseFailures(t *testing.T) {
	// Given
	isolateStorage(t)
	for want, args := range map[string][]string{
		"unknown_flag":       {"self", "config", "--nope"},
		"missing_flag_value": {"self", "config", "--jq"},
		"invalid_args":       {"self", "config", "extra"},
		"unknown_command":    {"self", "nope"},
	} {
		t.Run(want, func(t *testing.T) {
			// When
			_, err := run("", args...)

			// Then
			assert.Equal(t, want, errcode.Of(err))
		})
	}
}
