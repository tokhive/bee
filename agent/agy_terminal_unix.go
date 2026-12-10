//go:build unix

package bee

import (
	"os/exec"
	"syscall"
)

// withoutTerminal starts agy in a session of its own, so it has no
// controlling terminal. agy opens /dev/tty at start to ask the terminal for
// its colours and features, whatever its standard streams are; when Bee runs
// it from a person's shell (bee review status, bee doctor), the terminal's
// answers arrive after agy has ended, show as garbage and are left typed at
// the shell prompt. Without a terminal agy also cannot stop to read a
// sign-in code from it. Interrupting Bee still ends agy: its context does.
func withoutTerminal(command *exec.Cmd) *exec.Cmd {
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.Setsid = true
	return command
}
