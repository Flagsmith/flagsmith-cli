// Package detach starts the CLI's own background work — a flag refresh, a
// telemetry send — as a process that outlives the invocation that started it.
package detach

import "os"

// Start runs this executable with args, detached: in a session (Unix) or
// process group (Windows) of its own, with no terminal, and not waited for. Its
// stdin, stdout and stderr are the null device.
func Start(args ...string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return start(exe, args)
}
