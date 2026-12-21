package cmd

import (
	"bytes"
	"fmt"
	"io"
	"testing"

	"github.com/spf13/cobra"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/featureflags"
)

// fakeStderrTTY makes the animation think it has a terminal to draw on, with
// no FLAGSMITH_DEBUG to keep it off.
func fakeStderrTTY(t *testing.T, on bool) {
	t.Helper()
	t.Setenv("FLAGSMITH_DEBUG", "")
	orig := stderrIsTTY
	stderrIsTTY = func() bool { return on }
	t.Cleanup(func() { stderrIsTTY = orig })
}

// overrideSelfFlags loads the CLI's own flags with the given overrides, as
// startFeatureFlags would, and puts the defaults back afterwards.
func overrideSelfFlags(t *testing.T, specs string) {
	t.Helper()
	overrides, _ := featureflags.ParseOverrides(specs)
	featureflags.Start(featureflags.Options{Overrides: overrides})
	t.Cleanup(func() { featureflags.Start(featureflags.Options{}) })
}

// restoreAnimation points the flag at w and puts the package's animation state —
// and cobra's writers, which startAnimation replaces — back afterwards.
func restoreAnimation(t *testing.T, w io.Writer) {
	t.Helper()
	origOut, origFlag := animationOut, activeFlag
	animationOut = w
	activeFlag = nil
	t.Cleanup(func() {
		animationOut, activeFlag = origOut, origFlag
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
	})
}

func TestAnimationDecision(t *testing.T) {
	t.Run("without a terminal there is nothing to draw", func(t *testing.T) {
		// Given
		overrideSelfFlags(t, "loading_animation")
		fakeStderrTTY(t, false)

		// When / Then a piped or CI run does not animate
		if animation() {
			t.Error("animation() = true without a terminal")
		}
	})

	t.Run("FLAGSMITH_DEBUG keeps stderr to itself", func(t *testing.T) {
		// Given
		overrideSelfFlags(t, "loading_animation")
		fakeStderrTTY(t, true)
		t.Setenv("FLAGSMITH_DEBUG", "1")

		// When / Then the trace is not fighting a repainting line
		if animation() {
			t.Error("animation() = true with FLAGSMITH_DEBUG")
		}
	})

	t.Run("otherwise the CLI's own flag decides", func(t *testing.T) {
		// Given loading_animation is on
		overrideSelfFlags(t, "loading_animation")
		fakeStderrTTY(t, true)

		// When / Then
		if !animation() {
			t.Error("animation() = false with loading_animation on")
		}
	})

	t.Run("the flag is off by default", func(t *testing.T) {
		// Given nothing turns loading_animation on
		overrideSelfFlags(t, "")
		fakeStderrTTY(t, true)

		// When / Then
		if animation() {
			t.Error("animation() = true with loading_animation at its default")
		}
	})
}

// TestAnimationOwnsTheTerminalLine covers the wiring rather than the animation:
// the decision is made once the CLI's own flags are loaded, and the flag stands
// between requests, so something must take the line back before the command
// prints. A build where startAnimation ran but its writers were not installed
// left the flag stuck in front of the output.
// probeWriters adds a command that notes the writers it runs with, which an
// invocation restores once it ends, and prints through them.
func probeWriters(t *testing.T) (out, errOut *io.Writer) {
	t.Helper()
	out, errOut = new(io.Writer), new(io.Writer)
	probe := &cobra.Command{Use: "probe", Run: func(cmd *cobra.Command, _ []string) {
		*out, *errOut = cmd.OutOrStdout(), cmd.ErrOrStderr()
		fmt.Fprintln(cmd.OutOrStdout(), "probe output")
	}}
	rootCmd.AddCommand(probe)
	t.Cleanup(func() { rootCmd.RemoveCommand(probe) })
	return out, errOut
}

// counted reports whether w is the invocation's bare byte counter, with
// nothing wrapped around it.
func counted(w io.Writer) bool {
	_, ok := w.(*countingWriter)
	return ok
}

func TestAnimationOwnsTheTerminalLine(t *testing.T) {
	// Given an invocation that animates, turned on the way a user would
	t.Setenv(featureflags.EnvOverrides, "loading_animation")
	fakeStderrTTY(t, true)
	restoreAnimation(t, &bytes.Buffer{})
	outW, errW := probeWriters(t)

	// When a command runs
	out, err := run("", "probe")
	if err != nil {
		t.Fatal(err)
	}

	// Then a flag exists to be raised
	if activeFlag == nil {
		t.Fatal("no flag drawn with loading_animation on and a terminal")
	}
	// And neither of the command's writers is the bare stream any more: a flag
	// standing on the line would never be cleared if either were
	if counted(*outW) {
		t.Error("command output writes straight past the flag")
	}
	if counted(*errW) {
		t.Error("command errors write straight past the flag")
	}
	// And output written through them still arrives
	if !bytes.Contains([]byte(out), []byte("probe output")) {
		t.Errorf("output did not arrive through the guarded writer: %q", out)
	}
}

func TestAnimationLeavesWritersAloneWhenOff(t *testing.T) {
	// Given a terminal but the flag turned off
	t.Setenv(featureflags.EnvOverrides, "-loading_animation")
	fakeStderrTTY(t, true)
	drawn := &bytes.Buffer{}
	restoreAnimation(t, drawn)
	outW, _ := probeWriters(t)

	// When a command runs
	if _, err := run("", "probe"); err != nil {
		t.Fatal(err)
	}

	// Then nothing was wrapped, and releasing the line is a no-op rather than a
	// nil dereference
	if activeFlag != nil {
		t.Error("drew a flag with the animation switched off")
	}
	if !counted(*outW) {
		t.Error("command output was wrapped with the animation off")
	}
	releaseLine()
	if got := drawn.String(); got != "" {
		t.Errorf("wrote %q to the terminal with the animation off", got)
	}
}
