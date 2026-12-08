package bee

import "errors"

// Windows has no command-line release to update to, so nothing reopens.
func reopenMenu(string, string) error {
	return errors.New("not supported on Windows")
}
