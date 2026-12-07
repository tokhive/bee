package bee

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"sync"
	"time"

	"github.com/tokhive/bee/beewire"
)

// Agent mode PR review (hive ADR 0053): when the Provider turns review tasks
// on, Hive hands this Bee pull requests to review with the Provider's own
// sign-in: Claude Code (`claude -p`) for Claude models, the Antigravity CLI
// (`agy`) for Gemini models. The Bee downloads the head commit, removes the
// files that could instruct the agent, runs it read only, keeps the running
// cost against the buyer's cap, and reports the findings and the tokens used.
// The switch lives in Hive, apart from every platform's supply switch.

const (
	// reviewPoll is how often the Bee asks for a task without being told
	// one is waiting, in case an announcement was lost.
	reviewPoll = 30 * time.Second
	// reviewSwitchCheck is how often the Bee rereads the Provider's switch.
	reviewSwitchCheck = 5 * time.Minute
	// reviewClaimLimit bounds a claim's answer, which carries the diff.
	reviewClaimLimit = 4 << 20
)

// reviewHeartbeat is how often a running review reports its progress, from
// the moment it starts. Hive takes a task back after 90 seconds without one.
// Tests shorten it.
var reviewHeartbeat = 20 * time.Second

// reviewWorker claims review tasks and runs up to
// beewire.AgentReviewConcurrency at once. It outlives a dropped connection:
// a running review reports over HTTPS and goes on while the tunnel
// reconnects.
type reviewWorker struct {
	state  localState
	client *http.Client
	// claude and agy are the CLIs found, empty for one that is not.
	claude  string
	agy     string
	version string
	wakeup  chan struct{}
	// execute runs one task; tests replace it.
	execute func(context.Context, beewire.AgentReviewTask) beewire.AgentReviewResult

	mu      sync.Mutex
	running map[string]bool
	// refused holds the executors a review caught answering from somewhere
	// other than their vendor, with why, until the Bee restarts.
	refused      map[string]string
	blockedNoted map[string]string
	// pausedUntil holds claims back while claude's usage limit is reached.
	pausedUntil time.Time
	// agyUnready is why agy is not ready for review tasks, as the last check
	// or review found it, and agyChecked when (refreshAgy).
	agyUnready agyProblem
	agyChecked time.Time
	// checkAgy checks agy's readiness; tests replace it.
	checkAgy func(context.Context) agyProblem
}

// newReviewWorker returns nil when neither Claude Code nor the Antigravity
// CLI is installed: such a Bee does not offer review tasks to Hive at all.
// BEE_CLAUDE_BIN and BEE_AGY_BIN name the CLIs to run instead of the ones on
// PATH.
func newReviewWorker(ctx context.Context, state localState) *reviewWorker {
	claude, agy := reviewCLI("claude", "BEE_CLAUDE_BIN"), reviewCLI("agy", "BEE_AGY_BIN")
	if claude == "" && agy == "" {
		return nil
	}
	client := httpClient()
	client.Timeout = 30 * time.Second
	w := &reviewWorker{state: state, client: client, claude: claude, agy: agy, wakeup: make(chan struct{}, 1), running: map[string]bool{}}
	if claude != "" {
		w.version = claudeVersion(ctx)
	}
	w.execute = w.review
	return w
}

// reviewCLI finds a CLI by name on PATH, or as the environment variable
// names it; empty when it is not there.
func reviewCLI(name, override string) string {
	if bin := os.Getenv(override); bin != "" {
		name = bin
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return ""
	}
	return path
}

// executors are the CLIs this Bee can run tasks with now: installed, not
// refused for a third-party setting (reviewBlocked) and, for agy, signed in
// with a sandbox that runs (refreshAgy).
func (w *reviewWorker) executors() []string {
	var out []string
	for executor, path := range map[string]string{beewire.AgentReviewClaude: w.claude, beewire.AgentReviewAgy: w.agy} {
		if path == "" {
			continue
		}
		why := w.reviewBlocked(executor)
		if why == "" && executor == beewire.AgentReviewAgy {
			why = w.agyNotReady()
		}
		if why != "" {
			w.noteBlocked(executor, why)
			continue
		}
		out = append(out, executor)
	}
	slices.Sort(out)
	return out
}

// noteBlocked logs once per reason that an executor is not offered.
func (w *reviewWorker) noteBlocked(executor, why string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.blockedNoted == nil {
		w.blockedNoted = map[string]string{}
	}
	if w.blockedNoted[executor] == why {
		return
	}
	w.blockedNoted[executor] = why
	slog.Warn("review tasks refused for an executor", "module", "review", "executor", executor, "reason", why)
}

// wake asks the worker to claim now; Hive announced a waiting task.
func (w *reviewWorker) wake() {
	select {
	case w.wakeup <- struct{}{}:
	default:
	}
}

// run claims whenever Hive announces a task, and polls while the
// Provider's switch is on. The switch is read from Hive now and then, since
// it is kept there.
func (w *reviewWorker) run(ctx context.Context) {
	ticker := time.NewTicker(reviewPoll)
	defer ticker.Stop()
	enabled, checked := false, time.Time{}
	for {
		if time.Since(checked) >= reviewSwitchCheck {
			var current beewire.AgentReviewSwitch
			if err := callState(ctx, w.client, w.state, "/api/bee/agent-review", http.MethodGet, nil, &current); err == nil {
				enabled = current.Enabled
			}
			checked = time.Now()
		}
		if enabled {
			w.refreshAgy(ctx)
			w.claim(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-w.wakeup:
			// Hive announces only to a Provider whose switch is on.
			enabled = true
		case <-ticker.C:
		}
	}
}

// claim takes tasks until the Bee runs as many as it may or Hive has none.
func (w *reviewWorker) claim(ctx context.Context) {
	for ctx.Err() == nil {
		w.mu.Lock()
		running := make([]string, 0, len(w.running))
		for id := range w.running {
			running = append(running, id)
		}
		paused := time.Now().Before(w.pausedUntil)
		w.mu.Unlock()
		if paused || len(running) >= beewire.AgentReviewConcurrency {
			return
		}
		executors := w.executors()
		if len(executors) == 0 {
			return
		}
		var answer beewire.AgentReviewClaimResponse
		err := callStateLimit(ctx, w.client, w.state, "/api/bee/agent-review/claim", http.MethodPost, reviewClaimLimit, beewire.AgentReviewClaim{Running: running, ClaudeVersion: w.version, Executors: executors}, &answer)
		if err != nil {
			var failure *apiFailure
			if !errors.As(err, &failure) || failure.Status != http.StatusNotFound {
				slog.Warn("review task claim failed", "module", "review", "error", err.Error())
			}
			return
		}
		if answer.Task == nil {
			return
		}
		task := *answer.Task
		w.mu.Lock()
		w.running[task.ID] = true
		w.mu.Unlock()
		slog.Info("review task started", "module", "review", "task", task.ID, "repository", task.Repository, "pull_request", task.PullRequest, "model", task.Model)
		go func() {
			result := w.execute(ctx, task)
			if ctx.Err() != nil && result.Outcome == beewire.AgentReviewFailed {
				// The Bee is stopping, and the review with it. That is not
				// the review failing here: reported as a failure, Hive would
				// never give the task to this Bee again. Unreported, Hive
				// takes it back when this Bee claims after it restarts, and
				// may hand it straight back; if the Bee stays away, once its
				// heartbeat lapses.
				slog.Info("review task left to Hive: the Bee stopped", "module", "review", "task", task.ID)
			} else {
				w.finish(context.WithoutCancel(ctx), task, result)
			}
			w.mu.Lock()
			delete(w.running, task.ID)
			w.mu.Unlock()
			w.wake()
		}()
	}
}

// finish reports a task's end, retrying a few times: until Hive has it, the
// task stays this Bee's and its run waits.
func (w *reviewWorker) finish(ctx context.Context, task beewire.AgentReviewTask, result beewire.AgentReviewResult) {
	slog.Info("review task finished", "module", "review", "task", task.ID, "outcome", result.Outcome, "error", result.Error)
	for attempt := range 5 {
		err := callState(ctx, w.client, w.state, "/api/bee/agent-review/tasks/"+task.ID+"/finish", http.MethodPost, result, nil)
		if err == nil {
			return
		}
		var failure *apiFailure
		if errors.As(err, &failure) && failure.Status >= 400 && failure.Status < 500 {
			slog.Warn("review result refused", "module", "review", "task", task.ID, "error", err.Error())
			return
		}
		if pause(ctx, time.Duration(attempt+1)*2*time.Second) != nil {
			return
		}
	}
	slog.Warn("review result not delivered", "module", "review", "task", task.ID)
}

// progress reports a running review and returns what Hive answered.
func (w *reviewWorker) progress(ctx context.Context, task beewire.AgentReviewTask, cost string, usage map[string]beewire.AgentReviewUsage) beewire.AgentReviewProgressResponse {
	var answer beewire.AgentReviewProgressResponse
	if err := callState(ctx, w.client, w.state, "/api/bee/agent-review/tasks/"+task.ID+"/progress", http.MethodPost, beewire.AgentReviewProgress{CostUSD: cost, Usage: usage}, &answer); err != nil {
		// A missed heartbeat is not a reason to stop; Hive takes the task
		// back itself if it hears nothing for long.
		slog.Debug("review progress not reported", "module", "review", "task", task.ID, "error", err.Error())
		return beewire.AgentReviewProgressResponse{}
	}
	return answer
}

// limited holds claims back until claude's usage window resets.
func (w *reviewWorker) limited(until time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if until.After(w.pausedUntil) {
		w.pausedUntil = until
	}
}
