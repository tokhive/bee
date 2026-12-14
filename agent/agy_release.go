package bee

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/tokhive/bee/beewire"
)

// agyRelease is an Antigravity CLI (agy) release and its build, the two
// things its User-Agent names: "antigravity/cli/<release> (… cl=<build> …)".
// Zero means none was found.
type agyRelease struct{ version, build string }

// installedAgy reads the agy installed on this machine; tests replace it.
var installedAgy = localAgyRelease

// A Google account's requests are sent as the agy on the Provider's machine,
// as a Codex or Claude account's are sent as the Codex or Claude Code there:
// Bee's own calls for the account carry its User-Agent, and Bee reports it
// with the account's capabilities so that Hive's requests for the account
// carry the same one. agy updates itself every day or two, and a release
// fixed when Bee or Hive was built falls behind it within days.
//
// The release is what `agy --version` prints. The build is not printed; it is
// the changelist in the binary's build stamp,
//
//	changelist 1039158183 with baseline 1039158183 in a mint client based on //depot/google3
//
// which agy 1.5.27 sent as cl=1039158183 (captured 2026-12-09). Reading it
// means scanning a binary of some 300 MB, so the file is scanned once and
// looked at again at most once a minute, to see whether it changed. Running
// `agy --version` is cheap but can fail for a moment, timing out under load
// or while agy updates itself, so a run that printed no release is tried
// again at the next look rather than kept until agy changes.
var agyReleaseCache struct {
	sync.Mutex
	file    agyFile
	checked time.Time
}

// agyFile is what was read of one agy binary, named by its path, size and
// modification time.
type agyFile struct {
	path    string
	size    int64
	modTime time.Time
	// build is the stamp's build; scanned says the scan read the whole file,
	// so that an empty build means it has none rather than a read failed.
	build   string
	scanned bool
	// version is the release the file printed, empty until it printed one.
	version string
}

// release is the file's release and build, zero unless both were read.
func (f agyFile) release() agyRelease {
	if f.version == "" || f.build == "" {
		return agyRelease{}
	}
	return agyRelease{version: f.version, build: f.build}
}

// agyRecheck is how often Bee looks whether the installed agy changed.
var agyRecheck = time.Minute

// localAgyRelease is the release and build of the agy on this machine: the
// one BEE_AGY_BIN names, else agy on PATH or where its installer puts it
// (reviewCLI, the agy the review executor runs). Zero when there is none, or
// when either part cannot be read; the account is then sent as
// beewire.AntigravityClientVersion.
func localAgyRelease(ctx context.Context) agyRelease {
	cache := &agyReleaseCache
	cache.Lock()
	defer cache.Unlock()
	now := time.Now()
	if !cache.checked.IsZero() && now.Sub(cache.checked) < agyRecheck {
		return cache.file.release()
	}
	cache.checked = now
	path := reviewCLI("agy", "BEE_AGY_BIN")
	if path == "" {
		cache.file = agyFile{}
		return agyRelease{}
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		cache.file = agyFile{}
		return agyRelease{}
	}
	file := &cache.file
	if path != file.path || info.Size() != file.size || !info.ModTime().Equal(file.modTime) {
		*file = agyFile{path: path, size: info.Size(), modTime: info.ModTime()}
	}
	if !file.scanned {
		file.build, file.scanned = agyBuildIn(path)
	}
	// A release without a build is not sent, so agy is not run for one.
	if file.version == "" && file.build != "" {
		file.version = agyReleaseAt(ctx, path)
	}
	return file.release()
}

// agyReleaseAt asks the agy at path for its release ("1.5.27"), empty when it
// does not say one.
func agyReleaseAt(ctx context.Context, path string) string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	command := withoutTerminal(exec.CommandContext(ctx, path, "--version"))
	// A wrapper can exit while a descendant retains its output pipes.
	command.WaitDelay = 100 * time.Millisecond
	out, err := command.Output()
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return ""
	}
	version := strings.TrimPrefix(fields[0], "v")
	if !beewire.ValidClientVersion(version) {
		return ""
	}
	return version
}

// agyStamp opens the build stamp Google's build writes into agy.
var agyStamp = []byte("changelist ")

// agyBuildLimit bounds how much of a file is read for the stamp: agy is about
// 270 MB on macOS and 320 MB on Linux.
const agyBuildLimit = 1 << 30

// agyBuildIn is the build in the stamp of the agy binary at path, empty when
// the file has none. The stamp names the changelist twice, as the change and
// as its baseline, and only a stamp where the two agree is taken: that is the
// shape agy's releases have, and a stamp of another shape is not known to be
// the build its User-Agent names. complete is false when the file could not
// be read to the end, so that an empty build says nothing about it.
func agyBuildIn(path string) (build string, complete bool) {
	file, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer file.Close()
	const chunk = 1 << 20
	// The tail of one read is kept before the next, so a stamp that a read
	// cuts in two is still found whole.
	const overlap = 96
	buffer := make([]byte, overlap+chunk)
	kept, read := 0, 0
	for read < agyBuildLimit {
		n, err := io.ReadFull(file, buffer[kept:])
		read += n
		window := buffer[:kept+n]
		if build := agyBuildInWindow(window); build != "" {
			return build, true
		}
		if err != nil {
			// The end of the file without a stamp, or a read that failed.
			return "", errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		}
		kept = copy(buffer, window[len(window)-overlap:])
	}
	return "", true
}

// agyBuildInWindow finds a whole stamp in window: "changelist <n> with
// baseline <n>" with the same number of six to twelve digits.
func agyBuildInWindow(window []byte) string {
	for at := bytes.Index(window, agyStamp); at >= 0; {
		rest := window[at+len(agyStamp):]
		change := leadingDigits(rest)
		if change != "" && bytes.HasPrefix(rest[len(change):], []byte(" with baseline ")) {
			baseline := leadingDigits(rest[len(change)+len(" with baseline "):])
			if baseline == change && beewire.ValidClientBuild(change) {
				return change
			}
		}
		next := bytes.Index(rest, agyStamp)
		if next < 0 {
			break
		}
		at += len(agyStamp) + next
	}
	return ""
}

// leadingDigits is the run of ASCII digits b starts with, at most 13 of them
// so that a longer run is not taken for a build.
func leadingDigits(b []byte) string {
	n := 0
	for n < len(b) && n < 13 && b[n] >= '0' && b[n] <= '9' {
		n++
	}
	return string(b[:n])
}
