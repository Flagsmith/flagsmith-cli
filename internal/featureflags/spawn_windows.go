//go:build windows

package featureflags

import (
	"os"
	"os/exec"
	"syscall"
)

// detachedProcess is DETACHED_PROCESS: the child gets no console of its own.
const detachedProcess = 0x00000008

// spawnDetached starts the background refresh detached from the console, in a
// process group of its own, so it outlives this process and Ctrl+C doesn't
// reach it.
func spawnDetached() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "self", "flag", "refresh", "--background")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: detachedProcess | syscall.CREATE_NEW_PROCESS_GROUP,
		HideWindow:    true,
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
