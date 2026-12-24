package bee

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/tokhive/bee/beewire"
)

// While review tasks are on, the Bee tells Hive how each review CLI is doing,
// for the administrator's Agent Accounts page: ready, paused or why not, and
// the usage windows it happens to have seen. The report is for reading only.
// Nothing here decides which tasks the Bee takes, and nothing here queries an
// account: windows come from checks, reviews and supply reports that run
// anyway, each with the time it was observed.

const (
	// reviewStatusInterval is how often an unchanged report is repeated, and
	// how long a failed one waits.
	reviewStatusInterval = 2 * time.Minute
	// reviewStatusUnsupported is how long a Hive without the endpoint is left
	// alone.
	reviewStatusUnsupported = 30 * time.Minute
	// reviewStatusWindows is how many windows Hive takes per executor.
	reviewStatusWindows = 16
)

// reviewQuotaKey tells an executor's usage windows apart.
type reviewQuotaKey struct {
	seconds int
	scope   string
}

type reviewQuotaEntry struct {
	window beewire.QuotaWindow
	at     time.Time
}

// reviewStatusState is what status reports need to remember. reviewWorker.mu
// guards it.
type reviewStatusState struct {
	// confirmed is the pairing (reviewPairing) Hive last answered the review
	// switch for, and on what it answered. Nothing is reported to any other
	// pairing, nor on the word of another's Hive.
	confirmed string
	on        bool
	// since is when the pairing began: what was seen before it is not for its
	// Hive, though the Claude supply may still hold it.
	since time.Time
	// quota holds the windows seen, per executor.
	quota map[string]map[reviewQuotaKey]reviewQuotaEntry
	// sending is true while a report is on its way; next is when one is due
	// though nothing changed, and sent the last one Hive took.
	sending bool
	next    time.Time
	sent    string
}

// reviewPairing identifies the Hive device in state.
func reviewPairing(state localState) string {
	return state.Hive + "\x00" + state.Credential
}

// confirmPairing notes what Hive answered for the review switch of the device
// in state, unless the Bee has paired anew since.
func (w *reviewWorker) confirmPairing(state localState, enabled bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if reviewPairing(w.state) == reviewPairing(state) {
		w.reporting.confirmed, w.reporting.on = reviewPairing(state), enabled
	}
}

// observeQuota records usage windows of an executor's account as seen at at.
// whole says they are all the account has, so older ones not among them go.
func (w *reviewWorker) observeQuota(executor string, windows []beewire.QuotaWindow, at time.Time, whole bool) {
	if len(windows) == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if at.Before(w.reporting.since) {
		return
	}
	if w.reporting.quota == nil {
		w.reporting.quota = map[string]map[reviewQuotaKey]reviewQuotaEntry{}
	}
	seen := w.reporting.quota[executor]
	if seen == nil {
		seen = map[reviewQuotaKey]reviewQuotaEntry{}
		w.reporting.quota[executor] = seen
	}
	if whole {
		for key, entry := range seen {
			if entry.at.Before(at) {
				delete(seen, key)
			}
		}
	}
	for _, window := range windows {
		key := reviewQuotaKey{window.Seconds, window.Scope}
		if entry, ok := seen[key]; ok && entry.at.After(at) {
			continue
		}
		seen[key] = reviewQuotaEntry{window: window, at: at}
	}
}

// forgetAgyQuotaLocked drops the windows seen for agy when it is replaced or
// stops being ready: it may come back with another account, and the check that
// finds it ready reads them again. The caller holds w.mu.
func (w *reviewWorker) forgetAgyQuotaLocked() {
	delete(w.reporting.quota, beewire.AgentReviewAgy)
}

// quotaWindowsLocked is an executor's windows that have not reset, and when
// the oldest of them was observed. The caller holds w.mu.
func (w *reviewWorker) quotaWindowsLocked(executor string, now time.Time) ([]beewire.QuotaWindow, *time.Time) {
	var entries []reviewQuotaEntry
	for _, entry := range w.reporting.quota[executor] {
		if entry.window.ResetAt.After(now) {
			entries = append(entries, entry)
		}
	}
	if len(entries) == 0 {
		return nil, nil
	}
	slices.SortFunc(entries, func(a, b reviewQuotaEntry) int {
		if a.window.Seconds != b.window.Seconds {
			return a.window.Seconds - b.window.Seconds
		}
		return strings.Compare(a.window.Scope, b.window.Scope)
	})
	entries = entries[:min(len(entries), reviewStatusWindows)]
	windows := make([]beewire.QuotaWindow, 0, len(entries))
	oldest := entries[0].at
	for _, entry := range entries {
		windows = append(windows, entry.window)
		if entry.at.Before(oldest) {
			oldest = entry.at
		}
	}
	oldest = oldest.UTC()
	return windows, &oldest
}

// usedPercent is a used fraction in whole percent, rounded down so that only
// a window with nothing left reads as 100. The small addend keeps 0.29 from
// becoming 28.
func usedPercent(fraction float64) int {
	return int(math.Floor(max(0, min(1, fraction))*100 + 1e-9))
}

// claudeEventWindow is the usage window a rate limit event of a running
// review describes, if it says enough of one.
func claudeEventWindow(info *reviewRateLimit) (beewire.QuotaWindow, bool) {
	if info == nil || info.ResetsAt <= 0 {
		return beewire.QuotaWindow{}, false
	}
	window := beewire.QuotaWindow{ResetAt: time.Unix(info.ResetsAt, 0).UTC()}
	switch info.RateLimitType {
	case "five_hour":
		window.Seconds = 5 * 3600
	case "seven_day":
		window.Seconds = 7 * 24 * 3600
	case "seven_day_opus":
		window.Seconds, window.Scope = 7*24*3600, "opus"
	case "seven_day_sonnet":
		window.Seconds, window.Scope = 7*24*3600, "sonnet"
	default:
		return beewire.QuotaWindow{}, false
	}
	used := 100
	if info.Status != "rejected" {
		// A little over 1 is a window overrun; far over is not a share.
		var share *float64
		if json.Unmarshal(info.Utilization, &share) != nil || share == nil || *share > 2 {
			return beewire.QuotaWindow{}, false
		}
		used = usedPercent(*share)
	}
	window.UsedPercent = &used
	return window, true
}

// observeSupplyQuota takes the usage windows the Claude supply just read, when
// it reads the same sign-in reviews use: Claude Code's own store, with no
// token in the environment to replace it.
func (w *reviewWorker) observeSupplyQuota(source *claudeSource, snapshot beewire.Capabilities) {
	if w == nil || snapshot.Status != "ready" || source.Store != defaultClaudeStore() || os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") != "" {
		return
	}
	if source.ConfigDir != nil {
		configured, err := resolveClaudeStore(source.Store, source.ConfigDir)
		own, ownErr := resolveClaudeStore(source.Store, nil)
		if err != nil || ownErr != nil || configured.namespace != own.namespace {
			return
		}
	}
	// The snapshot is stamped now even when it repeats the last query.
	w.observeQuota(beewire.AgentReviewClaude, snapshot.Windows, source.capabilities.cachedAt, true)
}

// agyUsageWindows are the Gemini usage windows in an `agy usage` answer. A
// bucket without a known length or share left says nothing and is left out, so
// what was seen of it before stands. One without a coming reset is kept: it
// replaces what was seen before and is itself not reported. Of two for the
// same window, one still to reset counts first, then the fuller.
func agyUsageWindows(answer agyUsageAnswer, now time.Time) []beewire.QuotaWindow {
	if answer.Command == nil {
		return nil
	}
	var out []beewire.QuotaWindow
	for _, group := range answer.Command.Data.Groups {
		groupGemini := strings.Contains(strings.ToLower(group.Name), "gemini")
		for _, bucket := range group.Buckets {
			id := strings.ToLower(strings.TrimSpace(bucket.ID))
			if !strings.HasPrefix(id, "gemini-") && (id != "" || !groupGemini) || bucket.RemainingFraction == nil {
				continue
			}
			length := strings.ToLower(strings.TrimSpace(bucket.Window))
			scope := strings.TrimPrefix(id, "gemini-")
			for _, suffix := range []string{"5h", "weekly"} {
				if rest, ok := strings.CutSuffix(scope, suffix); ok {
					scope = strings.TrimSuffix(rest, "-")
					if length == "" {
						length = suffix
					}
				}
			}
			window := beewire.QuotaWindow{Scope: scope}
			switch length {
			case "5h":
				window.Seconds = 5 * 3600
			case "weekly":
				window.Seconds = 7 * 24 * 3600
			default:
				continue
			}
			reset, err := time.Parse(time.RFC3339, bucket.ResetTime)
			if err != nil || !reset.After(now) {
				reset = time.Time{}
			}
			if len(scope) > 64 {
				continue
			}
			used := usedPercent(1 - *bucket.RemainingFraction)
			window.UsedPercent, window.ResetAt = &used, reset.UTC()
			same := slices.IndexFunc(out, func(o beewire.QuotaWindow) bool {
				return o.Seconds == window.Seconds && o.Scope == window.Scope
			})
			if same < 0 {
				out = append(out, window)
				continue
			}
			current := out[same]
			if current.ResetAt.IsZero() != reset.IsZero() {
				if current.ResetAt.IsZero() {
					out[same] = window
				}
			} else if used > *current.UsedPercent {
				out[same] = window
			}
		}
	}
	return out
}

// statusReport is the report as of now. Its reasons are fixed texts: what a
// CLI printed or where a setting lies stays on this machine.
func (w *reviewWorker) statusReport() beewire.AgentReviewStatusReport {
	review := w.snapshot()
	now := time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	report := beewire.AgentReviewStatusReport{Kinds: slices.Clone(reviewTaskKinds), Concurrency: review.Concurrency, ObservedAt: now.UTC()}
	if w.plainClaims {
		report.Kinds = []string{beewire.AgentTaskReview}
	}
	for _, e := range review.Executors {
		status := beewire.AgentReviewExecutorStatus{Executor: e.Executor, State: e.State, Version: e.Version}
		// snapshot calls a paused agy not ready; only a broken one has a fix.
		held := e.PausedUntil != nil || e.PendingRecheck
		if held && (e.State == reviewExecutorReady || e.State == reviewExecutorNotReady && e.Fix == "") {
			status.State = beewire.AgentReviewStatePaused
		}
		switch status.State {
		case beewire.AgentReviewStatePaused:
			status.PausedUntil = e.PausedUntil
			status.Reason = e.Executor + " is waiting for a usage recheck"
			if e.PausedUntil != nil {
				status.Reason = e.Executor + " is near or at its usage limit until " + e.PausedUntil.UTC().Format(time.RFC3339)
			}
		case beewire.AgentReviewStateMissing:
			status.Reason, status.Fix = e.Executor+" is not installed", reviewInstallFix(e.Executor)
		case beewire.AgentReviewStateBlocked:
			status.Reason = "a third-party API setting keeps " + e.Executor + " from review tasks"
			status.Fix = "run bee doctor on the Bee host, remove the setting and restart Bee"
		case beewire.AgentReviewStateNotReady:
			status.Reason, status.Fix = "agy's terminal sandbox is unavailable", "run bee doctor on the Bee host"
			if e.Fix == agySignInFix {
				status.Reason, status.Fix = "agy's sign-in failed or could not be checked", agySignInFix
			}
		}
		if status.State == beewire.AgentReviewStateReady || status.State == beewire.AgentReviewStatePaused {
			status.Windows, status.ObservedAt = w.quotaWindowsLocked(e.Executor, now)
		}
		report.Executors = append(report.Executors, status)
	}
	return report
}

// reportStatus sends the report when it changed or is due again, without
// holding up the caller: the claiming loop.
func (w *reviewWorker) reportStatus(ctx context.Context) {
	report := w.statusReport()
	if !report.Valid() {
		slog.Debug("review status not reported", "module", "review", "error", "invalid report")
		return
	}
	// Times of observation alone do not make a report worth sending.
	same := report
	same.ObservedAt = time.Time{}
	same.Executors = slices.Clone(report.Executors)
	for i := range same.Executors {
		same.Executors[i].ObservedAt = nil
	}
	raw, err := json.Marshal(same)
	if err != nil {
		return
	}
	content, now := string(raw), time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	state, s := w.state, &w.reporting
	changed := s.sent != "" && s.sent != content
	if !w.enabled || !s.on || s.sending || s.confirmed != reviewPairing(state) || now.Before(s.next) && !changed {
		return
	}
	s.sending = true
	w.workers.Go(func() {
		err := callState(ctx, w.client, state, "/api/bee/agent-review/status", http.MethodPut, report, nil)
		w.mu.Lock()
		defer w.mu.Unlock()
		s.sending = false
		if reviewPairing(w.state) != reviewPairing(state) {
			return
		}
		s.sent, s.next = content, time.Now().Add(reviewStatusInterval)
		if err == nil {
			return
		}
		s.sent = ""
		var failure *apiFailure
		if errors.As(err, &failure) && (failure.Status == http.StatusNotFound || failure.Status == http.StatusMethodNotAllowed) {
			s.next = time.Now().Add(reviewStatusUnsupported)
		}
		slog.Debug("review status not reported", "module", "review", "error", err.Error())
	})
}
