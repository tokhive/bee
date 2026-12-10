//go:build unix

package bee

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// withoutTerminal starts agy in a session of its own, so it has no
// controlling terminal. agy opens /dev/tty at start to ask the terminal for
// its colours and features, whatever its standard streams are; when Bee runs
// it from a person's shell (bee review status, bee doctor), the terminal's
// answers arrive after agy has ended, show as garbage and are left typed at
// the shell prompt. Without a terminal agy also cannot stop to read a
// sign-in code from it.
//
// Out of Bee's process group, agy and what it starts no longer get the
// terminal's Ctrl-C or hangup. So a command with a context, when it is
// cancelled, kills agy's whole process group, which agy leads: the real agy
// behind a wrapper and agy's tool commands end with it.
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
