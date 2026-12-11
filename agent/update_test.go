//go:build !windows

package bee

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// releaseFixture serves Bee releases the way GitHub does: releases/latest
// redirects to the newest tag, and each release's files sit under
// releases/download/<tag>/.
type releaseFixture struct {
	latest  string
	files   map[string][]byte // "<tag>/<name>"
	checks  atomic.Int32
	updater *updater
	target  string
}

func fakeBee(tag string) string {
	return fmt.Sprintf("#!/bin/sh\necho 'bee %s %s/%s'\n", tag, runtime.GOOS, runtime.GOARCH)
}

func beeArchive(t *testing.T, program string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	zipped := gzip.NewWriter(&buffer)
	archive := tar.NewWriter(zipped)
	for _, file := range []struct{ name, body string }{{"README.md", "not the program"}, {"bee", program}} {
		if file.body == "" {
			continue
		}
		if err := archive.WriteHeader(&tar.Header{Name: file.name, Mode: 0o755, Size: int64(len(file.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := archive.Write([]byte(file.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zipped.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func archiveName() string { return fmt.Sprintf("bee_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH) }

// publish adds release tag with the given program and a matching checksums.txt.
func (f *releaseFixture) publish(t *testing.T, tag, program string) {
	t.Helper()
	archive := beeArchive(t, program)
	sum := sha256.Sum256(archive)
	f.files[tag+"/"+archiveName()] = archive
	f.files[tag+"/checksums.txt"] = []byte(hex.EncodeToString(sum[:]) + "  " + archiveName() + "\n" + strings.Repeat("0", 64) + "  bee_plan9_amd64.tar.gz\n")
}

func newReleaseFixture(t *testing.T, latest string) *releaseFixture {
	t.Helper()
	f := &releaseFixture{latest: latest, files: map[string][]byte{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tokhive/bee/releases/latest" {
			f.checks.Add(1)
			http.Redirect(w, r, "/tokhive/bee/releases/tag/"+f.latest, http.StatusFound)
			return
		}
		body, ok := f.files[strings.TrimPrefix(r.URL.Path, "/tokhive/bee/releases/download/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(body)
	}))
	t.Cleanup(server.Close)
	// Resolved, as target resolves it: macOS temporary directories are behind a link.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.target = filepath.Join(dir, "bee")
	if err := os.WriteFile(f.target, []byte("old program"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.updater = defaultUpdater()
	f.updater.base = server.URL + "/tokhive/bee/releases"
	f.updater.executable = func() (string, error) { return f.target, nil }
	return f
}

func (f *releaseFixture) installed(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(f.target)
	if err != nil {
		t.Fatal(err)
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(f.target), ".bee.update-*"))
	if len(leftovers) != 0 {
		t.Fatalf("staged files left behind: %v", leftovers)
	}
	return string(data)
}

func useVersion(t *testing.T, version string) {
	t.Helper()
	previous := Version
	Version = version
	t.Cleanup(func() { Version = previous })
}

func useUpdater(t *testing.T, u *updater) {
	t.Helper()
	previous := defaultUpdater
	defaultUpdater = func() *updater { return u }
	t.Cleanup(func() { defaultUpdater = previous })
}

func TestUpdateLatestReadsTheRedirect(t *testing.T) {
	f := newReleaseFixture(t, "v1.2.3")
	if tag, err := f.updater.latest(context.Background()); err != nil || tag != "v1.2.3" {
		t.Fatal(tag, err)
	}
	f.latest = "nightly"
	if _, err := f.updater.latest(context.Background()); err == nil || !strings.Contains(err.Error(), "names no Bee release") {
		t.Fatal(err)
	}
	f.updater.base += "/missing"
	if _, err := f.updater.latest(context.Background()); err == nil || !strings.Contains(err.Error(), "status 404") {
		t.Fatal(err)
	}
}

func TestUpdateInstallReplacesTheProgramOnlyAfterItRuns(t *testing.T) {
	f := newReleaseFixture(t, "v1.1.0")
	f.publish(t, "v1.1.0", fakeBee("v1.1.0"))
	target, err := f.updater.target("v1.1.0")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.updater.install(context.Background(), "v1.1.0", target); err != nil {
		t.Fatal(err)
	}
	if got := f.installed(t); got != fakeBee("v1.1.0") {
		t.Fatalf("installed %q", got)
	}
	if info, err := os.Stat(f.target); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatal(info.Mode(), err)
	}
}

func TestUpdateInstallRefusesABadRelease(t *testing.T) {
	cases := map[string]struct {
		prepare func(*testing.T, *releaseFixture)
		want    string
	}{
		"checksum mismatch": {func(t *testing.T, f *releaseFixture) {
			f.publish(t, "v1.1.0", fakeBee("v1.1.0"))
			f.files["v1.1.0/"+archiveName()] = beeArchive(t, fakeBee("v6.6.6"))
		}, "does not match its checksum"},
		"no build for this machine": {func(t *testing.T, f *releaseFixture) {
			f.publish(t, "v1.1.0", fakeBee("v1.1.0"))
			f.files["v1.1.0/checksums.txt"] = []byte(strings.Repeat("0", 64) + "  bee_plan9_amd64.tar.gz\n")
		}, "does not list " + archiveName()},
		"reports another release": {func(t *testing.T, f *releaseFixture) {
			f.publish(t, "v1.1.0", fakeBee("v1.0.9"))
		}, `reports "bee v1.0.9`},
		"does not run": {func(t *testing.T, f *releaseFixture) {
			f.publish(t, "v1.1.0", "#!/bin/sh\nexit 7\n")
		}, "does not run here"},
		"archive without bee": {func(t *testing.T, f *releaseFixture) {
			f.publish(t, "v1.1.0", "")
		}, "holds no bee program"},
		"release missing": {func(*testing.T, *releaseFixture) {}, "status 404"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newReleaseFixture(t, "v1.1.0")
			c.prepare(t, f)
			err := f.updater.install(context.Background(), "v1.1.0", f.target)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v; want %q", err, c.want)
			}
			if got := f.installed(t); got != "old program" {
				t.Fatalf("program changed to %q", got)
			}
		})
	}
}

func TestUpdateTargetRefusesFilesThatAreNotBeesToReplace(t *testing.T) {
	f := newReleaseFixture(t, "v1.1.0")
	bundle := filepath.Join(t.TempDir(), "Bee.app", "Contents", "MacOS")
	if err := os.MkdirAll(bundle, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundle, "bee"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	f.updater.goos = "darwin"
	f.updater.executable = func() (string, error) { return filepath.Join(bundle, "bee"), nil }
	if _, err := f.updater.target("v1.1.0"); err == nil || !strings.Contains(err.Error(), "desktop app") {
		t.Fatal(err)
	}
	f.updater.goos = "windows"
	// The archive of the release asked for, not the latest one: --version may roll back.
	if _, err := f.updater.target("v1.0.3"); err == nil || !strings.Contains(err.Error(), "/download/v1.0.3/bee_windows_"+f.updater.goarch+".zip") {
		t.Fatal(err)
	}
	f.updater.goos = "freebsd"
	if _, err := f.updater.target("v1.1.0"); err == nil || !strings.Contains(err.Error(), "no command-line release for freebsd") {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		return
	}
	f.updater = newReleaseFixture(t, "v1.1.0").updater
	locked := t.TempDir()
	if err := os.WriteFile(filepath.Join(locked, "bee"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	f.updater.executable = func() (string, error) { return filepath.Join(locked, "bee"), nil }
	if _, err := f.updater.target("v1.1.0"); err == nil || !strings.Contains(err.Error(), "update, or install again with install.sh") {
		t.Fatal(err)
	}
}

func TestUpdateCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	f := newReleaseFixture(t, "v1.1.0")
	f.publish(t, "v1.1.0", fakeBee("v1.1.0"))
	f.publish(t, "v1.0.0", fakeBee("v1.0.0"))
	useUpdater(t, f.updater)
	useVersion(t, "v1.0.0")
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := updateCommand(context.Background(), args, strings.NewReader(""), &out)
		return out.String(), err
	}

	out, err := run("--check")
	if !errors.Is(err, ErrUpdateAvailable) || !strings.Contains(out, "Newest release: v1.1.0") {
		t.Fatalf("%v\n%s", err, out)
	}
	if check, ok := readUpdateCheck(updateCheckPath()); !ok || check.Latest != "v1.1.0" {
		t.Fatalf("remembered %+v %v", check, ok)
	}
	if out, err = run(); err == nil || !strings.Contains(err.Error(), "pass --yes") || f.installed(t) != "old program" {
		t.Fatalf("installed without a terminal or --yes: %v\n%s", err, out)
	}
	if out, err = run("--yes"); err != nil || f.installed(t) != fakeBee("v1.1.0") || !strings.Contains(out, "keeps the previous release") && !strings.Contains(out, "systemctl restart") {
		t.Fatalf("%v\n%s", err, out)
	}

	useVersion(t, "v1.1.0")
	if out, err = run("--check"); err != nil || !strings.Contains(out, "Bee is up to date.") {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err = run("--version", "v1.1.0"); err != nil || !strings.Contains(out, "v1.1.0 is already installed") {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err = run("--version", "v1.0.0", "--yes"); err != nil || f.installed(t) != fakeBee("v1.0.0") {
		t.Fatalf("going back failed: %v\n%s", err, out)
	}
	if _, err = run("--version", "latest"); err == nil || !strings.Contains(err.Error(), "not a Bee release") {
		t.Fatal(err)
	}
	if _, err = run("--check", "--version", "v1.0.0"); err == nil {
		t.Fatal("--check with --version accepted")
	}

	useVersion(t, "dev")
	if _, err = run(); err == nil || !strings.Contains(err.Error(), "source build") {
		t.Fatal(err)
	}
}

func TestUpdateMenuInstallsAndReopens(t *testing.T) {
	useVersion(t, "v1.0.0")
	f := newReleaseFixture(t, "v1.1.0")
	f.publish(t, "v1.1.0", fakeBee("v1.1.0"))
	m, out := menuFixture(t, "1\n\n")
	m.updates = f.updater
	m.updateCheckFile = filepath.Join(t.TempDir(), "bee-update.json")
	var reopened []string
	m.reopen = func(file, lang string) error { reopened = append(reopened, file, lang); return nil }
	if err := m.checkUpdate(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if f.installed(t) != fakeBee("v1.1.0") || strings.Join(reopened, " ") != f.target+" zh" {
		t.Fatalf("reopened %v\n%s", reopened, out)
	}
	for _, want := range []string{"最新版本", "v1.1.0", "已安装 v1.1.0", "需重启后才会使用新版本"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q\n%s", want, out)
		}
	}

	// Cancelling leaves the program alone; being up to date offers nothing.
	f = newReleaseFixture(t, "v1.1.0")
	f.publish(t, "v1.1.0", fakeBee("v1.1.0"))
	m, out = menuFixture(t, "0\n")
	m.updates = f.updater
	m.reopen = func(string, string) error { t.Fatal("reopened after cancel"); return nil }
	if err := m.checkUpdate(); err != nil || f.installed(t) != "old program" {
		t.Fatalf("%v\n%s", err, out)
	}
	useVersion(t, "v1.1.0")
	m, out = menuFixture(t, "")
	m.updates = f.updater
	if err := m.checkUpdate(); err != nil || !strings.Contains(out.String(), "已是最新版本") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestUpdateNoticeComesFromTheRememberedCheck(t *testing.T) {
	useVersion(t, "v1.0.0")
	f := newReleaseFixture(t, "v1.1.0")
	file := filepath.Join(t.TempDir(), "tokhive", "bee-update.json")
	now := time.Now()

	refreshUpdateCheck(context.Background(), f.updater, file, now)
	refreshUpdateCheck(context.Background(), f.updater, file, now.Add(time.Hour))
	if f.checks.Load() != 1 {
		t.Fatalf("asked %d times within a day", f.checks.Load())
	}
	refreshUpdateCheck(context.Background(), f.updater, file, now.Add(updateCheckTTL+time.Minute))
	if f.checks.Load() != 2 {
		t.Fatalf("asked %d times after a day", f.checks.Load())
	}

	m, out := menuFixture(t, "")
	m.updateCheckFile = file
	m.updateNotice()
	if !strings.Contains(out.String(), "v1.1.0 可用") {
		t.Fatal(out.String())
	}
	useVersion(t, "v1.1.0")
	out.Reset()
	m.updateNotice()
	if out.Len() != 0 {
		t.Fatal(out.String())
	}
	useVersion(t, "dev")
	refreshUpdateCheck(context.Background(), f.updater, filepath.Join(t.TempDir(), "x.json"), now)
	if f.checks.Load() != 2 {
		t.Fatal("a source build asked for releases")
	}
}

func TestUpdateAskYesNoDefaultsToNo(t *testing.T) {
	for input, want := range map[string]bool{"\n": false, "n\n": false, "": false, "maybe\ny\n": true, "YES\n": true, "y": true} {
		var out bytes.Buffer
		got, err := askYesNo(context.Background(), bufio.NewReader(strings.NewReader(input)), &out, "? ")
		if err != nil || got != want {
			t.Fatalf("%q: %v %v", input, got, err)
		}
	}
}

func TestUpdateReopenKeepsTheMenuLanguage(t *testing.T) {
	got := withLanguage([]string{"HOME=/h", "BEE_LANG=en", "TERM=xterm"}, "zh")
	if strings.Join(got, " ") != "HOME=/h TERM=xterm BEE_LANG=zh" {
		t.Fatal(got)
	}
}

func TestUpdateQuestionEndsOnCtrlC(t *testing.T) {
	// Ctrl+C cancels the context; the read under it never returns.
	reader, writer := io.Pipe()
	t.Cleanup(func() { writer.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := askYesNo(ctx, bufio.NewReader(reader), io.Discard, "? ")
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the question kept waiting after Ctrl+C")
	}
}

func TestUpdateFromDevNullNeedsYes(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	if isTerminal(devNull) {
		t.Fatal("/dev/null taken for a terminal")
	}
	t.Setenv("BEE_DEBUG", "1") // logging settings must not decide this
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	f := newReleaseFixture(t, "v1.1.0")
	f.publish(t, "v1.1.0", fakeBee("v1.1.0"))
	useUpdater(t, f.updater)
	useVersion(t, "v1.0.0")
	var out bytes.Buffer
	err = updateCommand(context.Background(), nil, devNull, &out)
	if err == nil || !strings.Contains(err.Error(), "pass --yes") || f.installed(t) != "old program" {
		t.Fatalf("%v\n%s", err, out.String())
	}
}

func TestUpdateCheckStaysOutOfTheUsersCacheUnderSudo(t *testing.T) {
	t.Setenv("SUDO_USER", "someone")
	if got := updateCheckPath(); (os.Geteuid() == 0) != (got == "") {
		t.Fatalf("euid %d: path %q", os.Geteuid(), got)
	}
}
