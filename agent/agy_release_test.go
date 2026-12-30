package bee

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
)

func TestAgyBuildInReadsTheBuildStamp(t *testing.T) {
	directory := t.TempDir()
	write := func(name string, parts ...[]byte) string {
		t.Helper()
		path := filepath.Join(directory, name)
		if err := os.WriteFile(path, bytes.Join(parts, nil), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	stamp := []byte("changelist 1039158183 with baseline 1039158183 in a mint client based on //depot/google3")
	// A stamp that one read of the file cuts in two is still found: the
	// first read, of the overlap and a chunk, ends in the middle of its
	// number.
	straddling := write("straddling", bytes.Repeat([]byte{0}, 1<<20+96-len("changelist 10391")), stamp)
	if got, complete := agyBuildIn(straddling); got != "1039158183" || !complete {
		t.Fatalf("stamp across reads = %q %v", got, complete)
	}
	// Other text that starts the same way is passed over: another word,
	// a change and baseline that differ, a number too short or too long.
	decoys := write("decoys",
		[]byte("changelist of the day\x00changelist 1033592175 with baseline 1033592170\x00changelist 12345 with baseline 12345\x00changelist 12345678901234 with baseline 12345678901234\x00"),
		stamp)
	if got, complete := agyBuildIn(decoys); got != "1039158183" || !complete {
		t.Fatalf("stamp after decoys = %q %v", got, complete)
	}
	// A file read to its end without a stamp has none; one that could not be
	// read says nothing.
	if got, complete := agyBuildIn(write("none", []byte("an agy built some other way, cl/1012564305"))); got != "" || !complete {
		t.Fatalf("file without a stamp = %q %v", got, complete)
	}
	if got, complete := agyBuildIn(filepath.Join(directory, "missing")); got != "" || complete {
		t.Fatalf("missing file = %q %v", got, complete)
	}
}

func TestLocalAgyReleaseReadsTheInstalledAgy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake agy is a shell script")
	}
	forgetAgyRelease(t)
	recheck := agyRecheck
	t.Cleanup(func() { agyRecheck = recheck })
	agyRecheck = 0
	directory := t.TempDir()
	agy := filepath.Join(directory, "agy")
	install := func(version, stamp string) {
		t.Helper()
		script := "#!/bin/sh\nprintf '%s\\n' '" + version + "'\nexit 0\n# " + stamp + "\n"
		if err := os.WriteFile(agy, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		// The file is read again only once it changed.
		later := time.Now().Add(time.Duration(len(version)+len(stamp)) * time.Second)
		if err := os.Chtimes(agy, later, later); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("BEE_AGY_BIN", agy)
	install("1.5.25", "changelist 1036773067 with baseline 1036773067 in a mint client")
	if got := localAgyRelease(context.Background()); got != (agyRelease{"1.5.25", "1036773067"}) {
		t.Fatalf("installed agy = %+v", got)
	}
	install("1.5.27", "changelist 1039158183 with baseline 1039158183 in a mint client")
	if got := localAgyRelease(context.Background()); got != (agyRelease{"1.5.27", "1039158183"}) {
		t.Fatalf("updated agy = %+v", got)
	}
	// Either part missing leaves the account to the release Bee was built
	// with, rather than a release with a build that is not its own.
	install("1.5.28", "no stamp here")
	if got := localAgyRelease(context.Background()); got != (agyRelease{}) {
		t.Fatalf("agy without a stamp = %+v", got)
	}
	install("agy: command failed", "changelist 1039158183 with baseline 1039158183")
	if got := localAgyRelease(context.Background()); got != (agyRelease{}) {
		t.Fatalf("agy without a release = %+v", got)
	}
	t.Setenv("BEE_AGY_BIN", filepath.Join(directory, "missing"))
	if got := localAgyRelease(context.Background()); got != (agyRelease{}) {
		t.Fatalf("no agy = %+v", got)
	}
}

func TestLocalAgyReleaseLooksAtMostOnceAMinute(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake agy is a shell script")
	}
	forgetAgyRelease(t)
	directory := t.TempDir()
	agy := filepath.Join(directory, "agy")
	runs := filepath.Join(directory, "runs")
	script := "#!/bin/sh\necho run >> '" + runs + "'\nprintf '1.5.27\\n'\nexit 0\n# changelist 1039158183 with baseline 1039158183\n"
	if err := os.WriteFile(agy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEE_AGY_BIN", agy)
	for range 3 {
		if got := localAgyRelease(context.Background()); got != (agyRelease{"1.5.27", "1039158183"}) {
			t.Fatalf("installed agy = %+v", got)
		}
	}
	if raw, _ := os.ReadFile(runs); strings.Count(string(raw), "run") != 1 {
		t.Fatalf("agy was run %d times within a minute", strings.Count(string(raw), "run"))
	}
}

func TestLocalAgyReleaseRetriesAFailedRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake agy is a shell script")
	}
	forgetAgyRelease(t)
	recheck := agyRecheck
	t.Cleanup(func() { agyRecheck = recheck })
	agyRecheck = 0
	directory := t.TempDir()
	agy := filepath.Join(directory, "agy")
	runs := filepath.Join(directory, "runs")
	// The first run fails, as one that times out while agy updates itself
	// would; the file stays the same.
	script := "#!/bin/sh\necho run >> '" + runs + "'\n[ \"$(wc -l < '" + runs + "')\" -gt 1 ] || exit 1\nprintf '1.5.27\\n'\nexit 0\n# changelist 1039158183 with baseline 1039158183\n"
	if err := os.WriteFile(agy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEE_AGY_BIN", agy)
	if got := localAgyRelease(context.Background()); got != (agyRelease{}) {
		t.Fatalf("failed run = %+v", got)
	}
	if got := localAgyRelease(context.Background()); got != (agyRelease{"1.5.27", "1039158183"}) {
		t.Fatalf("next look = %+v", got)
	}
	// Once read, the release is kept until the file changes.
	if got := localAgyRelease(context.Background()); got != (agyRelease{"1.5.27", "1039158183"}) {
		t.Fatalf("third look = %+v", got)
	}
	if raw, _ := os.ReadFile(runs); strings.Count(string(raw), "run") != 2 {
		t.Fatalf("agy was run %d times", strings.Count(string(raw), "run"))
	}
	// An agy without a stamp is not run: there is no build to send with it.
	stampless := filepath.Join(directory, "stampless")
	if err := os.WriteFile(stampless, []byte("#!/bin/sh\necho run >> '"+runs+"'\nprintf '1.5.27\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEE_AGY_BIN", stampless)
	for range 2 {
		if got := localAgyRelease(context.Background()); got != (agyRelease{}) {
			t.Fatalf("agy without a stamp = %+v", got)
		}
	}
	if raw, _ := os.ReadFile(runs); strings.Count(string(raw), "run") != 2 {
		t.Fatalf("agy without a stamp was run")
	}
}

// forgetAgyRelease empties the cache of the installed agy for a test and
// again after it.
func forgetAgyRelease(t *testing.T) {
	t.Helper()
	forget := func() {
		agyReleaseCache.Lock()
		agyReleaseCache.file, agyReleaseCache.checked = agyFile{}, time.Time{}
		agyReleaseCache.Unlock()
	}
	forget()
	t.Cleanup(forget)
}

func TestGoogleAccountIsSentAndReportedAsTheLocalAgy(t *testing.T) {
	current := agyRelease{"1.5.25", "1036773067"}
	installedAgy = func(context.Context) agyRelease { return current }
	t.Cleanup(func() { installedAgy = func(context.Context) agyRelease { return agyRelease{} } })
	credential := antigravitySample(time.Now().Add(time.Hour))
	directory, _ := antigravityFixture(t, credential)
	hive := newAntigravityHive(t, credential, "")
	hive.account.SourceValidUntil = time.Now().Add(45 * time.Second)
	var reports []beewire.CapabilityReport
	hive.capabilityReport = func(report beewire.CapabilityReport) int {
		reports = append(reports, report)
		return 200
	}
	// The fake checks every Google call carries the local agy's User-Agent.
	google := antigravityCapabilityGoogle(t, googleDaily)
	cfg := &egressConfig{Targets: []string{beewire.AntigravityHost, beewire.AntigravityDailyHost}, Antigravity: &antigravitySource{Capabilities: true, transport: google}}
	cfg.useStateDirectory(directory)
	sources := cfg.fileSources()
	var output bytes.Buffer
	if err := sources[0].synchronize(context.Background(), hive.state(), "lease", &output, true); err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0].ClientVersion != "1.5.25" || reports[0].ClientBuild != "1036773067" || !reports[0].ValidFor(beewire.GooglePlatform, time.Now()) {
		t.Fatalf("reports %+v", reports)
	}
	// A report that reuses the metadata Hive has carries none of it, the
	// release included, as Codex and Claude reports do.
	cfg.control(beewire.Control{Control: beewire.ControlCapabilities, Platform: beewire.GooglePlatform})
	cfg.Antigravity.lastCapabilityAttempt = time.Now().Add(-11 * time.Second)
	if err := cfg.Antigravity.synchronize(context.Background(), hive.state(), "lease", &output, false); err != nil || len(reports) != 2 || !reports[1].ReuseMetadata || reports[1].ClientVersion != "" || reports[1].ClientBuild != "" {
		t.Fatalf("reused report: %v %+v", err, reports)
	}
	// Once agy updates itself, Bee's own calls go as the new release, and
	// the next report gives Hive the metadata again with it rather than
	// reusing what was reported as the old one.
	current = agyRelease{"1.5.27", "1039158183"}
	cfg.control(beewire.Control{Control: beewire.ControlCapabilities, Platform: beewire.GooglePlatform})
	cfg.Antigravity.lastCapabilityAttempt = time.Now().Add(-11 * time.Second)
	if err := cfg.Antigravity.synchronize(context.Background(), hive.state(), "lease", &output, false); err != nil || len(reports) != 3 || reports[2].ReuseMetadata ||
		reports[2].ClientVersion != "1.5.27" || reports[2].ClientBuild != "1039158183" || len(reports[2].Models) == 0 || !reports[2].ValidFor(beewire.GooglePlatform, time.Now()) {
		t.Fatalf("report after agy updated: %v %+v", err, reports)
	}
}
