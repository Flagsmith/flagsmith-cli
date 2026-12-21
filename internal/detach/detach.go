// Package detach starts the CLI's own background work — a flag refresh, a
// telemetry send — as a process that outlives the invocation that started it.
package detach

import (
	"os"
	"os/exec"
	"path/filepath"
)

// Start runs this executable with args, detached: in a process group of its
// own, with no terminal, and not waited for. Its stdin, stdout and stderr are
// the null device.
func Start(args ...string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}
	cmd := exec.Command(exe, args...)
	// Elsewhere than the invocation's directory, which the child would
	// otherwise hold on to: Windows won't delete a directory a process is in.
	if filepath.IsAbs(exe) {
		cmd.Dir = os.TempDir()
	}
	cmd.SysProcAttr = sysProcAttr()
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
