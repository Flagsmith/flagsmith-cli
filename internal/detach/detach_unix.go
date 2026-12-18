//go:build !windows

package detach

import (
	"os/exec"
	"syscall"
)

// start runs exe in a session of its own, so it outlives this process and no
// terminal signal reaches it. Stdin, Stdout and Stderr stay nil: the null
// device.
func start(exe string, args []string) error {
	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
