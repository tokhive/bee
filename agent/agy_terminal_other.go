//go:build !unix

package bee

import "os/exec"

// withoutTerminal leaves the command as it is where there is no session to
// start it in (agy_terminal_unix.go).
func withoutTerminal(command *exec.Cmd) *exec.Cmd {
	return command
}
