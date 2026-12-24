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

// snapshot is what the worker knows without asking Hive.
func (w *reviewWorker) snapshot() controlReview {
	review := controlReview{Available: true, Concurrency: beewire.AgentReviewConcurrency, Running: []controlReviewTask{}}
	home, _ := os.UserHomeDir()
	for _, executor := range []string{beewire.AgentReviewClaude, beewire.AgentReviewAgy} {
		path := w.cli(executor)
		e := controlReviewExecutor{Executor: executor, Path: path}
		for _, setting := range reviewSettings(executor, os.Environ(), home) {
			if !setting.Blocking {
				e.Warnings = append(e.Warnings, setting.Where)
			}
		}
		w.mu.Lock()
		now := time.Now()
		if executor == beewire.AgentReviewClaude {
			e.Version = w.version
			if now.Before(w.claudePausedUntil) {
				until := w.claudePausedUntil
				e.PausedUntil = &until
			}
		} else {
			e.Version = w.agyRelease
			until, pending := w.agyEffectivePauseStateLocked(now)
			if now.Before(until) {
				e.PausedUntil = &until
			}
			e.PendingRecheck = pending
		}
		agyUnready, agyChecked := w.agyUnready, w.agyChecked
		w.mu.Unlock()
		switch blocked := w.reviewBlocked(executor); {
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
	if time.Now().Before(w.claudePausedUntil) {
		until := w.claudePausedUntil
		review.PausedUntil = &until
	}
	w.mu.Unlock()
	slices.SortFunc(review.Running, func(a, b controlReviewTask) int { return a.StartedAt.Compare(b.StartedAt) })
	return review
}

func reviewInstallFix(executor string) string {
	if executor == beewire.AgentReviewAgy {
		return "install the Antigravity CLI and sign in with Google, or choose where agy is"
	}
	return "install Claude Code and sign in with your Claude subscription, or choose where claude is"
}

// heard records the switch as Hive just answered it.
func (w *reviewWorker) heard(enabled bool) {
	w.mu.Lock()
	changed := w.enabled != enabled
	w.enabled, w.switchChecked = enabled, time.Now()
	w.mu.Unlock()
	if changed {
		w.wake()
	}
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
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	var current beewire.AgentReviewSwitch
	if err := callState(ctx, c.client, state, "/api/bee/agent-review", http.MethodGet, nil, &current); err != nil {
		review.Problem = &controlProblem{Code: "hive_unavailable", Message: err.Error()}
	} else {
		review.Enabled = &current.Enabled
		if worker != nil {
			worker.confirmPairing(state, current.Enabled)
			worker.heard(current.Enabled)
		}
	}
	writeControlJSON(w, http.StatusOK, review)
}

// setReview answers PUT /v1/review: it sets the switch in Hive, for every
// Bee of the account, and this Bee follows it at once.
func (c *controlServer) setReview(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Enabled *bool `json:"enabled"`
	}
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || input.Enabled == nil {
		writeControlError(w, http.StatusBadRequest, "invalid_request", `body must be {"enabled": true} or {"enabled": false}`)
		return
	}
	state, ok := c.paired(w)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	var result beewire.AgentReviewSwitch
	if err := callState(ctx, c.client, state, "/api/bee/agent-review", http.MethodPut, beewire.AgentReviewSwitch{Enabled: *input.Enabled}, &result); err != nil {
		writeControlError(w, http.StatusBadGateway, "review_unconfirmed", fmt.Sprintf("Hive did not confirm the change: %v", err))
		return
	}
	review := controlReview{Executors: []controlReviewExecutor{}, Running: []controlReviewTask{}, Concurrency: beewire.AgentReviewConcurrency}
	if worker := c.reviewWorker(); worker != nil {
		worker.confirmPairing(state, result.Enabled)
		worker.setEnabled(result.Enabled)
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
