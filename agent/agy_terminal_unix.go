//go:build unix

package bee

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// withoutTerminal starts a review CLI in a session of its own, so it has no
// controlling terminal and terminal Ctrl-C or hangup aimed at Bee's process
// group does not interrupt it. That lets Bee drain a running review before
// exiting. It also keeps agy, which opens /dev/tty at start to ask the
// terminal for its colours and features, from leaving late answers as garbage
// at the shell prompt and from stopping to read a sign-in code there.
//
// Out of Bee's process group, the CLI and what it starts no longer get those
// signals. With a context, cancellation kills the whole process group the CLI
// leads, so the drain deadline still ends the real CLI behind a wrapper and
// its tool commands.
func withoutTerminal(command *exec.Cmd) *exec.Cmd {
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.Setsid = true
	// Only a command made with a context may have Cancel.
	if command.Cancel != nil {
		command.Cancel = func() error {
			err := syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
	}
	return command
}
