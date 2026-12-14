package bee

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/tokhive/bee/beewire"
)

// UpdateReleaseURL is where Bee's own releases are published: GitHub serves
// the newest non-prerelease under <url>/latest and each release's files under
// <url>/download/<tag>/. install.sh installs from the same place, and an
// update trusts what it does: HTTPS and the release's checksums.txt.
var UpdateReleaseURL = "https://github.com/tokhive/bee/releases"

// ErrUpdateAvailable ends bee update --check when a newer release exists, so
// a script can tell it apart from being up to date or failing.
var ErrUpdateAvailable = errors.New("a newer Bee release is available")

const (
	updateArchiveLimit   = 256 << 20
	updateChecksumsLimit = 1 << 20
	// The menu's notice reuses a check this long before asking again.
	updateCheckTTL = 24 * time.Hour
)

type updater struct {
	base         string
	goos, goarch string
	// latestClient does not follow redirects: the redirect is the answer.
	latestClient, downloadClient *http.Client
	executable                   func() (string, error)
}

// defaultUpdater is a variable so tests can point updates at a local server.
var defaultUpdater = func() *updater {
	return &updater{
		base: UpdateReleaseURL, goos: runtime.GOOS, goarch: runtime.GOARCH,
		latestClient: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		downloadClient: &http.Client{
			Timeout: 10 * time.Minute,
			// Release files redirect to GitHub's asset host; follow only HTTPS.
			CheckRedirect: func(request *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				if request.URL.Scheme != "https" {
					return errors.New("refusing a non-HTTPS redirect")
				}
				return nil
			},
		},
		executable: os.Executable,
	}
}

// validReleaseTag reports whether tag names a Bee release, such as v0.3.2 or
// v0.4.0-rc.1.
func validReleaseTag(tag string) bool {
	return strings.HasPrefix(tag, "v") && beewire.ValidClientVersion(tag[1:])
}

// currentRelease is the release this binary was built as, empty for a source
// build, which has no release to compare with.
func currentRelease() string {
	if validReleaseTag(Version) {
		return Version
	}
	return ""
}

// newerRelease reports whether release tag a is later than b.
func newerRelease(a, b string) bool { return newerVersion(a[1:], b[1:]) }

// latest asks GitHub which release is the newest: releases/latest redirects
// to releases/tag/<tag>. Reading the redirect needs no API and no API quota.
func (u *updater) latest(ctx context.Context) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(u.base, "/")+"/latest", nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("User-Agent", userAgent())
	response, err := u.latestClient.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode < 300 || response.StatusCode > 399 {
		return "", fmt.Errorf("GET %s: status %d; expected a redirect to the newest release", request.URL, response.StatusCode)
	}
	location, err := response.Location()
	if err != nil {
		return "", fmt.Errorf("GET %s: %w", request.URL, err)
	}
	dir, tag := path.Split(location.Path)
	if !strings.HasSuffix(dir, "/tag/") || !validReleaseTag(tag) {
		return "", fmt.Errorf("GET %s redirected to %s, which names no Bee release", request.URL, location)
	}
	return tag, nil
}

// target is the file an update to release tag replaces: this executable,
// resolved through links. It refuses where replacing the file is not Bee's to
// do, and checks that the directory takes a new file before anything is
// downloaded.
func (u *updater) target(tag string) (string, error) {
	if u.goos == "windows" {
		// Windows will not replace the file of a running program, and this one
		// is running: it is the bee update in progress. Name the archive of the
		// very release asked for, which --version may have made an older one.
		return "", fmt.Errorf("bee update cannot replace bee.exe on Windows yet: download %s/download/%s/bee_windows_%s.zip and replace bee.exe with the one inside, or let the desktop app update itself", UpdateReleaseURL, tag, u.goarch)
	}
	if u.goos != "darwin" && u.goos != "linux" {
		return "", fmt.Errorf("Bee publishes no command-line release for %s; the desktop app updates itself", u.goos)
	}
	file, err := u.executable()
	if err != nil {
		return "", fmt.Errorf("locate Bee executable: %w", err)
	}
	if file, err = filepath.EvalSymlinks(file); err != nil {
		return "", fmt.Errorf("resolve Bee executable: %w", err)
	}
	if u.goos == "darwin" && strings.Contains(file, ".app/Contents/") {
		return "", fmt.Errorf("%s belongs to the desktop app, which updates itself", file)
	}
	probe, err := os.CreateTemp(filepath.Dir(file), ".bee.update-*")
	if err != nil {
		return "", fmt.Errorf("cannot replace %s: %w\nRun sudo %s update, or install again with install.sh", file, err, file)
	}
	probe.Close()
	os.Remove(probe.Name())
	return file, nil
}

// install downloads release tag, checks it against the release's
// checksums.txt, makes sure it runs and reports itself as tag, and only then
// renames it over file. A Bee already running keeps the file it started from.
func (u *updater) install(ctx context.Context, tag, file string) (err error) {
	if !validReleaseTag(tag) {
		return fmt.Errorf("%q is not a Bee release; expected one like v0.3.2", tag)
	}
	archive := fmt.Sprintf("bee_%s_%s.tar.gz", u.goos, u.goarch)
	checksums, err := u.download(ctx, tag, "checksums.txt", updateChecksumsLimit)
	if err != nil {
		return err
	}
	want, err := checksumOf(checksums, archive)
	if err != nil {
		return fmt.Errorf("release %s: %w", tag, err)
	}
	body, err := u.download(ctx, tag, archive, updateArchiveLimit)
	if err != nil {
		return err
	}
	if got := sha256.Sum256(body); hex.EncodeToString(got[:]) != want {
		return fmt.Errorf("release %s: %s does not match its checksum in checksums.txt", tag, archive)
	}
	staged, err := os.CreateTemp(filepath.Dir(file), ".bee.update-*")
	if err != nil {
		return fmt.Errorf("cannot replace %s: %w", file, err)
	}
	defer func() {
		if err != nil {
			os.Remove(staged.Name())
		}
	}()
	if err = extractBee(body, staged); err != nil {
		staged.Close()
		return fmt.Errorf("release %s: %s: %w", tag, archive, err)
	}
	// Close before running it: Linux refuses to run a file open for writing.
	if err = staged.Close(); err != nil {
		return err
	}
	if err = os.Chmod(staged.Name(), 0o755); err != nil {
		return err
	}
	if err = u.verifyRuns(ctx, staged.Name(), tag); err != nil {
		return err
	}
	if err = os.Rename(staged.Name(), file); err != nil {
		return fmt.Errorf("replace %s: %w", file, err)
	}
	return nil
}

func (u *updater) download(ctx context.Context, tag, name string, limit int64) ([]byte, error) {
	address, err := url.JoinPath(u.base, "download", tag, name)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", userAgent())
	response, err := u.downloadClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", address, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: status %d", address, response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", address, err)
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("download %s: larger than %d bytes", address, limit)
	}
	return body, nil
}

// checksumOf finds name's SHA-256 in a checksums.txt of "<hex>  <name>" lines.
func checksumOf(checksums []byte, name string) (string, error) {
	scanner := bufio.NewScanner(bytes.NewReader(checksums))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 2 && fields[1] == name {
			if sum, err := hex.DecodeString(fields[0]); err != nil || len(sum) != sha256.Size {
				return "", fmt.Errorf("checksums.txt lists %s with a malformed checksum", name)
			}
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", fmt.Errorf("checksums.txt does not list %s; there may be no build for this machine", name)
}

// extractBee copies the archive's bee program, and nothing else, into out.
func extractBee(archive []byte, out io.Writer) error {
	unzipped, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return err
	}
	reader := tar.NewReader(unzipped)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return errors.New("the archive holds no bee program")
		}
		if err != nil {
			return err
		}
		if path.Clean(header.Name) != "bee" || header.Typeflag != tar.TypeReg {
			continue
		}
		if header.Size > updateArchiveLimit {
			return fmt.Errorf("bee in the archive is %d bytes, more than %d", header.Size, updateArchiveLimit)
		}
		_, err = io.Copy(out, io.LimitReader(reader, updateArchiveLimit))
		return err
	}
}

// verifyRuns runs the new program's version command: it must start on this
// machine and say it is the release that was asked for.
func (u *updater) verifyRuns(ctx context.Context, file, tag string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, file, "version")
	command.WaitDelay = time.Second
	output, err := command.Output()
	if err != nil {
		return fmt.Errorf("the downloaded %s does not run here: %w", tag, err)
	}
	want := fmt.Sprintf("bee %s %s/%s", tag, u.goos, u.goarch)
	if got := strings.TrimSpace(string(output)); got != want {
		return fmt.Errorf("the downloaded release reports %q; expected %q", got, want)
	}
	return nil
}

// The menu shows a newer release from a check it remembers, so opening the
// menu never waits on the network.
type updateCheck struct {
	CheckedAt time.Time `json:"checked_at"`
	Latest    string    `json:"latest"`
}

// updateCheckPath is where the remembered check lives, empty under sudo:
// sudo often keeps the invoking user's HOME, and a root-owned file there
// would leave that user's menu unable to read or replace it.
func updateCheckPath() string {
	if os.Geteuid() == 0 && os.Getenv("SUDO_USER") != "" {
		return ""
	}
	directory, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(directory, "tokhive", "bee-update.json")
}

func readUpdateCheck(file string) (updateCheck, bool) {
	var check updateCheck
	data, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(data, &check) != nil || !validReleaseTag(check.Latest) {
		return updateCheck{}, false
	}
	return check, true
}

func writeUpdateCheck(file, latest string, at time.Time) {
	if file == "" {
		return
	}
	data, err := json.Marshal(updateCheck{CheckedAt: at.UTC(), Latest: latest})
	if err != nil || os.MkdirAll(filepath.Dir(file), 0o700) != nil {
		return
	}
	temp, err := os.CreateTemp(filepath.Dir(file), ".bee-update-*")
	if err != nil {
		return
	}
	_, err = temp.Write(data)
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil || os.Rename(temp.Name(), file) != nil {
		os.Remove(temp.Name())
	}
}

// refreshUpdateCheck asks for the newest release when the remembered answer
// is missing or a day old. Failing quietly is the point: a machine without
// GitHub access simply never sees the notice.
func refreshUpdateCheck(ctx context.Context, u *updater, file string, now time.Time) {
	if file == "" || currentRelease() == "" {
		return
	}
	if check, ok := readUpdateCheck(file); ok && now.Sub(check.CheckedAt) < updateCheckTTL && !check.CheckedAt.After(now) {
		return
	}
	if latest, err := u.latest(ctx); err == nil {
		writeUpdateCheck(file, latest, now)
	}
}

func updateCommand(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	flags := flag.NewFlagSet("bee update", flag.ContinueOnError)
	flags.SetOutput(out)
	check := flags.Bool("check", false, "only report whether a newer release exists; the exit status is 10 when one does")
	wanted := flags.String("version", "", "install this release, such as v0.3.2, instead of the newest; also how to go back to an earlier one")
	yes := flags.Bool("yes", false, "install without asking; a running Bee is never restarted without asking")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	if *check && *wanted != "" {
		return errors.New("--check and --version cannot be combined")
	}
	if *wanted != "" && !validReleaseTag(*wanted) {
		return fmt.Errorf("--version %q is not a Bee release; expected one like v0.3.2", *wanted)
	}
	u := defaultUpdater()
	current := currentRelease()
	fmt.Fprintln(out, "This build:     "+versionLine())
	tag := *wanted
	if tag == "" {
		if current == "" {
			return fmt.Errorf("this is a source build (%s), which is not compared with releases; pass --version vX.Y.Z to install a release", BuildVersion())
		}
		latest, err := u.latest(ctx)
		if err != nil {
			return fmt.Errorf("find the newest release: %w", err)
		}
		writeUpdateCheck(updateCheckPath(), latest, time.Now())
		fmt.Fprintln(out, "Newest release: "+latest)
		if !newerRelease(latest, current) {
			fmt.Fprintln(out, "Bee is up to date.")
			return nil
		}
		if *check {
			fmt.Fprintln(out, "Run bee update to install it.")
			return ErrUpdateAvailable
		}
		tag = latest
	}
	if tag == current {
		fmt.Fprintf(out, "%s is already installed.\n", tag)
		return nil
	}
	file, err := u.target(tag)
	if err != nil {
		return err
	}
	answers := bufio.NewReader(in)
	terminal, ok := in.(*os.File)
	interactive := ok && isTerminal(terminal)
	if !*yes {
		if !interactive {
			return errors.New("installing asks for confirmation in a terminal; pass --yes to install without asking")
		}
		prompt := fmt.Sprintf("Replace %s with %s? [y/N]: ", file, tag)
		if current != "" && newerRelease(current, tag) {
			prompt = fmt.Sprintf("%s is older than this build. Replace %s with it? [y/N]: ", tag, file)
		}
		if ok, err := askYesNo(ctx, answers, out, prompt); err != nil || !ok {
			if err == nil {
				fmt.Fprintln(out, "Nothing was changed.")
			}
			return err
		}
	}
	fmt.Fprintf(out, "Downloading and verifying %s...\n", tag)
	if err := u.install(ctx, tag, file); err != nil {
		return err
	}
	fmt.Fprintf(out, "Installed bee %s at %s.\n", tag, file)
	return restartAfterUpdate(ctx, answers, out, interactive && !*yes)
}

// restartAfterUpdate says how a Bee that is already running gets the new
// release, and offers to restart the managed service, defaulting to no as
// install.sh does, because a restart can interrupt work in progress.
func restartAfterUpdate(ctx context.Context, answers *bufio.Reader, out io.Writer, ask bool) error {
	config := defaultConfigPath()
	if runtime.GOOS == "linux" && config != "" {
		if service, err := newManagedService(config, defaultEgressPath(config), os.Stdin, out); err == nil {
			if state, err := service.inspect(ctx); err == nil && state.ActiveState == "active" {
				fmt.Fprintln(out, "The background service still runs the previous release; restarting it may interrupt current work.")
				if ask {
					ok, err := askYesNo(ctx, answers, out, "Restart it now? [y/N]: ")
					if err != nil {
						return err
					}
					if ok {
						if _, err := service.apply(ctx, "restart"); err != nil {
							return err
						}
						fmt.Fprintln(out, "The background service restarted and is active.")
						return nil
					}
				}
				fmt.Fprintln(out, "Apply the update later: sudo systemctl restart tokhive-bee")
				return nil
			}
		}
	}
	fmt.Fprintln(out, "A Bee that is already running keeps the previous release until it is restarted.")
	return nil
}

// askYesNo asks until it gets an answer, defaulting to no. Ctrl+C cancels
// ctx rather than ending the process, so the read runs aside and a
// cancellation ends the question at once, as the menu's reads do.
func askYesNo(ctx context.Context, answers *bufio.Reader, out io.Writer, prompt string) (bool, error) {
	type reply struct {
		line string
		err  error
	}
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		fmt.Fprint(out, prompt)
		replies := make(chan reply, 1)
		go func() { line, err := answers.ReadString('\n'); replies <- reply{line, err} }()
		var r reply
		select {
		case <-ctx.Done():
			fmt.Fprintln(out)
			return false, ctx.Err()
		case r = <-replies:
		}
		answer, err := r.line, r.err
		if err != nil && (answer == "" || !errors.Is(err, io.EOF)) {
			if errors.Is(err, io.EOF) {
				fmt.Fprintln(out)
				return false, nil
			}
			return false, err
		}
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "y", "yes":
			return true, nil
		case "", "n", "no":
			return false, nil
		}
		fmt.Fprintln(out, "Please answer y or n.")
	}
}
