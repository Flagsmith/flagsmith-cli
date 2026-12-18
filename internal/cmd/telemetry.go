package cmd

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/featureflags"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/httpx"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/output"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/telemetry"
)

// telemetrySendBackground is `self telemetry send --background`.
var telemetrySendBackground bool

// telemetrySettings are the settings telemetry runs on, which it shares with
// the CLI's own flags; an invalid setting disables both.
func telemetrySettings() featureflags.Settings {
	s, err := featureflags.LoadSettings(os.Getenv)
	if err != nil {
		s.Enabled = false
	}
	return s
}

// backgroundCommand reports whether cmd is one of the CLI's own background
// processes, which run silently and record nothing.
func backgroundCommand(cmd *cobra.Command) bool {
	return (cmd == selfFlagRefreshCmd && selfFlagBackground) ||
		(cmd == selfTelemetrySendCmd && telemetrySendBackground)
}

// completionCommand reports whether cmd is cobra's hidden shell completion
// request, which a shell runs on every Tab.
func completionCommand(cmd *cobra.Command) bool {
	return cmd.Name() == cobra.ShellCompRequestCmd || cmd.Name() == cobra.ShellCompNoDescRequestCmd
}

// sendTelemetryLater starts a background sender as cmd exits, when events are
// queued and none is running. It never touches the network.
func sendTelemetryLater(cmd *cobra.Command) {
	if cmd == nil || backgroundCommand(cmd) || completionCommand(cmd) {
		return
	}
	telemetry.MaybeSpawn(telemetrySettings())
}

const selfTelemetryLong = `Inspect and send the CLI's usage telemetry.

Events are queued in the cache directory, never sent on a command's path: a
background process sends them to Flagsmith's events API, with the environment
key the CLI's own feature flags use. Events that failed to send are retried
later, and dropped after 10 days.

Set DO_NOT_TRACK=1 or FLAGSMITH_ON_FLAGSMITH_ENABLED=false to record and send
nothing. FLAGSMITH_ON_FLAGSMITH_EVENTS_API_URL sets the events API.`

var selfTelemetryCmd = &cobra.Command{
	Use:   "telemetry",
	Short: "Inspect and send the CLI's usage telemetry",
	Long:  selfTelemetryLong,
}

var selfTelemetryInspectCmd = &cobra.Command{
	Use:   "inspect",
	Short: "Print the telemetry events queued to send",
	Long: `Print the telemetry events queued to send, oldest first, as JSON in the shape
they are sent to the events API: {"events": [...]}.

The global --jq filters it.`,
	Example: `  flagsmith self telemetry inspect
  flagsmith self telemetry inspect --jq '.events[].metadata["flagsmith.cli.command"]'`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		queued, err := telemetry.List()
		if err != nil {
			return err
		}
		batch := struct {
			Events []telemetry.Event `json:"events"`
		}{Events: make([]telemetry.Event, len(queued))}
		for i, q := range queued {
			batch.Events[i] = q.Event
		}
		// Always JSON: what is sent is the point.
		return output.Render(cmd.OutOrStdout(), batch, output.Options{JSON: true, JQ: jqFlag}, nil)
	},
}

var selfTelemetrySendCmd = &cobra.Command{
	Use:   "send",
	Short: "Send the queued telemetry events now",
	Long: `Send the queued telemetry events to Flagsmith's events API now.

The CLI runs this with --background on its own when a command exits: silently,
not at all for five minutes after a failure, and never failing.`,
	Example: "  flagsmith self telemetry send",
	Args:    cobra.NoArgs,
	// It bounds its own waits: the events API's request timeout, and the
	// background send's lifetime.
	Annotations: map[string]string{annotationLongRunning: "true"},
	RunE: func(cmd *cobra.Command, args []string) error {
		s := telemetrySettings()
		hc := httpx.New(userAgent())
		if telemetrySendBackground {
			_ = telemetry.SendInBackground(cmd.Context(), s, hc, telemetry.Linger)
			return nil
		}
		n, err := telemetry.Send(cmd.Context(), s, hc)
		if err != nil {
			return fmt.Errorf("sending telemetry: %w", err)
		}
		output.Success(cmd.ErrOrStderr(), "Sent %d %s", n, plural(n, "event", "events"))
		return nil
	},
}

func init() {
	selfTelemetrySendCmd.Flags().BoolVar(&telemetrySendBackground, "background", false,
		"send silently, lingering for more events, never failing")

	selfTelemetryCmd.AddCommand(selfTelemetryInspectCmd, selfTelemetrySendCmd)
	selfCmd.AddCommand(selfTelemetryCmd)
}
