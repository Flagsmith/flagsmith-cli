package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/auth"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/httpx"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/output"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/version"
)

// annotationLongRunning marks a command that manages its own long wait (e.g. a
// browser login) and so opts out of the overall per-invocation deadline.
const annotationLongRunning = "longRunning"

// defaultTimeout is the overall deadline applied to a command's context, so a
// stuck network call fails instead of hanging indefinitely.
const defaultTimeout = 60 * time.Second

// commandTimeout is the per-invocation deadline. FLAGSMITH_TIMEOUT overrides it
// with a whole number of seconds; an explicit 0 disables the cap (context
// cancellation still works). A malformed value falls back to the default.
func commandTimeout() time.Duration {
	if v := os.Getenv("FLAGSMITH_TIMEOUT"); v != "" {
		secs, err := strconv.Atoi(v)
		if err != nil {
			return defaultTimeout
		}
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	return defaultTimeout
}

// cancelTimeout releases the deadline installed by PersistentPreRunE.
// timeoutParent is the context that deadline derives from, kept so it can be
// reinstalled fresh after interactive input.
var (
	cancelTimeout context.CancelFunc
	timeoutParent context.Context
)

// refreshCommandTimeout restarts the invocation deadline after interactive
// input: the deadline exists to catch stuck network calls, so time a human
// spends thinking at a prompt must not count against the requests that follow.
// A command without a deadline (long-running, or FLAGSMITH_TIMEOUT=0) is a no-op.
func refreshCommandTimeout(cmd *cobra.Command) {
	if cancelTimeout == nil || timeoutParent == nil {
		return
	}
	cancelTimeout()
	ctx, cancel := context.WithTimeout(timeoutParent, commandTimeout())
	cmd.SetContext(ctx)
	cancelTimeout = cancel
}

// singleLineUsage rewrites cobra's default two-line Usage block (one line for
// running the command bare, another for a subcommand) into a single
// context-appropriate line: "<path> [command] [flags]" for groups, or the
// command's own use line for leaves. Applied as a string replace on cobra's own
// template so it survives version bumps; a no-op if the block ever changes.
func singleLineUsage(template string) string {
	const defaultBlock = "Usage:{{if .Runnable}}\n  {{.UseLine}}{{end}}{{if .HasAvailableSubCommands}}\n  {{.CommandPath}} [command]{{end}}"
	const oneLine = "Usage:{{if .HasAvailableSubCommands}}\n  {{.CommandPath}} [command] [flags]{{else}}\n  {{.UseLine}}{{end}}"
	return strings.Replace(template, defaultBlock, oneLine, 1)
}

// apiURL and sdkAPIURL are the resolved Admin and SDK surface URLs for the
// current invocation, set by resolveContext as soon as each is known.
var (
	apiURL    string
	sdkAPIURL string
)

var (
	apiURLFlag       string
	sdkAPIURLFlag    string
	projectFlag      string
	organisationFlag string
	environmentFlag  string
	configPathFlag   string
	yesFlag          bool
	noInputFlag      bool
	jsonFlag         bool
	jqFlag           string
)

// jsonOutput reports whether machine-readable output was requested.
func jsonOutput() bool {
	return jsonFlag || jqFlag != "" || envBool("FLAGSMITH_JSON_OUTPUT")
}

// outputOpts is the render format for the current invocation.
func outputOpts() output.Options {
	return output.Options{JSON: jsonOutput(), JQ: jqFlag}
}

// usageError is a missing/invalid input a prompt would have collected
// interactively; it exits with code 2. Its code says which, for telemetry.
type usageError struct {
	msg  string
	code string
	// command is the command an unknown_command error couldn't find.
	command string
}

func (e *usageError) Error() string { return e.msg }

// Code is the usage error's code: one of the codes below.
func (e *usageError) Code() string { return e.code }

// Usage error codes.
const (
	codeUnknownFlag         = "unknown_flag"
	codeMissingFlagValue    = "missing_flag_value"
	codeInvalidValue        = "invalid_value"
	codeMissingRequiredFlag = "missing_required_flag"
	// codeInvalidArgs is arguments and flags that don't fit together: the
	// wrong number of arguments, flags that exclude each other.
	codeInvalidArgs = "invalid_args"
	// codeMissingInput is input a command needs and wasn't given: nothing to
	// update, no TTY to prompt on.
	codeMissingInput = "missing_input"
	// codeUnknownCommand is a command, or a subcommand of a group, the CLI
	// doesn't have.
	codeUnknownCommand = "unknown_command"
)

// usageErrorf is a usage error of arguments and flags that don't fit together.
func usageErrorf(format string, a ...any) error {
	return &usageError{msg: fmt.Sprintf(format, a...), code: codeInvalidArgs}
}

// invalidValueErrorf is a usage error of a value that isn't valid.
func invalidValueErrorf(format string, a ...any) error {
	return &usageError{msg: fmt.Sprintf(format, a...), code: codeInvalidValue}
}

// missingInputErrorf is a usage error of input a command needs and lacks.
func missingInputErrorf(format string, a ...any) error {
	return &usageError{msg: fmt.Sprintf(format, a...), code: codeMissingInput}
}

// flagUsageError classifies a flag-parse failure from pflag.
func flagUsageError(err error) error {
	var (
		notExist      *pflag.NotExistError
		valueRequired *pflag.ValueRequiredError
		invalidValue  *pflag.InvalidValueError
	)
	code := codeInvalidArgs
	switch {
	case errors.As(err, &notExist):
		code = codeUnknownFlag
	case errors.As(err, &valueRequired):
		code = codeMissingFlagValue
	case errors.As(err, &invalidValue):
		code = codeInvalidValue
	}
	return &usageError{msg: err.Error(), code: code}
}

// unknownCommand is the Args check of a command with subcommands: an argument
// is a subcommand it doesn't have.
func unknownCommand(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	msg := fmt.Sprintf("unknown command %q for %q", args[0], cmd.CommandPath())
	if suggestions := cmd.SuggestionsFor(args[0]); len(suggestions) > 0 {
		msg += "\n\nDid you mean this?\n\t" + strings.Join(suggestions, "\n\t")
	}
	return &usageError{msg: msg, code: codeUnknownCommand, command: args[0]}
}

// argsUsageError is a positional-argument failure from cobra: the wrong
// number of arguments.
func argsUsageError(err error) error {
	return &usageError{msg: err.Error(), code: codeInvalidArgs}
}

var rootCmd = &cobra.Command{
	Use:          "flagsmith",
	Short:        "The Flagsmith command-line interface",
	SilenceUsage: true,
	// Drop any memoised credential from a prior run before each invocation
	// (matters in-process, where rootCmd is reused across Execute calls).
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		resetCredentialCache()
		if cmd.Name() != "help" {
			attachStdout(cmd)
		}
		initPrompts(cmd)
		startFeatureFlags(cmd)
		// Give the command a sane overall deadline so a stuck network call
		// fails instead of hanging. Long-running commands (browser login) opt
		// out; cancellation via the parent context still propagates. The parent
		// is the root's context: cobra inherits it only while the leaf's is nil,
		// so deriving from the leaf would chain onto a previous in-process
		// invocation's (possibly expired) deadline. It is retained so time spent
		// at a prompt can be handed back.
		cancelTimeout, timeoutParent = nil, nil
		cmd.SetContext(cmd.Root().Context())
		if cmd.Annotations[annotationLongRunning] != "true" {
			if d := commandTimeout(); d > 0 {
				timeoutParent = cmd.Context()
				ctx, cancel := context.WithTimeout(timeoutParent, d)
				cmd.SetContext(ctx)
				cancelTimeout = cancel
			}
		}
		return nil
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "%s.\n\n", cmd.Short)
		if nudgeInit(cmd) {
			fmt.Fprint(out, "Don't know where to start? Try:\n  flagsmith init\n\n")
		}
		fmt.Fprint(out, cmd.UsageString())
		return nil
	},
}

// nudgeInit reports whether the user has neither project context nor
// credentials — the state flagsmith init exists to fix.
func nudgeInit(cmd *cobra.Command) bool {
	pc, err := resolveContext(cmd)
	if err != nil || pc.ConfigPath.Value != nil {
		return false
	}
	if _, v := envCredential(envAPIKey, pc.apiURL(), defaultAPIURL); v != "" {
		return false
	}
	if _, v := envCredential(envAccessToken, pc.apiURL(), defaultAPIURL); v != "" {
		return false
	}
	if _, err := auth.Load(pc.apiURL()); !errors.Is(err, auth.ErrNotLoggedIn) {
		return false
	}
	return true
}

// Root returns the command tree for cmd/docgen, as documented: unprepared, so
// groups are documented as groups.
func Root() *cobra.Command {
	return rootCmd
}

// stdout counts what an invocation writes to stdout. It is attached as the
// root's out writer only once a command runs or help is shown: until then
// cobra sends its own messages — deprecation warnings, an unknown help topic —
// to stderr, which an out writer would take over.
var stdout *countingWriter

func attachStdout(cmd *cobra.Command) {
	if stdout != nil {
		cmd.Root().SetOut(stdout)
	}
}

// Execute runs the CLI on the process's arguments, and exits with its code.
func Execute() {
	if _, code, _ := execute(); code != 0 {
		os.Exit(code)
	}
}

// execute runs one invocation as Execute does: it reports any error, records
// the invocation's telemetry event, and starts a background sender when there
// are events to send. It returns the command that ran (or failed to parse),
// the exit code, and the error.
func execute() (*cobra.Command, int, error) {
	prepare()
	start, requests := time.Now(), httpx.Requests()
	// State a previous in-process invocation may have left.
	apiURL, featureFlagsStarted = "", false
	// stdout is attached late, by attachStdout; stderr from the start.
	stdout = &countingWriter{w: rootCmd.OutOrStdout()}
	stderr := &countingWriter{w: rootCmd.ErrOrStderr()}
	rootCmd.SetErr(stderr)
	defer func(out io.Writer) {
		rootCmd.SetOut(out)
		rootCmd.SetErr(stderr.w)
		stdout = nil
	}(stdout.w)

	// ExecuteC returns the command that actually ran (or failed to parse), so a
	// usageError can print the nearest command's usage — not the root's. A
	// fresh context, as the root's may be the deadline an earlier in-process
	// invocation installed and cancelled.
	cmd, err := rootCmd.ExecuteContextC(context.Background())
	if cancelTimeout != nil {
		cancelTimeout()
		cancelTimeout = nil
	}
	code := 0
	if err != nil {
		code = reportError(cmd, err)
	}
	recordCommand(cmd, err, code, start, requests, stdout, stderr)
	sendTelemetryLater(cmd)
	return cmd, code, err
}

// reportError renders an error's hint and, for incorrect-input (exit 2) errors,
// the nearest command's usage. cobra has already printed "Error: <message>", so
// this appends the hint then the usage block and returns the process exit code.
func reportError(cmd *cobra.Command, err error) int {
	errOut := cmd.ErrOrStderr()
	if hint := hintFor(err); hint != "" {
		fmt.Fprintln(errOut, hint)
	}
	var usage *usageError
	if errors.As(err, &usage) {
		// Hidden commands aren't advertised, so don't print their usage — e.g.
		// the `flag create` redirect, which has no real usage to show. Still
		// exit 2: it's incorrect input.
		if !cmd.Hidden {
			// The help an unknown subcommand showed before it was an error.
			if usage.code == codeUnknownCommand {
				fmt.Fprintf(errOut, "\n%s\n\n", strings.TrimRightFunc(cmp.Or(cmd.Long, cmd.Short), unicode.IsSpace))
			}
			fmt.Fprint(errOut, cmd.UsageString())
		}
		return 2
	}
	return 1
}

// prepare wires up one-time behaviour that must see every registered command:
// incorrect positional-argument counts become usageErrors, so cobra's own
// arg-validation failures behave like every other usage error, and every
// command with subcommands rejects one it doesn't have.
// Idempotent — safe to call before each invocation.
var prepareOnce sync.Once

func prepare() {
	prepareOnce.Do(func() {
		// cobra adds these as it executes; now, so they're prepared too.
		rootCmd.InitDefaultHelpCmd()
		rootCmd.InitDefaultCompletionCmd()
		usageArgs(rootCmd)
		unknownHelpTopics()
	})
}

// unknownHelpTopics keeps `help <unknown>` an unknown topic: cobra's help
// command takes one from the root's Args check failing, which it no longer
// does.
func unknownHelpTopics() {
	for _, help := range rootCmd.Commands() {
		if help.Name() != "help" {
			continue
		}
		show := help.Run
		help.Run = func(c *cobra.Command, args []string) {
			if target, rest, _ := c.Root().Find(args); target.HasSubCommands() && unknownCommand(target, rest) != nil {
				c.Printf("Unknown help topic %#q\n", args)
				cobra.CheckErr(c.Root().Usage())
				return
			}
			show(c, args)
		}
	}
}

func usageArgs(cmd *cobra.Command) {
	switch {
	case cmd.HasSubCommands():
		cmd.Args = unknownCommand
		// cobra's default, which only its own unknown-command check applies.
		cmd.SuggestionsMinimumDistance = 2
		// Run on its own, a group still shows its help.
		if !cmd.Runnable() {
			cmd.RunE = func(c *cobra.Command, _ []string) error { return c.Help() }
		}
	case cmd.Args != nil:
		inner := cmd.Args
		cmd.Args = func(c *cobra.Command, args []string) error {
			if err := inner(c, args); err != nil {
				return argsUsageError(err)
			}
			return nil
		}
	}
	for _, sub := range cmd.Commands() {
		usageArgs(sub)
	}
}

func init() {
	rootCmd.Version = version.Version // --version comes with it

	flags := rootCmd.PersistentFlags()
	flags.StringVar(&apiURLFlag, "api-url", defaultAPIURL,
		"Flagsmith API base URL (env: FLAGSMITH_API_URL)")
	flags.StringVar(&sdkAPIURLFlag, "sdk-api-url", "",
		"SDK API base URL for flag evaluation (env: FLAGSMITH_SDK_API_URL)")
	flags.StringVarP(&projectFlag, "project", "p", "",
		"project ID or name (env: FLAGSMITH_PROJECT)")
	flags.StringVar(&organisationFlag, "organisation", "",
		"organisation ID or name (env: FLAGSMITH_ORGANISATION)")
	flags.StringVarP(&environmentFlag, "environment", "e", "",
		"environment as its client-side SDK key (env: FLAGSMITH_ENVIRONMENT)")
	flags.StringVarP(&configPathFlag, "config-path", "c", "",
		"path to flagsmith.json (env: FLAGSMITH_CONFIG_PATH)")
	flags.BoolVar(&yesFlag, "yes", false,
		"answer confirmations affirmatively")
	flags.BoolVar(&noInputFlag, "no-input", false,
		"never prompt or open a browser; fail if required input is missing (env: FLAGSMITH_NO_INPUT)")
	flags.BoolVar(&jsonFlag, "json", false,
		"output JSON instead of human-readable text (env: FLAGSMITH_JSON_OUTPUT)")
	flags.StringVar(&jqFlag, "jq", "",
		"filter JSON output through a jq expression (implies --json)")

	rootCmd.SetUsageTemplate(singleLineUsage(rootCmd.UsageTemplate()))
	help := rootCmd.HelpFunc()
	rootCmd.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		attachStdout(cmd)
		help(cmd, args)
	})

	// Flag-parse failures (unknown flag, missing value, bad value) are usage
	// errors. Set on the root; cobra walks up to it for every subcommand.
	rootCmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return flagUsageError(err)
	})

	// Hidden alias: --api for --api-url.
	rootCmd.SetGlobalNormalizationFunc(func(f *pflag.FlagSet, name string) pflag.NormalizedName {
		if name == "api" {
			name = "api-url"
		}
		return pflag.NormalizedName(name)
	})
}
