//go:build linux

package bee

import (
	"fmt"
	"syscall"
)

// HardenProcess removes two easy ways for a same-UID process to read secrets
// already resident in Bee's address space: ptrace via /proc/<pid>/mem and core
// dumps. It does not move credentials out of the process; that would need a
// different UID boundary or a broker.
func HardenProcess() error {
	if err := syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{Cur: 0, Max: 0}); err != nil {
		return fmt.Errorf("disable core dumps: %w", err)
	}
	if err := syscall.Prctl(syscall.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return fmt.Errorf("disable same-user ptrace: %w", err)
	}
	return nil
}
