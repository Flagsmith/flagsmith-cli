//go:build !windows

package featureflags

import (
	"os"
	"os/exec"
	"syscall"
)

// spawnDetached starts the background refresh in a session of its own, so it
// outlives this process and no terminal signal reaches it. Stdin, Stdout and
// Stderr stay nil: the null device.
func spawnDetached() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "self", "flag", "refresh", "--background")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
