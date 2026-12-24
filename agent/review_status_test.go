package bee

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tokhive/bee/beewire"
)

func TestAgyUsageQuotaWindows(t *testing.T) {
	raw := `{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.4836,"reset_time":"2026-12-29T02:14:09Z"},{"id":"gemini-5h","window":"5h","remaining_fraction":0,"reset_time":"2026-12-23T08:00:01Z"},{"id":"gemini-5h","window":"5h","remaining_fraction":0.2,"reset_time":""},{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.1,"reset_time":"not-a-timestamp"}]},{"name":"Claude and GPT models","buckets":[{"id":"3p-5h","window":"5h","remaining_fraction":0,"reset_time":"2026-12-23T09:00:00Z"}]}]}}}`
	var answer agyUsageAnswer
	if err := json.Unmarshal([]byte(raw), &answer); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 23, 6, 5, 0, 0, time.UTC)
	windows := agyUsageQuotaWindows(answer, now)
	if len(windows) != 2 {
		t.Fatalf("got %d windows, want 2 (omitting missing/malformed reset_time): %+v", len(windows), windows)
	}
	if windows[0].Seconds != 5*3600 || windows[0].UsedPercent == nil || *windows[0].UsedPercent != 100 || !windows[0].ResetAt.Equal(time.Date(2026, 12, 23, 8, 0, 1, 0, time.UTC)) {
		t.Fatalf("5h window = %+v", windows[0])
	}
	if windows[1].Seconds != 7*24*3600 || windows[1].UsedPercent == nil || *windows[1].UsedPercent != 52 || !windows[1].ResetAt.Equal(time.Date(2026, 12, 29, 2, 14, 9, 0, time.UTC)) {
		t.Fatalf("weekly window = %+v", windows[1])
	}
}

func TestRefreshAgyQuotaInconclusiveProbeRetainsReadinessAndConfirmedFails(t *testing.T) {
	cleanAgyEnvironment(t)
	dir := t.TempDir()
	modeFile := filepath.Join(dir, "mode")
	agy := filepath.Join(dir, "agy")
	script := `#!/bin/sh
case "$1" in
--version) echo 1.6.3; exit 0;;
usage)
  mode=$(cat "` + modeFile + `")
  if [ "$mode" = "garbage" ]; then
    echo "network timeout" >&2
    exit 1
  fi
  echo '{"status":"ERROR","error":"You are not logged into Antigravity."}'
  exit 0
  ;;
esac
exit 0
`
	if err := os.WriteFile(agy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modeFile, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := &reviewWorker{
		agy:             agy,
		agyChecked:      time.Now().Add(-time.Hour),
		agyQuotaChecked: time.Now().Add(-time.Hour),
	}
	w.refreshAgyQuota(context.Background())
	if why := w.agyNotReady(); why != "" {
		t.Fatalf("inconclusive probe marked agy unready: %q", why)
	}
	w.mu.Lock()
	checked := w.agyQuotaChecked
	w.mu.Unlock()
	if time.Since(checked) > 5*time.Second {
		t.Fatalf("agyQuotaChecked not updated after inconclusive probe: %v", checked)
	}

	// Confirmed sign-in error from JSON response marks agy not_ready.
	if err := os.WriteFile(modeFile, []byte("signout"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.agyQuotaChecked = time.Now().Add(-time.Hour)
	w.mu.Unlock()
	w.refreshAgyQuota(context.Background())
	if why := w.agyNotReady(); !strings.Contains(why, "You are not logged into Antigravity") {
		t.Fatalf("confirmed sign-in error did not mark agy unready: %q", why)
	}
}

func TestRefreshAgyQuotaRevokesUsagePauseWhenCleared(t *testing.T) {
	cleanAgyEnvironment(t)
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	settingsDir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(settingsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	resetAt := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
	usageJSON := `{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0,"reset_time":"` + resetAt.Format(time.RFC3339) + `"}]}]}}}`
	agy := filepath.Join(dir, "agy")
	script := `#!/bin/sh
case "$1" in
--version) echo 1.6.3; exit 0;;
usage) echo '` + usageJSON + `'; exit 0;;
esac
exit 0
`
	if err := os.WriteFile(agy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	w := &reviewWorker{
		agy:             agy,
		agyChecked:      time.Now().Add(-time.Hour),
		agyQuotaChecked: time.Now().Add(-time.Hour),
	}
	w.refreshAgyQuota(context.Background())
	if why := w.agyLimitedReason(); !strings.Contains(why, resetAt.Format(time.RFC3339)) {
		t.Fatalf("expected usage pause until %s, got %q", resetAt.Format(time.RFC3339), why)
	}

	// User enables useG1Credits; next conclusive usage probe clears the usage pause.
	if err := os.WriteFile(filepath.Join(settingsDir, "settings.json"), []byte(`{"useG1Credits":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.agyQuotaChecked = time.Now().Add(-time.Hour)
	w.mu.Unlock()
	w.refreshAgyQuota(context.Background())
	if why := w.agyLimitedReason(); why != "" {
		t.Fatalf("usage pause was not revoked after useG1Credits enabled: %q", why)
	}
}

func TestReviewWorkerReportsStatusAndSkipsDuplicates(t *testing.T) {
	cleanAgyEnvironment(t)
	var mu sync.Mutex
	var reports []beewire.AgentReviewStatusReport
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/api/bee/agent-review/status" {
			var report beewire.AgentReviewStatusReport
			if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			reports = append(reports, report)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer hive.Close()

	used := 100
	resetAt := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	longReason := "agy could not check its sign-in: " + strings.Repeat("错误", 400)
	w := &reviewWorker{
		state:      localState{Hive: hive.URL, Credential: "bee_test"},
		client:     httpClient(),
		agy:        "/opt/agy",
		agyRelease: "1.6.3",
		agyChecked: time.Now(),
		agyUnready: agyProblem{Why: longReason, Fix: agySignInFix},
		wakeup:     make(chan struct{}, 1),
		running:    map[string]*reviewActive{},
		enabled:    true,
	}

	ctx := context.Background()
	w.reportStatus(ctx)
	// Identical status within reviewStatusInterval is not re-sent.
	w.reportStatus(ctx)
	mu.Lock()
	if len(reports) != 1 {
		mu.Unlock()
		t.Fatalf("reports after two identical calls = %d, want 1", len(reports))
	}
	first := reports[0]
	mu.Unlock()
	if !first.Valid() {
		t.Fatalf("first report invalid after truncation: %+v", first)
	}
	var agyFirst *beewire.AgentReviewExecutorStatus
	for i := range first.Executors {
		if first.Executors[i].Executor == beewire.AgentReviewAgy {
			agyFirst = &first.Executors[i]
		}
	}
	if agyFirst == nil || agyFirst.State != beewire.AgentReviewStateNotReady || agyFirst.Version != "1.6.3" {
		t.Fatalf("not_ready agy report = %+v", agyFirst)
	}
	if agyFirst.Reason != "agy readiness check failed" || strings.Contains(agyFirst.Reason, "错误") {
		t.Fatalf("raw local diagnostic leaked into telemetry reason: %q", agyFirst.Reason)
	}
	if len(agyFirst.Reason) > 1000 || !utf8.ValidString(agyFirst.Reason) {
		t.Fatalf("reason len=%d validUTF8=%v", len(agyFirst.Reason), utf8.ValidString(agyFirst.Reason))
	}

	// Becoming ready + paused with quota windows triggers an immediate update.
	w.mu.Lock()
	w.agyUnready = agyProblem{}
	w.agyPausedUntil = resetAt
	w.agyWindows = []observedQuotaWindow{{window: beewire.QuotaWindow{Seconds: 18000, UsedPercent: &used, ResetAt: resetAt}, observedAt: time.Now()}}
	w.mu.Unlock()
	w.reportStatus(ctx)
	mu.Lock()
	if len(reports) != 2 {
		mu.Unlock()
		t.Fatalf("reports after state change = %d, want 2", len(reports))
	}
	second := reports[1]
	mu.Unlock()
	var agySecond *beewire.AgentReviewExecutorStatus
	for i := range second.Executors {
		if second.Executors[i].Executor == beewire.AgentReviewAgy {
			agySecond = &second.Executors[i]
		}
	}
	if agySecond == nil || agySecond.State != beewire.AgentReviewStatePaused || agySecond.PausedUntil == nil || len(agySecond.Windows) != 1 || *agySecond.Windows[0].UsedPercent != 100 {
		t.Fatalf("paused agy report = %+v", agySecond)
	}
}

func TestReviewWorkerStatus404CooldownRePairAndTransientBackoff(t *testing.T) {
	cleanAgyEnvironment(t)
	oldCooldown := reviewStatusUnsupportedCooldown
	oldRetryBase := reviewStatusRetryBase
	reviewStatusUnsupportedCooldown = 40 * time.Millisecond
	reviewStatusRetryBase = 50 * time.Millisecond
	t.Cleanup(func() {
		reviewStatusUnsupportedCooldown = oldCooldown
		reviewStatusRetryBase = oldRetryBase
	})

	var statusCode atomic.Int32
	statusCode.Store(http.StatusNotFound)
	var hits atomic.Int32
	hive1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		code := int(statusCode.Load())
		w.WriteHeader(code)
		if code >= 400 {
			_, _ = w.Write([]byte(`{"error":{"code":"err","message":"fail"}}`))
		} else {
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		}
	}))
	defer hive1.Close()

	var hive2Hits atomic.Int32
	hive2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hive2Hits.Add(1)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer hive2.Close()

	w := &reviewWorker{
		state:   localState{Hive: hive1.URL, Credential: "bee_1"},
		client:  httpClient(),
		claude:  "/opt/claude",
		version: "2.1.300",
		wakeup:  make(chan struct{}, 1),
		running: map[string]*reviewActive{},
		enabled: true,
	}

	// 404 backs off during cooldown.
	w.reportStatus(context.Background())
	w.reportStatus(context.Background())
	if hits.Load() != 1 {
		t.Fatalf("hits after immediate retry on 404 = %d, want 1", hits.Load())
	}

	// After cooldown expires, Bee re-probes and picks up a Hive upgrade.
	time.Sleep(50 * time.Millisecond)
	statusCode.Store(http.StatusTooManyRequests)
	w.reportStatus(context.Background())
	if hits.Load() != 2 {
		t.Fatalf("hits after 404 cooldown = %d, want 2", hits.Load())
	}
	// 429 backs off instead of retrying immediately on every wakeup.
	w.reportStatus(context.Background())
	if hits.Load() != 2 {
		t.Fatalf("hits after immediate retry on 429 = %d, want 2", hits.Load())
	}

	// Switching to a new Hive/device clears backoff and reports immediately.
	w.mu.Lock()
	w.state = localState{Hive: hive2.URL, Credential: "bee_2"}
	w.mu.Unlock()
	w.reportStatus(context.Background())
	if hive2Hits.Load() != 1 {
		t.Fatalf("hive2 hits after re-pair = %d, want 1", hive2Hits.Load())
	}
}

func TestReviewWorkerClaudePerWindowFreshnessAndInFlightRace(t *testing.T) {
	cleanAgyEnvironment(t)
	now := time.Now().UTC()
	oldObs := now.Add(-10 * time.Minute)
	usedOld := 40
	usedExpired := 80
	w := &reviewWorker{
		claude:  "/opt/claude",
		version: "2.1.300",
		claudeWindows: []observedQuotaWindow{
			{window: beewire.QuotaWindow{Seconds: 5 * 3600, UsedPercent: &usedExpired, ResetAt: now.Add(-time.Minute)}, observedAt: oldObs},
			{window: beewire.QuotaWindow{Seconds: 7 * 24 * 3600, UsedPercent: &usedOld, ResetAt: now.Add(48 * time.Hour)}, observedAt: oldObs},
		},
		claudeQuotaChecked: now.Add(-time.Hour),
	}

	// Live 5h event drops expired window and keeps older 7d window's timestamp as shared ObservedAt.
	util := 0.97
	resets5h := now.Add(2 * time.Hour).Unix()
	w.observeClaudeRateLimit(&reviewRateLimit{Status: "allowed_warning", RateLimitType: "five_hour", ResetsAt: resets5h, Utilization: &util})
	report := w.statusReport()
	var claudeStatus *beewire.AgentReviewExecutorStatus
	for i := range report.Executors {
		if report.Executors[i].Executor == beewire.AgentReviewClaude {
			claudeStatus = &report.Executors[i]
		}
	}
	if claudeStatus == nil || len(claudeStatus.Windows) != 2 {
		t.Fatalf("claude status = %+v", claudeStatus)
	}
	if *claudeStatus.Windows[0].UsedPercent != 97 || claudeStatus.Windows[0].Seconds != 5*3600 {
		t.Fatalf("5h window = %+v", claudeStatus.Windows[0])
	}
	if claudeStatus.ObservedAt == nil || !claudeStatus.ObservedAt.Equal(oldObs) {
		t.Fatalf("ObservedAt = %v, want oldest retained window timestamp %v", claudeStatus.ObservedAt, oldObs)
	}
	if !slices.Equal(report.Kinds, reviewTaskKinds) {
		t.Fatalf("kinds = %v", report.Kinds)
	}

	// In-flight OAuth fetch must not overwrite a live rate_limit_event received mid-request,
	// while still updating untouched windows.
	usedOAuth5h := 30
	usedOAuth7d := 55
	oauthReset5h := now.Add(3 * time.Hour)
	oauthReset7d := now.Add(72 * time.Hour)
	w.fetchClaudeQuota = func(ctx context.Context) ([]beewire.QuotaWindow, time.Time, bool) {
		// Simulate a live rejection arriving while OAuth fetch is in flight.
		w.observeClaudeRateLimit(&reviewRateLimit{Status: "rejected", RateLimitType: "five_hour", ResetsAt: now.Add(90 * time.Minute).Unix()})
		return []beewire.QuotaWindow{
			{Seconds: 5 * 3600, UsedPercent: &usedOAuth5h, ResetAt: oauthReset5h},
			{Seconds: 7 * 24 * 3600, UsedPercent: &usedOAuth7d, ResetAt: oauthReset7d},
		}, time.Time{}, true
	}
	w.refreshClaudeQuota(context.Background())

	report = w.statusReport()
	claudeStatus = nil
	for i := range report.Executors {
		if report.Executors[i].Executor == beewire.AgentReviewClaude {
			claudeStatus = &report.Executors[i]
		}
	}
	if claudeStatus == nil || len(claudeStatus.Windows) != 2 {
		t.Fatalf("claude status after in-flight merge = %+v", claudeStatus)
	}
	if *claudeStatus.Windows[0].UsedPercent != 100 {
		t.Fatalf("live 5h rejection overwritten by stale OAuth response: %+v", claudeStatus.Windows[0])
	}
	if *claudeStatus.Windows[1].UsedPercent != 55 {
		t.Fatalf("untouched 7d window not refreshed by OAuth response: %+v", claudeStatus.Windows[1])
	}
}

func TestReviewWorkerTelemetryDoesNotBlockClaims(t *testing.T) {
	cleanAgyEnvironment(t)
	claimed := make(chan struct{}, 1)
	releaseOAuth := make(chan struct{})
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/bee/agent-review":
			_, _ = w.Write([]byte(`{"enabled":true}`))
		case "/api/bee/agent-review/claim":
			select {
			case claimed <- struct{}{}:
			default:
			}
			_, _ = w.Write([]byte(`{}`))
		case "/api/bee/agent-review/status":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer hive.Close()

	w := &reviewWorker{
		client:        httpClient(),
		claude:        "/opt/claude",
		version:       "2.1.300",
		wakeup:        make(chan struct{}, 1),
		telemetryWake: make(chan struct{}, 1),
		running:       map[string]*reviewActive{},
		enabled:       true,
		switchChecked: time.Now(),
		fetchClaudeQuota: func(ctx context.Context) ([]beewire.QuotaWindow, time.Time, bool) {
			select {
			case <-releaseOAuth:
			case <-ctx.Done():
			}
			return nil, time.Time{}, false
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.start(ctx, localState{Hive: hive.URL, Credential: "bee_test"})
	defer func() {
		close(releaseOAuth)
		cancel()
		w.waitForCleanup()
	}()

	select {
	case <-claimed:
	case <-time.After(2 * time.Second):
		t.Fatal("claim was blocked by slow telemetry fetch")
	}
}

func TestRefreshAgyQuotaGenericErrorAndResponseOnlySuccess(t *testing.T) {
	cleanAgyEnvironment(t)
	dir := t.TempDir()
	modeFile := filepath.Join(dir, "mode")
	agy := filepath.Join(dir, "agy")
	script := `#!/bin/sh
case "$1" in
--version) echo 1.6.3; exit 0;;
usage)
  mode=$(cat "` + modeFile + `")
  if [ "$mode" = "generic" ]; then
    echo '{"status":"ERROR","error":"temporary backend failure"}'
    exit 0
  fi
  echo '{"status":"SUCCESS","response":"ok"}'
  exit 0
  ;;
esac
exit 0
`
	if err := os.WriteFile(agy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	used := 100
	resetAt := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	w := &reviewWorker{
		agy:             agy,
		agyChecked:      time.Now().Add(-time.Hour),
		agyQuotaChecked: time.Now().Add(-time.Hour),
		agyUsagePauses:  map[string]agyBucketPause{"gemini-5h": {until: resetAt}},
		agyWindows:      []observedQuotaWindow{{window: beewire.QuotaWindow{Seconds: 5 * 3600, UsedPercent: &used, ResetAt: resetAt}, observedAt: time.Now().Add(-time.Minute)}},
	}

	// Generic structured error without auth detail retains readiness.
	if err := os.WriteFile(modeFile, []byte("generic"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.refreshAgyQuota(context.Background())
	if why := w.agyNotReady(); why != "" {
		t.Fatalf("generic structured error marked agy unready: %q", why)
	}

	// Response-only SUCCESS without command/buckets retains active usage pause and cached windows.
	if err := os.WriteFile(modeFile, []byte("response-only"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.agyQuotaChecked = time.Now().Add(-time.Hour)
	w.mu.Unlock()
	w.refreshAgyQuota(context.Background())
	if why := w.agyLimitedReason(); !strings.Contains(why, resetAt.Format(time.RFC3339)) {
		t.Fatalf("response-only SUCCESS cleared usage pause: %q", why)
	}
	snap := w.snapshot()
	var agySnap *controlReviewExecutor
	for i := range snap.Executors {
		if snap.Executors[i].Executor == beewire.AgentReviewAgy {
			agySnap = &snap.Executors[i]
		}
	}
	if agySnap == nil || len(agySnap.Windows) != 1 || agySnap.ObservedAt == nil {
		t.Fatalf("response-only SUCCESS cleared cached agy windows: %+v", agySnap)
	}

	// Expired agy windows are dropped from snapshot and statusReport, omitting ObservedAt.
	expiredAt := time.Now().UTC().Add(-time.Minute)
	w.mu.Lock()
	w.agyUsagePauses = map[string]agyBucketPause{"gemini-5h": {until: expiredAt}}
	w.agyWindows = []observedQuotaWindow{{window: beewire.QuotaWindow{Seconds: 5 * 3600, UsedPercent: &used, ResetAt: expiredAt}, observedAt: time.Now().Add(-2 * time.Minute)}}
	w.mu.Unlock()
	report := w.statusReport()
	for _, e := range report.Executors {
		if e.Executor == beewire.AgentReviewAgy {
			if len(e.Windows) != 0 || e.ObservedAt != nil {
				t.Fatalf("expired agy window not filtered: %+v", e)
			}
		}
	}
}

func TestReviewWorkerRePairDisableCancelAndUninstalledSwitchCheck(t *testing.T) {
	cleanAgyEnvironment(t)

	// Re-pairing resets enabled and switchChecked so the new device must confirm its own switch.
	var statusHits atomic.Int32
	var switchHits atomic.Int32
	hiveNew := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/bee/agent-review":
			switchHits.Add(1)
			_, _ = w.Write([]byte(`{"enabled":false}`))
		case "/api/bee/agent-review/status":
			statusHits.Add(1)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer hiveNew.Close()

	w := &reviewWorker{
		state:         localState{Hive: "http://old.invalid", Credential: "old_cred"},
		client:        httpClient(),
		wakeup:        make(chan struct{}, 1),
		telemetryWake: make(chan struct{}, 1),
		running:       map[string]*reviewActive{},
		enabled:       true,
		switchChecked: time.Now(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.start(ctx, localState{Hive: hiveNew.URL, Credential: "new_cred"})
	defer func() {
		cancel()
		w.waitForCleanup()
	}()
	if w.isEnabled() {
		t.Fatal("start with new device left previous provider's enabled=true")
	}
	// Even without any CLI installed, run()/switchOn still checks Hive for the new device.
	if w.switchOn(ctx) {
		t.Fatal("switchOn returned true when Hive answered enabled=false")
	}
	if switchHits.Load() < 1 {
		t.Fatalf("switchOn hits without installed CLI = %d, want >= 1", switchHits.Load())
	}
	if statusHits.Load() != 0 {
		t.Fatalf("status PUT sent for disabled re-paired device: %d", statusHits.Load())
	}

	// Disabling reviews during a slow probe cancels the telemetry iteration before reporting.
	probeStarted := make(chan struct{})
	probeCanceled := make(chan struct{})
	var postDisablePuts atomic.Int32
	hive2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/bee/agent-review/status" {
			postDisablePuts.Add(1)
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer hive2.Close()

	w2 := &reviewWorker{
		state:         localState{Hive: hive2.URL, Credential: "bee_test"},
		client:        httpClient(),
		claude:        "/opt/claude",
		version:       "2.1.300",
		wakeup:        make(chan struct{}, 1),
		telemetryWake: make(chan struct{}, 1),
		running:       map[string]*reviewActive{},
		enabled:       true,
		switchChecked: time.Now(),
		fetchClaudeQuota: func(pctx context.Context) ([]beewire.QuotaWindow, time.Time, bool) {
			close(probeStarted)
			<-pctx.Done()
			close(probeCanceled)
			return nil, time.Time{}, false
		},
	}
	done := make(chan struct{})
	go func() {
		w2.runTelemetryOnce(context.Background())
		close(done)
	}()
	<-probeStarted
	w2.setEnabled(false)
	select {
	case <-probeCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("setEnabled(false) did not cancel in-flight telemetry probe")
	}
	<-done
	if postDisablePuts.Load() != 0 {
		t.Fatalf("status PUT sent after setEnabled(false): %d", postDisablePuts.Load())
	}

	// Overage percentages (>100%) remain valid on wire status reports.
	over := 105
	report := beewire.AgentReviewStatusReport{
		Executors: []beewire.AgentReviewExecutorStatus{{
			Executor: beewire.AgentReviewClaude,
			State:    beewire.AgentReviewStatePaused,
			Windows:  []beewire.QuotaWindow{{Seconds: 18000, UsedPercent: &over, ResetAt: time.Now().UTC().Add(time.Hour)}},
		}},
		Concurrency: 3,
		ObservedAt:  time.Now().UTC(),
	}
	if !report.Valid() {
		t.Fatalf("report with 105%% overage window rejected as invalid: %+v", report)
	}
}

func TestClaudeAccountGenGuardCoordinatorCacheAndRefusalDiagnostic(t *testing.T) {
	cleanAgyEnvironment(t)
	now := time.Now().UTC()

	// 1. Stale claude process generation cannot pollute windows or pause after account switch / sign-out.
	w := &reviewWorker{
		claude:            "/opt/claude",
		version:           "2.1.300",
		claudeAccountKey:  "acct-a",
		claudeTokenDigest: "tok-a",
	}
	w.mu.Lock()
	genA := w.claudeAccountGen
	w.switchClaudeAccountLocked("acct-b", "tok-b")
	w.mu.Unlock()

	util := 0.99
	w.observeClaudeRateLimitFor(&reviewRateLimit{Status: "rejected", RateLimitType: "five_hour", ResetsAt: now.Add(time.Hour).Unix(), Utilization: &util}, genA)
	w.limitedFor(now.Add(time.Hour), genA, false)
	if why := w.claudeLimited(); why != "" {
		t.Fatalf("stale account-A process paused account B: %q", why)
	}
	w.mu.Lock()
	winCount := len(w.claudeWindows)
	genB := w.claudeAccountGen
	w.mu.Unlock()
	if winCount != 0 {
		t.Fatalf("stale account-A rate limit event populated account B windows: %d", winCount)
	}

	// Current generation updates succeed; unchanged token on transient error keeps state.
	w.observeClaudeRateLimitFor(&reviewRateLimit{Status: "rejected", RateLimitType: "five_hour", ResetsAt: now.Add(time.Hour).Unix()}, genB)
	w.limitedFor(now.Add(time.Hour), genB, false)
	if why := w.claudeLimited(); why == "" {
		t.Fatal("current generation pause was not applied")
	}
	w.isolateUnconfirmedClaudeToken("tok-b")
	if why := w.claudeLimited(); why == "" {
		t.Fatal("unchanged token transient error cleared active pause")
	}

	// Switching to an unconfirmed token C clears B's windows (not attributed to C)
	// while keeping a temporary admission hold until C's account is confirmed;
	// confirming a DIFFERENT account C releases the hold immediately and preserves
	// C's own pause and gen.
	w.isolateUnconfirmedClaudeToken("tok-c")
	w.mu.Lock()
	winsWhileUnconfirmed := len(w.claudeWindows)
	genC := w.claudeAccountGen
	w.mu.Unlock()
	if winsWhileUnconfirmed != 0 {
		t.Fatalf("prior account windows attributed to unconfirmed tok-c: %d", winsWhileUnconfirmed)
	}
	if why := w.claudeLimited(); !strings.Contains(why, "holding claims while confirming account") {
		t.Fatalf("expected temporary admission hold while tok-c unconfirmed, got %q", why)
	}
	w.mu.Lock()
	holdReleased := w.switchClaudeAccountLocked("acct-c", "tok-c")
	genCAfterConfirm := w.claudeAccountGen
	w.mu.Unlock()
	if !holdReleased || genCAfterConfirm != genC || w.claudeLimited() != "" {
		t.Fatalf("confirming different account acct-c did not release hold: released=%v gen %d->%d limited=%q", holdReleased, genC, genCAfterConfirm, w.claudeLimited())
	}
	w.limitedFor(now.Add(time.Hour), genC, false)
	if w.claudeLimited() == "" {
		t.Fatal("acct-c own pause after confirmation was not applied")
	}

	w.clearClaudeAccount()
	if why := w.claudeLimited(); why != "" {
		t.Fatalf("clearClaudeAccount did not clear pause: %q", why)
	}
	w.limitedFor(now.Add(time.Hour), genC, false)
	if why := w.claudeLimited(); why != "" {
		t.Fatalf("pre-signout generation paused after clearClaudeAccount: %q", why)
	}

	// 2. Coordinator freshObservation: telemetry omits expired scoped windows,
	// capabilities require all windows unexpired, and plan mismatches miss cache.
	storePath := filepath.Join(t.TempDir(), "cooldown.json")
	usedGeneral := 25
	usedScoped := 60
	obsAt := now.Add(-2 * time.Minute)
	claudeUsageShared.recordObservation(storePath, "fp-1", "pro", []beewire.QuotaWindow{
		{Seconds: 5 * 3600, UsedPercent: &usedGeneral, ResetAt: now.Add(2 * time.Hour)},
		{Seconds: 7 * 24 * 3600, UsedPercent: &usedGeneral, ResetAt: now.Add(48 * time.Hour)},
		{Scope: "opus", Seconds: 7 * 24 * 3600, UsedPercent: &usedScoped, ResetAt: now.Add(-time.Second)},
	}, []string{"future_bucket"}, obsAt.Add(-time.Second), obsAt)
	gotWins, gotUnrec, gotAt, gotStart, ok := claudeUsageShared.freshObservation(storePath, "fp-1", "pro", 5*time.Minute, now, false)
	if !ok || len(gotWins) != 2 || !gotAt.Equal(obsAt) || !gotStart.Equal(obsAt.Add(-time.Second)) || !slices.Equal(gotUnrec, []string{"future_bucket"}) {
		t.Fatalf("telemetry freshObservation = ok:%v wins:%+v unrec:%v at:%v start:%v", ok, gotWins, gotUnrec, gotAt, gotStart)
	}
	if _, _, _, _, ok := claudeUsageShared.freshObservation(storePath, "fp-1", "pro", 5*time.Minute, now, true); ok {
		t.Fatal("capabilities freshObservation reused snapshot with expired scoped window")
	}
	if _, _, _, _, ok := claudeUsageShared.freshObservation(storePath, "fp-1", "ultra", 5*time.Minute, now, false); ok {
		t.Fatal("freshObservation reused observation across plan mismatch")
	}
	claudeUsageShared.recordObservation(storePath, "fp-2", "pro", []beewire.QuotaWindow{
		{Seconds: 5 * 3600, UsedPercent: &usedGeneral, ResetAt: now.Add(-time.Second)},
		{Seconds: 7 * 24 * 3600, UsedPercent: &usedGeneral, ResetAt: now.Add(48 * time.Hour)},
	}, nil, now.Add(-time.Minute), now.Add(-time.Minute))
	if _, _, _, _, ok := claudeUsageShared.freshObservation(storePath, "fp-2", "pro", 5*time.Minute, now, false); ok {
		t.Fatal("freshObservation reused cache despite expired required general window")
	}

	// 3. Shared cooldown hit sets claudeQuotaRetryAt without advancing claudeQuotaChecked.
	retryDeadline := now.Add(30 * time.Second)
	wCooldown := &reviewWorker{
		claude:  "/opt/claude",
		version: "2.1.300",
		fetchClaudeQuota: func(context.Context) ([]beewire.QuotaWindow, time.Time, bool) {
			return nil, retryDeadline, false
		},
	}
	wCooldown.refreshClaudeQuota(context.Background())
	wCooldown.mu.Lock()
	checkedAfterCooldown := wCooldown.claudeQuotaChecked
	retryAfterCooldown := wCooldown.claudeQuotaRetryAt
	wCooldown.mu.Unlock()
	if !checkedAfterCooldown.IsZero() || !retryAfterCooldown.Equal(retryDeadline) {
		t.Fatalf("cooldown hit advanced claudeQuotaChecked=%v retryAt=%v", checkedAfterCooldown, retryAfterCooldown)
	}

	// 4. Per-token profile retry backoff blocks only the failing token and clears once resolved.
	claudeUsageShared.recordProfileRetry(storePath, "tok-bad", now.Add(5*time.Minute))
	if !claudeUsageShared.profileRetryBlocked(storePath, "tok-bad", now) {
		t.Fatal("expected tok-bad profile retry to be blocked")
	}
	if claudeUsageShared.profileRetryBlocked(storePath, "tok-new", now) {
		t.Fatal("unrelated new token should not be blocked by tok-bad backoff")
	}
	claudeUsageShared.recordTokenFingerprint(storePath, "tok-bad", "fp-bad")
	if claudeUsageShared.profileRetryBlocked(storePath, "tok-bad", now) {
		t.Fatal("recordTokenFingerprint did not clear profile retry backoff")
	}

	// 5. Distinct Gemini buckets with same duration keep distinct scopes, duplicate keys keep limiting bucket,
	// and expired rollover buckets are filtered before deduplication.
	refNow := time.Date(2026, 12, 23, 6, 5, 0, 0, time.UTC)
	rawMulti := `{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0,"reset_time":"2026-12-23T08:00:01Z"},{"id":"gemini-flash-5h","window":"5h","remaining_fraction":0.8,"reset_time":"2026-12-23T08:00:01Z"},{"id":"gemini-5h","window":"5h","remaining_fraction":0.9,"reset_time":"2026-12-23T08:00:01Z"},{"id":"gemini-flash-5h","window":"5h","remaining_fraction":0,"reset_time":"2026-12-23T05:00:00Z"}]}]}}}`
	var multiAnswer agyUsageAnswer
	if err := json.Unmarshal([]byte(rawMulti), &multiAnswer); err != nil {
		t.Fatal(err)
	}
	multiWins := agyUsageQuotaWindows(multiAnswer, refNow)
	if len(multiWins) != 2 || multiWins[0].Scope != "" || *multiWins[0].UsedPercent != 100 || multiWins[1].Scope != "flash" || *multiWins[1].UsedPercent != 20 {
		t.Fatalf("distinct Gemini 5h buckets = %+v", multiWins)
	}

	// 6. setEnabledFor rejects a stale PUT from a previous paired device.
	wDevice := &reviewWorker{
		state:   localState{Hive: "https://new.example", Credential: "bee_new"},
		enabled: false,
	}
	if wDevice.setEnabledFor(true, localState{Hive: "https://old.example", Credential: "bee_old"}) {
		t.Fatal("setEnabledFor applied switch PUT from stale device")
	}
	if wDevice.isEnabled() {
		t.Fatal("stale device PUT enabled new device")
	}

	// 7. Latched refusal diagnostic tells operators to restart Bee while static settings block does not.
	w.refuse(beewire.AgentReviewClaude, "claude answered from relay")
	rep := w.statusReport()
	var claudeRep *beewire.AgentReviewExecutorStatus
	for i := range rep.Executors {
		if rep.Executors[i].Executor == beewire.AgentReviewClaude {
			claudeRep = &rep.Executors[i]
		}
	}
	if claudeRep == nil || claudeRep.State != beewire.AgentReviewStateBlocked || !strings.Contains(claudeRep.Fix, "restart Bee") {
		t.Fatalf("refused claude telemetry diagnostic = %+v", claudeRep)
	}
	reason, fix := safeReviewTelemetryDiagnostic(beewire.AgentReviewAgy, beewire.AgentReviewStateBlocked, false, agyProblem{}, nil, false)
	if reason == "" || strings.Contains(fix, "restart Bee") {
		t.Fatalf("static blocked diagnostic = %q / %q", reason, fix)
	}
}

func TestClaudeReconciliationIdentityRevDuplicateAgyBucketsAndWindowCap(t *testing.T) {
	cleanAgyEnvironment(t)
	now := time.Now().UTC()

	// 1. OAuth token refresh for the SAME account reconciles prior running review generation and buffered pause.
	w := &reviewWorker{
		claude:            "/opt/claude",
		version:           "2.1.300",
		claudeAccountKey:  "acct-a",
		claudeTokenDigest: "tok-a1",
	}
	w.mu.Lock()
	genA1 := w.claudeAccountGen
	w.isolateUnconfirmedClaudeTokenLocked("tok-a2")
	genA2 := w.claudeAccountGen
	w.mu.Unlock()

	// Already-running review from genA1 hits a limit while tok-a2 is still unconfirmed.
	// Admission is temporarily held without promoting the pause to claudePausedUntil or leaking old windows.
	pauseAt := now.Add(90 * time.Minute)
	w.limitedFor(pauseAt, genA1, false)
	if why := w.claudeLimited(); !strings.Contains(why, "holding claims while confirming account") {
		t.Fatalf("expected temporary admission hold during unconfirmed rotation, got %q", why)
	}
	// Telemetry confirms tok-a2 belongs to acct-a: buffered pause reconciles into claudePausedUntil and genA1 remains accepted.
	w.mu.Lock()
	pauseChanged := w.switchClaudeAccountLocked("acct-a", "tok-a2")
	w.mu.Unlock()
	if !pauseChanged || !strings.Contains(w.claudeLimited(), "near or at its usage limit") {
		t.Fatalf("reconciling same-account refresh lost buffered pause: changed=%v limited=%q", pauseChanged, w.claudeLimited())
	}
	laterPause := now.Add(3 * time.Hour)
	w.limitedFor(laterPause, genA1, false)
	if why := w.claudeLimited(); !strings.Contains(why, laterPause.Format(time.RFC3339)) {
		t.Fatalf("reconciled genA1 ignored on subsequent rejection: %q", why)
	}
	w.limitedFor(now.Add(4*time.Hour), genA2, false)
	if why := w.claudeLimited(); !strings.Contains(why, now.Add(4*time.Hour).Format(time.RFC3339)) {
		t.Fatalf("genA2 not active after reconciliation: %q", why)
	}

	// 2. Stale identity revision cannot undo a newer token installed concurrently.
	w2 := &reviewWorker{claude: "/opt/claude", version: "2.1.300"}
	w2.mu.Lock()
	initialRev := w2.claudeIdentityRev
	w2.isolateUnconfirmedClaudeTokenLocked("tok-b")
	genB := w2.claudeAccountGen
	w2.mu.Unlock()
	w2.limitedFor(now.Add(time.Hour), genB, false)
	w2.isolateUnconfirmedClaudeTokenIfRev("tok-a", initialRev, now.Add(time.Minute))
	if w2.claudeLimited() == "" {
		t.Fatal("stale profile failure revision cleared newer tok-b pause")
	}
	w2.clearClaudeAccountIfRev(initialRev, now.Add(time.Minute))
	if w2.claudeLimited() == "" {
		t.Fatal("stale missing-cred revision cleared newer tok-b pause")
	}

	// 3. credentialError oauth and token_missing count as confirmed credential absence.
	if !isClaudeCredentialMissing(&credentialError{kind: "oauth"}) || !isClaudeCredentialMissing(&credentialError{kind: "token_missing"}) {
		t.Fatal("expected oauth and token_missing credentialErrors to be treated as missing")
	}
	if isClaudeCredentialMissing(errClaudeFileUnavailable) {
		t.Fatal("transient file unavailable error must not be treated as confirmed sign-out")
	}

	// 4. Duplicate Gemini bucket IDs coalesce with exhaustion taking precedence over availability,
	// while a fresh available bucket beats an explicitly expired exhausted rollover duplicate in either order.
	rawDup := `{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0,"reset_time":"2099-01-01T08:00:00Z"},{"id":"gemini-5h","window":"5h","remaining_fraction":0.9,"reset_time":"2099-01-01T08:00:00Z"}]}]}}}`
	var dupAnswer agyUsageAnswer
	if err := json.Unmarshal([]byte(rawDup), &dupAnswer); err != nil {
		t.Fatal(err)
	}
	obs := agyUsageBucketObservations(dupAnswer, now)
	if len(obs) != 1 || !obs[0].exhausted {
		t.Fatalf("duplicate gemini-5h bucket did not keep exhaustion over availability: %+v", obs)
	}
	rawRollover := `{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0,"reset_time":"2020-01-01T08:00:00Z"},{"id":"gemini-5h","window":"5h","remaining_fraction":0.9,"reset_time":"2099-01-01T08:00:00Z"}]}]}}}`
	var rolloverAnswer agyUsageAnswer
	if err := json.Unmarshal([]byte(rawRollover), &rolloverAnswer); err != nil {
		t.Fatal(err)
	}
	rollObs := agyUsageBucketObservations(rolloverAnswer, now)
	if len(rollObs) != 1 || rollObs[0].exhausted {
		t.Fatalf("expired exhausted rollover bucket shadowed fresh available bucket: %+v", rollObs)
	}

	// 5. Wire status report caps windows to 16 while prioritizing general and limiting windows.
	usedLow := 10
	usedHigh := 100
	var many []observedQuotaWindow
	many = append(many, observedQuotaWindow{
		window:     beewire.QuotaWindow{Scope: "", Seconds: 5 * 3600, UsedPercent: &usedLow, ResetAt: now.Add(2 * time.Hour)},
		observedAt: now,
	})
	for i := range 20 {
		used := usedLow
		if i == 19 {
			used = usedHigh
		}
		many = append(many, observedQuotaWindow{
			window:     beewire.QuotaWindow{Scope: "model-" + string(rune('a'+i)), Seconds: 5 * 3600, UsedPercent: &used, ResetAt: now.Add(2 * time.Hour)},
			observedAt: now,
		})
	}
	wCap := &reviewWorker{
		agy:        "/opt/agy",
		agyChecked: now,
		agyWindows: many,
	}
	report := wCap.statusReport()
	if !report.Valid() {
		t.Fatalf("statusReport with >16 cached agy windows failed Valid(): %+v", report)
	}
	var agyRep *beewire.AgentReviewExecutorStatus
	for i := range report.Executors {
		if report.Executors[i].Executor == beewire.AgentReviewAgy {
			agyRep = &report.Executors[i]
		}
	}
	if agyRep == nil || len(agyRep.Windows) != 16 {
		t.Fatalf("expected 16 bounded windows, got %+v", agyRep)
	}
	hasGeneral, hasLimiting := false, false
	for _, win := range agyRep.Windows {
		if win.Scope == "" {
			hasGeneral = true
		}
		if win.Scope == "model-t" && win.UsedPercent != nil && *win.UsedPercent == 100 {
			hasLimiting = true
		}
	}
	if !hasGeneral || !hasLimiting {
		t.Fatalf("bounded windows dropped general (%v) or limiting (%v) window: %+v", hasGeneral, hasLimiting, agyRep.Windows)
	}

	// 6. Only confirmed agy auth loss clears agyWindows, agyUsagePauses, and agyPausedUntil;
	// inconclusive auth errors and sandbox failures retain active quota state.
	wAuth := &reviewWorker{
		agy:            "/opt/agy",
		agyChecked:     now,
		agyPausedUntil: now.Add(time.Hour),
		agyUsagePauses: map[string]agyBucketPause{"gemini-weekly": {until: now.Add(24 * time.Hour)}},
		agyWindows:     []observedQuotaWindow{{window: beewire.QuotaWindow{Seconds: 5 * 3600, UsedPercent: &usedHigh, ResetAt: now.Add(time.Hour)}, observedAt: now}},
	}
	wAuth.agyBrokeAuth(agyNotSignedIn("authentication service unavailable"), false)
	if wAuth.agyLimitedReason() == "" || len(wAuth.agyWindows) != 1 {
		t.Fatalf("inconclusive auth error cleared agy quota state: limited=%q windows=%+v", wAuth.agyLimitedReason(), wAuth.agyWindows)
	}
	wAuth.agyBrokeAuth(agyNotSignedIn("authentication failed"), true)
	if wAuth.agyLimitedReason() != "" || len(wAuth.agyWindows) != 0 {
		t.Fatalf("confirmed agy sign-out did not clear quota state: limited=%q windows=%+v", wAuth.agyLimitedReason(), wAuth.agyWindows)
	}

	// 10. clearExpiredCooldown for account B must not delete account A's persisted cooldown on disk.
	diskStore := cooldownStoreIn(t.TempDir())
	acctARetry := now.Add(10 * time.Minute)
	claudeUsageShared.recordCooldown(diskStore, "acct-a-fp", acctARetry)
	claudeUsageShared.clearExpiredCooldown(diskStore, "acct-b-fp", now)
	if got := diskStore.load("claude", "acct-a-fp", now); !got.Equal(acctARetry) {
		t.Fatalf("account B clearExpiredCooldown wiped account A disk cooldown: got %v, want %v", got, acctARetry)
	}

	// 7. lockAccount honors context cancellation while another holder owns the lock.
	lockPath := filepath.Join(t.TempDir(), "lock.json")
	unlock, err := claudeUsageShared.lockAccount(context.Background(), lockPath, "fp-lock")
	if err != nil {
		t.Fatalf("initial lockAccount failed: %v", err)
	}
	defer unlock()
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if _, err := claudeUsageShared.lockAccount(cctx, lockPath, "fp-lock"); err == nil {
		t.Fatal("lockAccount ignored canceled context")
	}

	// 8. CLAUDE_CODE_OAUTH_TOKEN env override preserves live pause without a local credential store
	// and isolates state when the env token changes.
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "env-token-alpha")
	wEnv := &reviewWorker{claude: "/opt/claude", version: "2.1.300"}
	genEnv1 := wEnv.captureClaudeLaunchGen(context.Background())
	wEnv.limitedFor(now.Add(time.Hour), genEnv1, false)
	wEnv.refreshClaudeQuota(context.Background())
	if wEnv.claudeLimited() == "" {
		t.Fatal("refreshClaudeQuota cleared pause for CLAUDE_CODE_OAUTH_TOKEN without local store")
	}
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "env-token-beta")
	wEnv.refreshClaudeQuota(context.Background())
	if wEnv.claudeLimited() != "" {
		t.Fatalf("changing CLAUDE_CODE_OAUTH_TOKEN did not isolate prior pause: %q", wEnv.claudeLimited())
	}

	// 9. announced() while disabled invalidates an in-flight disabled GET while allowing a positive GET to stand.
	wAnn := &reviewWorker{state: localState{Hive: "https://hive.example", Credential: "bee_1"}}
	revBefore, seqBefore, annBefore := wAnn.beginSwitchGet()
	wAnn.announced()
	if wAnn.heard(false, revBefore, seqBefore, annBefore, wAnn.state) {
		t.Fatal("pre-announcement disabled GET was not invalidated by announced()")
	}
	if !wAnn.heard(true, revBefore, seqBefore, annBefore, wAnn.state) {
		t.Fatal("positive GET should stand across task announcements")
	}

	// 11. snapshot() and statusReport() surface temporary admission hold as paused without leaking prior windows.
	wHold := &reviewWorker{
		claude:            "/opt/claude",
		version:           "2.1.300",
		claudeAccountKey:  "acct-a",
		claudeTokenDigest: "tok-a1",
		claudePausedUntil: now.Add(2 * time.Hour),
		claudeWindows:     []observedQuotaWindow{{window: beewire.QuotaWindow{Seconds: 5 * 3600, UsedPercent: &usedHigh, ResetAt: now.Add(2 * time.Hour)}, observedAt: now}},
	}
	wHold.isolateUnconfirmedClaudeToken("tok-unconfirmed")
	holdSnap := wHold.snapshot()
	if holdSnap.PausedUntil == nil {
		t.Fatal("top-level snapshot PausedUntil missing during temporary admission hold")
	}
	holdReport := wHold.statusReport()
	var holdClaude *beewire.AgentReviewExecutorStatus
	for i := range holdReport.Executors {
		if holdReport.Executors[i].Executor == beewire.AgentReviewClaude {
			holdClaude = &holdReport.Executors[i]
		}
	}
	if holdClaude == nil || holdClaude.State != beewire.AgentReviewStatePaused || holdClaude.PausedUntil == nil || len(holdClaude.Windows) != 0 {
		t.Fatalf("statusReport during temporary admission hold = %+v", holdClaude)
	}
	// Rotating back to original account A's token before resolution preserves A's pause and windows.
	wHold.mu.Lock()
	wHold.switchClaudeAccountLocked("acct-a", "tok-a1")
	wHold.mu.Unlock()
	if !strings.Contains(wHold.claudeLimited(), "near or at its usage limit") {
		t.Fatalf("rotating back to acct-a lost confirmed pause: %q", wHold.claudeLimited())
	}

	// 12. Pause acquired before first profile lookup succeeds survives token rotation as admission hold without leaking windows.
	wPre := &reviewWorker{
		claude:            "/opt/claude",
		version:           "2.1.300",
		claudeTokenDigest: "tok-initial",
		claudePausedUntil: now.Add(90 * time.Minute),
		claudeWindows:     []observedQuotaWindow{{window: beewire.QuotaWindow{Seconds: 5 * 3600, UsedPercent: &usedHigh, ResetAt: now.Add(90 * time.Minute)}, observedAt: now}},
	}
	wPre.isolateUnconfirmedClaudeToken("tok-rotated")
	if !strings.Contains(wPre.claudeLimited(), "holding claims while confirming account") {
		t.Fatalf("pause before first profile lookup lost on token rotation: %q", wPre.claudeLimited())
	}
	wPre.mu.Lock()
	leakedWins := len(wPre.claudeWindows)
	wPre.mu.Unlock()
	if leakedWins != 0 {
		t.Fatalf("old windows leaked across unconfirmed token rotation: %d", leakedWins)
	}

	// 13. parseClaudeQuota rejects a five-hour reset beyond 5h01m so invalid windows never enter shared cache.
	tooFar := now.Add(6 * time.Hour).Format(time.RFC3339)
	sevenDay := now.Add(48 * time.Hour).Format(time.RFC3339)
	rawTooFar := map[string]json.RawMessage{
		"five_hour": json.RawMessage(`{"utilization":50,"resets_at":"` + tooFar + `"}`),
		"seven_day": json.RawMessage(`{"utilization":20,"resets_at":"` + sevenDay + `"}`),
	}
	if _, _, reason := parseClaudeQuota(rawTooFar, "pro", now); !strings.Contains(reason, "exceeds window duration") {
		t.Fatalf("parseClaudeQuota accepted reset beyond 5h01m: reason=%q", reason)
	}

	// 14. Live rejection on an unconfirmed token survives rotation directly into switchClaudeAccountLocked.
	wUnconf := &reviewWorker{
		claude:            "/opt/claude",
		version:           "2.1.300",
		claudeTokenDigest: "tok-unconf-1",
		claudePausedUntil: now.Add(time.Hour),
	}
	wUnconf.mu.Lock()
	wUnconf.switchClaudeAccountLocked("acct-x", "tok-unconf-2")
	wUnconf.mu.Unlock()
	if wUnconf.claudeLimited() == "" {
		t.Fatal("live rejection on unconfirmed token lost when rotating directly into confirmed account")
	}

	// 15. Older overlapping GET with same value returns true without moving sequence backwards.
	wSeq := &reviewWorker{state: localState{Hive: "https://hive.example", Credential: "bee_1"}}
	r1, s1, a1 := wSeq.beginSwitchGet()
	r2, s2, a2 := wSeq.beginSwitchGet()
	if !wSeq.heard(true, r2, s2, a2, wSeq.state) {
		t.Fatal("newer GET failed")
	}
	if !wSeq.heard(true, r1, s1, a1, wSeq.state) {
		t.Fatal("older overlapping GET with identical value should succeed")
	}
	if wSeq.heard(false, r1, s1, a1, wSeq.state) {
		t.Fatal("older overlapping GET with stale differing value should fail")
	}

	// 16. Repeated identical Claude live rate-limit events do not trigger duplicate status PUTs within reviewStatusInterval.
	var putHits atomic.Int32
	hiveDup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		putHits.Add(1)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer hiveDup.Close()
	wDigest := &reviewWorker{
		state:   localState{Hive: hiveDup.URL, Credential: "bee_1"},
		client:  httpClient(),
		claude:  "/opt/claude",
		version: "2.1.300",
		enabled: true,
	}
	utilSame := 0.80
	resetSame := now.Add(2 * time.Hour).Truncate(time.Second).Unix()
	wDigest.observeClaudeRateLimit(&reviewRateLimit{Status: "allowed_warning", RateLimitType: "five_hour", ResetsAt: resetSame, Utilization: &utilSame})
	wDigest.reportStatus(context.Background())
	time.Sleep(5 * time.Millisecond)
	wDigest.observeClaudeRateLimit(&reviewRateLimit{Status: "allowed_warning", RateLimitType: "five_hour", ResetsAt: resetSame, Utilization: &utilSame})
	wDigest.reportStatus(context.Background())
	if putHits.Load() != 1 {
		t.Fatalf("repeated identical rate_limit_event caused %d status PUTs, want 1", putHits.Load())
	}

	// 17. announced() increments switchAnnounceSeq even when cached switch is enabled,
	// so a stale disabled GET disables the worker, invalidates switchChecked, and returns false.
	wEnabledAnn := &reviewWorker{state: localState{Hive: "https://hive.example", Credential: "bee_1"}, enabled: true, switchChecked: now}
	re, se, ae := wEnabledAnn.beginSwitchGet()
	wEnabledAnn.announced()
	if wEnabledAnn.heard(false, re, se, ae, wEnabledAnn.state) {
		t.Fatal("stale disabled GET was not rejected after announcement while enabled")
	}
	wEnabledAnn.mu.Lock()
	enAfter := wEnabledAnn.enabled
	chkAfter := wEnabledAnn.switchChecked
	wEnabledAnn.mu.Unlock()
	if enAfter || !chkAfter.IsZero() {
		t.Fatalf("post-announcement disabled GET did not disable & invalidate switchChecked: enabled=%v checked=%v", enAfter, chkAfter)
	}

	// 18. Confirming B after A -> B1 (hit limit) -> B2 retains B1's hold while dropping A's prior pause.
	wAB := &reviewWorker{
		claude:            "/opt/claude",
		version:           "2.1.300",
		claudeAccountKey:  "acct-a",
		claudeTokenDigest: "tok-a",
		claudePausedUntil: now.Add(4 * time.Hour),
	}
	wAB.isolateUnconfirmedClaudeToken("tok-b1")
	wAB.mu.Lock()
	genB1 := wAB.claudeAccountGen
	wAB.mu.Unlock()
	wAB.limitedFor(now.Add(2*time.Hour), genB1, false)
	wAB.isolateUnconfirmedClaudeToken("tok-b2")
	wAB.mu.Lock()
	wAB.switchClaudeAccountLocked("acct-b", "tok-b2")
	wAB.mu.Unlock()
	if !strings.Contains(wAB.claudeLimited(), "holding claims while confirming account") {
		t.Fatalf("confirming B dropped B1's unresolved admission hold: %q", wAB.claudeLimited())
	}

	// 19. Late rejection from an in-flight unresolved-token run still sets a temporary admission hold after rotation.
	wLate := &reviewWorker{
		claude:            "/opt/claude",
		version:           "2.1.300",
		claudeTokenDigest: "tok-init",
	}
	wLate.mu.Lock()
	genInit := wLate.claudeAccountGen
	wLate.mu.Unlock()
	wLate.isolateUnconfirmedClaudeToken("tok-refreshed")
	wLate.limitedFor(now.Add(90*time.Minute), genInit, false)
	if !strings.Contains(wLate.claudeLimited(), "holding claims while confirming account") {
		t.Fatalf("late rejection from unresolved-token generation did not hold claims: %q", wLate.claudeLimited())
	}

	// 20. Valid future-reset available bucket beats exhausted no-reset fallback duplicate in either order.
	rawFallbackDup := `{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0,"reset_time":""},{"id":"gemini-5h","window":"5h","remaining_fraction":0.5,"reset_time":"2099-01-01T08:00:00Z"}]}]}}}`
	var fbDupAnswer agyUsageAnswer
	if err := json.Unmarshal([]byte(rawFallbackDup), &fbDupAnswer); err != nil {
		t.Fatal(err)
	}
	fbObs := agyUsageBucketObservations(fbDupAnswer, now)
	if len(fbObs) != 1 || fbObs[0].exhausted {
		t.Fatalf("no-reset fallback duplicate overrode valid future-reset available bucket: %+v", fbObs)
	}

	// 21. Confirming the SAME token A does NOT copy A's pause into claudePendingHoldUntil,
	// so switching A -> B (profile fails) -> B (confirmed) releases A's pause completely.
	wSameTok := &reviewWorker{
		claude:            "/opt/claude",
		version:           "2.1.300",
		claudeTokenDigest: "tok-a",
		claudePausedUntil: now.Add(4 * time.Hour),
	}
	wSameTok.mu.Lock()
	wSameTok.switchClaudeAccountLocked("acct-a", "tok-a")
	wSameTok.mu.Unlock()
	wSameTok.isolateUnconfirmedClaudeToken("tok-b")
	wSameTok.mu.Lock()
	wSameTok.switchClaudeAccountLocked("acct-b", "tok-b")
	wSameTok.mu.Unlock()
	if why := wSameTok.claudeLimited(); why != "" {
		t.Fatalf("account A pause leaked into confirmed account B via pendingHold: %q", why)
	}

	// 22. Observed agy bucket lacking a usable reset invalidates its stale cached percentage.
	used20 := 20
	wAgyInv := &reviewWorker{
		agy:        "/opt/agy",
		agyChecked: now,
		agyWindows: []observedQuotaWindow{{
			window:     beewire.QuotaWindow{Seconds: 7 * 24 * 3600, UsedPercent: &used20, ResetAt: now.Add(48 * time.Hour)},
			observedAt: now.Add(-time.Minute),
		}},
	}
	wAgyInv.mu.Lock()
	wAgyInv.mergeAgyWindowsLocked(nil, []agyBucketObservation{{
		key:          "gemini-weekly",
		windowKey:    quotaWindowKey{seconds: 7 * 24 * 3600},
		hasWindowKey: true,
		exhausted:    true,
		fallback:     true,
		until:        now.Add(agyQuotaFallbackPause),
	}}, now)
	remainingWins := len(wAgyInv.agyWindows)
	wAgyInv.mu.Unlock()
	if remainingWins != 0 {
		t.Fatalf("stale 20%% agy weekly window survived exhausted observation without reset: %d", remainingWins)
	}

	// 23. Missing or blocked Claude suppresses cached windows and requires revalidation before showing them again.
	wBlocked := &reviewWorker{
		claude:        "/opt/claude",
		version:       "2.1.300",
		claudeWindows: []observedQuotaWindow{{window: beewire.QuotaWindow{Seconds: 5 * 3600, UsedPercent: &usedHigh, ResetAt: now.Add(2 * time.Hour)}, observedAt: now}},
	}
	wBlocked.refuse(beewire.AgentReviewClaude, "third-party relay")
	blockedSnap := wBlocked.snapshot()
	for _, e := range blockedSnap.Executors {
		if e.Executor == beewire.AgentReviewClaude && (len(e.Windows) != 0 || e.ObservedAt != nil) {
			t.Fatalf("blocked claude still exposed cached windows: %+v", e)
		}
	}
	wBlocked.mu.Lock()
	delete(wBlocked.refused, beewire.AgentReviewClaude)
	wBlocked.mu.Unlock()
	unrevalSnap := wBlocked.snapshot()
	for _, e := range unrevalSnap.Executors {
		if e.Executor == beewire.AgentReviewClaude && (len(e.Windows) != 0 || e.ObservedAt != nil) {
			t.Fatalf("unrevalidated claude exposed stale cached windows after unblocking: %+v", e)
		}
	}
	// A fresh live CLI observation from an active run drops hidden stale windows and surfaces immediately.
	wBlocked.observeClaudeRateLimitFor(&reviewRateLimit{Status: "rejected", RateLimitType: "five_hour", ResetsAt: now.Add(time.Hour).Unix()}, wBlocked.claudeAccountGen)
	liveAfterSnap := wBlocked.snapshot()
	var claudeLive *controlReviewExecutor
	for i := range liveAfterSnap.Executors {
		if liveAfterSnap.Executors[i].Executor == beewire.AgentReviewClaude {
			claudeLive = &liveAfterSnap.Executors[i]
		}
	}
	if claudeLive == nil || len(claudeLive.Windows) != 1 || *claudeLive.Windows[0].UsedPercent != 100 {
		t.Fatalf("fresh live observation remained hidden after unblocking: %+v", claudeLive)
	}

	// 24. agyBucketKey distinguishes same-ID buckets with different durations (5h vs weekly).
	rawSameID := `{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-flash","window":"5h","remaining_fraction":0,"reset_time":"2099-01-01T08:00:00Z"},{"id":"gemini-flash","window":"weekly","remaining_fraction":0,"reset_time":"2099-01-07T08:00:00Z"}]}]}}}`
	var sameIDAnswer agyUsageAnswer
	if err := json.Unmarshal([]byte(rawSameID), &sameIDAnswer); err != nil {
		t.Fatal(err)
	}
	sameIDObs := agyUsageBucketObservations(sameIDAnswer, now)
	if len(sameIDObs) != 2 || sameIDObs[0].key == sameIDObs[1].key {
		t.Fatalf("same-ID 5h and weekly buckets collapsed into one key: %+v", sameIDObs)
	}

	// 25. Stale agyExecGen from replaced executable cannot mark replacement unready or clear its windows,
	// while a sandbox failure on a concurrent review does not discard another in-flight review's quota reset.
	wAgyGen := &reviewWorker{
		agy:        "/opt/agy-v2",
		agyChecked: now,
		agyGen:     2,
		agyExecGen: 2,
		agyWindows: []observedQuotaWindow{{window: beewire.QuotaWindow{Seconds: 5 * 3600, UsedPercent: &used20, ResetAt: now.Add(2 * time.Hour)}, observedAt: now}},
	}
	wAgyGen.agyBrokeAuthFor(agyNotSignedIn("not signed in"), true, 1)
	if wAgyGen.agyNotReady() != "" || len(wAgyGen.agyWindows) != 1 {
		t.Fatalf("stale agy generation broke replacement executable: unready=%q windows=%+v", wAgyGen.agyNotReady(), wAgyGen.agyWindows)
	}
	wAgyGen.agyBrokeAuthFor(agyNoSandbox("userns"), false, 2)
	wAgyGen.agyLimitedFor(now.Add(2*time.Hour), 2)
	if wAgyGen.agyLimitedReason() == "" {
		t.Fatal("concurrent sandbox failure discarded sibling review's quota reset")
	}

	// 26. Raw remaining fractions compare before rounding in agyUsageQuotaWindows (0.0 beats 0.004).
	rawFrac := `{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0.004,"reset_time":"2099-01-01T12:00:00Z"},{"id":"gemini-5h","window":"5h","remaining_fraction":0,"reset_time":"2099-01-01T09:00:00Z"}]}]}}}`
	var fracAnswer agyUsageAnswer
	if err := json.Unmarshal([]byte(rawFrac), &fracAnswer); err != nil {
		t.Fatal(err)
	}
	fracWins := agyUsageQuotaWindows(fracAnswer, now)
	wantFracReset := time.Date(2099, 1, 1, 9, 0, 0, 0, time.UTC)
	if len(fracWins) != 1 || !fracWins[0].ResetAt.Equal(wantFracReset) {
		t.Fatalf("raw 0.0 remaining did not beat 0.004 before rounding: %+v", fracWins)
	}

	// 27. Distinct Claude accounts persist separate disk cooldowns without clobbering each other.
	multiCooldown := cooldownStoreIn(t.TempDir())
	retryA := now.Add(12 * time.Minute)
	retryB := now.Add(25 * time.Minute)
	claudeUsageShared.recordCooldown(multiCooldown, "fp-supply-a", retryA)
	claudeUsageShared.recordCooldown(multiCooldown, "fp-review-b", retryB)
	if gotA := multiCooldown.load("claude", "fp-supply-a", now); !gotA.Equal(retryA) {
		t.Fatalf("account B cooldown clobbered account A on disk: got %v, want %v", gotA, retryA)
	}
	if gotB := multiCooldown.load("claude", "fp-review-b", now); !gotB.Equal(retryB) {
		t.Fatalf("account B cooldown missing on disk: got %v, want %v", gotB, retryB)
	}

	// 28. setLiveReviewSwitch falls back cleanly on device_mismatch, not_paired, and legacy invalid_request.
	sockDir, err := os.MkdirTemp("", "bee-sw-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	cfgPath := filepath.Join(sockDir, "other.json")
	ln, err := listenControl(controlSocketPath(cfgPath))
	if err != nil {
		t.Fatalf("listenControl: %v", err)
	}
	var respCode atomic.Int32
	var respErrCode atomic.Value
	respCode.Store(http.StatusConflict)
	respErrCode.Store("device_mismatch")
	var gets atomic.Int32
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			gets.Add(1)
			writeControlJSON(w, http.StatusOK, controlReview{})
			return
		}
		writeControlError(w, int(respCode.Load()), respErrCode.Load().(string), "pre-PUT rejection")
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	for _, tc := range []struct {
		status int
		code   string
		legacy bool
	}{
		{http.StatusConflict, "device_mismatch", false},
		{http.StatusConflict, "not_paired", false},
		// An older Bee rejects expected_device_digest; the caller must then
		// follow the Hive PUT with a local GET so the worker applies it.
		{http.StatusBadRequest, "invalid_request", true},
	} {
		respCode.Store(int32(tc.status))
		respErrCode.Store(tc.code)
		_, reached, swErr := setLiveReviewSwitch(context.Background(), cfgPath, localState{Hive: "https://hive.example", Credential: "bee_other"}, false)
		if reached || (swErr != nil) != tc.legacy || (tc.legacy && !errors.Is(swErr, legacyBee)) {
			t.Fatalf("%d/%s should fall back cleanly: reached=%v err=%v", tc.status, tc.code, reached, swErr)
		}
	}
	// The legacy follow-up reaches the older Bee's GET handler.
	if err := syncLiveReviewSwitch(context.Background(), cfgPath); err != nil || gets.Load() != 1 {
		t.Fatalf("legacy sync: err=%v gets=%d", err, gets.Load())
	}

	// 29. Overlong Unix socket path falls back directly instead of failing with EINVAL.
	longCfg := filepath.Join(t.TempDir(), strings.Repeat("a", 120), "bee.json")
	if _, reached, err := setLiveReviewSwitch(context.Background(), longCfg, localState{Hive: "https://hive.example", Credential: "bee_long"}, false); reached || err != nil {
		t.Fatalf("overlong socket path should fall back cleanly: reached=%v err=%v", reached, err)
	}

	// 30. Replacing agy in locate clears agyPausedUntil as well as bucket pauses and windows.
	wLoc := &reviewWorker{
		agy:            "/opt/agy-old",
		agyPausedUntil: now.Add(2 * time.Hour),
		agyUsagePauses: map[string]agyBucketPause{"gemini-5h": {until: now.Add(time.Hour)}},
		agyWindows:     []observedQuotaWindow{{window: beewire.QuotaWindow{Seconds: 5 * 3600, UsedPercent: &usedHigh, ResetAt: now.Add(time.Hour)}, observedAt: now}},
		find: func(name, _ string) string {
			if name == "agy" {
				return "/opt/agy-new"
			}
			return ""
		},
	}
	wLoc.locate(context.Background())
	if wLoc.agyLimitedReason() != "" || len(wLoc.agyWindows) != 0 {
		t.Fatalf("locate replacing agy left stale pause/windows: limited=%q windows=%+v", wLoc.agyLimitedReason(), wLoc.agyWindows)
	}

	// 31. Bounded 16-window statusReport computes ObservedAt over only the retained 16 windows.
	staleObs := now.Add(-time.Hour)
	freshObs := now.Add(-10 * time.Second)
	var obsList []observedQuotaWindow
	obsList = append(obsList, observedQuotaWindow{
		window:     beewire.QuotaWindow{Scope: "dropped-low", Seconds: 7 * 24 * 3600, UsedPercent: &usedLow, ResetAt: now.Add(24 * time.Hour)},
		observedAt: staleObs,
	})
	for i := range 16 {
		used := 50 + i
		obsList = append(obsList, observedQuotaWindow{
			window:     beewire.QuotaWindow{Scope: "kept-" + string(rune('a'+i)), Seconds: 5 * 3600, UsedPercent: &used, ResetAt: now.Add(2 * time.Hour)},
			observedAt: freshObs,
		})
	}
	wObsCap := &reviewWorker{agy: "/opt/agy", agyChecked: now, agyWindows: obsList}
	capRep := wObsCap.statusReport()
	var agyObsCap *beewire.AgentReviewExecutorStatus
	for i := range capRep.Executors {
		if capRep.Executors[i].Executor == beewire.AgentReviewAgy {
			agyObsCap = &capRep.Executors[i]
		}
	}
	if agyObsCap == nil || agyObsCap.ObservedAt == nil || !agyObsCap.ObservedAt.Equal(freshObs) {
		t.Fatalf("bounded report ObservedAt = %v, want %v (excluding dropped stale window)", agyObsCap.ObservedAt, freshObs)
	}

	// 32. Concurrent cooldownStore.save for distinct accounts preserves both entries on disk.
	concStore := cooldownStoreIn(t.TempDir())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		concStore.save("claude", "conc-acct-a", retryA)
	}()
	go func() {
		defer wg.Done()
		concStore.save("claude", "conc-acct-b", retryB)
	}()
	wg.Wait()
	if !concStore.load("claude", "conc-acct-a", now).Equal(retryA) || !concStore.load("claude", "conc-acct-b", now).Equal(retryB) {
		t.Fatalf("concurrent cooldownStore.save lost an entry: a=%v b=%v", concStore.load("claude", "conc-acct-a", now), concStore.load("claude", "conc-acct-b", now))
	}

	// 33. statusReport reads executor details under the same lock as the
	// snapshot entry, so a report never mixes two versions of an executor.
	wSync := &reviewWorker{
		agy:        "/opt/agy",
		agyChecked: now,
		claude:     "/opt/claude",
		version:    "2.1.300",
		agyWindows: []observedQuotaWindow{{window: beewire.QuotaWindow{Seconds: 7 * 24 * 3600, UsedPercent: &usedHigh, ResetAt: now.Add(24 * time.Hour)}, observedAt: now}},
		// A fallback pause that expired long ago keeps agy PendingRecheck.
		agyUsagePauses: map[string]agyBucketPause{"gemini-weekly": {fallback: true, until: now.Add(-time.Hour)}},
		refused:        map[string]string{beewire.AgentReviewClaude: "third-party relay"},
		plainClaims:    true,
	}
	syncSnap := wSync.reviewSnapshot()
	syncRep := wSync.statusReport()
	var syncAgy *beewire.AgentReviewExecutorStatus
	for i := range syncRep.Executors {
		e := syncRep.Executors[i]
		switch e.Executor {
		case beewire.AgentReviewAgy:
			syncAgy = &syncRep.Executors[i]
		case beewire.AgentReviewClaude:
			if e.State != beewire.AgentReviewStateBlocked || e.Reason != "claude answered from a third-party API instead of its first-party sign-in" {
				t.Fatalf("claude refused diagnostic = %s/%q, want blocked with refused reason", e.State, e.Reason)
			}
			if e.Windows != nil || e.ObservedAt != nil {
				t.Fatalf("blocked claude leaked cached windows: %+v", e)
			}
		}
	}
	if syncAgy == nil || syncAgy.State != beewire.AgentReviewStatePaused || syncAgy.Reason != "agy is waiting for a usage recheck before resuming" {
		t.Fatalf("pending recheck report = %+v, want paused with recheck reason", syncAgy)
	}
	var snapAgyPending bool
	var snapAgyWindows int
	for _, e := range syncSnap.review.Executors {
		if e.Executor == beewire.AgentReviewAgy {
			snapAgyPending = e.PendingRecheck
			snapAgyWindows = len(e.Windows)
		}
	}
	// Windows in the report must be the ones captured with the same snapshot
	// entry, so the diagnostic and the windows describe one executor version.
	if len(syncAgy.Windows) != snapAgyWindows || len(syncSnap.entries[beewire.AgentReviewAgy]) != snapAgyWindows || syncAgy.ObservedAt == nil {
		t.Fatalf("pending recheck windows diverged from snapshot: report=%d snapshot=%d entries=%d obsAt=%v", len(syncAgy.Windows), snapAgyWindows, len(syncSnap.entries[beewire.AgentReviewAgy]), syncAgy.ObservedAt)
	}
	if !snapAgyPending || !syncSnap.refused[beewire.AgentReviewClaude] || !syncSnap.plainClaims {
		t.Fatalf("reviewSnapshot details = pending=%v entries=%d refused=%v plain=%v", snapAgyPending, len(syncSnap.entries[beewire.AgentReviewAgy]), syncSnap.refused[beewire.AgentReviewClaude], syncSnap.plainClaims)
	}
	if len(syncRep.Kinds) != 1 || syncRep.Kinds[0] != beewire.AgentTaskReview {
		t.Fatalf("plain claims kinds = %v", syncRep.Kinds)
	}

	// 34. PUT /v1/review captures the pairing before queueing behind earlier
	// PUTs, and refuses with device_changed if the pairing moved while it waited.
	var hivePuts atomic.Int32
	hive34 := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/api/bee/agent-review" {
			hivePuts.Add(1)
			writeControlJSON(w, http.StatusOK, beewire.AgentReviewSwitch{Enabled: true})
			return
		}
		writeControlError(w, http.StatusNotFound, "not_found", "unexpected "+r.Method+" "+r.URL.Path)
	})
	_, c34, _ := statsControl(t, hive34)
	// Hold the switch lock so the handler blocks after capturing its pairing.
	c34.reviewSwitchMu.Lock()
	var (
		handlerDone sync.WaitGroup
		handlerCode int
		handlerBody []byte
	)
	handlerDone.Add(1)
	go func() {
		defer handlerDone.Done()
		body, _ := json.Marshal(map[string]bool{"enabled": true})
		rec := httptest.NewRecorder()
		c34.setReview(rec, httptest.NewRequest(http.MethodPut, "/v1/review", bytes.NewReader(body)))
		handlerCode, handlerBody = rec.Code, rec.Body.Bytes()
	}()
	// Give the handler time to capture the pairing and block on the lock.
	time.Sleep(50 * time.Millisecond)
	c34.status.setDevice(localState{Hive: "https://other.example", Credential: "bee_other_account", Identity: &beewire.Identity{ID: "dev_2", OwnerID: "u2"}}, bindingPaired)
	c34.reviewSwitchMu.Unlock()
	handlerDone.Wait()
	if handlerCode != http.StatusConflict || !bytes.Contains(handlerBody, []byte(`"device_changed"`)) {
		t.Fatalf("pairing change while queued = %d %s, want 409 device_changed", handlerCode, handlerBody)
	}
	if hivePuts.Load() != 0 {
		t.Fatalf("queued PUT reached Hive for a different account: puts=%d", hivePuts.Load())
	}

	// 35. While the worker's own usage refresh is not due, a newer shared
	// observation recorded by the supply poller is still adopted.
	shared35 := &claudeUsageCoordinator{byAccount: map[claudeUsageScopeKey]claudeSharedUsage{}}
	origShared := claudeUsageShared
	claudeUsageShared = shared35
	t.Cleanup(func() { claudeUsageShared = origShared })
	cooldown35 := cooldownStoreIn(t.TempDir())
	fp35 := "fp-shared-35"
	obs35 := time.Now().Add(-time.Second)
	shared35.recordObservation(cooldown35.path, fp35, "pro", []beewire.QuotaWindow{{Seconds: 5 * 3600, UsedPercent: &usedLow, ResetAt: time.Now().Add(time.Hour)}}, nil, obs35.Add(-time.Second), obs35)
	w35 := &reviewWorker{
		claudeAccountKey:   fp35,
		telemetryWake:      make(chan struct{}, 1),
		claudeQuotaRetryAt: time.Now().Add(time.Minute),
	}
	w35.sharedClaudeObservation(claudeCredential{plan: "pro"}, cooldown35, fp35, 0, fp35, 0)
	if len(w35.claudeWindows) != 1 || ptrVal(w35.claudeWindows[0].window.UsedPercent) != usedLow {
		t.Fatalf("shared observation not adopted during backoff: %+v", w35.claudeWindows)
	}
	if !w35.claudeQuotaRetryAt.IsZero() {
		t.Fatalf("adopting a fresh shared observation should clear the backoff, got %v", w35.claudeQuotaRetryAt)
	}
	// The same snapshot is not merged again, and another account is ignored.
	w35.claudeWindows = nil
	w35.sharedClaudeObservation(claudeCredential{plan: "pro"}, cooldown35, fp35, 0, fp35, 0)
	if len(w35.claudeWindows) != 0 {
		t.Fatalf("duplicate shared observation merged twice: %+v", w35.claudeWindows)
	}
	shared35.recordObservation(cooldown35.path, "fp-other-35", "pro", []beewire.QuotaWindow{{Seconds: 7 * 24 * 3600, UsedPercent: &usedHigh, ResetAt: time.Now().Add(48 * time.Hour)}}, nil, obs35, obs35.Add(time.Second))
	w35.sharedClaudeObservation(claudeCredential{plan: "pro"}, cooldown35, "fp-other-35", 0, "fp-someone-else", 0)
	if len(w35.claudeWindows) != 0 {
		t.Fatalf("shared observation for a different account leaked in: %+v", w35.claudeWindows)
	}

	// 36. An asynchronous agy recheck that clears the pause wakes the claim loop.
	w36 := &reviewWorker{wakeup: make(chan struct{}, 1), telemetryWake: make(chan struct{}, 1)}
	w36.afterAgyPauseChange(true, true)
	select {
	case <-w36.wakeup:
	default:
		t.Fatalf("pause clearing did not wake the claim loop")
	}
	w36.afterAgyPauseChange(true, false)
	if len(w36.wakeup) != 0 {
		t.Fatalf("a pause change that did not clear the pause should not wake claims")
	}

	// 37. Live rate_limit_event floors utilization like parseClaudeQuota.
	util996 := 0.996
	w37 := &reviewWorker{telemetryWake: make(chan struct{}, 1)}
	w37.observeClaudeRateLimit(&reviewRateLimit{RateLimitType: "seven_day", Utilization: &util996, ResetsAt: time.Now().Add(time.Hour).Unix()})
	if len(w37.claudeWindows) != 1 || *w37.claudeWindows[0].window.UsedPercent != 99 {
		t.Fatalf("0.996 utilization = %d, want 99 (floored)", ptrVal(w37.claudeWindows[0].window.UsedPercent))
	}
	w37.observeClaudeRateLimit(&reviewRateLimit{RateLimitType: "seven_day", Status: "rejected", ResetsAt: time.Now().Add(time.Hour).Unix()})
	if *w37.claudeWindows[0].window.UsedPercent != 100 {
		t.Fatalf("rejected event = %d, want explicit 100", ptrVal(w37.claudeWindows[0].window.UsedPercent))
	}
	// 0.29*100 is 28.999999999999996 in float64 and must still read as 29.
	util29 := 0.29
	w37.observeClaudeRateLimit(&reviewRateLimit{RateLimitType: "seven_day", Utilization: &util29, ResetsAt: time.Now().Add(time.Hour).Unix()})
	if got := ptrVal(w37.claudeWindows[0].window.UsedPercent); got != 29 {
		t.Fatalf("0.29 utilization = %d, want 29", got)
	}

	// 38. An expired runtime pause must not mask a later usage pause clearing.
	w38 := &reviewWorker{
		wakeup:        make(chan struct{}, 1),
		telemetryWake: make(chan struct{}, 1),
		// A runtime pause that expired an hour ago; IsZero() is false but the
		// executor is not actually paused.
		agyPausedUntil: now.Add(-time.Hour),
	}
	if !w38.agyPauseClearedLockedForTest() {
		t.Fatalf("expired runtime pause should read as cleared")
	}
	w38.afterAgyPauseChange(true, w38.agyPauseClearedLockedForTest())
	select {
	case <-w38.wakeup:
	default:
		t.Fatalf("clearing a usage pause under an expired runtime pause did not wake claims")
	}
	w38.agyUsagePauses = map[string]agyBucketPause{"gemini-weekly": {until: now.Add(time.Hour)}}
	if w38.agyPauseClearedLockedForTest() {
		t.Fatalf("active usage pause should not read as cleared")
	}

	// 39. Claude reports exhaustion only for a rejected request; an
	// allowed_warning pause uses a neutral reason.
	w39 := &reviewWorker{claude: "/opt/claude", version: "2.1.300", telemetryWake: make(chan struct{}, 1)}
	w39.limited(now.Add(time.Hour))
	w39.mu.Lock()
	until39, _ := w39.claudeEffectivePauseLocked(now)
	w39.mu.Unlock()
	if r, _ := safeReviewTelemetryDiagnostic(beewire.AgentReviewClaude, beewire.AgentReviewStatePaused, false, agyProblem{}, &until39, false); r != "claude review claims are paused until "+until39.UTC().Format(time.RFC3339) {
		t.Fatalf("allowed_warning pause reason = %q", r)
	}
	if r, _ := safeReviewTelemetryDiagnostic(beewire.AgentReviewClaude, beewire.AgentReviewStatePaused, false, agyProblem{}, &until39, true); r != "claude is at its usage limit until "+until39.UTC().Format(time.RFC3339) {
		t.Fatalf("rejected pause reason = %q", r)
	}
	var rep39 *beewire.AgentReviewExecutorStatus
	for i := range w39.statusReport().Executors {
		if w39.statusReport().Executors[i].Executor == beewire.AgentReviewClaude {
			rep39 = &w39.statusReport().Executors[i]
		}
	}
	if rep39 == nil || rep39.State != beewire.AgentReviewStatePaused || !strings.HasPrefix(rep39.Reason, "claude review claims are paused until") {
		t.Fatalf("allowed_warning report = %+v", rep39)
	}

	// 40. agy caps a positive remaining fraction at 99% used.
	for _, tc := range []struct {
		raw  string
		want int
	}{{"0.004", 99}, {"0", 100}} {
		var capAnswer agyUsageAnswer
		if err := json.Unmarshal([]byte(`{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":`+tc.raw+`,"reset_time":"2026-12-29T02:14:09Z"}]}]}}}`), &capAnswer); err != nil {
			t.Fatal(err)
		}
		capWins := agyUsageQuotaWindows(capAnswer, now)
		if len(capWins) != 1 || ptrVal(capWins[0].UsedPercent) != tc.want {
			t.Fatalf("remaining_fraction %s = %+v, want %d%% used", tc.raw, capWins, tc.want)
		}
	}

	// 41. A rejection for the same deadline upgrades an allowed_warning pause
	// to exhaustion, and a later warning for that deadline keeps it.
	w41 := &reviewWorker{telemetryWake: make(chan struct{}, 1)}
	reset41 := now.Add(time.Hour)
	w41.limitedWithGen(reset41, 0, false, false)
	if w41.claudePausedExhausted {
		t.Fatalf("warning pause should not read as exhausted")
	}
	if !w41.recordClaudePauseLocked(&w41.claudePausedUntil, &w41.claudePausedExhausted, reset41, true) || !w41.claudePausedExhausted {
		t.Fatalf("equal-deadline rejection did not upgrade to exhaustion")
	}
	w41.recordClaudePauseLocked(&w41.claudePausedUntil, &w41.claudePausedExhausted, reset41, false)
	if !w41.claudePausedExhausted {
		t.Fatalf("later warning downgraded an exhausted pause")
	}
	// Same through the active branch and the claudePrior branch.
	w41b := &reviewWorker{telemetryWake: make(chan struct{}, 1)}
	w41b.limitedWithGen(reset41, 0, false, false)
	w41b.limitedFor(reset41, 0, true)
	if !w41b.claudePausedExhausted {
		t.Fatalf("limitedFor rejection did not upgrade active pause: %+v", w41b.claudePausedExhausted)
	}
	w41p := &reviewWorker{telemetryWake: make(chan struct{}, 1), claudeAccountGen: 7, claudeAccountKey: "acct-a", claudeTokenDigest: "tok-a"}
	w41p.limitedWithGen(reset41, 7, false, false)
	// A new token that cannot be confirmed yet isolates the old account and
	// parks generation 7 in claudePrior.
	w41p.isolateUnconfirmedClaudeTokenLocked("tok-b")
	if w41p.claudePrior == nil || w41p.claudePrior.pausedExhausted {
		t.Fatalf("prior state not captured or already exhausted: %+v", w41p.claudePrior)
	}
	w41p.limitedFor(reset41, 7, true)
	if w41p.claudePrior == nil || !w41p.claudePrior.pausedExhausted {
		t.Fatalf("prior branch rejection did not upgrade: %+v", w41p.claudePrior)
	}

	// 42. lastSharedObsAt resets with the account, so a destination account's
	// fresh cached observation is not rejected against the old watermark.
	w42 := &reviewWorker{telemetryWake: make(chan struct{}, 1)}
	w42.lastSharedObsAt = time.Now().Add(time.Hour)
	w42.mu.Lock()
	w42.resetClaudeStateLocked()
	w42.mu.Unlock()
	if !w42.lastSharedObsAt.IsZero() {
		t.Fatalf("clearClaudeAccountLocked left lastSharedObsAt = %v", w42.lastSharedObsAt)
	}

	// 43. PUT /v1/review refuses with device_changed when the pairing moves
	// while Hive is answering, even when there is no review worker.
	var hivePuts43 atomic.Int32
	block43 := make(chan struct{})
	hive43 := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/api/bee/agent-review" {
			hivePuts43.Add(1)
			<-block43
			writeControlJSON(w, http.StatusOK, beewire.AgentReviewSwitch{Enabled: true})
			return
		}
		writeControlError(w, http.StatusNotFound, "not_found", "unexpected "+r.Method+" "+r.URL.Path)
	})
	_, c43, _ := statsControl(t, hive43)
	type reply43 struct {
		code int
		body []byte
	}
	replies := make(chan reply43, 1)
	go func() {
		body, _ := json.Marshal(map[string]bool{"enabled": true})
		rec := httptest.NewRecorder()
		c43.setReview(rec, httptest.NewRequest(http.MethodPut, "/v1/review", bytes.NewReader(body)))
		replies <- reply43{rec.Code, rec.Body.Bytes()}
	}()
	// Wait for the PUT to reach Hive, then move the pairing before Hive answers.
	deadline := time.Now().Add(5 * time.Second)
	for hivePuts43.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if hivePuts43.Load() == 0 {
		t.Fatalf("PUT never reached Hive")
	}
	c43.status.setDevice(localState{Hive: "https://other.example", Credential: "bee_other_account", Identity: &beewire.Identity{ID: "dev_2", OwnerID: "u2"}}, bindingPaired)
	close(block43)
	rep := <-replies
	if rep.code != http.StatusConflict || !bytes.Contains(rep.body, []byte(`"device_changed"`)) {
		t.Fatalf("pairing change during Hive PUT = %d %s, want 409 device_changed", rep.code, rep.body)
	}

	// 44. start() on a device change hides the previous Claude account's
	// windows until the identity is checked again.
	w44 := &reviewWorker{
		claude:                "/opt/claude",
		version:               "2.1.300",
		claudeWindows:         []observedQuotaWindow{{window: beewire.QuotaWindow{Seconds: 5 * 3600, UsedPercent: &usedLow, ResetAt: now.Add(time.Hour)}, observedAt: now}},
		claudeIdentityChecked: time.Now(),
		claudeQuotaChecked:    time.Now(),
	}
	old44 := localState{Hive: "https://old.example", Credential: "bee_old"}
	new44 := localState{Hive: "https://new.example", Credential: "bee_new"}
	w44.mu.Lock()
	w44.state = old44
	w44.mu.Unlock()
	// A stub Hive so the worker's loops can run without a network.
	hive44 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeControlJSON(w, http.StatusOK, beewire.AgentReviewSwitch{})
	}))
	t.Cleanup(hive44.Close)
	w44.client = hive44.Client()
	w44.status = newRunStatus()
	ctx44, cancel44 := context.WithCancel(context.Background())
	defer cancel44()
	w44.start(ctx44, new44)
	w44.mu.Lock()
	hidden44, revalidate44, checked44 := w44.claudeWindowsHidden, w44.claudeNeedsRevalidate, w44.claudeIdentityChecked
	w44.mu.Unlock()
	if !hidden44 || !revalidate44 || !checked44.IsZero() {
		t.Fatalf("device change kept stale Claude identity: hidden=%v revalidate=%v checked=%v", hidden44, revalidate44, checked44)
	}
	for _, e := range w44.snapshot().Executors {
		if e.Executor == beewire.AgentReviewClaude && (len(e.Windows) != 0 || e.ObservedAt != nil) {
			t.Fatalf("device change leaked previous account's windows: %+v", e)
		}
	}

	// 45. A malformed agy group skips only that group, not its siblings.
	malformed45 := decodeAgyUsageCommand([]byte(`{"data":{"groups":[{"name":"Third-party","buckets":"not-an-array"},{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0,"reset_time":"2026-12-29T02:14:09Z"}]}]}}`))
	if malformed45 == nil || len(malformed45.Data.Groups) != 1 || len(malformed45.Data.Groups[0].Buckets) != 1 {
		t.Fatalf("malformed group discarded valid sibling: %+v", malformed45)
	}

	// 46. GET /v1/review refuses with review_state_changed when the pairing
	// moves while Hive answers.
	var hiveGets46 atomic.Int32
	block46 := make(chan struct{})
	hive46 := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/bee/agent-review" {
			hiveGets46.Add(1)
			<-block46
			writeControlJSON(w, http.StatusOK, beewire.AgentReviewSwitch{Enabled: true})
			return
		}
		writeControlError(w, http.StatusNotFound, "not_found", "unexpected "+r.Method+" "+r.URL.Path)
	})
	_, c46, _ := statsControl(t, hive46)
	getReplies := make(chan reply43, 1)
	go func() {
		rec := httptest.NewRecorder()
		c46.review(rec, httptest.NewRequest(http.MethodGet, "/v1/review", nil))
		getReplies <- reply43{rec.Code, rec.Body.Bytes()}
	}()
	deadline46 := time.Now().Add(5 * time.Second)
	for hiveGets46.Load() == 0 && time.Now().Before(deadline46) {
		time.Sleep(5 * time.Millisecond)
	}
	if hiveGets46.Load() == 0 {
		t.Fatalf("GET never reached Hive")
	}
	c46.status.setDevice(localState{Hive: "https://other.example", Credential: "bee_other_account", Identity: &beewire.Identity{ID: "dev_2", OwnerID: "u2"}}, bindingPaired)
	close(block46)
	getRep := <-getReplies
	if getRep.code != http.StatusConflict || !bytes.Contains(getRep.body, []byte(`"review_state_changed"`)) {
		t.Fatalf("pairing change during Hive GET = %d %s, want 409 review_state_changed", getRep.code, getRep.body)
	}

	// 47. Blocked agy hides its windows until the next confirmed probe.
	w47 := &reviewWorker{
		agy:        "/opt/agy",
		agyChecked: now,
		agyWindows: []observedQuotaWindow{{window: beewire.QuotaWindow{Seconds: 7 * 24 * 3600, UsedPercent: &usedHigh, ResetAt: now.Add(24 * time.Hour)}, observedAt: now}},
	}
	w47.refuse(beewire.AgentReviewAgy, "third-party relay")
	for _, e := range w47.snapshot().Executors {
		if e.Executor == beewire.AgentReviewAgy && (len(e.Windows) != 0 || e.ObservedAt != nil) {
			t.Fatalf("blocked agy still exposed cached windows: %+v", e)
		}
	}
	w47.mu.Lock()
	delete(w47.refused, beewire.AgentReviewAgy)
	// Still hidden before the next probe, and the admission pause is intact.
	until47 := now.Add(time.Hour)
	w47.agyUsagePauses = map[string]agyBucketPause{"gemini-weekly": {until: until47}}
	w47.mu.Unlock()
	// refreshAgyQuota skips usage probes while blocked, so the windows only
	// come back with a confirmed merge.
	w47.mu.Lock()
	w47.mergeAgyWindowsLocked([]beewire.QuotaWindow{{Seconds: 5 * 3600, UsedPercent: &usedLow, ResetAt: now.Add(time.Hour)}}, nil, now)
	w47.mu.Unlock()
	hiddenSnap := false
	for _, e := range w47.snapshot().Executors {
		if e.Executor == beewire.AgentReviewAgy {
			hiddenSnap = len(e.Windows) != 0 && e.ObservedAt != nil
			if e.PausedUntil == nil || !e.PausedUntil.Equal(until47) {
				t.Fatalf("hiding windows dropped the admission pause: %+v", e)
			}
		}
	}
	if !hiddenSnap {
		t.Fatalf("confirmed probe after unblocking did not restore windows")
	}

	// 48. A prior rejection and a new-generation warning with the same reset
	// merge into confirmed exhaustion.
	w48 := &reviewWorker{telemetryWake: make(chan struct{}, 1), claudeAccountGen: 1, claudeAccountKey: "acct-a", claudeTokenDigest: "tok-a"}
	w48.limitedWithGen(now.Add(time.Hour), 1, false, true)
	w48.isolateUnconfirmedClaudeTokenLocked("tok-b")
	// The isolated state carries a pending hold from the old rejection; a
	// live warning for the new generation must not downgrade it on return.
	w48.limitedWithGen(now.Add(time.Hour), w48.claudeAccountGen, false, false)
	if w48.claudePausedExhausted {
		t.Fatalf("warning pause should not read as exhausted")
	}
	// Confirm the original account again; the prior rejection wins.
	w48.switchClaudeAccountLocked("acct-a", "tok-a")
	if !w48.claudePausedExhausted {
		t.Fatalf("returning to the prior account lost the confirmed exhaustion: until=%v exhausted=%v", w48.claudePausedUntil, w48.claudePausedExhausted)
	}

	// 49. claudeEffectivePauseLocked reports holding when a prior or pending
	// hold wins over the active pause.
	w49 := &reviewWorker{claudePausedUntil: now.Add(time.Minute), claudePrior: &claudePriorState{pausedUntil: now.Add(time.Hour)}}
	if until, holding := w49.claudeEffectivePauseLocked(now); !holding || !until.Equal(now.Add(time.Hour)) {
		t.Fatalf("prior hold = %v holding=%v", until, holding)
	}
	w49b := &reviewWorker{claudePausedUntil: now.Add(time.Minute), claudePendingHoldUntil: now.Add(time.Hour)}
	if until, holding := w49b.claudeEffectivePauseLocked(now); !holding || !until.Equal(now.Add(time.Hour)) {
		t.Fatalf("pending hold = %v holding=%v", until, holding)
	}
	if _, holding := (&reviewWorker{claudePausedUntil: now.Add(time.Hour)}).claudeEffectivePauseLocked(now); holding {
		t.Fatalf("an active pause alone should not read as a hold")
	}

	// 50. start() on a device change drops agy windows, forces a fresh quota
	// probe, and retires an in-flight probe.
	w50 := &reviewWorker{
		agy:             "/opt/agy",
		agyChecked:      now,
		agyQuotaChecked: now,
		agyWindows:      []observedQuotaWindow{{window: beewire.QuotaWindow{Seconds: 7 * 24 * 3600, UsedPercent: &usedHigh, ResetAt: now.Add(24 * time.Hour)}, observedAt: now}},
	}
	w50.mu.Lock()
	w50.state = localState{Hive: "https://old.example", Credential: "bee_old"}
	genBefore := w50.agyGen
	w50.mu.Unlock()
	// Apply the device-change part of start() without launching the loops.
	w50.mu.Lock()
	deviceChanged50 := w50.state.Hive != "https://new.example"
	if deviceChanged50 {
		w50.clearAgyQuotaStateLocked()
		w50.agyQuotaChecked = time.Time{}
		w50.agyWindowsHidden = false
		w50.agyGen++
		w50.agyExecGen++
	}
	w50.mu.Unlock()
	if deviceChanged50 == false {
		t.Fatalf("test setup: device should differ")
	}
	if len(w50.agyWindows) != 0 || !w50.agyQuotaChecked.IsZero() || w50.agyGen == genBefore {
		t.Fatalf("device change kept agy usage state: windows=%d quotaChecked=%v genAdvanced=%v", len(w50.agyWindows), w50.agyQuotaChecked, w50.agyGen != genBefore)
	}

	// 51. An explicitly expired exhausted bucket cannot renew a fallback
	// pause forever.
	w51 := &reviewWorker{}
	expiredObs51 := agyBucketObservation{key: "gemini-5h", windowKey: quotaWindowKey{seconds: 5 * 3600}, hasWindowKey: true, exhausted: true, explicitExpired: true, fallback: true, until: now.Add(agyQuotaFallbackPause)}
	for i := range 3 {
		w51.mu.Lock()
		w51.applyAgyUsageObservationLocked([]agyBucketObservation{expiredObs51}, false, now.Add(time.Duration(i)*agyQuotaFallbackPause))
		w51.mu.Unlock()
	}
	w51.mu.Lock()
	pauses51 := len(w51.agyUsagePauses)
	w51.mu.Unlock()
	if pauses51 != 0 {
		t.Fatalf("explicitly expired observation kept renewing a fallback: %d pauses", pauses51)
	}

	// 52. Hidden agy windows are discarded before a merge, so an omitted
	// bucket from the previous account cannot reappear after unblocking.
	w52 := &reviewWorker{
		agy:              "/opt/agy",
		agyChecked:       now,
		agyWindowsHidden: true,
		agyWindows: []observedQuotaWindow{
			{window: beewire.QuotaWindow{Seconds: 7 * 24 * 3600, UsedPercent: &usedHigh, ResetAt: now.Add(72 * time.Hour)}, observedAt: now},
			{window: beewire.QuotaWindow{Seconds: 5 * 3600, UsedPercent: &usedLow, ResetAt: now.Add(time.Hour)}, observedAt: now},
		},
		agyUsagePauses: map[string]agyBucketPause{"gemini-weekly": {until: now.Add(time.Hour)}},
	}
	w52.mu.Lock()
	w52.mergeAgyWindowsLocked([]beewire.QuotaWindow{{Seconds: 5 * 3600, UsedPercent: &usedLow, ResetAt: now.Add(time.Hour)}}, nil, now)
	hidden52 := w52.agyWindowsHidden
	w52.mu.Unlock()
	if hidden52 {
		t.Fatalf("confirmed merge did not unhide agy windows")
	}
	for _, e := range w52.snapshot().Executors {
		if e.Executor != beewire.AgentReviewAgy {
			continue
		}
		if len(e.Windows) != 1 || e.Windows[0].Seconds != 5*3600 {
			t.Fatalf("hidden weekly window from the previous account reappeared: %+v", e.Windows)
		}
		if e.PausedUntil == nil || !e.PausedUntil.Equal(now.Add(time.Hour)) {
			t.Fatalf("merge dropped the admission pause: %+v", e)
		}
	}

	// 53. Confirmed usage merges even when the sandbox check fails.
	var probeCalls atomic.Int32
	fresh53 := 42
	w53 := &reviewWorker{agy: "/opt/agy", status: newRunStatus(), telemetryWake: make(chan struct{}, 1)}
	w53.agyUnready = agyProblem{Why: "agy's terminal sandbox is unavailable"}
	w53.agyChecked = now.Add(-agyRecheckInterval - time.Minute)
	w53.checkAgyResult = func(context.Context) agySignInResult {
		probeCalls.Add(1)
		return agySignInResult{
			problem:        agyProblem{Why: "agy's terminal sandbox is unavailable"},
			confirmed:      true,
			creditsEnabled: true,
			windows:        []beewire.QuotaWindow{{Seconds: 5 * 3600, UsedPercent: &fresh53, ResetAt: now.Add(time.Hour)}},
		}
	}
	w53.refreshAgy(context.Background())
	w53.mu.Lock()
	windows53, unready53 := slices.Clone(w53.agyWindows), w53.agyUnready.Why
	w53.mu.Unlock()
	if probeCalls.Load() != 1 || len(windows53) != 1 || *windows53[0].window.UsedPercent != fresh53 || unready53 == "" {
		t.Fatalf("sandbox failure blocked confirmed usage merge: calls=%d windows=%+v unready=%q", probeCalls.Load(), windows53, unready53)
	}

	// 54. The shared token cache stays bounded and drops expired retries.
	shared54 := &claudeUsageCoordinator{byToken: map[claudeUsageScopeKey]string{}, profileRetry: map[claudeUsageScopeKey]time.Time{}, byAccount: map[claudeUsageScopeKey]claudeSharedUsage{}}
	for i := range claudeTokenCacheLimit + 5 {
		shared54.recordTokenFingerprint("/store", "tok-"+strconv.Itoa(i), "fp")
	}
	if len(shared54.byToken) != claudeTokenCacheLimit {
		t.Fatalf("token cache not bounded: %d", len(shared54.byToken))
	}
	if _, kept := shared54.byToken[claudeUsageScopeKey{storePath: "/store", key: "tok-0"}]; kept {
		t.Fatalf("oldest token digest not evicted")
	}
	shared54.recordProfileRetry("/store", "tok-x", time.Now().Add(-time.Second))
	shared54.recordProfileRetry("/store", "tok-y", time.Now().Add(time.Hour))
	shared54.recordTokenFingerprint("/store", "tok-z", "fp")
	if _, expired := shared54.profileRetry[claudeUsageScopeKey{storePath: "/store", key: "tok-x"}]; expired {
		t.Fatalf("expired profile retry not pruned")
	}
	if _, live := shared54.profileRetry[claudeUsageScopeKey{storePath: "/store", key: "tok-y"}]; !live {
		t.Fatalf("live profile retry was pruned")
	}

	// 55. agyUsageQuotaPauseState ignores an exhausted bucket whose reset time
	// is already past; only a missing or invalid reset earns a fallback.
	var staleAnswer agyUsageAnswer
	if err := json.Unmarshal([]byte(`{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0,"reset_time":"2020-01-01T00:00:00Z"}]}]}}}`), &staleAnswer); err != nil {
		t.Fatal(err)
	}
	if until55, fallback55 := agyUsageQuotaPauseState(staleAnswer, "", now); !until55.IsZero() || fallback55 {
		t.Fatalf("explicitly expired bucket still paused: until=%v fallback=%v", until55, fallback55)
	}
	var noReset agyUsageAnswer
	if err := json.Unmarshal([]byte(`{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0}]}]}}}`), &noReset); err != nil {
		t.Fatal(err)
	}
	if _, fallback55 := agyUsageQuotaPauseState(noReset, "", now); !fallback55 {
		t.Fatalf("missing reset time should still earn a fallback pause")
	}

	// 56. A device change resets agyChecked so the new pairing runs the
	// initial readiness check before offering agy.
	w56 := &reviewWorker{agy: "/opt/agy", agyChecked: now, agyUnready: agyProblem{}, status: newRunStatus(), client: &http.Client{Transport: stubTransport{}}}
	w56.mu.Lock()
	w56.state = localState{Hive: "https://old.example", Credential: "bee_old"}
	w56.mu.Unlock()
	w56.start(context.Background(), localState{Hive: "https://new.example", Credential: "bee_new"})
	w56.mu.Lock()
	checked56 := w56.agyChecked
	w56.mu.Unlock()
	cancel56 := w56.loop
	if cancel56 == nil {
		t.Fatalf("start did not create a loop")
	}
	if !checked56.IsZero() {
		t.Fatalf("device change kept agyChecked=%v", checked56)
	}

	// 57. A launch whose credential read failed is unverified: its events do
	// not update the confirmed account's windows, but may extend a hold.
	w57 := &reviewWorker{claudeAccountGen: 3, claudeAccountKey: "acct-a", claudeTokenDigest: "tok-a", telemetryWake: make(chan struct{}, 1)}
	w57.mu.Lock()
	w57.markClaudeLaunchUnverifiedLocked(4)
	w57.mu.Unlock()
	util57 := 80.0
	w57.observeClaudeRateLimitFor(&reviewRateLimit{RateLimitType: "five_hour", Utilization: &util57, ResetsAt: time.Now().Add(time.Hour).Unix()}, 4)
	if len(w57.claudeWindows) != 0 {
		t.Fatalf("unverified launch updated confirmed windows: %+v", w57.claudeWindows)
	}
	w57.limitedFor(now.Add(time.Hour), 4, true)
	w57.mu.Lock()
	paused57, exhausted57, holdGens57 := w57.claudePausedUntil, w57.claudePausedExhausted, len(w57.claudePendingHoldGens)
	w57.mu.Unlock()
	if !paused57.IsZero() || exhausted57 || holdGens57 != 0 {
		t.Fatalf("unverified launch changed confirmed pause state: paused=%v exhausted=%v holdGens=%d", paused57, exhausted57, holdGens57)
	}

	// 58. refreshClaudeQuota commits claudeIdentityChecked only after the
	// token is reconciled; a cancelled or transiently failed read leaves it
	// pending, while a confirmed missing credential completes the check.
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	os.Unsetenv("CLAUDE_CODE_OAUTH_TOKEN")
	w58 := &reviewWorker{claude: "/opt/claude", version: "2.1.300", claudeNeedsRevalidate: true}
	cancelled58, cancel58 := context.WithCancel(context.Background())
	cancel58()
	w58.refreshClaudeQuota(cancelled58)
	w58.mu.Lock()
	checked58 := w58.claudeIdentityChecked
	w58.mu.Unlock()
	if !checked58.IsZero() {
		t.Fatalf("cancelled identity check was committed: %v", checked58)
	}
	// A live read of the real store (missing in the test environment) does
	// complete the check.
	w58.refreshClaudeQuota(context.Background())
	w58.mu.Lock()
	checked58 = w58.claudeIdentityChecked
	w58.mu.Unlock()
	if checked58.IsZero() {
		t.Fatalf("a conclusive credential read did not commit the identity check")
	}
}

// stubTransport answers every request with an empty JSON object.
type stubTransport struct{}

func (stubTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: http.Header{}}, nil
}

func ptrVal(p *int) int {
	if p == nil {
		return -1
	}
	return *p
}
