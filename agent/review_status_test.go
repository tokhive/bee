//go:build darwin || linux

package bee

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
)

// statusHive answers the review switch, and takes status reports with the
// status code it is set to.
type statusHive struct {
	*httptest.Server
	mu      sync.Mutex
	enabled bool
	code    int
	reports []beewire.AgentReviewStatusReport
}

func newStatusHive(t *testing.T) *statusHive {
	h := &statusHive{enabled: true, code: http.StatusOK}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/bee/agent-review/status" {
			_ = json.NewEncoder(w).Encode(beewire.AgentReviewSwitch{Enabled: h.enabled})
			return
		}
		var report beewire.AgentReviewStatusReport
		if err := json.NewDecoder(r.Body).Decode(&report); err != nil || !report.Valid() {
			t.Errorf("invalid report %+v: %v", report, err)
		}
		h.reports = append(h.reports, report)
		w.WriteHeader(h.code)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *statusHive) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.reports)
}

func statusWorker(t *testing.T, hive *statusHive) *reviewWorker {
	cleanAgyEnvironment(t)
	return &reviewWorker{state: localState{Hive: hive.URL, Credential: "bee_test"}, client: httpClient(), claude: "/opt/claude-is-never-run", version: "2.1.400", running: map[string]*reviewActive{}}
}

func (w *reviewWorker) reportAndWait() {
	w.reportStatus(context.Background())
	w.workers.Wait()
}

func quotaWindow(seconds, used int, reset time.Time) beewire.QuotaWindow {
	return beewire.QuotaWindow{Seconds: seconds, UsedPercent: &used, ResetAt: reset.UTC()}
}

func executorStatus(t *testing.T, w *reviewWorker, executor string) beewire.AgentReviewExecutorStatus {
	t.Helper()
	for _, e := range w.statusReport().Executors {
		if e.Executor == executor {
			return e
		}
	}
	t.Fatalf("no %s in the report", executor)
	return beewire.AgentReviewExecutorStatus{}
}

func TestReviewStatusIsSentOnlyWhenConfirmedAndChanged(t *testing.T) {
	hive := newStatusHive(t)
	w := statusWorker(t, hive)
	w.enabled = true
	w.reportAndWait()
	if hive.count() != 0 {
		t.Fatal("reported before Hive answered the switch")
	}
	w.switchOn(context.Background())
	w.reportAndWait()
	w.reportAndWait()
	if hive.count() != 1 {
		t.Fatalf("unchanged reports = %d, want 1", hive.count())
	}
	w.limited(time.Now().Add(time.Hour))
	w.reportAndWait()
	if hive.count() != 2 || hive.reports[1].Executors[0].State != beewire.AgentReviewStatePaused {
		t.Fatalf("a pause was not reported: %d", hive.count())
	}
	w.reporting.next = time.Time{}
	w.reportAndWait()
	if hive.count() != 3 {
		t.Fatal("the report was not repeated when due")
	}
	w.enabled = false
	w.reporting.next = time.Time{}
	w.reportAndWait()
	if hive.count() != 3 {
		t.Fatal("reported with the switch off")
	}
}

func TestReviewStatusFailureWaits(t *testing.T) {
	for code, wait := range map[int]time.Duration{http.StatusNotFound: reviewStatusUnsupported, http.StatusTooManyRequests: reviewStatusInterval} {
		hive := newStatusHive(t)
		hive.code = code
		w := statusWorker(t, hive)
		w.switchOn(context.Background())
		w.reportAndWait()
		// A change does not hurry a Hive that refused.
		w.limited(time.Now().Add(time.Hour))
		w.reportAndWait()
		if hive.count() != 1 {
			t.Fatalf("%d: reports = %d, want 1", code, hive.count())
		}
		if left := time.Until(w.reporting.next); left < wait-time.Minute || left > wait {
			t.Fatalf("%d: next in %s, want %s", code, left, wait)
		}
	}
}

// A slow Hive must not hold up claims.
func TestReviewStatusDoesNotBlockTheCaller(t *testing.T) {
	release := make(chan struct{})
	hive := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer hive.Close()
	cleanAgyEnvironment(t)
	w := &reviewWorker{state: localState{Hive: hive.URL, Credential: "bee_test"}, client: httpClient(), claude: "/opt/claude-is-never-run", enabled: true}
	w.confirmPairing(w.state, true)
	done := make(chan struct{})
	go func() {
		w.reportStatus(context.Background())
		w.reportStatus(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("reportStatus waited for Hive")
	}
	close(release)
	w.workers.Wait()
}

func TestReviewStatusStartsOverForANewPairing(t *testing.T) {
	first, second := newStatusHive(t), newStatusHive(t)
	second.enabled = false
	w := statusWorker(t, first)
	w.switchOn(context.Background())
	w.agyChecked = time.Now()
	w.observeQuota(beewire.AgentReviewClaude, []beewire.QuotaWindow{quotaWindow(18000, 40, time.Now().Add(time.Hour))}, time.Now(), true)
	w.reportAndWait()

	// The loop is already running here, so start only moves the pairing.
	live, stop := context.WithCancel(context.Background())
	defer stop()
	w.loop = live
	w.start(live, localState{Hive: second.URL, Credential: "bee_other"})
	w.reportAndWait()
	if second.count() != 0 {
		t.Fatal("reported to a new pairing before it answered the switch")
	}
	if len(w.reporting.quota) != 0 || !w.agyChecked.IsZero() {
		t.Fatal("the old pairing's observations were kept")
	}
	// The supply may still hand over what it read before the new pairing.
	w.observeQuota(beewire.AgentReviewClaude, []beewire.QuotaWindow{quotaWindow(18000, 40, time.Now().Add(time.Hour))}, time.Now().Add(-time.Minute), true)
	if len(w.reporting.quota) != 0 {
		t.Fatal("took an observation from before the pairing")
	}
	// Nor does a late answer for the old pairing confirm the new one.
	w.confirmPairing(localState{Hive: first.URL, Credential: "bee_test"}, true)
	if w.reporting.confirmed != "" {
		t.Fatal("the old pairing confirmed the new one")
	}
	if w.switchOn(live) {
		t.Fatal("the new pairing's switch was not read")
	}
	w.reportAndWait()
	if second.count() != 0 {
		t.Fatal("reported to a new pairing with reviews off")
	}
	// Nor on a late "on" from the old pairing's Hive.
	w.confirmPairing(localState{Hive: first.URL, Credential: "bee_test"}, true)
	w.heard(true)
	w.reportAndWait()
	if second.count() != 0 {
		t.Fatal("the old pairing's answer had reports sent to the new one")
	}
	// Its own "on" starts them.
	w.confirmPairing(w.device(), true)
	w.reportAndWait()
	if second.count() != 1 {
		t.Fatal("not reported once the new pairing was on")
	}

	// Reconnecting with the same pairing keeps what was seen.
	w.observeQuota(beewire.AgentReviewClaude, []beewire.QuotaWindow{quotaWindow(18000, 40, time.Now().Add(time.Hour))}, time.Now(), true)
	w.start(live, w.device())
	if len(w.reporting.quota) != 1 {
		t.Fatal("a reconnect dropped the observations")
	}
}

func TestReviewStatusQuotaMergesByObservationTime(t *testing.T) {
	w := statusWorker(t, newStatusHive(t))
	now := time.Now()
	reset := now.Add(time.Hour)
	five, week := 18000, 604800
	w.observeQuota(beewire.AgentReviewClaude, []beewire.QuotaWindow{quotaWindow(five, 100, reset)}, now, false)
	// A supply snapshot read before the event adds the week and leaves the
	// newer five-hour window.
	w.observeQuota(beewire.AgentReviewClaude, []beewire.QuotaWindow{quotaWindow(five, 60, reset), quotaWindow(week, 30, reset)}, now.Add(-time.Minute), true)
	got := executorStatus(t, w, beewire.AgentReviewClaude)
	if len(got.Windows) != 2 || *got.Windows[0].UsedPercent != 100 || *got.Windows[1].UsedPercent != 30 || !got.ObservedAt.Equal(now.Add(-time.Minute)) {
		t.Fatalf("merged = %+v", got)
	}
	// A newer whole answer replaces everything.
	w.observeQuota(beewire.AgentReviewClaude, []beewire.QuotaWindow{quotaWindow(week, 31, reset)}, now.Add(time.Minute), true)
	if got = executorStatus(t, w, beewire.AgentReviewClaude); len(got.Windows) != 1 || *got.Windows[0].UsedPercent != 31 {
		t.Fatalf("replaced = %+v", got.Windows)
	}
	// A window that reset is not reported.
	w.observeQuota(beewire.AgentReviewClaude, []beewire.QuotaWindow{quotaWindow(week, 31, now.Add(-time.Second))}, now.Add(2*time.Minute), true)
	if got = executorStatus(t, w, beewire.AgentReviewClaude); got.Windows != nil || got.ObservedAt != nil {
		t.Fatalf("expired = %+v", got)
	}
}

// The reasons Hive gets are fixed texts; what agy printed stays here.
func TestReviewStatusStatesAndReasons(t *testing.T) {
	w := statusWorker(t, newStatusHive(t))
	if got := executorStatus(t, w, beewire.AgentReviewAgy); got.State != beewire.AgentReviewStateMissing {
		t.Fatalf("no agy = %+v", got)
	}
	w.agy = "/opt/agy-is-never-run"
	if got := executorStatus(t, w, beewire.AgentReviewAgy); got.State != beewire.AgentReviewStateUnchecked {
		t.Fatalf("unchecked = %+v", got)
	}
	const secret = "/home/someone/private someone@example.com"
	w.observeQuota(beewire.AgentReviewAgy, []beewire.QuotaWindow{quotaWindow(18000, 5, time.Now().Add(time.Hour))}, time.Now(), true)
	for _, problem := range []agyProblem{agyNotSignedIn(secret), agyNoSandbox(secret)} {
		w.agyBroke(problem)
		w.agyLimited(time.Now().Add(time.Hour))
		got := executorStatus(t, w, beewire.AgentReviewAgy)
		if got.State != beewire.AgentReviewStateNotReady || got.Reason == "" || got.Fix == "" || got.Windows != nil {
			t.Fatalf("%s = %+v", problem.Why, got)
		}
		if raw, _ := json.Marshal(got); strings.Contains(string(raw), "someone") {
			t.Fatalf("local detail reported: %s", raw)
		}
	}
	w.agyUnready = agyProblem{}
	w.observeQuota(beewire.AgentReviewAgy, []beewire.QuotaWindow{quotaWindow(18000, 5, time.Now().Add(time.Hour))}, time.Now(), true)
	if got := executorStatus(t, w, beewire.AgentReviewAgy); got.State != beewire.AgentReviewStatePaused || got.PausedUntil == nil || len(got.Windows) != 1 {
		t.Fatalf("paused = %+v", got)
	}
	w.refuse(beewire.AgentReviewClaude, secret)
	if got := executorStatus(t, w, beewire.AgentReviewClaude); got.State != beewire.AgentReviewStateBlocked || strings.Contains(got.Reason, "someone") {
		t.Fatalf("blocked = %+v", got)
	}
}

func TestClaudeEventWindow(t *testing.T) {
	reset := time.Now().Add(time.Hour).Unix()
	for _, c := range []struct {
		info *reviewRateLimit
		used int
		ok   bool
	}{
		{&reviewRateLimit{Status: "allowed", RateLimitType: "five_hour", ResetsAt: reset, Utilization: json.RawMessage(`0.29`)}, 29, true},
		{&reviewRateLimit{Status: "allowed_warning", RateLimitType: "seven_day", ResetsAt: reset, Utilization: json.RawMessage(`0.996`)}, 99, true},
		{&reviewRateLimit{Status: "allowed", RateLimitType: "five_hour", ResetsAt: reset, Utilization: json.RawMessage(`"high"`)}, 0, false},
		{&reviewRateLimit{Status: "allowed", RateLimitType: "five_hour", ResetsAt: reset, Utilization: json.RawMessage(`29`)}, 0, false},
		{&reviewRateLimit{Status: "rejected", RateLimitType: "seven_day_opus", ResetsAt: reset}, 100, true},
		{&reviewRateLimit{Status: "allowed", RateLimitType: "five_hour", ResetsAt: reset}, 0, false},
		{&reviewRateLimit{Status: "rejected", RateLimitType: "overage", ResetsAt: reset}, 0, false},
		{nil, 0, false},
	} {
		window, ok := claudeEventWindow(c.info)
		if ok != c.ok || ok && *window.UsedPercent != c.used {
			t.Errorf("%+v = %+v %v", c.info, window, ok)
		}
	}
}

func TestAgyUsageWindows(t *testing.T) {
	now := time.Now()
	soon, past := now.Add(time.Hour).UTC().Format(time.RFC3339), now.Add(-time.Hour).UTC().Format(time.RFC3339)
	var answer agyUsageAnswer
	raw := `{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[
		{"id":"gemini-5h","remaining_fraction":0.004,"reset_time":"` + soon + `"},
		{"id":"gemini-weekly","window":"weekly","remaining_fraction":0,"reset_time":"` + soon + `"},
		{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.9,"reset_time":"` + soon + `"},
		{"id":"gemini-flash-5h","remaining_fraction":0.71,"reset_time":"` + soon + `"},
		{"id":"gemini-pro-5h","remaining_fraction":0.5,"reset_time":"` + past + `"},
		{"id":"gemini-pro-5h","remaining_fraction":0.8,"reset_time":"` + soon + `"},
		{"id":"gemini-old-5h","remaining_fraction":0.5,"reset_time":"` + past + `"},
		{"id":"gemini-lite-5h","reset_time":"` + soon + `"}]},
		{"name":"Claude","buckets":[{"id":"claude-5h","remaining_fraction":0.5,"reset_time":"` + soon + `"}]}]}}}`
	if err := json.Unmarshal([]byte(raw), &answer); err != nil {
		t.Fatal(err)
	}
	got := map[reviewQuotaKey]int{}
	for _, window := range agyUsageWindows(answer, now) {
		if window.Scope == "old" && !window.ResetAt.IsZero() {
			t.Errorf("a past reset was kept: %+v", window)
		}
		got[reviewQuotaKey{window.Seconds, window.Scope}] = *window.UsedPercent
	}
	want := map[reviewQuotaKey]int{{18000, ""}: 99, {604800, ""}: 100, {18000, "flash"}: 29, {18000, "pro"}: 20, {18000, "old"}: 50}
	if len(got) != len(want) {
		t.Fatalf("windows = %v", got)
	}
	for key, used := range want {
		if got[key] != used {
			t.Errorf("%v = %d, want %d", key, got[key], used)
		}
	}
}

// The check agy goes through before it takes tasks is where its windows come
// from.
func TestRefreshAgyRecordsUsageForTheReport(t *testing.T) {
	w := statusWorker(t, newStatusHive(t))
	w.agy = filepath.Join(t.TempDir(), "agy")
	reset := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	body := `#!/bin/sh
case "$1" in
--version) echo 1.6.3; exit 0;;
usage) echo '{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","remaining_fraction":0.25,"reset_time":"` + reset + `"}]}]}}}'; exit 0;;
conversations) exit 0;;
esac
cat > /dev/null
echo '{"event":"init","conversation_id":"` + fakeAgyConversation + `"}'
`
	if err := os.WriteFile(w.agy, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	w.refreshAgy(context.Background())
	got := executorStatus(t, w, beewire.AgentReviewAgy)
	if got.State != beewire.AgentReviewStateReady || len(got.Windows) != 1 || *got.Windows[0].UsedPercent != 75 {
		t.Fatalf("agy = %+v", got)
	}
	// The reading dates from the answer, not from the sandbox check after it.
	if !got.ObservedAt.Before(w.agyChecked) {
		t.Fatalf("observed at %v, checked at %v", got.ObservedAt, w.agyChecked)
	}
	// Signed out, it may come back with another account.
	w.agyBroke(agyNotSignedIn(""))
	w.agyUnready = agyProblem{}
	if got = executorStatus(t, w, beewire.AgentReviewAgy); got.Windows != nil {
		t.Fatalf("windows outlived the sign-in: %+v", got.Windows)
	}
}

// A bucket the answer says nothing of keeps its window; one that answers
// without a coming reset loses it.
func TestAgyPartialUsageUpdatesOnlyItsBuckets(t *testing.T) {
	w := statusWorker(t, newStatusHive(t))
	w.agy, w.agyChecked = "/opt/agy-is-never-run", time.Now()
	soon := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	observe := func(buckets string) []beewire.QuotaWindow {
		t.Helper()
		var answer agyUsageAnswer
		if err := json.Unmarshal([]byte(`{"command":{"data":{"groups":[{"buckets":[`+buckets+`]}]}}}`), &answer); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		w.observeQuota(beewire.AgentReviewAgy, agyUsageWindows(answer, now), now, false)
		return executorStatus(t, w, beewire.AgentReviewAgy).Windows
	}
	observe(`{"id":"gemini-5h","remaining_fraction":0,"reset_time":"` + soon + `"},{"id":"gemini-weekly","remaining_fraction":0,"reset_time":"` + soon + `"}`)
	if got := observe(`{"id":"gemini-5h","remaining_fraction":1,"reset_time":"` + soon + `"},{"id":"gemini-weekly","reset_time":"` + soon + `"}`); len(got) != 2 || *got[0].UsedPercent != 0 || *got[1].UsedPercent != 100 {
		t.Fatalf("partial = %+v", got)
	}
	if got := observe(`{"id":"gemini-weekly","remaining_fraction":1}`); len(got) != 1 || got[0].Seconds != 18000 {
		t.Fatalf("recovered without a reset = %+v", got)
	}
}

func TestSupplyQuotaOnlyFromTheSignInReviewsUse(t *testing.T) {
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	other := t.TempDir()
	at := time.Now().Add(-time.Minute)
	snapshot := beewire.Capabilities{Status: "ready", ObservedAt: time.Now(), Windows: []beewire.QuotaWindow{quotaWindow(18000, 40, time.Now().Add(time.Hour))}}
	seen := func(source *claudeSource, snapshot beewire.Capabilities) *time.Time {
		w := statusWorker(t, newStatusHive(t))
		source.capabilities.cachedAt = at
		w.observeSupplyQuota(source, snapshot)
		return executorStatus(t, w, beewire.AgentReviewClaude).ObservedAt
	}
	if got := seen(&claudeSource{Store: defaultClaudeStore()}, snapshot); got == nil || !got.Equal(at) {
		t.Fatalf("own sign-in observed at %v, want %v", got, at)
	}
	if seen(&claudeSource{Store: defaultClaudeStore(), ConfigDir: &other}, snapshot) != nil {
		t.Fatal("took another directory's account")
	}
	if seen(&claudeSource{Store: "other"}, snapshot) != nil {
		t.Fatal("took another store's account")
	}
	limited := snapshot
	limited.Status = "rate_limited"
	if seen(&claudeSource{Store: defaultClaudeStore()}, limited) != nil {
		t.Fatal("took a refused query")
	}
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "test")
	if seen(&claudeSource{Store: defaultClaudeStore()}, snapshot) != nil {
		t.Fatal("took the stored account though a token replaces it")
	}
	(*reviewWorker)(nil).observeSupplyQuota(&claudeSource{}, snapshot)
}
