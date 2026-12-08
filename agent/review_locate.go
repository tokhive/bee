package bee

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
)

// A Bee the desktop app starts, or a service manager runs, does not get the
// PATH of the person's shell: on macOS an app started from Finder or at login
// has /usr/bin:/bin:/usr/sbin:/sbin, where neither Claude Code nor the
// Antigravity CLI installs itself. So when PATH does not have a review CLI,
// Bee looks in the places their installers and the usual package managers
// put it.

// reviewCLI finds a review CLI: the program the override variable names (a
// path, or a name looked up on PATH), else name on PATH, else name in one of
// reviewCLIDirs. Empty when it is not there. An override that names nothing
// that runs finds nothing: Bee does not run another program than the one it
// was told to.
func reviewCLI(name, override string) string {
	if bin := os.Getenv(override); bin != "" {
		path, err := exec.LookPath(bin)
		if err != nil {
			return ""
		}
		return absolute(path)
	}
	if path, err := exec.LookPath(name); err == nil {
		return absolute(path)
	}
	for _, dir := range reviewCLIDirs() {
		for _, file := range executableNames(name) {
			if path := filepath.Join(dir, file); isExecutable(path) {
				return path
			}
		}
	}
	return ""
}

// reviewCLIDirs are the directories Bee looks in after PATH, most likely
// first. Tests replace it.
var reviewCLIDirs = commonCLIDirs

func commonCLIDirs() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	var dirs []string
	add := func(parts ...string) {
		if parts[0] == "" {
			return
		}
		dirs = append(dirs, filepath.Join(parts...))
	}
	// Claude Code's native installer and the Antigravity CLI's installer
	// both write to ~/.local/bin; older Claude Code kept itself in
	// ~/.claude/local.
	add(home, ".local", "bin")
	add(home, ".claude", "local")
	if runtime.GOOS == "windows" {
		local := os.Getenv("LOCALAPPDATA")
		add(local, "agy", "bin")
		add(os.Getenv("APPDATA"), "npm")
		add(local, "pnpm")
		add(home, ".bun", "bin")
		add(home, ".volta", "bin")
		return dirs
	}
	// Package managers: Homebrew, the system's npm prefix, a per-user npm
	// prefix, pnpm, Bun, Volta, and the newest Node that nvm or fnm installed.
	dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin")
	if prefix := os.Getenv("NPM_CONFIG_PREFIX"); prefix != "" {
		add(prefix, "bin")
	}
	add(home, ".npm-global", "bin")
	add(home, ".npm-packages", "bin")
	if runtime.GOOS == "darwin" {
		add(home, "Library", "pnpm")
	} else {
		add(home, ".local", "share", "pnpm")
	}
	add(home, ".bun", "bin")
	add(home, ".volta", "bin")
	if home != "" {
		dirs = append(dirs, newestFirst(filepath.Join(home, ".nvm", "versions", "node", "*", "bin"))...)
		dirs = append(dirs, newestFirst(filepath.Join(home, ".local", "share", "fnm", "node-versions", "*", "installation", "bin"))...)
	}
	return dirs
}

// newestFirst lists the directories a pattern matches, the last in name order
// first: for Node versions, roughly the newest.
func newestFirst(pattern string) []string {
	matches, _ := filepath.Glob(pattern)
	sort.Sort(sort.Reverse(sort.StringSlice(matches)))
	return matches
}

func executableNames(name string) []string {
	if runtime.GOOS == "windows" {
		return []string{name + ".exe", name + ".cmd"}
	}
	return []string{name}
}

func isExecutable(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return runtime.GOOS == "windows" || info.Mode().Perm()&0o111 != 0
}

func absolute(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}
