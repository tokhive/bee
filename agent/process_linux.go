//go:build linux

package bee

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// HardenProcess removes two easy ways for a same-UID process to read secrets
// already resident in Bee's address space: ptrace via /proc/<pid>/mem and core
// dumps. It does not move credentials out of the process; that would need a
// different UID boundary or a broker.
func HardenProcess() error {
	var errs []error
	if err := unix.Setrlimit(unix.RLIMIT_CORE, &unix.Rlimit{Cur: 0, Max: 0}); err != nil {
		errs = append(errs, fmt.Errorf("disable core dumps: %w", err))
	}
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		errs = append(errs, fmt.Errorf("disable same-user ptrace: %w", err))
	}
	return errors.Join(errs...)
}
