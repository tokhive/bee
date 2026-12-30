package bee

import (
	"os"

	"golang.org/x/sys/unix"
)

// machinePlatform names this Linux machine as os_info does from
// /etc/os-release: the distribution by its ID, VERSION_ID as os_info formats
// it ("22.04" reads "22.4.0"), and the uname machine.
func machinePlatform() (osType, osVersion, arch string) {
	osType, osVersion = linuxRelease(readOSRelease("/etc/os-release"), fileExists("/etc/rpi-issue"))
	return osType, osVersion, unameMachine()
}

func readOSRelease(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}

func unameMachine() string {
	var name unix.Utsname
	if unix.Uname(&name) != nil {
		return ""
	}
	return unix.ByteSliceToString(name.Machine[:])
}
