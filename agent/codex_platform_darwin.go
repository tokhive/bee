package bee

import "golang.org/x/sys/unix"

// machinePlatform names this Mac as os_info does: "Mac OS", the product
// version (the one SystemVersion.plist holds, which the kernel reports as
// kern.osproductversion) and the uname machine.
func machinePlatform() (osType, osVersion, arch string) {
	version, _ := unix.Sysctl("kern.osproductversion")
	return "Mac OS", osInfoVersion(version), unameMachine()
}

func unameMachine() string {
	var name unix.Utsname
	if unix.Uname(&name) != nil {
		return ""
	}
	return unix.ByteSliceToString(name.Machine[:])
}
