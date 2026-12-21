package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/featureflags"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/httpx"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/output"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/telemetry"
)

// selfFlagOverrides is --self-flag: overrides for the CLI's own feature flags.
var selfFlagOverrides []string

// selfFlagBackground is `self flag refresh --background`.
var selfFlagBackground bool

// saasAPIURL is Flagsmith's SaaS Admin API. A var so tests can stand in for it.
var saasAPIURL = defaultAPIURL

// noteOrganisation passes the organisation a command works with on to the CLI's
// own flags — on Flagsmith's SaaS only, where the ID means what it says.
func noteOrganisation(id int) {
	if strings.TrimRight(apiURL, "/") == saasAPIURL {
		featureflags.NoteOrganisation(id)
	}
}

// featureFlagsStarted reports whether startFeatureFlags ran in this invocation.
// A usage error, --help or --version end an invocation before it does.
var featureFlagsStarted bool

// startFeatureFlags loads the CLI's own feature flags for this invocation. It
// never fails a command: a misconfiguration warns, and flags fall back to their
// defaults.
func startFeatureFlags(cmd *cobra.Command) {
	featureFlagsStarted = true
	errOut := cmd.ErrOrStderr()
	// Background processes don't spawn refreshes of their own, and have no one
	// to warn or notify.
	quiet := backgroundCommand(cmd)
	refresh := cmd == selfFlagRefreshCmd || quiet

	settings, err := featureflags.LoadSettings()
	// self config fails with the same error, so it needs no warning first.
	if err != nil && !quiet && cmd != selfConfigCmd {
		for line := range strings.SplitSeq(err.Error(), "\n") {
			fmt.Fprintf(errOut, "Warning: %s\n", line)
		}
	}
	overrides, warnings := featureflags.ParseOverrides(append([]string{os.Getenv(featureflags.EnvOverrides)}, selfFlagOverrides...)...)
	if !quiet {
		for _, w := range warnings {
			fmt.Fprintf(errOut, "Warning: %s\n", w)
		}
	}
	opts := featureflags.Options{Settings: settings, Overrides: overrides, NoRefresh: refresh}
	if !quiet {
		opts.Notice = errOut
	}
	featureflags.Start(opts)
}

const selfLong = `Inspect and manage the Flagsmith CLI itself.

We roll out some of the CLI’s features with Flagsmith.
CLI's own feature flags are read from a local cache and refreshed in the background.

Override any of the CLI's feature flags with a comma-separated list, in the
spirit of GODEBUG:

    FLAGSMITH_ON_FLAGSMITH_OVERRIDES=loading_animation flagsmith ...
    flagsmith --self-flag -loading_animation ...

flagsmith self flag list shows every flag the CLI knows.

The CLI's usage telemetry is sent the same way, in the background:
flagsmith self telemetry inspect prints the events queued to send.

Configuration:

    FLAGSMITH_ON_FLAGSMITH_ENABLED          false to never fetch flags
    FLAGSMITH_ON_FLAGSMITH_SDK_API_URL      the SDK API to fetch flags from
    FLAGSMITH_ON_FLAGSMITH_EVENTS_ENABLED   false to never record or send telemetry
    FLAGSMITH_ON_FLAGSMITH_EVENTS_API_URL   the events API to send telemetry to
    FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY  the environment key for Flagsmith's own APIs
    DO_NOT_TRACK                            1 for both of the falses above

For an API of your own, scope the key to its host, as for FLAGSMITH_API_KEY:
FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY_flagsmith_acme_com for flagsmith.acme.com.`

var selfCmd = &cobra.Command{
	Use:   "self",
	Short: "Inspect and manage the Flagsmith CLI itself",
	Long:  selfLong,
}

// enabledState is a switch as self config shows it.
func enabledState(on bool) string {
	if on {
		return "enabled"
	}
	return "disabled"
}

// optional is v from source, or nothing when it's empty.
func optional(v, source string) resolved {
	if v == "" {
		return resolved{Value: nil, Source: source}
	}
	return resolved{Value: v, Source: source}
}

// keyValue is an environment key as self config shows it: cut down to its first
// characters, after any ser. prefix.
func keyValue(key, source string) resolved {
	if key == "" {
		return optional(key, source)
	}
	shown := 4
	if strings.HasPrefix(key, "ser.") {
		shown += len("ser.")
	}
	if len(key) > shown {
		key = key[:shown] + "…"
	}
	return resolved{Value: key, Source: source}
}

var selfConfigCmd = &cobra.Command{
	Use:     "config",
	Short:   "Show how the CLI evaluates its own feature flags and sends telemetry",
	Example: "  flagsmith self config",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		settings, err := featureflags.LoadSettings()
		if err != nil {
			return err
		}
		installation := resolved{Value: nil, Source: featureflags.SourceDefault}
		installationSource := featureflags.SourceDefault
		if id := featureflags.InstallationID(); id != "" {
			installation.Value = id
			if path, err := featureflags.InstallationIDPath(); err == nil {
				installationSource = abbreviateHome(path)
			}
		}
		key := keyValue(settings.EnvironmentKey, settings.EnvironmentKeySource)
		eventsKey := keyValue(settings.EventsEnvironmentKey, settings.EventsEnvironmentKeySource)
		sdkURL := optional(settings.SDKAPIURL, settings.SDKAPIURLSource)
		eventsURL := optional(settings.EventsAPIURL, settings.EventsAPIURLSource)
		data := struct {
			InstallationID       resolved `json:"installationId"`
			SDKAPIURL            resolved `json:"sdkApiUrl"`
			EventsAPIURL         resolved `json:"eventsApiUrl"`
			EnvironmentKey       resolved `json:"environmentKey"`
			EventsEnvironmentKey resolved `json:"eventsEnvironmentKey"`
			FlagsEnabled         resolved `json:"flagsEnabled"`
			TelemetryEnabled     resolved `json:"telemetryEnabled"`
		}{
			installation,
			sdkURL,
			eventsURL,
			key,
			eventsKey,
			resolved{Value: settings.Enabled, Source: settings.EnabledSource},
			resolved{Value: settings.EventsEnabled, Source: settings.EventsEnabledSource},
		}
		return output.Render(cmd.OutOrStdout(), data, outputOpts(), func(w io.Writer) error {
			fields := []output.Field{
				{Label: "Installation ID", Value: formatValue(installation), Source: installationSource},
				{Label: "SDK API", Value: formatValue(sdkURL), Source: sdkURL.Source},
				{Label: "Events API", Value: formatValue(eventsURL), Source: eventsURL.Source},
				{Label: "Environment key", Value: formatValue(key), Source: key.Source},
				{Label: "Events environment key", Value: formatValue(eventsKey), Source: eventsKey.Source},
				{Label: "Feature flags", Value: enabledState(settings.Enabled), Source: settings.EnabledSource},
				{Label: "Telemetry", Value: enabledState(settings.EventsEnabled), Source: settings.EventsEnabledSource},
			}
			return output.Detail(w, fields)
		})
	},
}

var selfFlagCmd = &cobra.Command{
	Use:   "flag",
	Short: "Inspect and refresh the CLI's own feature flags",
}

var selfFlagListCmd = &cobra.Command{
	Use:   "list",
	Short: "List the CLI's own feature flags and how each resolved",
	Long: `List every feature flag the CLI knows, and its state for this invocation.

REASON is the SDK API's evaluation reason for a flag fetched from Flagsmith,
LOCAL_DEFAULT for a flag never fetched, or USER_OVERRIDE for a flag overridden
with FLAGSMITH_ON_FLAGSMITH_OVERRIDES or --self-flag.`,
	Example: `  flagsmith self flag list
  FLAGSMITH_ON_FLAGSMITH_OVERRIDES=loading_animation flagsmith self flag list`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return renderSelfFlags(cmd)
	},
}

var selfFlagRefreshCmd = &cobra.Command{
	Use:   "refresh",
	Short: "Fetch the CLI's own feature flags now",
	Long: `Fetch the CLI's own feature flags from Flagsmith, update the local cache, and
list the result.

The CLI runs this with --background on its own when the cache is older than an
hour: silently, at most once every five minutes, and never failing. It then
sends any queued telemetry too.`,
	Example: "  flagsmith self flag refresh",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		hc := httpx.New(userAgent())
		if selfFlagBackground {
			_ = featureflags.RefreshInBackground(cmd.Context(), hc)
			// Send queued telemetry too, without lingering.
			_ = telemetry.SendInBackground(cmd.Context(), telemetrySettings(), httpx.New(userAgent()), 0)
			return nil
		}
		if err := featureflags.Refresh(cmd.Context(), hc); err != nil {
			if errors.Is(err, featureflags.ErrDisabled) {
				return err
			}
			return fmt.Errorf("refreshing the CLI's own feature flags: %w", err)
		}
		if !jsonOutput() {
			output.Success(cmd.ErrOrStderr(), "Refreshed feature flags")
		}
		return renderSelfFlags(cmd)
	},
}

// renderSelfFlags writes the CLI's flags: an EvaluationResult as JSON, or the
// evaluate table.
func renderSelfFlags(cmd *cobra.Command) error {
	flags := featureflags.List()
	result := featureflags.EvaluationResult{
		Schema:   evaluationResultSchema,
		Flags:    make(map[string]featureflags.FlagResult, len(flags)),
		Segments: []featureflags.SegmentResult{},
	}
	views := make([]evalView, len(flags))
	for i, f := range flags {
		r := featureflags.FlagResult{Name: f.Name, Enabled: f.Enabled, Value: f.Value, Reason: f.Reason}
		if f.Variant != "" {
			variant := f.Variant
			r.Variant = &variant
		}
		result.Flags[f.Name] = r
		views[i] = evalView{Feature: f.Name, Enabled: f.Enabled, Value: f.Value, Reason: f.Reason, Variant: f.Variant}
	}
	return output.Render(cmd.OutOrStdout(), result, outputOpts(), func(w io.Writer) error {
		if err := evalTable(w, views); err != nil {
			return err
		}
		fmt.Fprintf(w, "\n%d %s, %s\n", len(views), plural(len(views), "flag", "flags"), fetchedAgo(featureflags.FetchedAt(), time.Now()))
		return nil
	})
}

// fetchedAgo describes the cache's age for the list footer.
func fetchedAgo(at, now time.Time) string {
	if at.IsZero() {
		return "never fetched"
	}
	switch age := now.Sub(at); {
	case age < time.Minute:
		return "fetched just now"
	case age < time.Hour:
		return fmt.Sprintf("fetched %dm ago", int(age.Minutes()))
	case age < 48*time.Hour:
		return fmt.Sprintf("fetched %dh ago", int(age.Hours()))
	default:
		return fmt.Sprintf("fetched %dd ago", int(age.Hours()/24))
	}
}

func init() {
	rootCmd.PersistentFlags().StringArrayVar(&selfFlagOverrides, "self-flag", nil,
		"override one of the CLI's own feature flags: name, -name or name=value (repeatable; see `flagsmith self`)")
	_ = rootCmd.PersistentFlags().MarkHidden("self-flag")

	selfFlagRefreshCmd.Flags().BoolVar(&selfFlagBackground, "background", false,
		"refresh silently, at most once every five minutes, never failing")

	selfFlagCmd.AddCommand(selfFlagListCmd, selfFlagRefreshCmd)
	selfCmd.AddCommand(selfConfigCmd, selfFlagCmd)
	rootCmd.AddCommand(selfCmd)
}
