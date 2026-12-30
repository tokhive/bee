//go:build !darwin && !linux && !windows

package bee

// machinePlatform has no name for a system Bee does not ship for.
func machinePlatform() (osType, osVersion, arch string) {
	return "Unknown", "Unknown", ""
}
