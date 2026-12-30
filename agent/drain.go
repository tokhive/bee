package bee

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tokhive/bee/beewire"
)

// defaultDrainTimeout is how long a stopping Bee waits for its in-flight work
// before it closes anyway. drainTimeout is that default, overridable in tests.
const defaultDrainTimeout = 5 * time.Minute

var drainTimeout = defaultDrainTimeout

// atomicDuration lets tests shorten polling intervals without racing the
// background goroutines that read them.
type atomicDuration struct{ v atomic.Int64 }

func newAtomicDuration(d time.Duration) *atomicDuration {
	a := &atomicDuration{}
	a.Store(d)
	return a
}

func (a *atomicDuration) Load() time.Duration   { return time.Duration(a.v.Load()) }
func (a *atomicDuration) Store(d time.Duration) { a.v.Store(int64(d)) }

// drainPoll is how often the wait loop rechecks active work; finishing a
// stream or review task does not have to signal it, while a resume does.
var drainPoll = newAtomicDuration(100 * time.Millisecond)

// drainSyncEvery is how often an unacknowledged drain state is retried
// against Hive. Tests shorten it.
var drainSyncEvery = newAtomicDuration(2 * time.Second)

// drainReportGrace bounds how long a Bee waits for its drain report to reach
// Hive before cancelling the run context on an idle connection.
var drainReportGrace = 2 * time.Second

type stopSignalKey struct{}

type parentLossKey struct{}

// withParentLoss attaches a channel that closes when the process that started
// Bee is gone (--stop-with-parent). Its drain cannot be resumed into an
// orphaned Bee.
func withParentLoss(ctx context.Context, done <-chan struct{}) context.Context {
	return context.WithValue(ctx, parentLossKey{}, done)
}

// StopSignalSource is a re-armable parent stop signal. A signal that starts a
// drain is consumed; after the user cancels the drain, Rearm restores signal
// handling so a later signal still stops the Bee.
type StopSignalSource interface {
	Done() <-chan struct{}
	Rearm()
}

// WithStopSignalSource attaches a re-armable stop signal to the run context.
func WithStopSignalSource(ctx context.Context, source StopSignalSource) context.Context {
	return context.WithValue(ctx, stopSignalKey{}, source)
}

// drainStatus is the local control interface's view of the drain state and
// what is still holding a stopping Bee open.
type drainStatus struct {
	Draining      bool `json:"draining"`
	Stopping      bool `json:"stopping,omitempty"`
	ActiveStreams int  `json:"active_streams"`
	ActiveReviews int  `json:"active_reviews"`
}

// drainController owns the running -> draining -> stopping transitions. A
// drain can be cancelled while work is still finishing; every transition
// bumps generation so an older wait loop cannot close a resumed Bee.
//
// mu is also the admission gate: checking whether the Bee is draining and
// registering new work happen under it, serialized with the final zero-work
// check that commits to stopping.
type drainController struct {
	status    *runStatus
	egress    *egressConfig
	cancelRun context.CancelFunc
	timeout   time.Duration

	mu         sync.Mutex
	draining   bool
	stopping   bool
	generation uint64
	// run identifies this Bee process on the wire; seq orders its drain state
	// across reports and reconnects, so Hive can ignore a delayed report from
	// an older state or an earlier process.
	run       string
	seq       uint64
	closeCode int
	started   time.Time
	// parentLoss closes when the process that started Bee is gone; parentDone
	// is the cancellation channel of a non-rearmable parent context. Either
	// makes the drain non-resumable.
	parentLoss <-chan struct{}
	parentDone <-chan struct{}
	source     StopSignalSource
	// reported is the drain state Hive last confirmed from a handshake or PUT.
	reported *bool
	// pending is the state of a PUT that is in flight, if any. awaitReport
	// waits for a pending write of the opposite state to resolve so it cannot
	// overwrite the state Hive already confirmed.
	pending *bool
	// needsReport marks an ambiguous write: Hive may hold another state than
	// desired, so the latest desired state must be PUT again even if it
	// matches reported. A handshake does not clear it, since a request issued
	// before the handshake can still reach Hive afterwards.
	needsReport bool
	// handshakeEpoch increments on each successful handshake so an older PUT
	// response cannot overwrite the state that handshake established.
	handshakeEpoch uint64
	// handshaking marks a connection request whose outcome is not known yet:
	// Hive may already hold that connection.
	handshaking bool
	// changed broadcast-closes on drain and report state changes.
	changed chan struct{}
	wake    chan struct{}
}

func newDrainController(status *runStatus, egress *egressConfig, cancelRun context.CancelFunc, timeout time.Duration) *drainController {
	if timeout <= 0 {
		timeout = drainTimeout
	}
	return &drainController{
		status:    status,
		egress:    egress,
		cancelRun: cancelRun,
		timeout:   timeout,
		run:       rand.Text(),
		seq:       1,
		changed:   make(chan struct{}),
		wake:      make(chan struct{}, 1),
	}
}

// withDrainControl derives the run context from parent without inheriting its
// cancellation: ending parent (the stop signal) starts a graceful drain, and
// only the drain controller cancels the run context when the Bee is done. The
// returned stop releases the derived context and background goroutines.
func withDrainControl(parent context.Context, status *runStatus, egress *egressConfig) (context.Context, func()) {
	return withDrainControlFor(parent, status, egress, drainTimeout)
}

// withDrainControlFor is withDrainControl with an explicit shutdown budget;
// supervisors pass a shorter one than fits inside their own kill timeout.
func withDrainControlFor(parent context.Context, status *runStatus, egress *egressConfig, timeout time.Duration) (context.Context, func()) {
	runCtx, cancel := context.WithCancel(context.WithoutCancel(parent))
	dc := newDrainController(status, egress, cancel, timeout)
	dc.parentLoss, _ = parent.Value(parentLossKey{}).(<-chan struct{})
	dc.source, _ = parent.Value(stopSignalKey{}).(StopSignalSource)
	if dc.source == nil {
		// Cancelling an ordinary parent must not leave a resumed Bee serving
		// after the only watcher for that parent has gone.
		dc.parentDone = parent.Done()
	}
	status.setDrainController(dc)
	if egress != nil {
		egress.setDrainStatus(status)
	}
	go dc.watch(runCtx)
	go dc.syncLoop(runCtx)
	if egress == nil || egress.review == nil {
		return runCtx, cancel
	}
	cleanup, stopCleanup := context.WithCancel(context.WithoutCancel(runCtx))
	return context.WithValue(runCtx, reviewCleanupKey{}, cleanup), func() {
		cancel()
		defer stopCleanup()
		timer := time.AfterFunc(reviewCleanupGrace-2*time.Second, stopCleanup)
		defer timer.Stop()
		egress.review.waitForCleanup()
	}
}

// parentGoneLocked reports whether the process that started Bee is gone.
// Caller holds c.mu.
func (c *drainController) parentGoneLocked() bool {
	select {
	case <-c.parentLoss:
		return true
	default:
	}
	select {
	case <-c.parentDone:
		return true
	default:
		return false
	}
}

func (c *drainController) watch(runCtx context.Context) {
	for {
		stop := c.parentDone
		var changed <-chan struct{}
		if c.source != nil {
			c.mu.Lock()
			if c.draining {
				changed = c.changed
			} else {
				stop = c.source.Done()
			}
			c.mu.Unlock()
		}
		select {
		case <-c.parentLoss:
			_ = c.SetDraining(true)
			return
		case <-stop:
			_ = c.setDraining(true, stop)
			if c.source == nil {
				return
			}
		case <-changed:
		case <-runCtx.Done():
			return
		}
	}
}

// Draining reports whether the Bee is currently refusing new work.
func (c *drainController) Draining() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.draining
}

// reportState snapshots the drain state as it appears on the wire.
func (c *drainController) reportState() beewire.DrainState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return beewire.DrainState{Draining: c.draining, Seq: c.seq, Run: c.run}
}

// exitCode is the WebSocket close code for the connection that ends with
// this controller, or 0 while no final stop was decided.
func (c *drainController) exitCode() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closeCode
}

// Status reports the drain state and what is still active.
func (c *drainController) Status() drainStatus {
	if c == nil {
		return drainStatus{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	status := drainStatus{Draining: c.draining, Stopping: c.stopping}
	status.ActiveStreams, status.ActiveReviews = c.activeLocked()
	return status
}

// activeLocked returns the in-flight work count. Caller holds c.mu, which
// serializes it with work admission.
func (c *drainController) activeLocked() (int, int) {
	if c.egress == nil {
		return 0, 0
	}
	streams := c.egress.activeStreamCount()
	reviews := 0
	if c.egress.review != nil {
		reviews = c.egress.review.active()
	}
	return streams, reviews
}

// SetDraining starts or cancels a graceful drain. Starting one while already
// draining is a no-op; cancelling one while already stopping is refused.
func (c *drainController) SetDraining(draining bool) error {
	return c.setDraining(draining, nil)
}

func (c *drainController) setDraining(draining bool, signal <-chan struct{}) error {
	c.mu.Lock()
	if c.stopping {
		c.mu.Unlock()
		return errors.New("the Bee is already stopping")
	}
	if !draining && c.parentGoneLocked() {
		c.mu.Unlock()
		return errors.New("the parent stopped this Bee")
	}
	if c.draining == draining || (signal != nil && c.source != nil && signal != c.source.Done()) {
		c.mu.Unlock()
		return nil
	}
	if !draining && c.source != nil {
		select {
		case <-c.source.Done():
			c.source.Rearm()
		default:
		}
	}
	c.draining = draining
	c.generation++
	c.seq++
	gen := c.generation
	if draining {
		c.started = time.Now()
		c.closeCode = 0
		if c.egress != nil {
			c.egress.residential.beginDrain()
		}
	}
	c.signalChangedLocked()
	c.mu.Unlock()
	c.publish()
	c.wakeSync()
	if draining {
		slog.Info("stopping gracefully: draining in-flight work", "module", "drain")
		go c.wait(gen)
	} else {
		slog.Info("drain cancelled; the Bee takes work again", "module", "drain")
		if c.egress != nil && c.egress.review != nil {
			c.egress.review.wake()
		}
	}
	return nil
}

// signalChangedLocked wakes every waiter of the current drain or report state.
// Caller holds c.mu.
func (c *drainController) signalChangedLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *drainController) publish() {
	if c.status == nil {
		return
	}
	c.status.publish(controlEvent{Name: "drain", Data: c.Status()})
}

func (c *drainController) wakeSync() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// wait blocks a draining Bee until its in-flight work ends, the deadline
// passes, or the drain is cancelled.
func (c *drainController) wait(gen uint64) {
	for {
		c.mu.Lock()
		if c.stopping || !c.draining || c.generation != gen {
			c.mu.Unlock()
			return
		}
		started, changed := c.started, c.changed
		streams, reviews := c.activeLocked()
		remaining := started.Add(c.timeout).Sub(time.Now())
		if streams == 0 && reviews == 0 {
			// Commit to stopping under the admission gate: no new stream or
			// review task can slip in between the zero-work check and here.
			c.stopping = true
			c.closeCode = beewire.CloseDrained
			c.mu.Unlock()
			c.stop(beewire.CloseDrained, "in-flight work finished")
			return
		}
		if remaining <= 0 {
			c.stopping = true
			c.closeCode = beewire.CloseStopping
			c.mu.Unlock()
			c.stop(beewire.CloseStopping, "drain timed out with work still active")
			return
		}
		c.mu.Unlock()
		delay := drainPoll.Load()
		if remaining < delay {
			delay = remaining
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-changed:
		}
		timer.Stop()
	}
}

// stop gives Hive a bounded chance to receive the drain report before
// cancelling the run context, then closes the connection.
func (c *drainController) stop(code int, reason string) {
	c.awaitReport(drainReportGrace)
	attrs := []any{"module", "drain", "reason", reason, "graceful", code == beewire.CloseDrained}
	if c.status != nil {
		s := c.Status()
		attrs = append(attrs, "active_streams", s.ActiveStreams, "active_reviews", s.ActiveReviews)
	}
	slog.Info("stopping after drain", attrs...)
	c.publish()
	c.cancelRun()
}

// awaitReport waits until Hive confirms the drain state or a bounded grace
// period passes, so an idle Bee's PUT is not cancelled by its own shutdown. It
// does not wait for a run Hive has never seen.
func (c *drainController) awaitReport(limit time.Duration) {
	c.mu.Lock()
	if c.stopReadyLocked() {
		c.mu.Unlock()
		return
	}
	ch := c.changed
	c.mu.Unlock()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for {
		select {
		case <-ch:
		case <-timer.C:
			return
		}
		c.mu.Lock()
		if c.stopReadyLocked() {
			c.mu.Unlock()
			return
		}
		ch = c.changed
		c.mu.Unlock()
	}
}

// stopReadyLocked reports whether cancelling the run now loses nothing Hive
// should hear. A handshake in flight is awaited even if a report was confirmed:
// Hive may hold that connection already, and cancelling the request would drop
// it without a close code. Without one, a run that never connected is ready at
// once, because Hive applies a report only to the live connection of the same
// run. Caller holds c.mu.
func (c *drainController) stopReadyLocked() bool {
	if !c.canReportLocked() {
		return true
	}
	return !c.handshaking && (c.handshakeEpoch == 0 || c.reportSettledLocked())
}

// handshakeStarted records that a connection request is about to be sent.
func (c *drainController) handshakeStarted() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.handshaking = true
	c.mu.Unlock()
}

// handshakeFailed records that the connection request did not succeed.
func (c *drainController) handshakeFailed() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.handshaking = false
	c.signalChangedLocked()
	c.mu.Unlock()
}

// reportSettledLocked reports whether Hive is confirmed to hold the current
// desired state and no report for the opposite state is still in flight to
// change it. Caller holds c.mu.
func (c *drainController) reportSettledLocked() bool {
	if c.needsSyncLocked() {
		return false
	}
	return c.pending == nil || *c.pending == c.draining
}

// connected records the drain state actually carried by a successful
// handshake, even when it differs from the current local state: Hive knows
// that exact value until the sync loop reconciles it. A handshake whose
// sequence predates a local transition cannot confirm the current state, so
// reconciliation is forced even when its draining flag matches by chance.
func (c *drainController) connected(state beewire.DrainState) {
	if c == nil {
		return
	}
	c.mu.Lock()
	value := state.Draining
	c.reported = &value
	if state.Seq < c.seq {
		c.needsReport = true
	}
	// needsReport is kept: a request whose outcome is unknown may still reach
	// Hive after this handshake, so the latest state must be reconciled.
	c.handshaking = false
	c.handshakeEpoch++
	c.signalChangedLocked()
	c.mu.Unlock()
	c.wakeSync()
}

// syncLoop keeps Hive's copy of the drain flag aligned with the local state.
func (c *drainController) syncLoop(ctx context.Context) {
	ticker := time.NewTicker(drainSyncEvery.Load())
	defer ticker.Stop()
	for {
		c.syncOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-c.wake:
		case <-ticker.C:
		}
	}
}

// needsSyncLocked reports whether Hive's known state differs from desired, or
// an ambiguous write requires reconciliation. Caller holds c.mu.
func (c *drainController) needsSyncLocked() bool {
	if c.needsReport {
		return true
	}
	if c.reported == nil {
		return c.draining
	}
	return *c.reported != c.draining
}

func (c *drainController) canReportLocked() bool {
	if c.status == nil {
		return false
	}
	state, binding := c.status.device()
	return binding == bindingPaired && state.Identity != nil
}

type reportOutcome int

const (
	// reportConfirmed: Hive now holds the reported state, or lacks the endpoint.
	reportConfirmed reportOutcome = iota
	// reportNotApplied: the request was not accepted; a later tick or the next
	// handshake reports the state again.
	reportNotApplied
	// reportUnknown: the write may have reached Hive, so the latest desired
	// state must be reported again, including false.
	reportUnknown
)

// syncOnce reports the current state when Hive has not yet confirmed it. An
// older Hive that lacks the endpoint is treated as confirmed so the Bee does
// not retry forever.
func (c *drainController) syncOnce(ctx context.Context) {
	c.mu.Lock()
	if c.pending != nil || !c.needsSyncLocked() || !c.canReportLocked() {
		c.mu.Unlock()
		return
	}
	desired, epoch := c.draining, c.handshakeEpoch
	report := beewire.DrainState{Draining: desired, Seq: c.seq, Run: c.run}
	value := desired
	c.pending = &value
	c.mu.Unlock()
	state, _ := c.status.device()
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	var accepted beewire.DrainState
	err := callState(callCtx, httpClient(), state, beewire.DrainPath, "PUT", report, &accepted)
	cancel()
	var failure *apiFailure
	outcome := reportUnknown
	switch {
	case err == nil:
		if accepted == report {
			outcome = reportConfirmed
		}
	case errors.As(err, &failure) && (failure.Status == http.StatusNotFound || failure.Status == http.StatusMethodNotAllowed):
		outcome = reportConfirmed
		slog.Debug("Hive does not accept drain reports; continuing locally", "module", "drain", "status", failure.Status)
	case errors.As(err, &failure) && (failure.Status == http.StatusConflict || failure.Status == http.StatusUnauthorized || failure.Status == http.StatusForbidden):
		// The connection is not registered (yet or any more): a later tick
		// retries, and the next handshake also carries the state.
		outcome = reportNotApplied
		slog.Debug("drain state not reported on this connection", "module", "drain", "error", err.Error())
	case ctx.Err() != nil:
		// The run itself ended; there is no later tick to reconcile.
		outcome = reportNotApplied
	default:
		slog.Warn("drain state not reported to Hive; retrying", "module", "drain", "error", err.Error())
	}
	c.finishReport(desired, epoch, outcome)
}

// finishReport records what a PUT for desired told us. An acknowledgement from
// a connection a newer handshake replaced cannot be trusted, and an unknown
// outcome requires reconciliation of the latest desired state.
func (c *drainController) finishReport(desired bool, epoch uint64, outcome reportOutcome) {
	c.mu.Lock()
	c.pending = nil
	switch outcome {
	case reportConfirmed:
		if c.handshakeEpoch != epoch {
			c.needsReport = true
		} else {
			value := desired
			c.reported = &value
			c.needsReport = false
		}
	case reportUnknown:
		c.reported = nil
		c.needsReport = true
	case reportNotApplied:
		// Nothing was applied; an existing reconciliation need stays.
	}
	c.signalChangedLocked()
	c.mu.Unlock()
}
