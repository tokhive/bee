package bee

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/tokhive/bee/beewire"
)

// The control interface shows Agent mode PR review: the Provider's switch,
// kept in Hive, each review CLI as this Bee sees it, and the reviews it runs.
// The desktop app turns the switch on and off here; bee review does the same
// from the command line.

// reviewProxyOf is the local proxy Bee's own connections use, for the review
// CLIs to use too: the one in the egress configuration or the desktop app's
// network setting. Empty for none.
func reviewProxyOf(egress *egressConfig) string {
	if egress == nil || egress.ConnectProxy == "" {
		return ""
	}
	address, err := localConnectProxy(egress.ConnectProxy)
	if err != nil {
		return ""
	}
	return "http://" + address
}

// reviewProxyNames are the variables through which a review CLI, or the
// download of the repository, finds a proxy.
var reviewProxyNames = []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"}

// reviewProxyEnv sends a review CLI through proxy. A proxy the environment
// already names wins, as it does for Bee's own connections: a Bee started
// from a shell keeps the shell's.
func reviewProxyEnv(environ []string, proxy string) []string {
	if proxy == "" {
		return environ
	}
	noProxy := false
	for _, entry := range environ {
		name, value, _ := strings.Cut(entry, "=")
		if value != "" && slices.Contains(reviewProxyNames, name) {
			return environ
		}
		if strings.EqualFold(name, "NO_PROXY") {
			noProxy = true
		}
	}
	out := append(slices.Clip(environ), "HTTPS_PROXY="+proxy, "https_proxy="+proxy, "HTTP_PROXY="+proxy, "http_proxy="+proxy)
	if !noProxy {
		out = append(out, "NO_PROXY=localhost,127.0.0.1,::1")
	}
	return out
}

// reviewDownloadProxy is the proxy the repository download goes through: the
// environment's, else proxy.
func reviewDownloadProxy(proxy string) func(*http.Request) (*url.URL, error) {
	return func(r *http.Request) (*url.URL, error) {
		if fromEnv, err := http.ProxyFromEnvironment(r); fromEnv != nil || err != nil || proxy == "" {
			return fromEnv, err
		}
		return url.Parse(proxy)
	}
}

// Executor states the control interface reports.
const (
	reviewExecutorReady = "ready"
	// reviewExecutorMissing: the CLI was not found.
	reviewExecutorMissing = "missing"
	// reviewExecutorBlocked: a third-party setting, or claude answering
	// from elsewhere, keeps the Bee from taking its tasks.
	reviewExecutorBlocked = "blocked"
	// reviewExecutorNotReady: agy is not signed in or its sandbox cannot
	// run.
	reviewExecutorNotReady = "not_ready"
	// reviewExecutorUnchecked: agy is checked once review tasks are on.
	reviewExecutorUnchecked = "unchecked"
)

type controlReview struct {
	// Enabled is the Provider's switch in Hive, for every Bee of the
	// account; absent when Hive could not be asked, and Problem says why.
	Enabled *bool           `json:"enabled,omitempty"`
	Problem *controlProblem `json:"problem,omitempty"`
	// Available is false for a Bee that cannot take review tasks at all:
	// one started from the command line without an egress configuration.
	Available   bool                    `json:"available"`
	Executors   []controlReviewExecutor `json:"executors"`
	Running     []controlReviewTask     `json:"running"`
	Concurrency int                     `json:"concurrency"`
	// PausedUntil is when claude's usage limit resets, while it keeps
	// claude out of claims; agy still takes tasks meanwhile.
	PausedUntil *time.Time `json:"paused_until,omitempty"`
}

type controlReviewExecutor struct {
	Executor string `json:"executor"`
	State    string `json:"state"`
	Path     string `json:"path,omitempty"`
	Version  string `json:"version,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Fix      string `json:"fix,omitempty"`
	// PausedUntil is when this executor's usage limit resets, while it is
	// held out of claims. PendingRecheck is true when a fallback pause
	// expired and the worker is withholding claims until a usage recheck runs.
	PausedUntil    *time.Time `json:"paused_until,omitempty"`
	PendingRecheck bool       `json:"pending_recheck,omitempty"`
	// Exhausted is true when PausedUntil came from a rejected request rather
	// than an allowed_warning or a temporary hold during account verification.
	// It is not serialised; statusReport uses it to pick a reason.
	Exhausted bool `json:"-"`
	// Windows are the executor's latest observed quota windows.
	Windows    []beewire.QuotaWindow `json:"windows,omitempty"`
	ObservedAt *time.Time            `json:"observed_at,omitempty"`
	// Warnings are third-party settings reviews ignore.
	Warnings []string `json:"warnings,omitempty"`
}

type controlReviewTask struct {
	ID          string    `json:"id"`
	Executor    string    `json:"executor"`
	Repository  string    `json:"repository"`
	PullRequest int       `json:"pull_request"`
	Model       string    `json:"model"`
	StartedAt   time.Time `json:"started_at"`
	// CostUSD is the buyer's cost so far, at the task's prices.
	CostUSD string `json:"cost_usd,omitempty"`
}

// reviewSnapshot is what snapshot read for statusReport in addition to the
// controlReview itself. Each executor's entries were captured under the same
// w.mu hold as its controlReviewExecutor.
type reviewSnapshot struct {
	review  controlReview
	entries map[string][]observedQuotaWindow
	// agyUnready is the readiness problem seen at the same time as the agy
	// executor entry.
	agyUnready agyProblem
	refused    map[string]bool
	// plainClaims is true when reviews are limited to plain claims.
	plainClaims bool
}

// snapshot is what the worker knows without asking Hive.
func (w *reviewWorker) snapshot() controlReview {
	return w.reviewSnapshot().review
}

// reviewSnapshot is snapshot plus the per-executor details that statusReport
// needs but GET /v1/review does not serialise. Every field is read under the
// same w.mu hold as the matching controlReviewExecutor, so one report can
// never mix two versions of an executor.
func (w *reviewWorker) reviewSnapshot() reviewSnapshot {
	review := controlReview{Available: true, Concurrency: beewire.AgentReviewConcurrency, Running: []controlReviewTask{}}
	snap := reviewSnapshot{review: review, entries: map[string][]observedQuotaWindow{}}
	home, _ := os.UserHomeDir()
	for _, executor := range []string{beewire.AgentReviewClaude, beewire.AgentReviewAgy} {
		path := w.cli(executor)
		e := controlReviewExecutor{Executor: executor, Path: path}
		for _, setting := range reviewSettings(executor, os.Environ(), home) {
			if !setting.Blocking {
				e.Warnings = append(e.Warnings, setting.Where)
			}
		}
		blocked := w.reviewBlocked(executor)
		w.mu.Lock()
		now := time.Now()
		if executor == beewire.AgentReviewClaude {
			e.Version = w.version
			if path == "" || blocked != "" {
				if !w.claudeNeedsRevalidate || !w.claudeWindowsHidden {
					w.claudeNeedsRevalidate = true
					w.claudeWindowsHidden = true
					w.claudeIdentityChecked = time.Time{}
					w.claudeCredRetryAt = time.Time{}
				}
			} else {
				if until, _ := w.claudeEffectivePauseLocked(now); now.Before(until) {
					e.PausedUntil = &until
					e.Exhausted = w.claudePausedExhausted && now.Before(w.claudePausedUntil) && !until.After(w.claudePausedUntil)
				}
				if !w.claudeWindowsHidden {
					e.Windows, e.ObservedAt = w.claudeQuotaSnapshotLocked(now)
				}
			}
		} else {
			e.Version = w.agyRelease
			if path == "" || blocked != "" {
				w.hideAgyWindowsLocked()
			}
			until, pending := w.agyEffectivePauseStateLocked(now)
			if now.Before(until) {
				e.PausedUntil = &until
			}
			e.PendingRecheck = pending
			e.Windows, e.ObservedAt = w.agyQuotaSnapshotLocked(now)
		}
		// Keep the raw observed entries for statusReport, in the same lock
		// hold as the executor entry itself.
		switch executor {
		case beewire.AgentReviewClaude:
			snap.entries[executor] = slices.Clone(w.claudeWindows)
		default:
			snap.entries[executor] = slices.Clone(w.agyWindows)
		}
		agyUnready, agyChecked := w.agyUnready, w.agyChecked
		if executor == beewire.AgentReviewAgy {
			snap.agyUnready = agyUnready
			snap.refused = make(map[string]bool, len(w.refused))
			for execName, why := range w.refused {
				if why != "" {
					snap.refused[execName] = true
				}
			}
			snap.plainClaims = w.plainClaims
		}
		w.mu.Unlock()
		switch {
		case path == "":
			e.State = reviewExecutorMissing
			e.Fix = reviewInstallFix(executor)
		case blocked != "":
			e.State, e.Reason = reviewExecutorBlocked, blocked
			e.Fix = "remove it: a third-party API cannot vouch for the model"
		case executor == beewire.AgentReviewAgy && agyUnready.Why != "":
			e.State, e.Reason, e.Fix = reviewExecutorNotReady, agyUnready.Why, agyUnready.Fix
		case executor == beewire.AgentReviewAgy && e.PausedUntil != nil:
			e.State = reviewExecutorNotReady
			e.Reason = "agy is at its usage limit until " + e.PausedUntil.UTC().Format(time.RFC3339)
		case executor == beewire.AgentReviewAgy && e.PendingRecheck:
			e.State = reviewExecutorNotReady
			e.Reason = "agy is waiting for a usage recheck before resuming"
		case executor == beewire.AgentReviewAgy && agyChecked.IsZero():
			e.State = reviewExecutorUnchecked
		default:
			e.State = reviewExecutorReady
		}
		review.Executors = append(review.Executors, e)
		snap.review = review
	}
	w.mu.Lock()
	for _, active := range w.running {
		task := controlReviewTask{ID: active.task.ID, Executor: active.task.Executor, Repository: active.task.Repository, PullRequest: active.task.PullRequest, Model: active.task.Model, StartedAt: active.started}
		if task.Executor == "" {
			task.Executor = beewire.AgentReviewClaude
		}
		if active.meter != nil {
			task.CostUSD, _ = active.meter.snapshot()
		}
		review.Running = append(review.Running, task)
	}
	now := time.Now()
	if until, _ := w.claudeEffectivePauseLocked(now); now.Before(until) {
		review.PausedUntil = &until
	}
	w.mu.Unlock()
	slices.SortFunc(review.Running, func(a, b controlReviewTask) int { return a.StartedAt.Compare(b.StartedAt) })
	snap.review = review
	return snap
}

func reviewInstallFix(executor string) string {
	if executor == beewire.AgentReviewAgy {
		return "install the Antigravity CLI and sign in with Google, or choose where agy is"
	}
	return "install Claude Code and sign in with your Claude subscription, or choose where claude is"
}

// heard records the switch as Hive just answered a GET, returning false when
// a newer PUT, GET, re-pairing, or post-announcement disabled race superseded
// it meanwhile.
func (w *reviewWorker) heard(enabled bool, expectedRev, seq, expectedAnnounce uint64, device localState) bool {
	w.mu.Lock()
	if w.switchRev != expectedRev || (w.state.Hive != "" && (w.state.Hive != device.Hive || w.state.Credential != device.Credential)) {
		w.mu.Unlock()
		return false
	}
	if seq < w.switchAppliedSeq {
		same := enabled == w.enabled
		w.mu.Unlock()
		return same
	}
	if !enabled && w.switchAnnounceSeq != expectedAnnounce {
		// An announcement arrived while this GET sampled disabled. Apply the
		// disabled state, cancel telemetry, and leave switchChecked zero so
		// the queued wake re-checks Hive before claiming.
		w.switchAppliedSeq = seq
		w.enabled = false
		w.switchChecked = time.Time{}
		w.cancelTelemetryLocked()
		w.mu.Unlock()
		w.wake()
		return false
	}
	w.switchAppliedSeq = seq
	changed := w.enabled != enabled
	w.enabled, w.switchChecked = enabled, time.Now()
	if !enabled {
		w.cancelTelemetryLocked()
	}
	w.mu.Unlock()
	if changed {
		w.wake()
		if enabled {
			w.wakeTelemetry()
		}
	}
	return true
}

// review answers GET /v1/review: the switch from Hive and the rest from the
// worker.
func (c *controlServer) review(w http.ResponseWriter, r *http.Request) {
	worker := c.reviewWorker()
	review := controlReview{Executors: []controlReviewExecutor{}, Running: []controlReviewTask{}, Concurrency: beewire.AgentReviewConcurrency}
	if worker != nil {
		review = worker.snapshot()
	}
	if r.URL.Query().Get("local") == "1" {
		writeControlJSON(w, http.StatusOK, review)
		return
	}
	state, binding := c.status.device()
	if binding != bindingPaired || state.Identity == nil {
		review.Problem = &controlProblem{Code: "not_paired", Message: "this Bee is not paired with Hive"}
		writeControlJSON(w, http.StatusOK, review)
		return
	}
	var startRev, seq, startAnnounce uint64
	if worker != nil {
		startRev, seq, startAnnounce = worker.beginSwitchGet()
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	var current beewire.AgentReviewSwitch
	if err := callState(ctx, c.client, state, "/api/bee/agent-review", http.MethodGet, nil, &current); err != nil {
		review.Problem = &controlProblem{Code: "hive_unavailable", Message: err.Error()}
	} else {
		// The pairing can move while Hive answers, before the worker's own
		// state catches up in start; never apply the old account's switch.
		if currentDevice, currentBinding := c.status.device(); currentBinding != bindingPaired || currentDevice.Identity == nil || reviewDeviceDigest(currentDevice) != reviewDeviceDigest(state) {
			writeControlError(w, http.StatusConflict, "review_state_changed", "this Bee's device pairing changed while checking Hive; retry")
			return
		}
		if worker != nil && !worker.heard(current.Enabled, startRev, seq, startAnnounce, state) {
			writeControlError(w, http.StatusConflict, "review_state_changed", "review switch or device pairing changed while checking Hive; retry")
			return
		}
		review.Enabled = &current.Enabled
	}
	writeControlJSON(w, http.StatusOK, review)
}

// setReview answers PUT /v1/review: it sets the switch in Hive, for every
// Bee of the account, and this Bee follows it at once.
func (c *controlServer) setReview(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Enabled              *bool  `json:"enabled"`
		ExpectedDeviceDigest string `json:"expected_device_digest,omitempty"`
	}
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || input.Enabled == nil {
		writeControlError(w, http.StatusBadRequest, "invalid_request", `body must be {"enabled": true} or {"enabled": false}`)
		return
	}
	// Capture the pairing before queueing behind earlier PUTs: a pairing that
	// completes while this request waits must not have its switch changed.
	state, binding := c.status.device()
	c.reviewSwitchMu.Lock()
	defer c.reviewSwitchMu.Unlock()
	if binding != bindingPaired || state.Identity == nil {
		writeControlError(w, http.StatusConflict, "not_paired", "this Bee is not paired with Hive")
		return
	}
	if input.ExpectedDeviceDigest != "" && input.ExpectedDeviceDigest != reviewDeviceDigest(state) {
		writeControlError(w, http.StatusConflict, "device_mismatch", "local Bee is running a different device pairing")
		return
	}
	if current, currentBinding := c.status.device(); currentBinding != bindingPaired || current.Identity == nil || reviewDeviceDigest(current) != reviewDeviceDigest(state) {
		writeControlError(w, http.StatusConflict, "device_changed", "this Bee's device pairing changed while waiting to update review tasks; refresh and retry")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	var result beewire.AgentReviewSwitch
	if err := callState(ctx, c.client, state, "/api/bee/agent-review", http.MethodPut, beewire.AgentReviewSwitch{Enabled: *input.Enabled}, &result); err != nil {
		writeControlError(w, http.StatusBadGateway, "review_unconfirmed", fmt.Sprintf("Hive did not confirm the change: %v", err))
		return
	}
	// The pairing can move while Hive answers: the runner adopts the new device
	// at once while the review worker keeps the old one until it reconnects,
	// so check the binding before applying or publishing anything.
	if current, currentBinding := c.status.device(); currentBinding != bindingPaired || current.Identity == nil || reviewDeviceDigest(current) != reviewDeviceDigest(state) {
		writeControlError(w, http.StatusConflict, "device_changed", "this Bee's device pairing changed while Hive confirmed the change; refresh and retry")
		return
	}
	review := controlReview{Executors: []controlReviewExecutor{}, Running: []controlReviewTask{}, Concurrency: beewire.AgentReviewConcurrency}
	if worker := c.reviewWorker(); worker != nil {
		if !worker.setEnabledFor(result.Enabled, state) {
			writeControlError(w, http.StatusConflict, "device_changed", "this Bee's device pairing changed while updating review tasks; refresh and retry")
			return
		}
		review = worker.snapshot()
	}
	review.Enabled = &result.Enabled
	c.status.publish(controlEvent{Name: "review", Data: map[string]any{"changed": "switch", "enabled": result.Enabled}})
	writeControlJSON(w, http.StatusOK, review)
}

func (c *controlServer) reviewWorker() *reviewWorker {
	if c.egress == nil {
		return nil
	}
	return c.egress.review
}
