//go:build !linux

package bee

// HardenProcess has no portable equivalent outside Linux. The gVisor runtime
// this protects is Linux-only.
func HardenProcess() error { return nil }
