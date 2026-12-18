package cmd

import (
	"io"
	"os"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/featureflags"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/spinner"
)

// stderrIsTTY reports whether there is a terminal to animate on; tests stub it.
var stderrIsTTY = func() bool {
	return term.IsTerminal(int(os.Stderr.Fd()))
}

// animation decides whether requests raise a waving flag.
//
// Never when it cannot matter: a pipe or a CI log has nothing to animate, and
// FLAGSMITH_DEBUG puts a trace line on stderr for every request, which a
// repainting flag would fight over. Otherwise the CLI's own loading_animation
// flag decides — which a user can override either way with
// FLAGSMITH_ON_FLAGSMITH_OVERRIDES or --self-flag.
func animation() bool {
	if !stderrIsTTY() || envBool("FLAGSMITH_DEBUG") {
		return false
	}
	return featureflags.LoadingAnimation.Enabled()
}

// activeFlag is the flag for this invocation, nil when there is none.
var activeFlag *spinner.Spinner

// animationOut is where the flag is drawn: stderr, which is where progress
// belongs. A var so tests can watch it.
var animationOut io.Writer = os.Stderr

// startAnimation gives the flag the terminal, when there is one and it is
// wanted. It runs once the CLI's own flags are loaded, and before any request
// reaches for the shared client, whose transport it wraps. cobra's writers are
// wrapped because the flag stands between requests rather than being erased
// after each: the command's own output is what takes the line back, whenever it
// has something to print.
func startAnimation(cmd *cobra.Command) {
	if !animation() {
		return
	}
	activeFlag = spinner.New(animationOut)
	// Both writers, or a standing flag outlives whichever one the command happens
	// to print through.
	root := cmd.Root()
	root.SetOut(activeFlag.Guard(root.OutOrStdout()))
	root.SetErr(activeFlag.Guard(root.ErrOrStderr()))
}

// releaseLine takes the line back from a standing flag. Called before anything
// that writes to the terminal without going through cobra — an interactive
// prompt — and once more before the process exits, for a command that printed
// nothing at all.
func releaseLine() {
	if activeFlag != nil {
		activeFlag.Release()
	}
}
