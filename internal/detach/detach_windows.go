//go:build windows

package detach

import "syscall"

// createNoWindow is CREATE_NO_WINDOW: the child gets a console nobody sees,
// which any console program it runs inherits instead of flashing up a window
// of its own, as it would under DETACHED_PROCESS.
const createNoWindow = 0x08000000

// sysProcAttr puts the child in a process group of its own, so Ctrl+C in the
// invocation's console doesn't reach it, with no visible console.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP | createNoWindow}
}
