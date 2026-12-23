package bee

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
)

// agyNoSandboxReason is what agy 1.5.25 logs on Ubuntu with AppArmor's
// default restriction on unprivileged user namespaces.
const agyNoSandboxReason = "AppArmor restricts unprivileged user namespaces (kernel.apparmor_restrict_unprivileged_userns = 1; fix: sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0 or add an AppArmor profile granting userns)"

// fakeAgyConversation is the conversation the fake agy says it saved.
const fakeAgyConversation = "3f9a6c2e-8b1d-4e7a-9c5f-0d2b4a6e8c1f"

// fakeAgyCLI writes an agy that answers the Bee's checks and reviews the way
// agy 1.5.25 does, from files in its directory: "signed-in" lets `agy usage`
// succeed, "no-sandbox" makes print mode log that the terminal sandbox is
// unavailable, "version" replaces the version, and "review" is what a review
// prints after its init event. It records its arguments in "calls" and the
// conversations deleted in "cleaned".
func fakeAgyCLI(t *testing.T) (agy, dir string) {
	t.Helper()
	dir = t.TempDir()
	agy = filepath.Join(dir, "agy")
	body := `#!/bin/sh
dir="` + dir + `"
echo "$*" >> "$dir/calls"
case "$1" in
--version)
	if [ -e "$dir/version" ]; then cat "$dir/version"; else echo 1.5.25; fi
	exit 0;;
usage)
	if [ -e "$dir/signed-in" ]; then
		echo '{"conversation_id":"","status":"SUCCESS","response":"Gemini Models Weekly Limit Remaining 96%"}'
		exit 0
	fi
	echo '{"conversation_id":"","status":"ERROR","error":"You are not logged into Antigravity."}'
	exit 1;;
conversations)
	echo "$4" >> "$dir/cleaned"
	exit 0;;
esac
log=""
review=""
prev=""
for arg in "$@"; do
	[ "$prev" = "--log-file" ] && log="$arg"
	[ "$prev" = "--model" ] && review=1
	prev="$arg"
done
cat > /dev/null
if [ -e "$dir/no-sandbox" ]; then
	echo 'W1207 09:10:43.832177       1 store.go:32] Terminal sandbox unavailable: ` + agyNoSandboxReason + `' > "$log"
else
	echo 'I1207 16:57:22.937750       1 session.go:90] Print mode: enabling terminal sandbox for this session' > "$log"
fi
echo '{"event":"init","conversation_id":"` + fakeAgyConversation + `","init":{"cwd":"x","permission_mode":"request-review"}}'
if [ -n "$review" ] && [ -e "$dir/review" ]; then cat "$dir/review"; fi
exit 0
`
	if err := os.WriteFile(agy, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return agy, dir
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func readText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

// cleanAgyEnvironment keeps the machine's own agy settings out of a test
// that asks which executors a worker offers.
func cleanAgyEnvironment(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	for _, name := range agyEnvNames {
		t.Setenv(name, "")
	}
}

// Bee asks agy about its sign-in first, without calling a model, and only
// then starts it to see whether its terminal sandbox runs. The empty
// conversation that check leaves is deleted.
func TestAgyReadinessChecksTheSignInThenTheSandbox(t *testing.T) {
	cleanAgyEnvironment(t)
	agy, dir := fakeAgyCLI(t)
	ctx := context.Background()
	if problem := agyReadiness(ctx, agy, ""); problem.Why != "agy is not signed in: You are not logged into Antigravity." || problem.Fix != agySignInFix {
		t.Fatalf("not signed in: %+v", problem)
	}
	if calls := readText(t, filepath.Join(dir, "calls")); strings.Contains(calls, "--sandbox") {
		t.Fatalf("the sandbox was checked before the sign-in: %s", calls)
	}
	touch(t, filepath.Join(dir, "signed-in"))
	touch(t, filepath.Join(dir, "no-sandbox"))
	problem := agyReadiness(ctx, agy, "")
	if problem.Why != "agy's terminal sandbox is unavailable: "+agyNoSandboxReason || !strings.Contains(problem.Fix, "Bee checks again within 5m0s") {
		t.Fatalf("no sandbox: %+v", problem)
	}
	if cleaned := readText(t, filepath.Join(dir, "cleaned")); cleaned != fakeAgyConversation+"\n" {
		t.Fatalf("conversations deleted: %q", cleaned)
	}
	if calls := readText(t, filepath.Join(dir, "calls")); strings.Contains(calls, "--model") {
		t.Fatalf("a check named a model: %s", calls)
	}
	if err := os.Remove(filepath.Join(dir, "no-sandbox")); err != nil {
		t.Fatal(err)
	}
	if problem := agyReadiness(ctx, agy, ""); problem.Why != "" {
		t.Fatalf("ready: %+v", problem)
	}
	// An agy from before `agy usage` is not asked about its sign-in.
	if err := os.Remove(filepath.Join(dir, "signed-in")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "version"), []byte("1.5.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "calls")); err != nil {
		t.Fatal(err)
	}
	if problem := agyReadiness(ctx, agy, ""); problem.Why != "" {
		t.Fatalf("an older agy: %+v", problem)
	}
	if calls := readText(t, filepath.Join(dir, "calls")); strings.Contains(calls, "usage") {
		t.Fatalf("an older agy was asked for its usage: %s", calls)
	}
}

// A worker checks agy before it first offers agy tasks, and while agy is not
// ready checks again every agyRecheckInterval, offering it once it is.
func TestReviewWorkerOffersAgyOnlyOnceItIsReady(t *testing.T) {
	cleanAgyEnvironment(t)
	agy, dir := fakeAgyCLI(t)
	touch(t, filepath.Join(dir, "signed-in"))
	touch(t, filepath.Join(dir, "no-sandbox"))
	previous := agyRecheckInterval
	agyRecheckInterval = time.Hour
	t.Cleanup(func() { agyRecheckInterval = previous })
	w := &reviewWorker{agy: agy}
	ctx := context.Background()
	w.refreshAgy(ctx)
	if executors := w.executors(); slices.Contains(executors, beewire.AgentReviewAgy) {
		t.Fatalf("agy offered without its sandbox: %v", executors)
	}
	if why := w.agyNotReady(); !strings.Contains(why, agyNoSandboxReason) {
		t.Fatalf("why agy is not offered: %q", why)
	}
	if err := os.Remove(filepath.Join(dir, "no-sandbox")); err != nil {
		t.Fatal(err)
	}
	w.refreshAgy(ctx)
	if executors := w.executors(); slices.Contains(executors, beewire.AgentReviewAgy) {
		t.Fatalf("agy checked again before it was due: %v", executors)
	}
	agyRecheckInterval = 0
	w.refreshAgy(ctx)
	if executors := w.executors(); !slices.Contains(executors, beewire.AgentReviewAgy) {
		t.Fatalf("agy not offered once ready: %v", executors)
	}
	// A ready agy is not checked again before each claim.
	if err := os.Remove(filepath.Join(dir, "calls")); err != nil {
		t.Fatal(err)
	}
	w.refreshAgy(ctx)
	if calls := readText(t, filepath.Join(dir, "calls")); calls != "" {
		t.Fatalf("a ready agy was checked again: %s", calls)
	}
}

// A worker does not run agy to check it while a third-party setting keeps
// agy's tasks away, as bee review status and bee doctor do not. The check
// stays due: with the setting gone, agy is checked before it is offered.
func TestReviewWorkerDoesNotCheckAgyAThirdPartySettingBlocks(t *testing.T) {
	cleanAgyEnvironment(t)
	agy, dir := fakeAgyCLI(t)
	touch(t, filepath.Join(dir, "signed-in"))
	touch(t, filepath.Join(dir, "no-sandbox"))
	t.Setenv("GOOGLE_GEMINI_BASE_URL", "https://relay.example")
	w := &reviewWorker{agy: agy}
	ctx := context.Background()
	w.refreshAgy(ctx)
	if calls := readText(t, filepath.Join(dir, "calls")); calls != "" {
		t.Fatalf("agy was run with a third-party setting configured: %s", calls)
	}
	if executors := w.executors(); slices.Contains(executors, beewire.AgentReviewAgy) {
		t.Fatalf("agy offered with a third-party setting configured: %v", executors)
	}
	t.Setenv("GOOGLE_GEMINI_BASE_URL", "")
	w.refreshAgy(ctx)
	if executors := w.executors(); slices.Contains(executors, beewire.AgentReviewAgy) {
		t.Fatalf("agy offered without the check it had not had: %v", executors)
	}
	if why := w.agyNotReady(); !strings.Contains(why, agyNoSandboxReason) {
		t.Fatalf("why agy is not offered: %q", why)
	}
}

// reviewAgy runs one agy review with the fake agy and returns its result.
func reviewAgy(t *testing.T, w *reviewWorker) beewire.AgentReviewResult {
	t.Helper()
	archive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gz := gzip.NewWriter(w)
		tw := tar.NewWriter(gz)
		_ = tw.WriteHeader(&tar.Header{Name: "repo-sha/main.go", Mode: 0o644, Size: 13, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("package main\n"))
		_ = tw.Close()
		_ = gz.Close()
	}))
	t.Cleanup(archive.Close)
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{}`) }))
	t.Cleanup(hive.Close)
	w.state, w.client = localState{Hive: hive.URL, Credential: "bee_test"}, httpClient()
	return w.review(context.Background(), beewire.AgentReviewTask{ID: "t", Executor: beewire.AgentReviewAgy, ArchiveURL: archive.URL, Model: "gemini-4-neon", CapUSD: "1.00", Schema: json.RawMessage(`{}`), Deadline: time.Now().Add(time.Minute)})
}

// agyEndsAtACommand is agy's output when the turn ends at a command nobody
// could approve: a successful result with no findings.
const agyEndsAtACommand = `{"event":"step_update","step_update":{"conversation_id":"` + fakeAgyConversation + `","step_index":2,"state":"ERROR","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"git diff"},"error":{"type":"TOOL_ERROR","message":"permission check failed for unsandboxed \"git diff\": user denied permission to run command"}}}}
{"event":"result","result":{"conversation_id":"` + fakeAgyConversation + `","status":"SUCCESS","response":"","num_turns":1,"usage":{"input_tokens":100,"output_tokens":5,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":105}}}
`

// A review that ends without findings because agy had no sandbox says so,
// and the Bee stops offering agy until a check finds the sandbox. Without
// that, the failed tool call is the reason given.
func TestAgyReviewWithoutItsSandboxSaysSoAndStopsAgy(t *testing.T) {
	cleanAgyEnvironment(t)
	agy, dir := fakeAgyCLI(t)
	if err := os.WriteFile(filepath.Join(dir, "review"), []byte(agyEndsAtACommand), 0o644); err != nil {
		t.Fatal(err)
	}
	touch(t, filepath.Join(dir, "no-sandbox"))
	w := &reviewWorker{agy: agy}
	result := reviewAgy(t, w)
	if result.Outcome != beewire.AgentReviewFailed || result.Error != "agy did not finish the review: agy's terminal sandbox is unavailable: "+agyNoSandboxReason {
		t.Fatalf("result: %+v", result)
	}
	if executors := w.executors(); slices.Contains(executors, beewire.AgentReviewAgy) {
		t.Fatalf("agy still offered: %v", executors)
	}
	if calls := readText(t, filepath.Join(dir, "calls")); !strings.Contains(calls, "--log-file") {
		t.Fatalf("the review kept no agy log: %s", calls)
	}

	if err := os.Remove(filepath.Join(dir, "no-sandbox")); err != nil {
		t.Fatal(err)
	}
	w = &reviewWorker{agy: agy}
	result = reviewAgy(t, w)
	if result.Outcome != beewire.AgentReviewFailed || result.Error != `agy did not finish the review: the last tool call failed: permission check failed for unsandboxed "git diff": user denied permission to run command` {
		t.Fatalf("result with a sandbox: %+v", result)
	}
	if executors := w.executors(); !slices.Contains(executors, beewire.AgentReviewAgy) {
		t.Fatalf("one failed review stopped agy: %v", executors)
	}
}

// A review whose agy cannot sign in stops agy tasks until a check finds the
// sign-in.
func TestAgyReviewThatCannotSignInStopsAgy(t *testing.T) {
	cleanAgyEnvironment(t)
	agy, dir := fakeAgyCLI(t)
	failed := `{"event":"result","result":{"conversation_id":"` + fakeAgyConversation + `","status":"ERROR","error":"authentication failed or timed out","num_turns":0}}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "review"), []byte(failed), 0o644); err != nil {
		t.Fatal(err)
	}
	w := &reviewWorker{agy: agy}
	result := reviewAgy(t, w)
	if result.Outcome != beewire.AgentReviewFailed || result.Error != "agy did not finish the review: agy is not signed in: authentication failed or timed out" {
		t.Fatalf("result: %+v", result)
	}
	if why := w.agyNotReady(); !strings.Contains(why, agySignInFix) {
		t.Fatalf("why agy is not offered: %q", why)
	}
	if executors := w.executors(); slices.Contains(executors, beewire.AgentReviewAgy) {
		t.Fatalf("agy still offered: %v", executors)
	}
}

// A review deletes the conversation agy saved and the brain directory that
// `agy conversations clean` leaves, where agy keeps the transcript and every
// tool's output: both hold the pull request's code. Other conversations stay,
// and an id that is not agy's is never made into a path.
func TestAgyReviewLeavesNoConversationBehind(t *testing.T) {
	cleanAgyEnvironment(t)
	agy, dir := fakeAgyCLI(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	brain := filepath.Join(home, ".gemini", "antigravity-cli", "brain")
	review := filepath.Join(brain, fakeAgyConversation, ".system_generated", "logs")
	other := filepath.Join(brain, "0b7d1e4a-2c6f-4a8e-b3d5-7f9e1a3c5b2d")
	for _, path := range []string{review, other} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	touch(t, filepath.Join(review, "transcript_full.jsonl"))
	done := `{"event":"result","result":{"conversation_id":"` + fakeAgyConversation + `","status":"SUCCESS","num_turns":1,"structured_output":{"comments":[]}}}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "review"), []byte(done), 0o644); err != nil {
		t.Fatal(err)
	}
	if result := reviewAgy(t, &reviewWorker{agy: agy}); result.Outcome != beewire.AgentReviewCompleted {
		t.Fatalf("result: %+v", result)
	}
	if cleaned := readText(t, filepath.Join(dir, "cleaned")); cleaned != fakeAgyConversation+"\n" {
		t.Fatalf("conversations deleted: %q", cleaned)
	}
	if _, err := os.Stat(filepath.Join(brain, fakeAgyConversation)); !os.IsNotExist(err) {
		t.Fatalf("the review's brain directory is still there: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("another conversation was deleted: %v", err)
	}
	forgetAgyConversation(context.Background(), agy, "..")
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("an id that is not agy's deleted files: %v", err)
	}
	if cleaned := readText(t, filepath.Join(dir, "cleaned")); cleaned != fakeAgyConversation+"\n" {
		t.Fatalf("an id that is not agy's was cleaned: %q", cleaned)
	}
}

func TestParseAgyVersion(t *testing.T) {
	for text, want := range map[string]bool{"1.5.25\n": true, "1.5.22": true, "1.6.0": true, "2.0.0 (abc)": true, "1.5.21": false, "1.4.99": false} {
		version, ok := parseVersion(text)
		if !ok || versionAtLeast(version, agyUsageSince) != want {
			t.Fatalf("%q: %v %v", text, version, ok)
		}
	}
	if _, ok := parseVersion("agy"); ok {
		t.Fatal("parsed a version from no version")
	}
}

func TestAgyFileAuthEnv(t *testing.T) {
	home := t.TempDir()
	agyDir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(agyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	base := []string{"USER=ubuntu", "HOME=" + home, "PATH=/usr/bin"}

	// No token file on disk: leave the environment untouched.
	if got := agyFileAuthEnv(base, "linux"); slices.Contains(got, "SSH_CONNECTION=1") {
		t.Fatalf("added SSH_CONNECTION without a token file: %v", got)
	}
	// An empty token file does not trigger it either.
	touch(t, filepath.Join(agyDir, "antigravity-oauth-token-unified"))
	if got := agyFileAuthEnv(base, "linux"); slices.Contains(got, "SSH_CONNECTION=1") {
		t.Fatalf("added SSH_CONNECTION for an empty token file: %v", got)
	}

	// Non-empty unified token file on headless Linux sets SSH_CONNECTION=1.
	if err := os.WriteFile(filepath.Join(agyDir, "antigravity-oauth-token-unified"), []byte("token-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := agyFileAuthEnv(base, "linux"); !slices.Contains(got, "SSH_CONNECTION=1") {
		t.Fatalf("missing SSH_CONNECTION=1 on headless linux: %v", got)
	}
	// Replaces an empty SSH_CONNECTION= rather than keeping a duplicate.
	withEmpty := append(slices.Clone(base), "SSH_CONNECTION=")
	got := agyFileAuthEnv(withEmpty, "linux")
	if slices.Contains(got, "SSH_CONNECTION=") || !slices.Contains(got, "SSH_CONNECTION=1") {
		t.Fatalf("did not replace empty SSH_CONNECTION: %v", got)
	}
	// Non-Linux platforms are untouched.
	if got := agyFileAuthEnv(base, "darwin"); slices.Contains(got, "SSH_CONNECTION=1") {
		t.Fatalf("added SSH_CONNECTION on darwin: %v", got)
	}
	// Existing SSH or desktop session variables are untouched.
	for _, keep := range []string{"SSH_CONNECTION=10.0.0.1 1234 10.0.0.2 22", "SSH_CLIENT=10.0.0.1 1234 22", "SSH_TTY=/dev/pts/0", "DISPLAY=:0", "WAYLAND_DISPLAY=wayland-0"} {
		env := append(slices.Clone(base), keep)
		if got := agyFileAuthEnv(env, "linux"); slices.Contains(got, "SSH_CONNECTION=1") {
			t.Fatalf("added SSH_CONNECTION when %s was set: %v", keep, got)
		}
	}
}

func TestAgyQuotaResetParsing(t *testing.T) {
	now := time.Date(2026, 12, 23, 6, 1, 9, 0, time.UTC)
	cases := []struct {
		text    string
		wantOK  bool
		wantDur time.Duration
	}{
		{
			text:    "Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 1h58m52s.",
			wantOK:  true,
			wantDur: time.Hour + 58*time.Minute + 52*time.Second,
		},
		{
			text:    "Individual quota reached. Resets in 2d3h4m5s.",
			wantOK:  true,
			wantDur: 2*24*time.Hour + 3*time.Hour + 4*time.Minute + 5*time.Second,
		},
		{
			text:    "You have hit your 5-hour limit, it will refresh in 1 hour, 53 minutes.",
			wantOK:  true,
			wantDur: time.Hour + 53*time.Minute,
		},
		{
			text:    "Individual quota reached.",
			wantOK:  true,
			wantDur: agyQuotaFallbackPause,
		},
		{
			text:   "authentication failed or timed out",
			wantOK: false,
		},
		{
			text:   "internal server error",
			wantOK: false,
		},
	}
	for _, tc := range cases {
		until, ok := agyQuotaReset(tc.text, now)
		if ok != tc.wantOK {
			t.Fatalf("%q: ok=%v, want %v", tc.text, ok, tc.wantOK)
		}
		if ok && until.Sub(now) != tc.wantDur {
			t.Fatalf("%q: duration=%v, want %v", tc.text, until.Sub(now), tc.wantDur)
		}
	}
}

func TestAgyUsageQuotaPause(t *testing.T) {
	now := time.Date(2026, 12, 23, 6, 5, 0, 0, time.UTC)
	parse := func(raw string) agyUsageAnswer {
		t.Helper()
		var answer agyUsageAnswer
		if err := json.Unmarshal([]byte(raw), &answer); err != nil {
			t.Fatal(err)
		}
		return answer
	}
	home := t.TempDir()

	// Exhausted gemini-5h pauses until its reset_time.
	exhausted := parse(`{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","remaining_fraction":0.48,"reset_time":"2026-12-29T02:14:09Z"},{"id":"gemini-5h","remaining_fraction":0,"reset_time":"2026-12-23T08:00:01Z"}]},{"name":"Claude and GPT models","buckets":[{"id":"3p-5h","remaining_fraction":1}]}]}}}`)
	want := time.Date(2026, 12, 23, 8, 0, 1, 0, time.UTC)
	if got := agyUsageQuotaPause(exhausted, home, now); !got.Equal(want) {
		t.Fatalf("exhausted gemini-5h = %v, want %v", got, want)
	}

	// Exhausted third-party bucket does not pause agy (which runs Gemini only).
	thirdPartyOnly := parse(`{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","remaining_fraction":0.5,"reset_time":"2026-12-23T08:00:01Z"}]},{"name":"Claude and GPT models","buckets":[{"id":"3p-5h","remaining_fraction":0,"reset_time":"2026-12-23T09:00:00Z"}]}]}}}`)
	if got := agyUsageQuotaPause(thirdPartyOnly, home, now); !got.IsZero() {
		t.Fatalf("3p exhaustion paused agy: %v", got)
	}

	// Both gemini-5h and gemini-weekly exhausted: wait for the later reset.
	both := parse(`{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","remaining_fraction":0,"reset_time":"2026-12-29T02:14:09Z"},{"id":"gemini-5h","remaining_fraction":0,"reset_time":"2026-12-23T08:00:01Z"}]}]}}}`)
	wantWeekly := time.Date(2026, 12, 29, 2, 14, 9, 0, time.UTC)
	if got := agyUsageQuotaPause(both, home, now); !got.Equal(wantWeekly) {
		t.Fatalf("both exhausted = %v, want %v", got, wantWeekly)
	}

	// useG1Credits enabled skips pre-emptive pausing from `agy usage`.
	agyDir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(agyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agyDir, "settings.json"), []byte(`{"useG1Credits":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := agyUsageQuotaPause(exhausted, home, now); !got.IsZero() {
		t.Fatalf("useG1Credits enabled still paused agy: %v", got)
	}
}

// A review that hits agy's quota pauses only agy until the reported reset
// time; claude keeps taking tasks, and agy resumes once the window resets.
func TestAgyReviewQuotaErrorPausesOnlyAgy(t *testing.T) {
	cleanAgyEnvironment(t)
	agy, dir := fakeAgyCLI(t)
	failed := `{"event":"result","result":{"conversation_id":"` + fakeAgyConversation + `","status":"ERROR","error":"Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 1h58m52s.","num_turns":0}}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "review"), []byte(failed), 0o644); err != nil {
		t.Fatal(err)
	}
	w := &reviewWorker{agy: agy, claude: "/opt/claude-is-never-run"}
	result := reviewAgy(t, w)
	if result.Outcome != beewire.AgentReviewFailed || !strings.Contains(result.Error, "Individual quota reached") {
		t.Fatalf("result: %+v", result)
	}
	if executors := w.executors(); !slices.Equal(executors, []string{beewire.AgentReviewClaude}) {
		t.Fatalf("executors while agy paused = %v, want [claude]", executors)
	}
	if why := w.agyLimitedReason(); !strings.Contains(why, "usage limit until") {
		t.Fatalf("agyLimitedReason = %q", why)
	}
	snap := w.snapshot()
	if snap.PausedUntil != nil {
		t.Fatalf("claude top-level PausedUntil set by agy pause: %v", snap.PausedUntil)
	}
	var agySnap *controlReviewExecutor
	for i := range snap.Executors {
		if snap.Executors[i].Executor == beewire.AgentReviewAgy {
			agySnap = &snap.Executors[i]
		}
	}
	if agySnap == nil || agySnap.PausedUntil == nil || time.Until(*agySnap.PausedUntil) < time.Hour+50*time.Minute {
		t.Fatalf("agy snapshot PausedUntil = %+v", agySnap)
	}
	if agySnap.State != reviewExecutorNotReady || !strings.Contains(agySnap.Reason, "usage limit until") {
		t.Fatalf("paused agy snapshot state/reason = %+v", agySnap)
	}
	w.mu.Lock()
	w.agyPausedUntil = time.Now().Add(-time.Second)
	w.mu.Unlock()
	if executors := w.executors(); !slices.Equal(executors, []string{beewire.AgentReviewAgy, beewire.AgentReviewClaude}) {
		t.Fatalf("executors after reset = %v", executors)
	}
}

// refreshAgy reads an exhausted Gemini bucket from `agy usage` and pauses
// agy until reset_time before claiming any review tasks.
func TestRefreshAgyPausesWhenUsageReportsExhaustedGeminiQuota(t *testing.T) {
	cleanAgyEnvironment(t)
	dir := t.TempDir()
	agy := filepath.Join(dir, "agy")
	resetAt := time.Now().UTC().Add(90 * time.Minute).Truncate(time.Second)
	usageJSON := `{"conversation_id":"","status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","remaining_fraction":0,"reset_time":"` + resetAt.Format(time.RFC3339) + `"}]}]}}}`
	body := `#!/bin/sh
case "$1" in
--version) echo 1.6.3; exit 0;;
usage) echo '` + usageJSON + `'; exit 0;;
conversations) exit 0;;
esac
cat > /dev/null
echo '{"event":"init","conversation_id":"` + fakeAgyConversation + `"}'
exit 0
`
	if err := os.WriteFile(agy, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	w := &reviewWorker{agy: agy, claude: "/opt/claude-is-never-run"}
	w.refreshAgy(context.Background())
	if executors := w.executors(); !slices.Equal(executors, []string{beewire.AgentReviewClaude}) {
		t.Fatalf("executors while agy usage exhausted = %v, want [claude]", executors)
	}
	if why := w.agyLimitedReason(); !strings.Contains(why, resetAt.Format(time.RFC3339)) {
		t.Fatalf("agyLimitedReason = %q, want reset at %s", why, resetAt.Format(time.RFC3339))
	}

	// Enabling AI credits revokes the proactive usage pause on the next due refresh.
	home := filepath.Join(dir, "home")
	settingsDir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(settingsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(settingsDir, "settings.json"), []byte(`{"useG1Credits":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	w.mu.Lock()
	w.agyQuotaChecked = time.Now().Add(-agyQuotaRefreshInterval - time.Second)
	w.mu.Unlock()
	w.refreshAgyQuota(context.Background())
	if why := w.agyLimitedReason(); why != "" {
		t.Fatalf("proactive usage pause was not cleared after useG1Credits enabled: %q", why)
	}
	if executors := w.executors(); !slices.Equal(executors, []string{beewire.AgentReviewAgy, beewire.AgentReviewClaude}) {
		t.Fatalf("executors after clearing proactive pause = %v", executors)
	}
}

func TestRefreshAgyFallbackExpirySignOutAndNullFraction(t *testing.T) {
	cleanAgyEnvironment(t)
	dir := t.TempDir()
	modeFile := filepath.Join(dir, "mode")
	agy := filepath.Join(dir, "agy")
	script := `#!/bin/sh
case "$1" in
--version) echo 1.6.3; exit 0;;
usage)
  mode=$(cat "` + modeFile + `")
  case "$mode" in
  exhausted-no-reset)
    echo '{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","remaining_fraction":0,"reset_time":""}]}]}}}'
    ;;
  partial-recovery)
    echo '{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","remaining_fraction":0.8,"reset_time":"2099-01-01T00:00:00Z"},{"id":"gemini-weekly","reset_time":"2099-01-02T00:00:00Z"}]}]}}}'
    ;;
  empty-success)
    echo '{"status":"SUCCESS","response":"ok"}'
    ;;
  signed-out)
    echo '{"status":"ERROR","error":"You are not logged into Antigravity."}'
    ;;
  esac
  exit 0
  ;;
conversations) exit 0;;
esac
cat > /dev/null
echo '{"event":"init","conversation_id":"` + fakeAgyConversation + `"}'
exit 0
`
	if err := os.WriteFile(agy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modeFile, []byte("exhausted-no-reset"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Exhausted bucket with missing reset_time sets a fallback pause that remains ineligible
	// even after its deadline until refreshAgy rechecks usage.
	w := &reviewWorker{agy: agy, claude: "/opt/claude-is-never-run"}
	w.refreshAgy(context.Background())
	if why := w.agyLimitedReason(); why == "" {
		t.Fatal("expected fallback pause after exhausted bucket without reset_time")
	}
	w.mu.Lock()
	w.agyUsagePauses["gemini-5h"] = agyBucketPause{until: time.Now().Add(-time.Second), fallback: true}
	w.agyChecked = time.Now()
	w.mu.Unlock()
	if executors := w.executors(); slices.Contains(executors, beewire.AgentReviewAgy) {
		t.Fatalf("agy offered across expired fallback before recheck: %v", executors)
	}
	w.refreshAgyQuota(context.Background())
	if why := w.agyLimitedReason(); !strings.Contains(why, "usage limit until") {
		t.Fatalf("expired fallback pause was not extended while quota remained exhausted: %q", why)
	}

	// Partial recovery (5h positive, weekly null) does NOT clear an unexpired weekly pause.
	if err := os.WriteFile(modeFile, []byte("partial-recovery"), 0o600); err != nil {
		t.Fatal(err)
	}
	weeklyReset := time.Now().Add(24 * time.Hour).Truncate(time.Second)
	w.mu.Lock()
	w.agyUsagePauses = map[string]agyBucketPause{
		"gemini-5h":     {until: time.Now().Add(time.Hour)},
		"gemini-weekly": {until: weeklyReset},
	}
	w.agyQuotaChecked = time.Now().Add(-agyQuotaRefreshInterval - time.Second)
	w.mu.Unlock()
	w.refreshAgyQuota(context.Background())
	if why := w.agyLimitedReason(); !strings.Contains(why, weeklyReset.UTC().Format(time.RFC3339)) {
		t.Fatalf("partial recovery cleared weekly pause: %q", why)
	}

	// Bounded per-bucket fallback renewals: even when another healthy bucket is reported,
	// an unobserved expired fallback renews once then releases for runtime probe.
	if err := os.WriteFile(modeFile, []byte("partial-recovery"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.agyUsagePauses = map[string]agyBucketPause{"gemini-weekly": {until: time.Now().Add(-time.Second), fallback: true}}
	w.agyQuotaChecked = time.Now()
	w.mu.Unlock()
	w.refreshAgyQuota(context.Background())
	if why := w.agyLimitedReason(); !strings.Contains(why, "usage limit until") {
		t.Fatalf("first unobserved fallback recheck should renew once, got %q", why)
	}
	w.mu.Lock()
	p := w.agyUsagePauses["gemini-weekly"]
	p.until = time.Now().Add(-time.Second)
	w.agyUsagePauses["gemini-weekly"] = p
	w.agyQuotaChecked = time.Now()
	w.mu.Unlock()
	w.refreshAgyQuota(context.Background())
	if why := w.agyLimitedReason(); why != "" {
		t.Fatalf("second unobserved fallback recheck should release for runtime probe, got %q", why)
	}

	// Confirmed sign-out during proactive pause marks agy unready via agyBroke.
	if err := os.WriteFile(modeFile, []byte("signed-out"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.agyUsagePauses = map[string]agyBucketPause{"gemini-5h": {until: time.Now().Add(time.Hour)}}
	w.agyQuotaChecked = time.Now().Add(-agyQuotaRefreshInterval - time.Second)
	w.mu.Unlock()
	w.refreshAgyQuota(context.Background())
	if why := w.agyNotReady(); !strings.Contains(why, "You are not logged into Antigravity") {
		t.Fatalf("sign-out during proactive pause did not mark agy unready: %q", why)
	}
}

func TestReviewReadinessLiveReadyWorkerKeepsExplicitQuotaDistinctFromFallback(t *testing.T) {
	cleanAgyEnvironment(t)
	dir, err := os.MkdirTemp("", "bee-rdy-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	modeFile := filepath.Join(dir, "mode")
	agy := filepath.Join(dir, "agy")
	explicitReset := time.Now().UTC().Add(45 * time.Minute).Truncate(time.Second)
	script := `#!/bin/sh
case "$1" in
--version) echo 1.6.3; exit 0;;
usage)
  mode=$(cat "` + modeFile + `")
  case "$mode" in
  explicit)
    echo '{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","remaining_fraction":0,"reset_time":"` + explicitReset.Format(time.RFC3339) + `"}]}]}}}'
    ;;
  fallback)
    echo '{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","remaining_fraction":0,"reset_time":""}]}]}}}'
    ;;
  esac
  exit 0
  ;;
conversations) exit 0;;
esac
cat > /dev/null
echo '{"event":"init","conversation_id":"` + fakeAgyConversation + `"}'
exit 0
`
	if err := os.WriteFile(agy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEE_AGY_BIN", agy)
	t.Setenv("BEE_CLAUDE_BIN", filepath.Join(dir, "missing-claude"))

	cfgPath := filepath.Join(dir, "bee.json")
	ln, err := listenControl(controlSocketPath(cfgPath))
	if err != nil {
		t.Fatalf("listenControl: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(controlReview{
			Executors: []controlReviewExecutor{{Executor: beewire.AgentReviewAgy, State: reviewExecutorReady}},
		})
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	findAgy := func(list []reviewReadiness) reviewReadiness {
		t.Helper()
		for _, r := range list {
			if r.Executor == beewire.AgentReviewAgy {
				return r
			}
		}
		t.Fatalf("agy readiness missing: %+v", list)
		return reviewReadiness{}
	}

	// Explicit reset time from local `agy usage` is surfaced as a local quota warning
	// rather than being erased or claiming the live worker is already paused.
	if err := os.WriteFile(modeFile, []byte("explicit"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := findAgy(reviewReadinessOf(context.Background(), "", cfgPath))
	if !got.PausedUntil.IsZero() {
		t.Fatalf("live ready worker should not report PausedUntil: %v", got.PausedUntil)
	}
	if !got.QuotaExhausted || !got.QuotaExhaustedUntil.Equal(explicitReset) {
		t.Fatalf("QuotaExhausted=%v QuotaExhaustedUntil=%v, want true / %v", got.QuotaExhausted, got.QuotaExhaustedUntil, explicitReset)
	}

	// Synthetic fallback deadline is not invented as a live pause, but the local
	// exhaustion warning (with unknown reset time) is preserved.
	if err := os.WriteFile(modeFile, []byte("fallback"), 0o600); err != nil {
		t.Fatal(err)
	}
	got = findAgy(reviewReadinessOf(context.Background(), "", cfgPath))
	if !got.PausedUntil.IsZero() || !got.QuotaExhausted || !got.QuotaExhaustedUntil.IsZero() {
		t.Fatalf("fallback exhaustion when live worker is ready: %+v", got)
	}

	// Malformed optional quota metadata in `agy usage` must not break SUCCESS
	// sign-in recognition or sibling Gemini bucket parsing.
	if err := os.WriteFile(agy, []byte(`#!/bin/sh
case "$1" in
--version) echo 1.6.3; exit 0;;
usage)
  echo '{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Claude and GPT models","buckets":[{"id":"3p-5h","remaining_fraction":"bad"}]},{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0.25,"reset_time":"2099-01-01T00:00:00Z"}]}]}}}'
  exit 0;;
esac
exit 0
`), 0o755); err != nil {
		t.Fatal(err)
	}
	res := agySignIn(context.Background(), agy, "")
	if res.problem.Why != "" || !res.confirmed {
		t.Fatalf("malformed sibling bucket invalidated sign-in: %+v", res)
	}
	if len(res.windows) != 1 || res.windows[0].UsedPercent == nil || *res.windows[0].UsedPercent != 75 {
		t.Fatalf("valid Gemini bucket lost beside malformed sibling: %+v", res.windows)
	}
}
