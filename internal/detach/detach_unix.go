//go:build !windows

package detach

import "syscall"

// sysProcAttr puts the child in a process group of its own, so signals sent to
// the invocation's group (SIGINT, SIGHUP) don't reach it.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
