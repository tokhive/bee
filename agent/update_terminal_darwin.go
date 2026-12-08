package bee

import (
	"os"

	"golang.org/x/sys/unix"
)

// isTerminal reports whether file is a terminal someone can answer from:
// /dev/null is a character device too, but has no terminal settings.
func isTerminal(file *os.File) bool {
	_, err := unix.IoctlGetTermios(int(file.Fd()), unix.TIOCGETA)
	return err == nil
}
