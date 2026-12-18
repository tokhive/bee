package bee

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/tokhive/bee/beewire"
)

// drainTimeout bounds how long a stopping Bee waits for its in-flight work
// before it closes anyway. Tests shorten it.
var drainTimeout = 5 * time.Minute

// drainPoll is how often the wait loop rechecks active work; finishing a
// stream or review task does not have to signal it, while a resume does.
var drainPoll = 100 * time.Millisecond

// drainSyncEvery is how often an unacknowledged drain state is retried
// against Hive. Tests shorten it.
var drainSyncEvery = 2 * time.Second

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
type drainController struct {
	status    *runStatus
	egress    *egressConfig
	cancelRun context.CancelFunc
	timeout   time.Duration

	mu         sync.Mutex
	draining   bool
	stopping   bool
	generation uint64
	closeCode  int
	started    time.Time
	// reported is the drain state Hive last confirmed, if any.
	reported *bool
	changed  chan struct{}
	wake     chan struct{}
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
		changed:   make(chan struct{}),
		wake:      make(chan struct{}, 1),
	}
}

// withDrainControl derives the run context from parent without inheriting its
// cancellation: ending parent (the stop signal) starts a graceful drain, and
// only the drain controller cancels the run context when the Bee is done. The
// returned stop releases the derived context and background goroutines.
func withDrainControl(parent context.Context, status *runStatus, egress *egressConfig) (context.Context, func()) {
	runCtx, cancel := context.WithCancel(context.WithoutCancel(parent))
	dc := newDrainController(status, egress, cancel, drainTimeout)
	status.setDrainController(dc)
	if egress != nil {
		egress.setDrainStatus(status)
	}
	go dc.watch(parent, runCtx)
	go dc.syncLoop(runCtx)
	return runCtx, cancel
}

// watch turns the end of parent into a graceful drain request.
func (c *drainController) watch(parent, runCtx context.Context) {
	select {
	case <-parent.Done():
		if err := c.SetDraining(true); err != nil {
			slog.Warn("drain request refused", "module", "drain", "error", err.Error())
		}
	case <-runCtx.Done():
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
	status := drainStatus{Draining: c.draining, Stopping: c.stopping}
	c.mu.Unlock()
	if c.egress != nil {
		status.ActiveStreams = c.egress.activeStreamCount()
		if c.egress.review != nil {
			status.ActiveReviews = c.egress.review.active()
		}
	}
	return status
}

// SetDraining starts or cancels a graceful drain. Starting one while already
// draining is a no-op; cancelling one while already stopping is refused.
func (c *drainController) SetDraining(draining bool) error {
	c.mu.Lock()
	if c.stopping {
		c.mu.Unlock()
		return errors.New("the Bee is already stopping")
	}
	if c.draining == draining {
		c.mu.Unlock()
		return nil
	}
	c.draining = draining
	c.generation++
	gen := c.generation
	if draining {
		c.started = time.Now()
		c.closeCode = 0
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

// signalChangedLocked wakes every waiter of the current state. Caller holds c.mu.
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
		c.mu.Unlock()
		status := c.Status()
		if status.ActiveStreams == 0 && status.ActiveReviews == 0 {
			c.finish(gen, beewire.CloseDrained,
				"in-flight work finished")
			return
		}
		remaining := started.Add(c.timeout).Sub(time.Now())
		if remaining <= 0 {
			c.finish(gen, beewire.CloseStopping,
				"drain timed out with work still active")
			return
		}
		delay := drainPoll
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

// finish ends the current drain if it is still the current one, chooses the
// close code, and cancels the run context so the connection loop leaves.
func (c *drainController) finish(gen uint64, code int, reason string) {
	c.mu.Lock()
	if c.stopping || !c.draining || c.generation != gen {
		c.mu.Unlock()
		return
	}
	c.stopping = true
	c.closeCode = code
	status := c.status
	c.mu.Unlock()
	attrs := []any{"module", "drain", "reason", reason, "graceful", code == beewire.CloseDrained}
	if status != nil {
		s := c.Status()
		attrs = append(attrs, "active_streams", s.ActiveStreams, "active_reviews", s.ActiveReviews)
	}
	slog.Info("stopping after drain", attrs...)
	c.publish()
	c.cancelRun()
}

// connected records that a new connection carried the current drain state on
// the handshake, so the sync loop need not send it again while it holds.
func (c *drainController) connected(draining bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.draining == draining {
		value := draining
		c.reported = &value
	}
	c.mu.Unlock()
	c.wakeSync()
}

// syncLoop keeps Hive's copy of the drain flag aligned with the local state.
func (c *drainController) syncLoop(ctx context.Context) {
	ticker := time.NewTicker(drainSyncEvery)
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

// syncOnce reports the current state when Hive has not yet confirmed it. An
// older Hive that lacks the endpoint is treated as confirmed so the Bee does
// not retry forever.
func (c *drainController) syncOnce(ctx context.Context) {
	c.mu.Lock()
	desired := c.draining
	var reported bool
	known := c.reported != nil
	if known {
		reported = *c.reported
	}
	c.mu.Unlock()
	if known && reported == desired {
		return
	}
	if !known && !desired {
		// A fresh connection is not draining unless its handshake said so;
		// no need to call Hive before the Bee has ever drained.
		c.markReported(false)
		return
	}
	if c.status == nil {
		return
	}
	state, binding := c.status.device()
	if binding != bindingPaired || state.Identity == nil {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	err := callState(callCtx, httpClient(), state, beewire.DrainPath, "PUT", beewire.DrainState{Draining: desired}, nil)
	cancel()
	var failure *apiFailure
	switch {
	case err == nil:
		c.markReported(desired)
	case errors.As(err, &failure) && (failure.Status == http.StatusNotFound || failure.Status == http.StatusMethodNotAllowed):
		c.markReported(desired)
		slog.Debug("Hive does not accept drain reports; continuing locally", "module", "drain", "status", failure.Status)
	case ctx.Err() != nil:
	case errors.As(err, &failure) && (failure.Status == http.StatusConflict || failure.Status == http.StatusUnauthorized || failure.Status == http.StatusForbidden):
		// The connection is not registered (yet or any more): the next
		// handshake carries the state, so retrying the HTTP call is useless.
		slog.Debug("drain state not reported on this connection", "module", "drain", "error", err.Error())
	default:
		slog.Warn("drain state not reported to Hive; retrying", "module", "drain", "error", err.Error())
	}
}

func (c *drainController) markReported(draining bool) {
	c.mu.Lock()
	value := draining
	c.reported = &value
	c.mu.Unlock()
}
