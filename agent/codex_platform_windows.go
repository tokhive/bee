package bee

import (
	"fmt"
	"runtime"

	"golang.org/x/sys/windows"
)

// machinePlatform names this Windows machine as os_info does: "Windows",
// RtlGetVersion's major.minor.build, and the processor architecture in its
// words.
func machinePlatform() (osType, osVersion, arch string) {
	version := "Unknown"
	if v := windows.RtlGetVersion(); v != nil {
		version = fmt.Sprintf("%d.%d.%d", v.MajorVersion, v.MinorVersion, v.BuildNumber)
	}
	switch runtime.GOARCH {
	case "amd64":
		arch = "x86_64"
	case "arm64":
		arch = "aarch64"
	case "386":
		arch = "i386"
	}
	return "Windows", version, arch
}
