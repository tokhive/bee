package bee

import (
	"os"
	"strconv"
	"strings"
	"sync"
)

// Codex writes its User-Agent as
//
//	<originator>/<release> (<os type> <os version>; <architecture>) <terminal>
//
// with the platform part from the os_info crate and the terminal from its own
// detection (codex-rs login/src/auth/default_client.rs get_codex_user_agent,
// terminal-detection). Bee runs on the machine of the account's owner, so the
// requests Bee itself sends for a ChatGPT account (capability queries, OAuth
// sign-in and refresh) name this machine the way a Codex running here would,
// rather than one fixed tail every Bee shared. The requests Hive relays carry
// the platform Hive records for the account.

// codexUserAgentSuffix is the platform and terminal part of the User-Agent,
// with its leading space: " (Mac OS 27.2.1; arm64) unknown". It is read once
// per process; tests replace it.
var codexUserAgentSuffix = sync.OnceValue(func() string {
	osType, osVersion, arch := machinePlatform()
	return codexUserAgentSuffixFor(osType, osVersion, arch, os.Getenv)
})

// codexUserAgentSuffixFor builds the suffix from the platform and the
// environment the way Codex does. A character a header cannot carry becomes
// an underscore, as Codex's sanitize_user_agent does.
func codexUserAgentSuffixFor(osType, osVersion, arch string, getenv func(string) string) string {
	if osType == "" {
		osType = "Unknown"
	}
	if osVersion == "" {
		osVersion = "Unknown"
	}
	if arch == "" {
		arch = "unknown"
	}
	suffix := " (" + osType + " " + osVersion + "; " + arch + ") " + codexTerminalToken(getenv)
	return strings.Map(func(r rune) rune {
		if r < ' ' || r > '~' {
			return '_'
		}
		return r
	}, suffix)
}

// codexTerminalToken is the terminal part Codex writes: TERM_PROGRAM, with
// TERM_PROGRAM_VERSION after a slash when set (tmux is skipped, as Codex
// skips it, so the terminal underneath is named), else TERM, else
// "unknown", which is what a Bee started as a service has.
func codexTerminalToken(getenv func(string) string) string {
	if program := strings.TrimSpace(getenv("TERM_PROGRAM")); program != "" && !strings.EqualFold(program, "tmux") {
		if version := strings.TrimSpace(getenv("TERM_PROGRAM_VERSION")); version != "" {
			return program + "/" + version
		}
		return program
	}
	if term := strings.TrimSpace(getenv("TERM")); term != "" {
		return term
	}
	return "unknown"
}

// osInfoVersion formats a version string the way os_info's
// Version::from_string displays it: up to three dot-separated numbers, the
// missing ones zero ("22.04" reads "22.4.0", "15.1" reads "15.1.0"); any
// other string as it is, and nothing as "Unknown".
func osInfoVersion(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "Unknown"
	}
	parts := strings.Split(strings.TrimSuffix(trimmed, "."), ".")
	if len(parts) > 3 {
		return raw
	}
	numbers := []uint64{0, 0, 0}
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return raw
		}
		numbers[i] = n
	}
	return strconv.FormatUint(numbers[0], 10) + "." + strconv.FormatUint(numbers[1], 10) + "." + strconv.FormatUint(numbers[2], 10)
}

// osReleaseTypes maps /etc/os-release IDs to the names os_info gives them.
// An ID it does not know leaves the machine named plain "Linux".
var osReleaseTypes = map[string]string{
	"almalinux": "AlmaLinux", "alpaquita": "Alpaquita Linux", "alpine": "Alpine Linux", "altlinux": "ALT Linux",
	"amzn": "Amazon Linux AMI", "aosc": "AOSC OS", "arch": "Arch Linux", "archarm": "Arch Linux", "artix": "Artix Linux",
	"azurelinux": "Azure Linux", "bazzite": "Bazzite", "bluefin": "Bluefin", "cachyos": "CachyOS Linux", "centos": "CentOS",
	"debian": "Debian", "elementary": "Elementary OS", "fedora": "Fedora", "instantos": "instantOS", "kali": "Kali Linux",
	"neon": "KDE neon", "manjaro-arm": "Manjaro", "linuxmint": "Linux Mint", "mariner": "Mariner", "nixos": "NixOS",
	"nobara": "Nobara Linux", "Uos": "UOS", "opencloudos": "OpenCloudOS", "openEuler": "EulerOS", "ol": "Oracle Linux",
	"opensuse": "openSUSE", "opensuse-leap": "openSUSE", "opensuse-microos": "openSUSE", "opensuse-tumbleweed": "openSUSE",
	"parrot": "Parrot OS", "pika": "PikaOS", "rhel": "Red Hat Enterprise Linux", "rocky": "Rocky Linux",
	"sled": "SUSE Linux Enterprise Server", "sles": "SUSE Linux Enterprise Server", "sles_sap": "SUSE Linux Enterprise Server",
	"ubuntu": "Ubuntu", "ultramarine": "Ultramarine Linux", "void": "Void Linux", "zorin": "Zorin OS",
}

// linuxRelease reads the distribution and its version from /etc/os-release
// the way os_info does.
func linuxRelease(osRelease string, raspberryPi bool) (osType, osVersion string) {
	values := map[string]string{}
	for _, line := range strings.Split(osRelease, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok {
			if _, seen := values[key]; !seen {
				values[key] = strings.Trim(strings.TrimSpace(value), `"`)
			}
		}
	}
	osType, known := osReleaseTypes[values["ID"]]
	if !known {
		return "Linux", "Unknown"
	}
	if values["ID"] == "debian" {
		switch {
		case raspberryPi:
			osType = "Raspberry Pi OS"
		case values["NAME"] == "Parrot Security":
			osType = "Parrot OS"
		}
	}
	return osType, osInfoVersion(values["VERSION_ID"])
}
