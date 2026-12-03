// Package localpipe carries a Bee's local control interface on Windows, where
// it is served on a named pipe instead of a Unix socket.
//
// Pipe names are global on a computer, so a pipe is named after the device
// configuration it belongs to, and only the user running Bee may open it. The
// desktop app derives the same name (desktop/src-tauri/src/control.rs) and
// checks that the process serving it runs as the same user.
package localpipe

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Prefix starts the name of every Bee control pipe.
const Prefix = `\\.\pipe\tokhive-bee-`

// NameOf is the pipe for the device configuration at the absolute, cleaned
// path abs. Windows paths ignore case, so ASCII letters are folded to lower
// case first: C:\Users and c:\users give one pipe. Only ASCII is folded, as
// the app does, so both always agree byte for byte.
func NameOf(abs string) string {
	folded := strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, abs)
	sum := sha256.Sum256([]byte(folded))
	return Prefix + hex.EncodeToString(sum[:16])
}
