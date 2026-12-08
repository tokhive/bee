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
