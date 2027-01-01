package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"golang.org/x/term"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/errcode"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/featureflags"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/httpx"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/output"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/telemetry"
)

// telemetrySendBackground is `self telemetry send --background`.
var telemetrySendBackground bool

// telemetrySettings are the settings telemetry runs on: an invalid one has
// turned it off.
func telemetrySettings() featureflags.Settings {
	s, _ := featureflags.LoadSettings()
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

// recordEvents turns recording command events on; tests opt in.
var recordEvents = true

// recordCommand records the invocation's flagsmith.cli.command.executed event,
// unless telemetry is disabled or cmd is one of the CLI's own background
// processes or a shell completion. It never touches the network, and never
// fails the command.
func recordCommand(cmd *cobra.Command, err error, code int, start time.Time, requests int64, stdout, stderr *countingWriter) {
	if !recordEvents || cmd == nil || backgroundCommand(cmd) || completionCommand(cmd) {
		return
	}
	// An invocation that ended before PersistentPreRunE — a usage error,
	// --help — loads the settings and installation ID now, notice and all.
	if !featureFlagsStarted {
		startFeatureFlags(cmd)
	}
	id := featureflags.InstallationID()
	if !telemetry.Enabled(telemetrySettings()) || id == "" {
		return
	}
	var flags []string
	// Changed, not Visit: Visit lists every flag a FlagSet has ever parsed,
	// which in-process reruns of a command accumulate.
	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		if f.Changed {
			flags = append(flags, "--"+f.Name)
		}
	})
	_ = telemetry.Record(telemetry.CommandEvent(telemetry.Invocation{
		InstallationID: id,
		Start:          start,
		Duration:       time.Since(start),
		Command:        recordedCommand(cmd, err),
		Flags:          flags,
		OutputFormat:   outputFormat(cmd),
		OutputSize:     stdout.n,
		StderrSize:     stderr.n,
		APIDeployment:  apiDeployment(cmd),
		APIRequests:    httpx.Requests() - requests,
		ErrorCode:      errcode.Of(err),
		OrganisationID: featureflags.NotedOrganisation(),
		Interactive:    isTerminal(stdout.w),
		ExitCode:       code,
	}))
}

// outputFormat is the format cmd's output was requested in.
func outputFormat(cmd *cobra.Command) string {
	switch {
	case jqFlag != "":
		return "jq"
	case jsonOutput(), cmd == evaluateCmd && evalJSFlag:
		return "json"
	}
	return "text"
}

// commandWord is what may be recorded of a command the CLI doesn't have: a
// word, never a value meant as an argument, such as a key.
var commandWord = regexp.MustCompile(`^[A-Za-z_-]{1,23}$`)

// recordedCommand is the command path without "flagsmith", and the command it
// couldn't find, if that's how it failed.
func recordedCommand(cmd *cobra.Command, err error) string {
	path := strings.TrimPrefix(strings.TrimPrefix(cmd.CommandPath(), rootCmd.Name()), " ")
	var usage *usageError
	if !errors.As(err, &usage) || usage.code != codeUnknownCommand {
		return path
	}
	unknown := usage.command
	if !commandWord.MatchString(unknown) {
		unknown = "(unrecognised)"
	}
	return strings.TrimPrefix(path+" "+unknown, " ")
}

// apiDeployment is whether the Admin API in play is Flagsmith's SaaS: the one
// the command resolved, or else the one it would have.
func apiDeployment(cmd *cobra.Command) string {
	u := apiURL
	if u == "" {
		u = defaultAPIURL
		if pc, err := resolveContext(cmd); err == nil {
			u = pc.apiURL()
		}
	}
	if strings.TrimRight(u, "/") == saasAPIURL {
		return "saas"
	}
	return "self-hosted"
}

// isTerminal reports whether w is a terminal.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// countingWriter counts the bytes written through it.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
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

Set DO_NOT_TRACK=1 or FLAGSMITH_ON_FLAGSMITH_EVENTS_ENABLED=false to record and
send nothing. FLAGSMITH_ON_FLAGSMITH_EVENTS_API_URL sets the events API.`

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
