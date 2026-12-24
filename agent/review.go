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
	agyRelease    string
	wakeup        chan struct{}
	telemetryWake chan struct{}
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
	// enabled is the Provider's switch as this Bee last heard it,
	// switchChecked when it last read it from Hive, switchRev a monotonic
	// revision bumped on PUT/re-pair/announcement, and switchGetSeq /
	// switchAppliedSeq a shared sequence preventing older GETs from
	// overwriting newer GETs.
	enabled           bool
	switchChecked     time.Time
	switchRev         uint64
	switchAnnounceSeq uint64
	switchGetSeq      uint64
	switchAppliedSeq  uint64
	// refused holds the executors a review caught answering from somewhere
	// other than their vendor, with why, until the Bee restarts.
	refused      map[string]string
	blockedNoted map[string]string
	// claudePausedUntil keeps claude out of claims while its usage limit is
	// near or reached (limited); agy is still offered meanwhile.
	claudePausedUntil time.Time
	// claudePausedExhausted is true when claudePausedUntil came from a
	// rejected request, as opposed to an allowed_warning near the limit.
	claudePausedExhausted bool
	// agyPausedUntil keeps agy out of claims after a review hits a quota error
	// (agyLimited), while agyUsagePauses tracks per-bucket proactive pauses
	// from `agy usage` so partial responses never clear another bucket's
	// unexpired limit and enabling AI credits revokes all proactive pauses.
	agyPausedUntil time.Time
	agyUsagePauses map[string]agyBucketPause
	// agyUnready is why agy is not ready for review tasks, as the last check
	// or review found it, agyChecked when (refreshAgy), and agyGen a monotonic
	// generation bumped whenever locate replaces agy or refreshAgy completes a
	// readiness check so a stale telemetry probe cannot overwrite newer state.
	agyUnready agyProblem
	agyChecked time.Time
	agyGen     uint64
	// agyExecGen advances only on agy executable replacement or confirmed auth
	// loss, so a concurrent sandbox or inconclusive auth failure does not
	// discard another in-flight review's quota reset.
	agyExecGen uint64
	// agyWindows and claudeWindows hold the latest observed quota windows for
	// each headless review CLI, reported to Hive for administrator visibility.
	agyWindows      []observedQuotaWindow
	agyQuotaChecked time.Time
	// agyWindowsHidden drops cached agy windows from reports while a
	// third-party API setting blocks agy, until the next successful probe
	// after unblocking replaces them.
	agyWindowsHidden      bool
	claudeWindows         []observedQuotaWindow
	claudeWindowRev       uint64
	claudeAccountKey      string
	claudeTokenDigest     string
	claudeAccountGen      uint64
	claudeIdentityRev     uint64
	claudeIdentityChecked time.Time
	claudeCredRetryAt     time.Time
	claudeNeedsRevalidate bool
	claudeWindowsHidden   bool
	claudeValidGens       map[uint64]bool
	// claudeUnverifiedGens holds launches whose credential could not be read,
	// so their rate-limit events neither update a confirmed account's windows
	// nor pause it until the identity is reconciled; only a temporary
	// admission hold may be extended for them.
	claudeUnverifiedGens   map[uint64]bool
	claudePrior            *claudePriorState
	claudePendingHoldUntil time.Time
	claudePendingHoldGens  map[uint64]bool
	claudeQuotaChecked     time.Time
	// lastSharedObsAt is the newest observation adopted from the shared usage
	// cache, so the same snapshot is not merged twice.
	lastSharedObsAt    time.Time
	claudeQuotaRetryAt time.Time
	claudeCooldown     cooldownStore
	// checkAgy and fetchClaudeQuota are replaced by tests.
	checkAgy func(context.Context) agyProblem
	// checkAgyResult replaces the full agyCheck result for tests.
	checkAgyResult   func(context.Context) agySignInResult
	fetchClaudeQuota func(context.Context) ([]beewire.QuotaWindow, time.Time, bool)
	// statusTarget, statusReportedAt, statusDigest, statusNextAttempt,
	// statusFailures and telemetryCancel track periodic
	// PUT /api/bee/agent-review/status updates to Hive, scoped to the active
	// Hive/device connection.
	statusTarget      string
	statusReportedAt  time.Time
	statusDigest      string
	statusNextAttempt time.Time
	statusFailures    int
	telemetryCancel   context.CancelFunc
	telemetryToken    uint64
	// plainClaims is set once Hive refused a claim that named task kinds: a
	// Hive from before them reads no field it does not know. Claims then
	// name none, as an older Bee's do, and that Hive hands out reviews only.
	// It holds until the Bee restarts.
	plainClaims bool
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
	w := &reviewWorker{client: client, wakeup: make(chan struct{}, 1), telemetryWake: make(chan struct{}, 1), running: map[string]*reviewActive{}, find: reviewCLI, proxy: proxy, status: status}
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
	newLoop := w.loop == nil || w.loop.Err() != nil
	deviceChanged := w.state.Hive != state.Hive || w.state.Credential != state.Credential
	if newLoop || deviceChanged {
		w.enabled = false
		w.switchChecked = time.Time{}
		w.switchRev++
		w.cancelTelemetryLocked()
		w.resetStatusCacheLocked()
	}
	if deviceChanged {
		// A new Hive pairing must not receive the previous Claude account's
		// windows before the current identity has been checked.
		w.claudeNeedsRevalidate = true
		w.claudeWindowsHidden = true
		w.claudeIdentityChecked = time.Time{}
		w.claudeCredRetryAt = time.Time{}
		// agy usage belongs to the Hive pairing too: drop its windows, force a
		// fresh quota probe, and retire any probe still in flight.
		w.clearAgyQuotaStateLocked()
		// Run the initial readiness and usage check again before offering
		// agy to the new pairing.
		w.agyChecked = time.Time{}
		w.agyQuotaChecked = time.Time{}
		w.agyWindowsHidden = false
		w.agyGen++
		w.agyExecGen++
	}
	w.state = state
	if newLoop {
		if w.telemetryWake == nil {
			w.telemetryWake = make(chan struct{}, 1)
		}
		telemetryWake := w.telemetryWake
		w.loop = ctx
		w.workers.Go(func() { w.run(ctx) })
		w.workers.Go(func() { w.runTelemetry(ctx, telemetryWake) })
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
	prevClaude := w.claude
	w.claude, w.agy = claude, agy
	if claudeChanged {
		w.claudeNeedsRevalidate = true
		if claude == "" || prevClaude != "" || len(w.claudeWindows) > 0 {
			w.claudeWindowsHidden = true
		}
		w.claudeIdentityChecked = time.Time{}
		w.claudeCredRetryAt = time.Time{}
	}
	if agyChanged {
		w.agyUnready, w.agyChecked = agyProblem{}, time.Time{}
		w.agyGen++
		w.agyExecGen++
		w.agyQuotaChecked = time.Time{}
		w.clearAgyQuotaStateLocked()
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
		w.wakeTelemetry()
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

// wakeTelemetry nudges the non-blocking telemetry worker to report state or
// quota changes without delaying task claims.
func (w *reviewWorker) wakeTelemetry() {
	w.mu.Lock()
	ch := w.telemetryWake
	w.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (w *reviewWorker) isEnabled() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.enabled
}

func (w *reviewWorker) beginSwitchGet() (rev, seq, announceSeq uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.switchGetSeq++
	return w.switchRev, w.switchGetSeq, w.switchAnnounceSeq
}

func (w *reviewWorker) setClaudeCooldown(store cooldownStore) {
	w.mu.Lock()
	w.claudeCooldown = store
	w.mu.Unlock()
}

func (w *reviewWorker) cancelTelemetryLocked() {
	if w.telemetryCancel != nil {
		w.telemetryCancel()
		w.telemetryCancel = nil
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
// Provider whose switch is on, but announcements travel on a separate control
// stream without a switch revision; when locally disabled, force an immediate
// switch re-check and wait for Hive confirmation before claiming or uploading
// telemetry without discarding an in-flight GET that confirms enabled=true.
func (w *reviewWorker) announced() {
	w.mu.Lock()
	w.switchAnnounceSeq++
	if !w.enabled {
		w.switchChecked = time.Time{}
	}
	w.mu.Unlock()
	w.wake()
}

// setEnabled records the switch as the control interface just set it in
// Hive, so it applies now rather than at the next read.
func (w *reviewWorker) setEnabled(enabled bool) {
	w.setEnabledWithDevice(enabled, localState{}, false)
}

// setEnabledFor applies a control-interface switch PUT only if the worker is
// still paired with the same Hive/device that sent the PUT, returning false
// when a re-pair superseded it.
func (w *reviewWorker) setEnabledFor(enabled bool, device localState) bool {
	return w.setEnabledWithDevice(enabled, device, true)
}

func (w *reviewWorker) setEnabledWithDevice(enabled bool, device localState, checkDevice bool) bool {
	w.mu.Lock()
	if checkDevice && w.state.Hive != "" && (w.state.Hive != device.Hive || w.state.Credential != device.Credential) {
		w.mu.Unlock()
		return false
	}
	changed := w.enabled != enabled
	w.enabled, w.switchChecked = enabled, time.Now()
	w.switchRev++
	if !enabled {
		w.cancelTelemetryLocked()
	}
	w.mu.Unlock()
	if changed {
		slog.Info("review tasks switched", "module", "review", "enabled", enabled)
	}
	w.wake()
	if enabled {
		w.wakeTelemetry()
	}
	return true
}

// switchOn is the switch as this Bee knows it, read from Hive when it is
// due. Even a Bee without an installed review CLI checks periodically so an
// enabled Provider's missing executors are reported to Hive.
func (w *reviewWorker) switchOn(ctx context.Context) bool {
	w.mu.Lock()
	due := time.Since(w.switchChecked) >= reviewSwitchCheck
	enabled := w.enabled
	device := w.state
	var startRev, seq, startAnnounce uint64
	if due && device.Hive != "" && device.Credential != "" {
		w.switchGetSeq++
		startRev, seq, startAnnounce = w.switchRev, w.switchGetSeq, w.switchAnnounceSeq
	}
	w.mu.Unlock()
	if !due || device.Hive == "" || device.Credential == "" {
		return enabled
	}
	var current beewire.AgentReviewSwitch
	err := callState(ctx, w.client, device, "/api/bee/agent-review", http.MethodGet, nil, &current)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.switchRev != startRev || seq < w.switchAppliedSeq || w.state.Hive != device.Hive || w.state.Credential != device.Credential {
		return w.enabled
	}
	if err == nil {
		w.switchAppliedSeq = seq
		w.enabled = current.Enabled
		if !w.enabled {
			w.cancelTelemetryLocked()
			if w.switchAnnounceSeq != startAnnounce {
				// An announcement arrived while this GET sampled disabled;
				// leave switchChecked zero so the queued wake re-checks Hive.
				w.switchChecked = time.Time{}
				return w.enabled
			}
		}
		w.switchChecked = time.Now()
		return w.enabled
	}
	// Leave switchChecked untouched on transient GET errors so the next poll
	// retries Hive instead of suppressing checks for the full switch interval.
	return w.enabled
}

// run claims whenever Hive announces a task, and polls while the
// Provider's switch is on. The switch is read from Hive now and then, since
// it is kept there. The CLIs are looked for again at every poll. Periodic
// quota refreshes and status reporting run in runTelemetry so slow probes or
// telemetry HTTP timeouts never block task claims.
func (w *reviewWorker) run(ctx context.Context) {
	ticker := time.NewTicker(reviewPoll)
	defer ticker.Stop()
	for {
		w.locate(ctx)
		if !w.draining() && w.switchOn(ctx) {
			w.refreshAgy(ctx)
			w.wakeTelemetry()
			w.claim(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-w.wakeup:
		case <-ticker.C:
		}
	}
}

// runTelemetry runs periodic quota probes and Hive status reports in a single
// non-overlapping worker tied to the connection context. Disabling reviews or
// re-pairing cancels the active iteration immediately so no stale telemetry is
// uploaded after the switch is turned off.
func (w *reviewWorker) runTelemetry(ctx context.Context, wake <-chan struct{}) {
	ticker := time.NewTicker(reviewPoll)
	defer ticker.Stop()
	for {
		w.runTelemetryOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-ticker.C:
		}
	}
}

func (w *reviewWorker) runTelemetryOnce(ctx context.Context) {
	if w.draining() || ctx.Err() != nil {
		return
	}
	w.mu.Lock()
	if !w.enabled || (w.loop != nil && w.loop != ctx) || ctx.Err() != nil {
		w.mu.Unlock()
		return
	}
	iterCtx, cancel := context.WithCancel(ctx)
	w.telemetryToken++
	token := w.telemetryToken
	w.telemetryCancel = cancel
	w.mu.Unlock()
	defer func() {
		cancel()
		w.mu.Lock()
		if w.telemetryToken == token {
			w.telemetryCancel = nil
		}
		w.mu.Unlock()
	}()
	if !w.draining() && w.isEnabled() && iterCtx.Err() == nil {
		w.refreshAgyQuota(iterCtx)
	}
	if !w.draining() && w.isEnabled() && iterCtx.Err() == nil {
		w.refreshClaudeQuota(iterCtx)
	}
	if !w.draining() && w.isEnabled() && iterCtx.Err() == nil {
		w.reportStatus(iterCtx)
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
	w.limitedWithGen(until, 0, false, false)
}

func (w *reviewWorker) limitedFor(until time.Time, accountGen uint64, exhausted bool) {
	w.limitedWithGen(until, accountGen, true, exhausted)
}

func (w *reviewWorker) limitedWithGen(until time.Time, accountGen uint64, checkGen, exhausted bool) {
	w.mu.Lock()
	if checkGen && !w.claudeGenActiveLocked(accountGen) {
		if w.claudePrior != nil && w.claudePrior.matchesGen(accountGen) {
			now := time.Now()
			prevEff, _ := w.claudeEffectivePauseLocked(now)
			classified := w.recordClaudePauseLocked(&w.claudePrior.pausedUntil, &w.claudePrior.pausedExhausted, until, exhausted)
			nextEff, _ := w.claudeEffectivePauseLocked(now)
			w.mu.Unlock()
			if nextEff.After(prevEff) || classified {
				w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "paused"}})
				w.wakeTelemetry()
			}
			return
		}
		if w.claudePendingHoldGens[accountGen] || w.claudeUnverifiedGens[accountGen] {
			laterHold := until.After(w.claudePendingHoldUntil)
			if laterHold {
				w.claudePendingHoldUntil = until
			}
			w.mu.Unlock()
			if laterHold {
				w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "paused"}})
				w.wakeTelemetry()
			}
			return
		}
		w.mu.Unlock()
		return
	}
	changed := w.recordClaudePauseLocked(&w.claudePausedUntil, &w.claudePausedExhausted, until, exhausted)
	w.mu.Unlock()
	if changed {
		w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "paused"}})
		w.wakeTelemetry()
	}
}

// recordClaudePauseLocked advances a pause deadline and records whether it is
// confirmed exhaustion. A later deadline replaces the current one with its own
// classification, a rejection for the same deadline upgrades a warning to
// exhaustion, and a later warning for the same deadline leaves the
// classification alone. It reports whether telemetry should be refreshed.
// The caller holds w.mu.
func (w *reviewWorker) recordClaudePauseLocked(until *time.Time, exhaustedFlag *bool, next time.Time, exhausted bool) bool {
	if next.After(*until) {
		*until = next
		*exhaustedFlag = exhausted
		return true
	}
	if exhausted && !*exhaustedFlag && next.Equal(*until) {
		*exhaustedFlag = true
		return true
	}
	return false
}

// claudeEffectivePauseLocked returns the active Claude pause deadline (either
// a confirmed usage pause or a temporary admission hold for an unresolved
// token rotation after a usage limit) and whether it is a temporary hold.
func (w *reviewWorker) claudeEffectivePauseLocked(now time.Time) (until time.Time, holding bool) {
	if now.Before(w.claudePausedUntil) {
		until = w.claudePausedUntil
	}
	if w.claudePrior != nil && now.Before(w.claudePrior.pausedUntil) && w.claudePrior.pausedUntil.After(until) {
		until = w.claudePrior.pausedUntil
		holding = true
	}
	if now.Before(w.claudePendingHoldUntil) && w.claudePendingHoldUntil.After(until) {
		until = w.claudePendingHoldUntil
		holding = true
	}
	return until, holding
}

// claudeLimited is why claude is not offered for its usage limit, empty when
// the limit has not been reached or its window has reset. While an unconfirmed
// token rotation is awaiting profile resolution after a usage limit, an
// admission hold prevents reopening claims for the same exhausted account
// until identity is confirmed as a different account or the limit expires.
func (w *reviewWorker) claudeLimited() string {
	w.mu.Lock()
	now := time.Now()
	until, holding := w.claudeEffectivePauseLocked(now)
	w.mu.Unlock()
	if !now.Before(until) {
		return ""
	}
	if holding {
		return "claude is holding claims while confirming account after a usage limit until " + until.UTC().Format(time.RFC3339)
	}
	return "claude is near or at its usage limit until " + until.UTC().Format(time.RFC3339)
}

// agyExec returns the current agy executable path together with the
// executable/account generation active when it was selected so an in-flight
// review from a replaced executable or signed-out account cannot overwrite a
// newer one's state.
func (w *reviewWorker) agyExec() (string, uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.agy, w.agyExecGen
}

// agyLimited stops offering agy until its quota window resets after a review
// hits a quota error. It holds back only agy: claude runs on a separate
// account and quota, so this Bee goes on taking claude tasks.
func (w *reviewWorker) agyLimited(until time.Time) {
	w.agyLimitedWithGen(until, 0, false)
}

func (w *reviewWorker) agyLimitedFor(until time.Time, execGen uint64) {
	w.agyLimitedWithGen(until, execGen, true)
}

func (w *reviewWorker) agyLimitedWithGen(until time.Time, execGen uint64, checkGen bool) {
	w.mu.Lock()
	if checkGen && w.agyExecGen != execGen {
		w.mu.Unlock()
		return
	}
	later := until.After(w.agyPausedUntil)
	if later {
		w.agyPausedUntil = until
	}
	w.mu.Unlock()
	if later {
		w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "paused"}})
		w.wakeTelemetry()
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
		w.wakeTelemetry()
	}
}

func (w *reviewWorker) applyAgyUsageObservationLocked(buckets []agyBucketObservation, creditsEnabled bool, now time.Time) bool {
	beforeUntil, beforePending := w.agyEffectivePauseStateLocked(now)
	if creditsEnabled {
		w.agyUsagePauses = nil
	} else {
		observed := make(map[string]bool, len(buckets))
		for _, b := range buckets {
			if b.explicitExpired {
				// The bucket reports a past reset time, so the reading is
				// stale. Do not let it confirm or renew a pause here; the
				// renewal logic below bounds a fallback for an unobserved
				// bucket to one more interval.
				continue
			}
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
