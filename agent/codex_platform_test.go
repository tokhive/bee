package bee

import (
	"regexp"
	"runtime"
	"testing"
)

func TestCodexUserAgentSuffixNamesThePlatformAsCodexDoes(t *testing.T) {
	env := func(values map[string]string) func(string) string {
		return func(key string) string { return values[key] }
	}
	for _, c := range []struct {
		osType, osVersion, arch string
		env                     map[string]string
		want                    string
	}{
		// What the captured Codex 0.174 on a Mac sends from a script.
		{"Mac OS", "27.2.1", "arm64", nil, " (Mac OS 27.2.1; arm64) unknown"},
		{"Mac OS", "27.2.1", "arm64", map[string]string{"TERM_PROGRAM": "iTerm.app", "TERM_PROGRAM_VERSION": "3.7.7", "TERM": "xterm-256color"}, " (Mac OS 27.2.1; arm64) iTerm.app/3.7.7"},
		{"Ubuntu", "22.4.0", "x86_64", map[string]string{"TERM": "xterm-256color"}, " (Ubuntu 22.4.0; x86_64) xterm-256color"},
		// tmux names itself; the terminal underneath is what counts.
		{"Ubuntu", "24.4.0", "aarch64", map[string]string{"TERM_PROGRAM": "tmux", "TERM": "screen-256color"}, " (Ubuntu 24.4.0; aarch64) screen-256color"},
		{"Windows", "10.0.26100", "x86_64", map[string]string{"TERM_PROGRAM": "vscode", "TERM_PROGRAM_VERSION": "1.99\x01"}, " (Windows 10.0.26100; x86_64) vscode/1.99_"},
		{"", "", "", nil, " (Unknown Unknown; unknown) unknown"},
	} {
		if got := codexUserAgentSuffixFor(c.osType, c.osVersion, c.arch, env(c.env)); got != c.want {
			t.Errorf("suffix = %q, want %q", got, c.want)
		}
	}

	// This machine's own suffix has the shape Hive accepts as a platform.
	shape := regexp.MustCompile(`^ \([^;()]+ [^;()]+; [^;()]+\) \S+$`)
	if got := codexUserAgentSuffix(); !shape.MatchString(got) || (runtime.GOOS == "darwin" && got[:9] != " (Mac OS ") {
		t.Errorf("this machine's suffix %q", got)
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
