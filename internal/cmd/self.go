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

// startFeatureFlags loads the CLI's own feature flags for this invocation. It
// never fails a command: a misconfiguration warns, and flags fall back to their
// defaults.
func startFeatureFlags(cmd *cobra.Command) {
	errOut := cmd.ErrOrStderr()
	refresh := cmd == selfFlagRefreshCmd
	quiet := refresh && selfFlagBackground

	settings, err := featureflags.LoadSettings(os.Getenv)
	if err != nil {
		if !quiet {
			fmt.Fprintf(errOut, "Warning: %v; the CLI's own feature flags are disabled\n", err)
		}
		settings.Enabled = false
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

The CLI rolls out some of its features with Flagsmith, evaluated for this
installation as the identity cli.<installation ID>, with the traits
cli.version, cli.os.type, cli.host.arch and, once a command has worked with a
Flagsmith SaaS organisation, organisation.id. Flags are read from a local cache
and refreshed in the background, so they never slow a command down.

Override any of the CLI's feature flags with a comma-separated list, in the
spirit of GODEBUG — name enables, -name disables, name=value enables with a
value: a JSON number, true, false, null or "string", else the text as a string:

    FLAGSMITH_ON_FLAGSMITH_OVERRIDES=loading_animation flagsmith ...
    flagsmith --self-flag -loading_animation ...

flagsmith self flag list shows every flag the CLI knows.

Configuration:

    FLAGSMITH_ON_FLAGSMITH_ENABLED          false to never fetch flags: defaults
                                            and overrides only
    FLAGSMITH_ON_FLAGSMITH_SDK_API_URL      the SDK API to fetch flags from
    FLAGSMITH_ON_FLAGSMITH_ENVIRONMENT_KEY  the client-side key to fetch flags with
    DO_NOT_TRACK                            1 to never fetch flags, like
                                            FLAGSMITH_ON_FLAGSMITH_ENABLED=false;
                                            either one opts out`

var selfCmd = &cobra.Command{
	Use:   "self",
	Short: "Inspect and manage the Flagsmith CLI itself",
	Long:  selfLong,
}

var selfConfigCmd = &cobra.Command{
	Use:     "config",
	Short:   "Show how the CLI evaluates its own feature flags",
	Example: "  flagsmith self config",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		settings, err := featureflags.LoadSettings(os.Getenv)
		if err != nil {
			return err
		}
		installation := resolved{Value: nil, Source: featureflags.SourceDefault}
		installationSource := "-"
		if id := featureflags.InstallationID(); id != "" {
			installation.Value = id
			if path, err := featureflags.InstallationIDPath(); err == nil {
				installationSource = abbreviateHome(path)
			}
		}
		data := struct {
			InstallationID resolved `json:"installationId"`
			SDKAPIURL      resolved `json:"sdkApiUrl"`
			EnvironmentKey resolved `json:"environmentKey"`
			Enabled        resolved `json:"flagsmithOnFlagsmithEnabled"`
		}{
			installation,
			resolved{Value: settings.SDKAPIURL, Source: settings.SDKAPIURLSource},
			resolved{Value: settings.EnvironmentKey, Source: settings.EnvironmentKeySource},
			resolved{Value: settings.Enabled, Source: settings.EnabledSource},
		}
		return output.Render(cmd.OutOrStdout(), data, outputOpts(), func(w io.Writer) error {
			enabled := "disabled"
			if settings.Enabled {
				enabled = "enabled"
			}
			return output.Detail(w, []output.Field{
				{Label: "Installation ID", Value: formatValue(installation), Source: installationSource},
				{Label: "SDK API", Value: settings.SDKAPIURL, Source: settings.SDKAPIURLSource},
				{Label: "Environment key", Value: settings.EnvironmentKey, Source: settings.EnvironmentKeySource},
				{Label: "Flagsmith on Flagsmith", Value: enabled, Source: settings.EnabledSource},
			})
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
hour: silently, at most once every five minutes, and never failing.`,
	Example: "  flagsmith self flag refresh",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		hc := httpx.New(userAgent())
		if selfFlagBackground {
			_ = featureflags.RefreshInBackground(cmd.Context(), hc)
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
