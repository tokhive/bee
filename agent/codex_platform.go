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
	return codexUserAgentSuffixFor(osType, osVersion, arch, os.LookupEnv)
})

// codexUserAgentSuffixFor builds the suffix from the platform and the
// environment the way Codex does. A character a header cannot carry becomes
// an underscore, as Codex's sanitize_user_agent does.
func codexUserAgentSuffixFor(osType, osVersion, arch string, lookup func(string) (string, bool)) string {
	if osType == "" {
		osType = "Unknown"
	}
	if osVersion == "" {
		osVersion = "Unknown"
	}
	if arch == "" {
		arch = "unknown"
	}
	suffix := " (" + osType + " " + osVersion + "; " + arch + ") " + codexTerminalToken(lookup)
	return strings.Map(func(r rune) rune {
		if r < ' ' || r > '~' {
			return '_'
		}
		return r
	}, suffix)
}

// codexTerminalToken is the terminal part Codex writes, ported from codex-rs
// terminal-detection (unchanged from 0.174.0 to main as of 2026-12-07):
// TERM_PROGRAM with TERM_PROGRAM_VERSION unless it names tmux, then the
// terminal-specific variables in Codex's order, then TERM, then "unknown",
// which is what a Bee started as a service has. Codex skips a tmux
// TERM_PROGRAM and goes on probing; it does not ask tmux for the client's
// terminal. lookup reports whether a variable is set, as os.LookupEnv does:
// several probes count a variable that is set but empty.
func codexTerminalToken(lookup func(string) (string, bool)) string {
	has := func(name string) bool {
		_, ok := lookup(name)
		return ok
	}
	// A value that is only whitespace counts as unset; any other is kept as
	// it is, spaces included, and sanitized at the end.
	nonEmpty := func(name string) string {
		value, _ := lookup(name)
		if strings.TrimSpace(value) == "" {
			return ""
		}
		return value
	}
	named := func(name, version string) string {
		if version == "" {
			return name
		}
		return name + "/" + version
	}
	term, _ := lookup("TERM")

	var token string
	switch program := nonEmpty("TERM_PROGRAM"); {
	case program != "" && !strings.EqualFold(program, "tmux"):
		token = named(program, nonEmpty("TERM_PROGRAM_VERSION"))
	case nonEmpty("GHOSTTY_RESOURCES_DIR") != "":
		token = "Ghostty"
	case has("WEZTERM_VERSION"):
		token = named("WezTerm", nonEmpty("WEZTERM_VERSION"))
	case has("ITERM_SESSION_ID") || has("ITERM_PROFILE") || has("ITERM_PROFILE_NAME"):
		token = "iTerm.app"
	case has("KITTY_WINDOW_ID") || strings.Contains(term, "kitty"):
		token = "kitty"
	case has("ALACRITTY_SOCKET") || term == "alacritty":
		token = "Alacritty"
	case has("KONSOLE_VERSION"):
		token = named("Konsole", nonEmpty("KONSOLE_VERSION"))
	case has("GNOME_TERMINAL_SCREEN"):
		token = "gnome-terminal"
	case has("VTE_VERSION"):
		token = named("VTE", nonEmpty("VTE_VERSION"))
	case has("WT_SESSION"):
		token = "WindowsTerminal"
	case nonEmpty("TERM") != "":
		token = term
	default:
		token = "unknown"
	}
	// Codex's sanitize_header_value: anything but letters, digits and -_./
	// becomes an underscore, one per character.
	return strings.Map(func(r rune) rune {
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./", r)) {
			return r
		}
		return '_'
	}, token)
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
