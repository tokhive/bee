//go:build !linux && !darwin

package bee

import "os"

// Bee publishes command-line releases only for Linux and macOS, so elsewhere
// bee update never gets as far as asking.
func isTerminal(*os.File) bool { return false }
