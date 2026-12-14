//go:build !windows

package bee

import (
	"os"
	"strings"
	"syscall"
)

// reopenMenu replaces this process with the program just installed, opening
// its menu in the same language. Paths chosen in Advanced options are not
// carried over.
func reopenMenu(file, lang string) error {
	return syscall.Exec(file, []string{file}, withLanguage(os.Environ(), lang))
}

// withLanguage sets BEE_LANG in env, replacing any value already there: a
// process reads the first of duplicate entries.
func withLanguage(env []string, lang string) []string {
	kept := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if !strings.HasPrefix(entry, "BEE_LANG=") {
			kept = append(kept, entry)
		}
	}
	return append(kept, "BEE_LANG="+lang)
}
