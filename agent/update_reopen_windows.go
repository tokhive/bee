package bee

import "errors"

// bee update cannot replace itself on Windows yet, so nothing reopens.
func reopenMenu(string, string) error {
	return errors.New("not supported on Windows")
}
