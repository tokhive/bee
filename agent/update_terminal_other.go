//go:build !linux && !darwin

package bee

import "os"

// Only on Linux and macOS can bee update replace itself, so elsewhere it never
// gets as far as asking.
func isTerminal(*os.File) bool { return false }
