package bee

import (
	"regexp"
	"runtime"
	"testing"
)

func lookupIn(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}

func TestCodexUserAgentSuffixNamesThePlatformAsCodexDoes(t *testing.T) {
	for _, c := range []struct {
		osType, osVersion, arch string
		env                     map[string]string
		want                    string
	}{
		// What the captured Codex 0.174 on a Mac sends from a script.
		{"Mac OS", "27.2.1", "arm64", nil, " (Mac OS 27.2.1; arm64) unknown"},
		{"Mac OS", "27.2.1", "arm64", map[string]string{"TERM_PROGRAM": "iTerm.app", "TERM_PROGRAM_VERSION": "3.7.7", "TERM": "xterm-256color"}, " (Mac OS 27.2.1; arm64) iTerm.app/3.7.7"},
		{"Ubuntu", "22.4.0", "x86_64", map[string]string{"TERM": "xterm-256color"}, " (Ubuntu 22.4.0; x86_64) xterm-256color"},
		{"Windows", "10.0.26100", "x86_64", map[string]string{"WT_SESSION": "f0e1"}, " (Windows 10.0.26100; x86_64) WindowsTerminal"},
		{"", "", "", nil, " (Unknown Unknown; unknown) unknown"},
	} {
		if got := codexUserAgentSuffixFor(c.osType, c.osVersion, c.arch, lookupIn(c.env)); got != c.want {
			t.Errorf("suffix = %q, want %q", got, c.want)
		}
	}

	// This machine's own suffix has the shape Hive accepts as a platform.
	shape := regexp.MustCompile(`^ \([^;()]+ [^;()]+; [^;()]+\) \S+$`)
	if got := codexUserAgentSuffix(); !shape.MatchString(got) || (runtime.GOOS == "darwin" && got[:9] != " (Mac OS ") {
		t.Errorf("this machine's suffix %q", got)
	}
}

// The cases follow codex-rs terminal-detection's probe order and sanitizer.
func TestCodexTerminalTokenFollowsCodexDetection(t *testing.T) {
	for _, c := range []struct {
		env  map[string]string
		want string
	}{
		{nil, "unknown"},
		{map[string]string{"TERM": "  "}, "unknown"},
		{map[string]string{"TERM_PROGRAM": "Apple_Terminal", "TERM_PROGRAM_VERSION": "455", "WT_SESSION": "x"}, "Apple_Terminal/455"},
		{map[string]string{"TERM_PROGRAM": "vscode", "TERM_PROGRAM_VERSION": " "}, "vscode"},
		// Codex keeps TERM_PROGRAM as it is and sanitizes it: spaces and
		// parentheses become underscores, one per character.
		{map[string]string{"TERM_PROGRAM": "My Term (beta)", "TERM_PROGRAM_VERSION": "1.0+é"}, "My_Term__beta_/1.0__"},
		// A tmux TERM_PROGRAM is skipped and probing goes on.
		{map[string]string{"TERM_PROGRAM": "tmux", "TERM_PROGRAM_VERSION": "3.5a", "TERM": "tmux-256color"}, "tmux-256color"},
		{map[string]string{"TERM_PROGRAM": "TMUX", "ITERM_SESSION_ID": "w0t0p0", "TERM": "tmux-256color"}, "iTerm.app"},
		{map[string]string{"GHOSTTY_RESOURCES_DIR": "/Applications/Ghostty.app", "TERM": "xterm-ghostty"}, "Ghostty"},
		{map[string]string{"GHOSTTY_RESOURCES_DIR": " ", "TERM": "xterm-256color"}, "xterm-256color"},
		{map[string]string{"WEZTERM_VERSION": "20240203", "TERM": "xterm-256color"}, "WezTerm/20240203"},
		{map[string]string{"WEZTERM_VERSION": ""}, "WezTerm"},
		{map[string]string{"ITERM_PROFILE": "Default"}, "iTerm.app"},
		// TERM_SESSION_ID is not iTerm's.
		{map[string]string{"TERM_SESSION_ID": "w0t0p0:1", "TERM": "xterm-256color"}, "xterm-256color"},
		{map[string]string{"KITTY_WINDOW_ID": "1", "TERM": "xterm-256color"}, "kitty"},
		{map[string]string{"TERM": "xterm-kitty"}, "kitty"},
		{map[string]string{"ALACRITTY_SOCKET": "/tmp/a.sock"}, "Alacritty"},
		{map[string]string{"TERM": "alacritty"}, "Alacritty"},
		{map[string]string{"KONSOLE_VERSION": "240802", "TERM": "xterm-256color"}, "Konsole/240802"},
		{map[string]string{"GNOME_TERMINAL_SCREEN": "/org/gnome/Terminal/screen/1", "VTE_VERSION": "7600", "TERM": "xterm-256color"}, "gnome-terminal"},
		{map[string]string{"VTE_VERSION": "7600", "TERM": "xterm-256color"}, "VTE/7600"},
		{map[string]string{"WT_SESSION": ""}, "WindowsTerminal"},
	} {
		if got := codexTerminalToken(lookupIn(c.env)); got != c.want {
			t.Errorf("terminal token for %v = %q, want %q", c.env, got, c.want)
		}
	}
}

func TestOSInfoVersion(t *testing.T) {
	for raw, want := range map[string]string{
		"22.04": "22.4.0", "12": "12.0.0", "15.1": "15.1.0", "27.2.1": "27.2.1", "1.": "1.0.0",
		"3.0.20240727": "3.0.20240727", "1.2.3.4": "1.2.3.4", "21.05pre275822": "21.05pre275822", "": "Unknown",
	} {
		if got := osInfoVersion(raw); got != want {
			t.Errorf("osInfoVersion(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestLinuxReleaseNamesTheDistributionAsOSInfoDoes(t *testing.T) {
	for _, c := range []struct {
		osRelease   string
		raspberryPi bool
		osType      string
		osVersion   string
	}{
		{"NAME=\"Ubuntu\"\nVERSION_ID=\"22.04\"\nID=ubuntu\nID_LIKE=debian\n", false, "Ubuntu", "22.4.0"},
		{"ID=debian\nVERSION_ID=\"12\"\n", false, "Debian", "12.0.0"},
		{"ID=debian\nVERSION_ID=\"12\"\n", true, "Raspberry Pi OS", "12.0.0"},
		{"NAME=\"Parrot Security\"\nID=debian\nVERSION_ID=\"6.2\"\n", false, "Parrot OS", "6.2.0"},
		{"ID=\"rhel\"\nVERSION_ID=\"9.3\"\n", false, "Red Hat Enterprise Linux", "9.3.0"},
		{"ID=amzn\nVERSION_ID=\"2023\"\n", false, "Amazon Linux AMI", "2023.0.0"},
		{"ID=arch\n", false, "Arch Linux", "Unknown"},
		{"ID=gentoo\nVERSION_ID=2.15\n", false, "Linux", "Unknown"},
		{"", false, "Linux", "Unknown"},
	} {
		osType, osVersion := linuxRelease(c.osRelease, c.raspberryPi)
		if osType != c.osType || osVersion != c.osVersion {
			t.Errorf("linuxRelease(%q) = %q %q, want %q %q", c.osRelease, osType, osVersion, c.osType, c.osVersion)
		}
	}
}
