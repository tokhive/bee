package bee

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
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
//
// The same switch takes the other kinds of task Hive hands out this way
// (beewire.AgentTaskSecurity: the steps of a pull request's security scan).
// Hive writes each kind's prompt and schema, so they all run as a review
// does, and only the result's shape differs (reviewCompleted).

const (
	// reviewPoll is how often the Bee asks for a task without being told
	// one is waiting, in case an announcement was lost.
	reviewPoll = 30 * time.Second
	// reviewSwitchCheck is how often the Bee rereads the Provider's switch.
	reviewSwitchCheck = 5 * time.Minute
	// reviewClaimLimit bounds a claim's answer, which carries the diff.
	reviewClaimLimit = 4 << 20
)

// reviewTaskKinds are the task kinds this Bee runs, as it tells Hive in each
// claim. It runs every kind the same way; a kind is listed once the Bee
// returns its result in the shape Hive reads.
var reviewTaskKinds = []string{beewire.AgentTaskReview, beewire.AgentTaskSecurity}

// reviewHeartbeat is how often a running review reports its progress, from
// the moment it starts. Hive takes a task back after 90 seconds without one.
// Tests shorten it.
var reviewHeartbeat = 20 * time.Second

// reviewTaskKind is a task's kind, a review when Hive names none.
func reviewTaskKind(task beewire.AgentReviewTask) string {
	if task.Kind == "" {
		return beewire.AgentTaskReview
	}
	return task.Kind
}

// reviewWorker claims review tasks and runs up to
// beewire.AgentReviewConcurrency at once. It outlives a dropped connection:
// a running review reports over HTTPS and goes on while the tunnel
// reconnects.
type reviewWorker struct {
	state  localState
	client *http.Client
	// claude and agy are the CLIs found, empty for one that is not. Read
	// them with cli: locate changes them while the Bee runs.
	claude  string
	agy     string
	version string
	// agyRelease is the release of the agy found, as it says it.
	agyRelease string
	wakeup     chan struct{}
	// execute runs one task; tests replace it.
	execute func(context.Context, beewire.AgentReviewTask) beewire.AgentReviewResult
	// find looks a review CLI up (reviewCLI); nil keeps claude and agy as
	// they are, as tests set them.
	find func(name, override string) string
	// proxy is the local HTTP proxy the review CLIs and the repository
	// download go through, empty for none (reviewProxyEnv).
	proxy string
	// status hears of what the control interface shows; nil when nothing
	// listens.
	status *runStatus

	mu sync.Mutex
	// loop is the context the claiming loop runs in (start).
	loop    context.Context
	workers sync.WaitGroup
	running map[string]*reviewActive
	// enabled is the Provider's switch as this Bee last heard it, and
	// switchChecked when it last read it from Hive.
	enabled       bool
	switchChecked time.Time
	// refused holds the executors a review caught answering from somewhere
	// other than their vendor, with why, until the Bee restarts.
	refused      map[string]string
	blockedNoted map[string]string
	// claudePausedUntil keeps claude out of claims while its usage limit is
	// near or reached (limited); agy is still offered meanwhile.
	claudePausedUntil time.Time
	// agyPausedUntil keeps agy out of claims after a review hits a quota error
	// (agyLimited), while agyUsagePauses tracks per-bucket proactive pauses
	// from `agy usage` so partial responses never clear another bucket's
	// unexpired limit and enabling AI credits revokes all proactive pauses.
	agyPausedUntil time.Time
	agyUsagePauses map[string]agyBucketPause
	// agyUnready is why agy is not ready for review tasks, as the last check
	// or review found it, and agyChecked when (refreshAgy).
	agyUnready agyProblem
	agyChecked time.Time
	// checkAgy checks agy's readiness; tests replace it.
	checkAgy func(context.Context) agyProblem
	// plainClaims is set once Hive refused a claim that named task kinds: a
	// Hive from before them reads no field it does not know. Claims then
	// name none, as an older Bee's do, and that Hive hands out reviews only.
	// It holds until the Bee restarts.
	plainClaims bool
	// reporting is what the status reports to Hive remember; claims never
	// read it (review_status.go).
	reporting reviewStatusState
}

// reviewActive is a task the Bee is running, as the control interface lists
// it.
type reviewActive struct {
	task    beewire.AgentReviewTask
	started time.Time
	// meter is the running cost, once the review has its prices.
	meter *reviewMeter
}

// newReviewWorker returns a worker whether or not Claude Code or the
// Antigravity CLI is installed: it looks for them again while it runs, so
// one installed later takes tasks without restarting Bee. BEE_CLAUDE_BIN and
// BEE_AGY_BIN name the CLIs to run instead of the ones Bee finds.
func newReviewWorker(ctx context.Context, proxy string, status *runStatus) *reviewWorker {
	client := httpClient()
	client.Timeout = 30 * time.Second
	w := &reviewWorker{client: client, wakeup: make(chan struct{}, 1), running: map[string]*reviewActive{}, find: reviewCLI, proxy: proxy, status: status}
	w.execute = w.review
	w.locate(ctx)
	return w
}

// start has the worker claim for the device in state while ctx lasts: a
// connection to Hive. The desktop app's Bee connects again with a new device
// after it pairs anew, and the worker follows it.
func (w *reviewWorker) start(ctx context.Context, state localState) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if reviewPairing(w.state) != reviewPairing(state) {
		// A new pairing hears nothing seen for the old one: ask it for its
		// switch, and check agy again, before reporting to it.
		w.reporting = reviewStatusState{since: time.Now(), sending: w.reporting.sending}
		w.switchChecked, w.agyChecked = time.Time{}, time.Time{}
	}
	w.state = state
	if w.loop == nil || w.loop.Err() != nil {
		w.loop = ctx
		w.workers.Go(func() { w.run(ctx) })
	}
}

const reviewCleanupGrace = 7 * time.Second

type reviewCleanupKey struct{}

func reviewCleanupContext(ctx context.Context) context.Context {
	if cleanup, ok := ctx.Value(reviewCleanupKey{}).(context.Context); ok {
		return cleanup
	}
	return context.WithoutCancel(ctx)
}

func (w *reviewWorker) waitForCleanup() {
	done := make(chan struct{})
	go func() {
		w.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(reviewCleanupGrace):
		slog.Warn("review cleanup timed out", "module", "review")
	}
}

// device is the device configuration the worker claims for.
func (w *reviewWorker) device() localState {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state
}

// locate looks for the review CLIs again. A CLI that appeared, moved or went
// away is noted, and a new agy is checked before it takes tasks.
func (w *reviewWorker) locate(ctx context.Context) {
	if w.find == nil {
		return
	}
	claude, agy := w.find("claude", "BEE_CLAUDE_BIN"), w.find("agy", "BEE_AGY_BIN")
	w.mu.Lock()
	claudeChanged, agyChanged := claude != w.claude, agy != w.agy
	w.claude, w.agy = claude, agy
	if agyChanged {
		w.agyUnready, w.agyChecked = agyProblem{}, time.Time{}
		w.agyUsagePauses = nil
		delete(w.reporting.quota, beewire.AgentReviewAgy)
		delete(w.blockedNoted, beewire.AgentReviewAgy)
	}
	w.mu.Unlock()
	if claudeChanged {
		version := ""
		if claude != "" {
			version = claudeReleaseAt(ctx, claude)
		}
		w.mu.Lock()
		w.version = version
		w.mu.Unlock()
	}
	if agyChanged {
		release := ""
		if agy != "" {
			check, cancel := context.WithTimeout(ctx, 5*time.Second)
			if version, ok := agyVersion(check, agy); ok {
				release = fmt.Sprintf("%d.%d.%d", version[0], version[1], version[2])
			}
			cancel()
		}
		w.mu.Lock()
		w.agyRelease = release
		w.mu.Unlock()
	}
	for executor, changed := range map[string]bool{beewire.AgentReviewClaude: claudeChanged, beewire.AgentReviewAgy: agyChanged} {
		if !changed {
			continue
		}
		path := w.cli(executor)
		if path == "" {
			slog.Info("review CLI not found", "module", "review", "executor", executor)
		} else {
			slog.Info("review CLI found", "module", "review", "executor", executor, "path", path)
		}
		w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "executors"}})
	}
}

// cli is the path of an executor's CLI, empty when it is not found.
func (w *reviewWorker) cli(executor string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if executor == beewire.AgentReviewAgy {
		return w.agy
	}
	return w.claude
}

// installed reports whether any review CLI was found.
func (w *reviewWorker) installed() bool {
	return w.cli(beewire.AgentReviewClaude) != "" || w.cli(beewire.AgentReviewAgy) != ""
}

// executors are the CLIs this Bee can run tasks with now: installed, not
// refused for a third-party setting (reviewBlocked), for claude not at its
// usage limit (limited) and, for agy, signed in with a sandbox that runs
// (refreshAgy).
func (w *reviewWorker) executors() []string {
	var out []string
	for _, executor := range []string{beewire.AgentReviewAgy, beewire.AgentReviewClaude} {
		if w.cli(executor) == "" {
			continue
		}
		why := w.reviewBlocked(executor)
		if why == "" && executor == beewire.AgentReviewClaude {
			why = w.claudeLimited()
		}
		if why == "" && executor == beewire.AgentReviewAgy {
			why = w.agyLimitedReason()
		}
		if why == "" && executor == beewire.AgentReviewAgy {
			why = w.agyNotReady()
		}
		if why != "" {
			w.noteBlocked(executor, why)
			continue
		}
		w.noteOffered(executor)
		out = append(out, executor)
	}
	slices.Sort(out)
	return out
}

// noteBlocked logs once per reason that an executor is not offered.
func (w *reviewWorker) noteBlocked(executor, why string) {
	w.mu.Lock()
	if w.blockedNoted == nil {
		w.blockedNoted = map[string]string{}
	}
	if w.blockedNoted[executor] == why {
		w.mu.Unlock()
		return
	}
	w.blockedNoted[executor] = why
	w.mu.Unlock()
	slog.Warn("review tasks refused for an executor", "module", "review", "executor", executor, "reason", why)
	w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "executors"}})
}

// noteOffered logs once that an executor noteBlocked logged is offered again,
// as claude is once its usage window resets.
func (w *reviewWorker) noteOffered(executor string) {
	w.mu.Lock()
	_, was := w.blockedNoted[executor]
	delete(w.blockedNoted, executor)
	w.mu.Unlock()
	if !was {
		return
	}
	slog.Info("review tasks taken again for an executor", "module", "review", "executor", executor)
	w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "executors"}})
}

// wake asks the worker to look for tasks now.
func (w *reviewWorker) wake() {
	select {
	case w.wakeup <- struct{}{}:
	default:
	}
}

// active is how many tasks the worker is running now.
func (w *reviewWorker) active() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.running)
}

// draining reports whether the Bee is stopping and must not claim new tasks.
// Running tasks finish and are reported as usual.
func (w *reviewWorker) draining() bool {
	return w.status != nil && w.status.isDraining()
}

// admit registers a claimed task under the drain controller's admission gate,
// so a drain cannot observe zero active tasks between the final drain check
// and this insertion.
func (w *reviewWorker) admit(task beewire.AgentReviewTask) bool {
	dc := w.status.drainController()
	if dc == nil {
		w.mu.Lock()
		w.running[task.ID] = &reviewActive{task: task, started: time.Now()}
		w.mu.Unlock()
		return true
	}
	dc.mu.Lock()
	defer dc.mu.Unlock()
	if dc.draining || dc.stopping {
		return false
	}
	w.mu.Lock()
	w.running[task.ID] = &reviewActive{task: task, started: time.Now()}
	w.mu.Unlock()
	return true
}

// announced is Hive saying a task is waiting. Hive announces only to a
// Provider whose switch is on.
func (w *reviewWorker) announced() {
	w.mu.Lock()
	w.enabled = true
	w.mu.Unlock()
	w.wake()
}

// setEnabled records the switch as the control interface just set it in
// Hive, so it applies now rather than at the next read.
func (w *reviewWorker) setEnabled(enabled bool) {
	w.mu.Lock()
	changed := w.enabled != enabled
	w.enabled, w.switchChecked = enabled, time.Now()
	w.mu.Unlock()
	if changed {
		slog.Info("review tasks switched", "module", "review", "enabled", enabled)
	}
	w.wake()
}

// switchOn is the switch as this Bee knows it, read from Hive when it is
// due. A Bee without any review CLI does not ask.
func (w *reviewWorker) switchOn(ctx context.Context) bool {
	w.mu.Lock()
	due := time.Since(w.switchChecked) >= reviewSwitchCheck
	enabled := w.enabled
	w.mu.Unlock()
	if !due || !w.installed() {
		return enabled
	}
	var current beewire.AgentReviewSwitch
	device := w.device()
	err := callState(ctx, w.client, device, "/api/bee/agent-review", http.MethodGet, nil, &current)
	if err == nil {
		w.confirmPairing(device)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err == nil {
		w.enabled = current.Enabled
	}
	w.switchChecked = time.Now()
	return w.enabled
}

// run claims whenever Hive announces a task, and polls while the
// Provider's switch is on. The switch is read from Hive now and then, since
// it is kept there. The CLIs are looked for again at every poll.
func (w *reviewWorker) run(ctx context.Context) {
	ticker := time.NewTicker(reviewPoll)
	defer ticker.Stop()
	for {
		w.locate(ctx)
		if !w.draining() && w.switchOn(ctx) {
			w.refreshAgy(ctx)
			w.claim(ctx)
			w.reportStatus(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-w.wakeup:
		case <-ticker.C:
		}
	}
}

// claim takes tasks until the Bee runs as many as it may or Hive has none.
func (w *reviewWorker) claim(ctx context.Context) {
	for ctx.Err() == nil && !w.draining() {
		w.mu.Lock()
		running := make([]string, 0, len(w.running))
		for id := range w.running {
			running = append(running, id)
		}
		slices.Sort(running)
		enabled, version := w.enabled, w.version
		kinds := reviewTaskKinds
		if w.plainClaims {
			kinds = nil
		}
		w.mu.Unlock()
		if !enabled {
			return
		}
		if len(running) >= beewire.AgentReviewConcurrency {
			return
		}
		executors := w.executors()
		if len(executors) == 0 {
			return
		}
		var answer beewire.AgentReviewClaimResponse
		err := callStateLimit(ctx, w.client, w.device(), "/api/bee/agent-review/claim", http.MethodPost, reviewClaimLimit, beewire.AgentReviewClaim{Running: running, ClaudeVersion: version, Executors: executors, Kinds: kinds}, &answer)
		if err != nil {
			var failure *apiFailure
			if errors.As(err, &failure) && failure.Status == http.StatusBadRequest && failure.Code == "invalid_json" && kinds != nil {
				slog.Info("Hive does not read task kinds yet: claiming review tasks only", "module", "review")
				w.mu.Lock()
				w.plainClaims = true
				w.mu.Unlock()
				continue
			}
			if !errors.As(err, &failure) || failure.Status != http.StatusNotFound {
				slog.Warn("review task claim failed", "module", "review", "error", err.Error())
			}
			return
		}
		if answer.Task == nil {
			return
		}
		task := *answer.Task
		if !w.admit(task) {
			// Hive handed the task out just as draining began; leave it
			// unreported so Hive reclaims it rather than failing it here.
			slog.Info("review task left for Hive: the Bee is draining", "module", "review", "task", task.ID)
			return
		}
		w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "running"}})
		slog.Info("review task started", "module", "review", "task", task.ID, "kind", reviewTaskKind(task), "repository", task.Repository, "pull_request", task.PullRequest, "model", task.Model)
		w.workers.Go(func() {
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
				w.finish(reviewCleanupContext(ctx), task, result)
			}
			w.mu.Lock()
			delete(w.running, task.ID)
			w.mu.Unlock()
			w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "running"}})
			w.wake()
		})
	}
}

// finish reports a task's end, retrying a few times: until Hive has it, the
// task stays this Bee's and its run waits.
func (w *reviewWorker) finish(ctx context.Context, task beewire.AgentReviewTask, result beewire.AgentReviewResult) {
	slog.Info("review task finished", "module", "review", "task", task.ID, "outcome", result.Outcome, "error", result.Error)
	for attempt := range 5 {
		err := callState(ctx, w.client, w.device(), "/api/bee/agent-review/tasks/"+task.ID+"/finish", http.MethodPost, result, nil)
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
	if err := callState(ctx, w.client, w.device(), "/api/bee/agent-review/tasks/"+task.ID+"/progress", http.MethodPost, beewire.AgentReviewProgress{CostUSD: cost, Usage: usage}, &answer); err != nil {
		// A missed heartbeat is not a reason to stop; Hive takes the task
		// back itself if it hears nothing for long.
		slog.Debug("review progress not reported", "module", "review", "task", task.ID, "error", err.Error())
		return beewire.AgentReviewProgressResponse{}
	}
	return answer
}

// limited stops offering claude until its usage window resets: claude said
// its 5-hour window is near the limit, or a limit is reached
// (reviewRateLimit.pausesClaude). It holds back only claude:
// agy runs on a separate account and quota, so this Bee goes on taking agy
// tasks.
func (w *reviewWorker) limited(until time.Time) {
	w.mu.Lock()
	later := until.After(w.claudePausedUntil)
	if later {
		w.claudePausedUntil = until
	}
	w.mu.Unlock()
	if later {
		w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "paused"}})
	}
}

// claudeLimited is why claude is not offered for its usage limit, empty when
// the limit has not been reached or its window has reset.
func (w *reviewWorker) claudeLimited() string {
	w.mu.Lock()
	until := w.claudePausedUntil
	w.mu.Unlock()
	if !time.Now().Before(until) {
		return ""
	}
	return "claude is near or at its usage limit until " + until.UTC().Format(time.RFC3339)
}

// agyLimited stops offering agy until its quota window resets after a review
// hits a quota error. It holds back only agy: claude runs on a separate
// account and quota, so this Bee goes on taking claude tasks.
func (w *reviewWorker) agyLimited(until time.Time) {
	w.mu.Lock()
	later := until.After(w.agyPausedUntil)
	if later {
		w.agyPausedUntil = until
	}
	w.mu.Unlock()
	if later {
		w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "paused"}})
	}
}

// applyAgyUsageObservation updates per-bucket proactive pauses from `agy
// usage`. Enabling AI credits revokes every proactive pause; otherwise each
// Gemini bucket with a non-nil remaining_fraction updates or clears only its
// own pause so partial responses never clear another bucket's unexpired limit.
// Each expired fallback pause whose bucket was missing from the response renews
// at most once (tracked per bucket) before letting a real review probe runtime
// quota.
func (w *reviewWorker) applyAgyUsageObservation(buckets []agyBucketObservation, creditsEnabled bool, now time.Time) {
	w.mu.Lock()
	changed := w.applyAgyUsageObservationLocked(buckets, creditsEnabled, now)
	w.mu.Unlock()
	if changed {
		w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "paused"}})
	}
}

func (w *reviewWorker) applyAgyUsageObservationLocked(buckets []agyBucketObservation, creditsEnabled bool, now time.Time) bool {
	beforeUntil, beforePending := w.agyEffectivePauseStateLocked(now)
	if creditsEnabled {
		w.agyUsagePauses = nil
	} else {
		observed := make(map[string]bool, len(buckets))
		for _, b := range buckets {
			observed[b.key] = true
			if b.exhausted {
				if w.agyUsagePauses == nil {
					w.agyUsagePauses = map[string]agyBucketPause{}
				}
				if b.fallback {
					if prev, ok := w.agyUsagePauses[b.key]; ok && !prev.fallback && prev.until.After(now) {
						continue
					}
				}
				w.agyUsagePauses[b.key] = agyBucketPause{until: b.until, fallback: b.fallback}
			} else {
				delete(w.agyUsagePauses, b.key)
			}
		}
		for key, p := range w.agyUsagePauses {
			if !p.fallback && !p.until.After(now) {
				delete(w.agyUsagePauses, key)
				continue
			}
			if p.fallback && !p.until.After(now) && !observed[key] {
				if !p.renewed {
					w.agyUsagePauses[key] = agyBucketPause{until: now.Add(agyQuotaFallbackPause), fallback: true, renewed: true}
				} else {
					delete(w.agyUsagePauses, key)
				}
			}
		}
	}
	afterUntil, afterPending := w.agyEffectivePauseStateLocked(now)
	return !beforeUntil.Equal(afterUntil) || beforePending != afterPending
}

func (w *reviewWorker) agyUsagePauseSummaryLocked(now time.Time) (until time.Time, hasActive, fallbackExpired bool) {
	for _, p := range w.agyUsagePauses {
		if p.until.After(now) {
			hasActive = true
			if p.until.After(until) {
				until = p.until
			}
		} else if p.fallback {
			hasActive = true
			fallbackExpired = true
		}
	}
	return until, hasActive, fallbackExpired
}

func (w *reviewWorker) agyEffectivePauseStateLocked(now time.Time) (until time.Time, pendingRecheck bool) {
	usageUntil, _, fallbackExpired := w.agyUsagePauseSummaryLocked(now)
	until = w.agyPausedUntil
	if usageUntil.After(until) {
		until = usageUntil
	}
	return until, fallbackExpired
}

func (w *reviewWorker) agyEffectivePauseLocked() time.Time {
	until, _ := w.agyEffectivePauseStateLocked(time.Now())
	return until
}

// agyLimitedReason is why agy is not offered for its usage limit, empty when
// the limit has not been reached or its window has reset.
func (w *reviewWorker) agyLimitedReason() string {
	now := time.Now()
	w.mu.Lock()
	until, pendingRecheck := w.agyEffectivePauseStateLocked(now)
	w.mu.Unlock()
	if now.Before(until) {
		return "agy is at its usage limit until " + until.UTC().Format(time.RFC3339)
	}
	if pendingRecheck {
		return "agy is waiting for a usage recheck before resuming"
	}
	return ""
}

// track keeps a running task's meter, for the control interface to show its
// cost.
func (w *reviewWorker) track(id string, meter *reviewMeter) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if active := w.running[id]; active != nil {
		active.meter = meter
	}
}
