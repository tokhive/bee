package bee

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/tokhive/bee/beewire"
)

// drainStatusForTest returns a runStatus paired with a device, without a
// live Hive connection.
func drainStatusForTest() *runStatus {
	status := newRunStatus()
	status.setDevice(localState{Hive: "https://hive.example", Credential: "bee_" + "c", Identity: &beewire.Identity{ID: "dev_1", OwnerID: "u1"}}, bindingUnpaired)
	return status
}

func waitForDrain(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDrainWaitsForActiveWorkThenLeavesWithDrainedCode(t *testing.T) {
	oldPoll := drainPoll.Load()
	drainPoll.Store(10 * time.Millisecond)
	defer func() { drainPoll.Store(oldPoll) }()

	status := drainStatusForTest()
	egress := &egressConfig{}
	egress.setDrainStatus(status)
	var cancelled atomic.Bool
	dc := newDrainController(status, egress, func() { cancelled.Store(true) }, time.Minute)
	status.setDrainController(dc)

	release := egress.beginStream("api.anthropic.com")
	if got := egress.activeStreamCount(); got != 1 {
		t.Fatalf("active streams = %d, want 1", got)
	}
	if err := dc.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	if !status.isDraining() {
		t.Fatal("Bee did not enter draining")
	}
	time.Sleep(60 * time.Millisecond)
	if cancelled.Load() {
		t.Fatal("Bee stopped while a stream was active")
	}
	if s := dc.Status(); !s.Draining || s.ActiveStreams != 1 {
		t.Fatalf("status = %+v", s)
	}

	release()
	waitForDrain(t, "drain to finish", cancelled.Load)
	if code := status.leaveCode(); code != beewire.CloseDrained {
		t.Fatalf("leave code = %d, want %d", code, beewire.CloseDrained)
	}
	if s := dc.Status(); !s.Stopping || s.ActiveStreams != 0 {
		t.Fatalf("status = %+v", s)
	}
}

func TestDrainWaitsForRunningReviewTasks(t *testing.T) {
	oldPoll := drainPoll.Load()
	drainPoll.Store(10 * time.Millisecond)
	defer func() { drainPoll.Store(oldPoll) }()

	status := drainStatusForTest()
	egress := &egressConfig{}
	egress.setDrainStatus(status)
	worker := &reviewWorker{status: status, running: map[string]*reviewActive{"run_1": {task: beewire.AgentReviewTask{ID: "run_1"}}}}
	egress.review = worker
	var cancelled atomic.Bool
	dc := newDrainController(status, egress, func() { cancelled.Store(true) }, time.Minute)
	status.setDrainController(dc)

	if err := dc.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	if cancelled.Load() {
		t.Fatal("Bee stopped while a review task was running")
	}
	worker.mu.Lock()
	delete(worker.running, "run_1")
	worker.mu.Unlock()
	waitForDrain(t, "drain to finish", cancelled.Load)
	if code := status.leaveCode(); code != beewire.CloseDrained {
		t.Fatalf("leave code = %d, want %d", code, beewire.CloseDrained)
	}
}

func TestResumeDuringDrainKeepsBeeRunning(t *testing.T) {
	oldPoll := drainPoll.Load()
	drainPoll.Store(10 * time.Millisecond)
	defer func() { drainPoll.Store(oldPoll) }()

	status := drainStatusForTest()
	egress := &egressConfig{}
	egress.setDrainStatus(status)
	var cancelled atomic.Bool
	dc := newDrainController(status, egress, func() { cancelled.Store(true) }, time.Minute)
	status.setDrainController(dc)

	release := egress.beginStream("chatgpt.com:443")
	if err := dc.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	if err := dc.SetDraining(false); err != nil {
		t.Fatal(err)
	}
	if status.isDraining() {
		t.Fatal("Bee still draining after resume")
	}
	release()
	time.Sleep(80 * time.Millisecond)
	if cancelled.Load() {
		t.Fatal("resumed Bee was stopped")
	}

	// A second stop with no work left exits cleanly.
	if err := dc.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	waitForDrain(t, "second drain to finish", cancelled.Load)
	if code := status.leaveCode(); code != beewire.CloseDrained {
		t.Fatalf("leave code = %d, want %d", code, beewire.CloseDrained)
	}
	if err := dc.SetDraining(false); err == nil {
		t.Fatal("resume accepted after stopping")
	}
}

func TestDrainTimeoutStopsWithStoppingCode(t *testing.T) {
	oldPoll := drainPoll.Load()
	drainPoll.Store(10 * time.Millisecond)
	defer func() { drainPoll.Store(oldPoll) }()

	status := drainStatusForTest()
	egress := &egressConfig{}
	egress.setDrainStatus(status)
	var cancelled atomic.Bool
	dc := newDrainController(status, egress, func() { cancelled.Store(true) }, 50*time.Millisecond)
	status.setDrainController(dc)

	release := egress.beginStream("chatgpt.com:443")
	defer release()
	if err := dc.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	waitForDrain(t, "drain timeout", cancelled.Load)
	if code := status.leaveCode(); code != beewire.CloseStopping {
		t.Fatalf("leave code = %d, want %d", code, beewire.CloseStopping)
	}
}

func TestReviewDoesNotClaimWhileDraining(t *testing.T) {
	oldPoll := drainPoll.Load()
	drainPoll.Store(10 * time.Millisecond)
	defer func() { drainPoll.Store(oldPoll) }()

	var claims atomic.Int32
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer hive.Close()
	status := drainStatusForTest()
	dc := newDrainController(status, nil, func() {}, time.Minute)
	status.setDrainController(dc)
	dc.mu.Lock()
	dc.draining = true
	dc.mu.Unlock()
	worker := &reviewWorker{client: hive.Client(), state: localState{Hive: hive.URL}, status: status, running: map[string]*reviewActive{}}
	worker.claim(context.Background())
	if claims.Load() != 0 {
		t.Fatalf("draining Bee sent %d claims", claims.Load())
	}
}

// A draining Bee tells Hive on reconnect and leaves with CloseDrained once its
// work finishes; Hive learns the drain state through PUT /api/bee/drain.
func TestConnectReportsDrainAndLeavesDrained(t *testing.T) {
	oldPoll, oldSync := drainPoll.Load(), drainSyncEvery.Load()
	drainPoll.Store(10 * time.Millisecond)
	drainSyncEvery.Store(20 * time.Millisecond)
	defer func() { drainPoll.Store(oldPoll); drainSyncEvery.Store(oldSync) }()

	connected := make(chan struct{})
	closeCode := make(chan websocket.StatusCode, 1)
	var sawDrainHeader, sawDrainSeqHeader atomic.Bool
	var sawDrainRun atomic.Value
	var drainReports atomic.Int32
	var reportSeq atomic.Uint64
	var reportRun atomic.Value
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == beewire.DrainPath {
			if r.Method != "PUT" {
				http.Error(w, "method", http.StatusMethodNotAllowed)
				return
			}
			var state beewire.DrainState
			if json.NewDecoder(r.Body).Decode(&state) != nil {
				http.Error(w, "body", http.StatusBadRequest)
				return
			}
			if state.Draining {
				drainReports.Add(1)
			}
			if state.Seq != 0 {
				reportSeq.Store(state.Seq)
			}
			if state.Run != "" {
				reportRun.Store(state.Run)
			}
			json.NewEncoder(w).Encode(state)
			return
		}
		if r.Header.Get(beewire.DrainHeader) == "1" {
			sawDrainHeader.Store(true)
			if r.Header.Get(beewire.DrainSeqHeader) != "" {
				sawDrainSeqHeader.Store(true)
			}
			if run := r.Header.Get(beewire.DrainRunHeader); run != "" {
				sawDrainRun.Store(run)
			}
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for first := true; ; first = false {
			if _, _, err := conn.Read(context.Background()); err != nil {
				closeCode <- websocket.CloseStatus(err)
				return
			}
			if first {
				close(connected)
			}
		}
	}))
	defer hive.Close()

	state := localState{Hive: hive.URL, Identity: &beewire.Identity{ID: "dev_1", OwnerID: "u1"}, Credential: "bee_credential"}
	status := newRunStatus()
	status.setDevice(state, bindingPaired)
	parent := withRunStatus(context.Background(), status)
	egress := &egressConfig{Targets: []string{}, synchronizeOverride: func(context.Context, localState, string, io.Writer) (<-chan error, func()) {
		return make(chan error), func() {}
	}}
	egress.review = newReviewWorker(context.Background(), "", status)
	runCtx, stopDrain := withDrainControl(parent, status, egress)
	defer stopDrain()
	dc := status.drainController()
	release := egress.beginStream("chatgpt.com:443")
	defer release()
	if err := dc.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- connect(runCtx, state, egress, io.Discard) }()

	select {
	case <-connected:
	case <-time.After(3 * time.Second):
		t.Fatal("Bee did not connect")
	}
	if !sawDrainHeader.Load() {
		t.Fatal("connect did not carry the draining header")
	}
	if !sawDrainSeqHeader.Load() {
		t.Fatal("connect did not carry the drain sequence header")
	}
	if run, _ := sawDrainRun.Load().(string); run == "" {
		t.Fatal("connect did not carry the drain run header")
	}
	waitForDrain(t, "drain report", func() bool { return drainReports.Load() > 0 })
	if reportSeq.Load() == 0 {
		t.Fatal("drain report did not carry a sequence")
	}
	if sawDrainRun.Load() != reportRun.Load() {
		t.Fatalf("handshake run=%v, report run=%v", sawDrainRun.Load(), reportRun.Load())
	}

	release()
	select {
	case code := <-closeCode:
		if int(code) != beewire.CloseDrained {
			t.Fatalf("Hive saw close status %d, want %d", code, beewire.CloseDrained)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Hive saw no close")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("connect returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("connect did not return")
	}
}

// A stream admitted just as a drain begins must be counted before the drain
// commits to stopping, so the Bee never cancels an accepted stream.
func TestDrainAdmissionNeverLosesAcceptedStream(t *testing.T) {
	oldPoll := drainPoll.Load()
	drainPoll.Store(2 * time.Millisecond)
	defer func() { drainPoll.Store(oldPoll) }()

	for round := 0; round < 60; round++ {
		status := drainStatusForTest()
		egress := &egressConfig{}
		egress.setDrainStatus(status)
		var activeAtCancel atomic.Int32
		var cancelled atomic.Bool
		dc := newDrainController(status, egress, func() {
			activeAtCancel.Store(int32(egress.activeStreamCount()))
			cancelled.Store(true)
		}, time.Minute)
		status.setDrainController(dc)

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				release, ok := egress.admitStream("api.anthropic.com")
				if !ok {
					return
				}
				time.Sleep(time.Millisecond)
				release()
			}
		}()
		if err := dc.SetDraining(true); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		waitForDrain(t, "drain to finish", cancelled.Load)
		if got := activeAtCancel.Load(); got != 0 {
			t.Fatalf("round %d: drain cancelled with %d active streams", round, got)
		}
	}
}

// The same gate must cover the final drain check and registration of a claim.
func TestDrainAdmissionNeverLosesAcceptedReview(t *testing.T) {
	oldPoll := drainPoll.Load()
	drainPoll.Store(2 * time.Millisecond)
	defer func() { drainPoll.Store(oldPoll) }()

	status := drainStatusForTest()
	egress := &egressConfig{}
	egress.setDrainStatus(status)
	worker := &reviewWorker{status: status, running: map[string]*reviewActive{}}
	egress.review = worker
	var activeAtCancel atomic.Int32
	var cancelled atomic.Bool
	dc := newDrainController(status, egress, func() {
		activeAtCancel.Store(int32(worker.active()))
		cancelled.Store(true)
	}, time.Minute)
	status.setDrainController(dc)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			id := "task_" + string(rune('a'+i%26))
			if !worker.admit(beewire.AgentReviewTask{ID: id}) {
				return
			}
			time.Sleep(time.Millisecond)
			worker.mu.Lock()
			delete(worker.running, id)
			worker.mu.Unlock()
		}
	}()
	if err := dc.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	waitForDrain(t, "drain to finish", cancelled.Load)
	if got := activeAtCancel.Load(); got != 0 {
		t.Fatalf("drain cancelled with %d active reviews", got)
	}
}

// A handshake can carry a drain state that differs from the local state by
// the time it completes; the sync loop must correct Hive afterwards.
func TestConnectedMismatchReconcilesDrainState(t *testing.T) {
	oldSync := drainSyncEvery.Load()
	drainSyncEvery.Store(20 * time.Millisecond)
	defer func() { drainSyncEvery.Store(oldSync) }()

	reports := make(chan bool, 8)
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != beewire.DrainPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var state beewire.DrainState
		if json.NewDecoder(r.Body).Decode(&state) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reports <- state.Draining
		json.NewEncoder(w).Encode(state)
	}))
	defer hive.Close()

	status := newRunStatus()
	status.setDevice(localState{Hive: hive.URL, Credential: "bee_credential", Identity: &beewire.Identity{ID: "dev_1"}}, bindingPaired)
	runCtx, stop := context.WithCancel(context.Background())
	defer stop()
	dc := newDrainController(status, nil, stop, time.Minute)
	status.setDrainController(dc)
	syncDone := make(chan struct{})
	go func() { defer close(syncDone); dc.syncLoop(runCtx) }()
	defer func() { stop(); <-syncDone }()

	handshake := dc.reportState()
	handshake.Draining = true
	dc.connected(handshake)
	select {
	case draining := <-reports:
		if draining {
			t.Fatal("Hive was not told to clear draining")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no corrective drain report sent")
	}
}

// A lost response after Hive applied draining=true must not be mistaken for
// confirmation: resuming still sends draining=false.
func TestAmbiguousReportRetriesResume(t *testing.T) {
	oldSync := drainSyncEvery.Load()
	drainSyncEvery.Store(20 * time.Millisecond)
	defer func() { drainSyncEvery.Store(oldSync) }()

	reports := make(chan bool, 8)
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var state beewire.DrainState
		if json.NewDecoder(r.Body).Decode(&state) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reports <- state.Draining
		if state.Draining {
			// Hive applied the state but its answer never reaches Bee.
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					conn.Close()
					return
				}
			}
		}
		json.NewEncoder(w).Encode(state)
	}))
	defer hive.Close()

	status := newRunStatus()
	status.setDevice(localState{Hive: hive.URL, Credential: "bee_credential", Identity: &beewire.Identity{ID: "dev_1"}}, bindingPaired)
	runCtx, stop := context.WithCancel(context.Background())
	defer stop()
	egress := &egressConfig{}
	egress.setDrainStatus(status)
	dc := newDrainController(status, egress, stop, time.Minute)
	status.setDrainController(dc)
	syncDone := make(chan struct{})
	go func() { defer close(syncDone); dc.syncLoop(runCtx) }()
	defer func() { stop(); <-syncDone }()

	release := egress.beginStream("api.anthropic.com")
	defer release()
	if err := dc.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	select {
	case draining := <-reports:
		if !draining {
			t.Fatal("first report was not draining=true")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no initial drain report")
	}
	waitForDrain(t, "ambiguous report", func() bool {
		dc.mu.Lock()
		defer dc.mu.Unlock()
		return dc.needsReport
	})
	if err := dc.SetDraining(false); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(2 * time.Second)
	for {
		select {
		case draining := <-reports:
			if !draining {
				return
			}
		case <-deadline:
			t.Fatal("no corrective report after resume")
		}
	}
}

// On an idle Bee, the first drain report must have a bounded chance to reach
// Hive before the run context is cancelled by shutdown.
func TestIdleDrainReportsBeforeCancel(t *testing.T) {
	oldPoll, oldSync := drainPoll.Load(), drainSyncEvery.Load()
	drainPoll.Store(10 * time.Millisecond)
	drainSyncEvery.Store(20 * time.Millisecond)
	defer func() { drainPoll.Store(oldPoll); drainSyncEvery.Store(oldSync) }()

	var reported atomic.Bool
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != beewire.DrainPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var state beewire.DrainState
		if json.NewDecoder(r.Body).Decode(&state) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		time.Sleep(60 * time.Millisecond)
		reported.Store(true)
		json.NewEncoder(w).Encode(state)
	}))
	defer hive.Close()

	status := newRunStatus()
	status.setDevice(localState{Hive: hive.URL, Credential: "bee_credential", Identity: &beewire.Identity{ID: "dev_1"}}, bindingPaired)
	runCtx, stop := context.WithCancel(context.Background())
	defer stop()
	var reportedAtCancel atomic.Bool
	dc := newDrainController(status, nil, func() {
		reportedAtCancel.Store(reported.Load())
		stop()
	}, time.Minute)
	status.setDrainController(dc)
	dc.connected(dc.reportState())
	syncDone := make(chan struct{})
	go func() { defer close(syncDone); dc.syncLoop(runCtx) }()
	defer func() { stop(); <-syncDone }()

	if err := dc.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	waitForDrain(t, "idle drain to cancel", func() bool { return runCtx.Err() != nil })
	if !reportedAtCancel.Load() {
		t.Fatal("run context was cancelled before the drain report completed")
	}
}

// The report grace is only for a run Hive may know: a Bee that never reached
// Hive stops at once, a connected one waits for an unanswered report, and a
// connection request in flight is awaited until its outcome is known.
func TestIdleDrainWaitsForReportOnlyAfterHandshake(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*drainController)
		want    time.Duration
	}{
		{"never_connected", func(*drainController) {}, 0},
		{"connected", func(dc *drainController) { dc.connected(dc.reportState()) }, drainReportGrace},
		{"handshake_failed", func(dc *drainController) { dc.handshakeStarted(); dc.handshakeFailed() }, 0},
		{"handshake_unanswered", func(dc *drainController) { dc.handshakeStarted() }, drainReportGrace},
		{"handshake_fails_while_stopping", func(dc *drainController) {
			dc.handshakeStarted()
			time.AfterFunc(time.Second, dc.handshakeFailed)
		}, time.Second},
		{"handshake_reports_drain_while_stopping", func(dc *drainController) {
			dc.handshakeStarted()
			time.AfterFunc(time.Second, func() { dc.connected(dc.reportState()) })
		}, time.Second},
		{"report_confirmed_before_handshake", func(dc *drainController) {
			dc.handshakeStarted()
			time.AfterFunc(500*time.Millisecond, func() { dc.finishReport(true, 0, reportConfirmed) })
			time.AfterFunc(time.Second, func() { dc.connected(dc.reportState()) })
		}, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				status := newRunStatus()
				status.setDevice(localState{Hive: "https://hive.example", Credential: "bee_credential", Identity: &beewire.Identity{ID: "dev_1"}}, bindingPaired)
				cancelled := make(chan struct{})
				dc := newDrainController(status, nil, func() { close(cancelled) }, time.Minute)
				status.setDrainController(dc)
				tc.prepare(dc)
				started := time.Now()
				if err := dc.SetDraining(true); err != nil {
					t.Fatal(err)
				}
				<-cancelled
				if got := time.Since(started); got != tc.want {
					t.Fatalf("idle Bee stopped after %s, want %s", got, tc.want)
				}
				if code := status.leaveCode(); code != beewire.CloseDrained {
					t.Fatalf("leave code = %d, want %d", code, beewire.CloseDrained)
				}
			})
		})
	}
}

// A Bee without egress configuration still gives Hive a graceful close frame.
func TestPresenceOnlyConnectLeavesDrained(t *testing.T) {
	connected := make(chan struct{})
	closeCode := make(chan websocket.StatusCode, 1)
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == beewire.DrainPath {
			var state beewire.DrainState
			if json.NewDecoder(r.Body).Decode(&state) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			json.NewEncoder(w).Encode(state)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		close(connected)
		for {
			if _, _, err := conn.Read(context.Background()); err != nil {
				closeCode <- websocket.CloseStatus(err)
				return
			}
		}
	}))
	defer hive.Close()

	state := localState{Hive: hive.URL, Identity: &beewire.Identity{ID: "dev_1", OwnerID: "u1"}, Credential: "bee_credential"}
	status := newRunStatus()
	status.setDevice(state, bindingPaired)
	parent := withRunStatus(context.Background(), status)
	runCtx, stopDrain := withDrainControl(parent, status, nil)
	defer stopDrain()

	done := make(chan error, 1)
	go func() { done <- connect(runCtx, state, nil, io.Discard) }()
	select {
	case <-connected:
	case <-time.After(3 * time.Second):
		t.Fatal("presence-only Bee did not connect")
	}
	if err := status.drainController().SetDraining(true); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-closeCode:
		if int(code) != beewire.CloseDrained {
			t.Fatalf("Hive saw close status %d, want %d", code, beewire.CloseDrained)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Hive saw no close")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("connect returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("connect did not return")
	}
}

func TestDrainOwnerWaitsForReviewCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		status := drainStatusForTest()
		worker := &reviewWorker{status: status, running: map[string]*reviewActive{"task": {}}}
		ctx, stop := withDrainControlFor(t.Context(), status, &egressConfig{review: worker}, time.Second)
		cleaned := make(chan struct{})
		worker.workers.Go(func() {
			<-ctx.Done()
			<-reviewCleanupContext(ctx).Done()
			time.Sleep(time.Second)
			close(cleaned)
		})
		if err := status.drainController().SetDraining(true); err != nil {
			t.Fatal(err)
		}
		<-ctx.Done()
		start := time.Now()
		stop()
		select {
		case <-cleaned:
		default:
			t.Fatal("run owner returned before review cleanup")
		}
		if time.Since(start) >= reviewCleanupGrace {
			t.Fatal("cleanup exceeded its budget")
		}
	})
}

func TestDrainOwnerBoundsReviewCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		worker := &reviewWorker{}
		release := make(chan struct{})
		defer close(release)
		worker.workers.Go(func() { <-release })
		_, stop := withDrainControl(t.Context(), drainStatusForTest(), &egressConfig{review: worker})
		start := time.Now()
		stop()
		if elapsed := time.Since(start); elapsed != reviewCleanupGrace {
			t.Fatalf("cleanup took %v, want %v", elapsed, reviewCleanupGrace)
		}
	})
}

func TestDrainRejectsMismatchedAcknowledgement(t *testing.T) {
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var state beewire.DrainState
		json.NewDecoder(r.Body).Decode(&state)
		state.Run = "other"
		json.NewEncoder(w).Encode(state)
	}))
	defer hive.Close()
	status := newRunStatus()
	status.setDevice(localState{Hive: hive.URL, Identity: &beewire.Identity{ID: "dev"}}, bindingPaired)
	dc := newDrainController(status, nil, nil, time.Minute)
	dc.draining = true
	dc.syncOnce(t.Context())
	if !dc.needsReport {
		t.Fatal("another run's acknowledgement did not trigger reconciliation")
	}
}

type fakeSignalSource struct {
	mu     sync.Mutex
	done   chan struct{}
	rearms int
}

func newFakeSignalSource() *fakeSignalSource {
	return &fakeSignalSource{done: make(chan struct{})}
}

func (s *fakeSignalSource) Done() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done
}

func (s *fakeSignalSource) Rearm() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done = make(chan struct{})
	s.rearms++
}

func (s *fakeSignalSource) Signal() {
	s.mu.Lock()
	done := s.done
	s.mu.Unlock()
	close(done)
}

func (s *fakeSignalSource) Rearms() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rearms
}

// Resuming a signal-triggered drain must re-arm the stop signal so a later
// signal still drains and stops the Bee instead of being swallowed.
func TestRearmableStopSignalAfterResume(t *testing.T) {
	status := drainStatusForTest()
	egress := &egressConfig{}
	egress.setDrainStatus(status)
	source := newFakeSignalSource()
	parent := WithStopSignalSource(withRunStatus(context.Background(), status), source)
	runCtx, stop := withDrainControl(parent, status, egress)
	defer stop()
	dc := status.drainController()

	release := egress.beginStream("api.anthropic.com")
	for cycle := 1; cycle <= 20; cycle++ {
		source.Signal()
		waitForDrain(t, "signal-triggered drain", dc.Draining)
		if err := dc.SetDraining(false); err != nil {
			t.Fatal(err)
		}
		if source.Rearms() != cycle {
			t.Fatal("resume returned before signal rearm")
		}
	}
	if runCtx.Err() != nil {
		t.Fatal("Bee stopped while a stream was active")
	}
	source.Signal()
	waitForDrain(t, "final signal-triggered drain", dc.Draining)
	release()
	waitForDrain(t, "resumed drain to finish", func() bool { return runCtx.Err() != nil })
}

// Only a lease this Bee had already admitted before the drain is in-flight
// work. Admission does not compare Hive's lease timestamps with the local
// clock, so skew in either direction cannot admit a new lease or refuse one
// already in use.
func TestDrainAdmitsOnlyPreDrainLeases(t *testing.T) {
	plane, key := residentialForTest(t, "", true)
	// Hive's clock is ahead of the Bee's: this pre-drain lease has a NotBefore
	// after the local drain start.
	oldToken := residentialToken(t, key, beewire.EgressLease{ID: "old", NotBefore: time.Now().Add(30 * time.Second).Unix()})
	// A lease first seen during the drain can carry any timestamp, including
	// one that looks older than the local drain start.
	newToken := residentialToken(t, key, beewire.EgressLease{ID: "new", NotBefore: time.Now().Add(-time.Minute).Unix()})
	otherKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, beewire.EgressKeyBytes))
	forgedToken := residentialToken(t, otherKey, beewire.EgressLease{ID: "forged", NotBefore: time.Now().Add(-time.Minute).Unix()})

	// The old lease was already admitted before the drain began.
	oldLease, err := beewire.ParseEgressLease(oldToken, key.Public().(ed25519.PublicKey), plane.now())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := plane.admit(oldLease, oldLease.BPS); !ok {
		t.Fatal("pre-drain lease was not admitted")
	}
	plane.release(oldLease.ID)
	// A stream admitted just before the drain may still be dialling when the
	// drain starts; its lease must not become eligible for later streams.
	lateToken := residentialToken(t, key, beewire.EgressLease{ID: "late", NotBefore: time.Now().Add(-time.Minute).Unix()})

	status := drainStatusForTest()
	egress := &egressConfig{residential: plane}
	egress.setDrainStatus(status)
	dc := newDrainController(status, egress, func() {}, time.Minute)
	status.setDrainController(dc)
	releaseLate, ok := egress.admitLeaseStream(lateToken)
	if !ok {
		t.Fatal("running Bee refused a new lease")
	}
	defer releaseLate()
	if err := dc.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	lateLease, err := beewire.ParseEgressLease(lateToken, key.Public().(ed25519.PublicKey), plane.now())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := plane.admit(lateLease, lateLease.BPS); !ok {
		t.Fatal("late lease was not admitted")
	}
	plane.release(lateLease.ID)
	for _, token := range []string{newToken, lateToken, forgedToken} {
		if _, ok := egress.admitLeaseStream(token); ok {
			t.Fatalf("draining Bee admitted a lease outside the drain snapshot: token=%q", token[:min(len(token), 40)])
		}
	}
	release, ok := egress.admitLeaseStream(oldToken)
	if !ok {
		t.Fatal("draining Bee refused a lease it had already admitted")
	}
	release()
}

// Every drain transition gets a new sequence so Hive can discard delayed
// reports from an older state.
func TestDrainSequenceIncrementsOnTransitions(t *testing.T) {
	status := drainStatusForTest()
	egress := &egressConfig{}
	egress.setDrainStatus(status)
	dc := newDrainController(status, egress, func() {}, time.Minute)
	status.setDrainController(dc)
	hold := egress.beginStream("api.anthropic.com")
	defer hold()
	initial := dc.reportState()
	if initial.Draining || initial.Seq == 0 || initial.Run == "" {
		t.Fatalf("initial report state = %+v, want non-draining, positive seq, non-empty run", initial)
	}
	if err := dc.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	draining := dc.reportState()
	if !draining.Draining || draining.Seq <= initial.Seq || draining.Run != initial.Run {
		t.Fatalf("drain report state = %+v, want draining, seq > %d, run %q", draining, initial.Seq, initial.Run)
	}
	if err := dc.SetDraining(false); err != nil {
		t.Fatal(err)
	}
	resumed := dc.reportState()
	if resumed.Draining || resumed.Seq <= draining.Seq || resumed.Run != initial.Run {
		t.Fatalf("resume report state = %+v, want non-draining, seq > %d, run %q", resumed, draining.Seq, initial.Run)
	}
}

// A PUT response that arrives after a reconnect must not erase the state the
// new handshake reported; the sync loop has to reconcile it.
func TestStalePutResponseForcesReconciliation(t *testing.T) {
	oldSync := drainSyncEvery.Load()
	drainSyncEvery.Store(20 * time.Millisecond)
	defer func() { drainSyncEvery.Store(oldSync) }()

	oldStarted := make(chan struct{})
	releaseOld := make(chan struct{})
	var reports atomic.Int32
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var state beewire.DrainState
		if json.NewDecoder(r.Body).Decode(&state) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !state.Draining && reports.Add(1) == 1 {
			close(oldStarted)
			<-releaseOld
		}
		json.NewEncoder(w).Encode(state)
	}))
	defer hive.Close()

	status := newRunStatus()
	status.setDevice(localState{Hive: hive.URL, Credential: "bee_credential", Identity: &beewire.Identity{ID: "dev_1"}}, bindingPaired)
	runCtx, stop := context.WithCancel(context.Background())
	defer stop()
	dc := newDrainController(status, nil, stop, time.Minute)
	status.setDrainController(dc)
	syncDone := make(chan struct{})
	go func() { defer close(syncDone); dc.syncLoop(runCtx) }()
	defer func() { stop(); <-syncDone }()

	handshake := dc.reportState()
	handshake.Draining = true
	dc.connected(handshake)
	select {
	case <-oldStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("no initial corrective PUT")
	}
	// A new handshake lands while the old PUT is still in flight.
	dc.connected(handshake)
	close(releaseOld)
	waitForDrain(t, "reconciliation after handshake", func() bool { return reports.Load() >= 2 })
}

// Cancelling an ordinary parent context makes the resulting drain
// non-resumable: the non-rearmable watcher exits after starting the drain, so
// a resume would otherwise leave Bee serving after its caller cancelled.
func TestParentCancelDrainIsNotResumable(t *testing.T) {
	status := drainStatusForTest()
	egress := &egressConfig{}
	egress.setDrainStatus(status)
	parent, cancelParent := context.WithCancel(context.Background())
	runCtx, stop := withDrainControl(parent, status, egress)
	defer stop()
	dc := status.drainController()
	release := egress.beginStream("api.anthropic.com")
	var releaseOnce sync.Once
	releaseStream := func() { releaseOnce.Do(release) }
	defer releaseStream()

	cancelParent()
	waitForDrain(t, "parent-cancel drain", dc.Draining)
	if err := dc.SetDraining(false); err == nil {
		t.Fatal("a parent-cancel drain was resumed")
	}
	if runCtx.Err() != nil {
		t.Fatal("Bee stopped while a stream was active")
	}
	releaseStream()
	waitForDrain(t, "drain to finish", func() bool { return runCtx.Err() != nil })
}

func TestParentLossDrainIsNotResumable(t *testing.T) {
	status := drainStatusForTest()
	egress := &egressConfig{}
	egress.setDrainStatus(status)
	lossDone := make(chan struct{})
	parent := withParentLoss(withRunStatus(context.Background(), status), lossDone)
	runCtx, stop := withDrainControl(parent, status, egress)
	defer stop()
	dc := status.drainController()
	release := egress.beginStream("api.anthropic.com")
	defer release()

	close(lossDone)
	waitForDrain(t, "parent-loss drain", dc.Draining)
	if err := dc.SetDraining(false); err == nil {
		t.Fatal("a parent-loss drain was resumed")
	}
	if runCtx.Err() != nil {
		t.Fatal("Bee stopped while a stream was active")
	}
	release()
	waitForDrain(t, "drain to finish", func() bool { return runCtx.Err() != nil })
}

// A parent-loss drain cannot be resumed even before the watcher marks the
// loss, and a refused resume must not reset the drain deadline.
func TestParentLossBlocksResumeWhileDraining(t *testing.T) {
	oldPoll := drainPoll.Load()
	drainPoll.Store(10 * time.Millisecond)
	defer func() { drainPoll.Store(oldPoll) }()

	status := drainStatusForTest()
	egress := &egressConfig{}
	egress.setDrainStatus(status)
	lossDone := make(chan struct{})
	parent := withParentLoss(withRunStatus(context.Background(), status), lossDone)
	runCtx, stop := withDrainControl(parent, status, egress)
	defer stop()
	dc := status.drainController()
	release := egress.beginStream("api.anthropic.com")

	if err := dc.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	dc.mu.Lock()
	started, generation := dc.started, dc.generation
	dc.mu.Unlock()
	close(lossDone)
	if err := dc.SetDraining(false); err == nil {
		t.Fatal("a drain was resumed after the parent disappeared")
	}
	dc.mu.Lock()
	changed, newStarted, newGeneration := dc.generation != generation || !dc.started.Equal(started), dc.started, dc.generation
	dc.mu.Unlock()
	if changed {
		t.Fatalf("refused resume changed drain state: generation %d->%d, started %v->%v", generation, newGeneration, started, newStarted)
	}
	if !dc.Draining() {
		t.Fatal("Bee stopped draining after a refused resume")
	}
	release()
	waitForDrain(t, "parent-loss drain to finish", func() bool { return runCtx.Err() != nil })
}

// A resume accepted just before the parent disappears must still drain again:
// the watcher keeps watching parent loss across resumes.
func TestParentLossAfterResumeDrainsAgain(t *testing.T) {
	oldPoll := drainPoll.Load()
	drainPoll.Store(10 * time.Millisecond)
	defer func() { drainPoll.Store(oldPoll) }()

	status := drainStatusForTest()
	egress := &egressConfig{}
	egress.setDrainStatus(status)
	lossDone := make(chan struct{})
	parent := withParentLoss(withRunStatus(context.Background(), status), lossDone)
	runCtx, stop := withDrainControl(parent, status, egress)
	defer stop()
	dc := status.drainController()
	release := egress.beginStream("api.anthropic.com")

	if err := dc.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	if err := dc.SetDraining(false); err != nil {
		t.Fatal(err)
	}
	close(lossDone)
	waitForDrain(t, "parent-loss drain after resume", dc.Draining)
	if runCtx.Err() != nil {
		t.Fatal("Bee stopped while a stream was active")
	}
	if err := dc.SetDraining(false); err == nil {
		t.Fatal("a parent-loss drain was resumed")
	}
	release()
	waitForDrain(t, "parent-loss drain to finish", func() bool { return runCtx.Err() != nil })
}

// A stop must wait for a PUT carrying the opposite state to resolve before
// trusting an earlier acknowledgement, and reconcile the desired state before
// cancelling the run.
func TestStopWaitsForOpposingPendingReport(t *testing.T) {
	oldSync := drainSyncEvery.Load()
	drainSyncEvery.Store(20 * time.Millisecond)
	defer func() { drainSyncEvery.Store(oldSync) }()

	falseStarted := make(chan struct{})
	releaseFalse := make(chan struct{})
	var falseOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFalse) }) }
	var trueAcks atomic.Int32
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != beewire.DrainPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var state beewire.DrainState
		if json.NewDecoder(r.Body).Decode(&state) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if state.Draining {
			trueAcks.Add(1)
			json.NewEncoder(w).Encode(state)
			return
		}
		falseOnce.Do(func() { close(falseStarted) })
		<-releaseFalse
		json.NewEncoder(w).Encode(state)
	}))
	defer hive.Close()
	defer release()

	status := newRunStatus()
	status.setDevice(localState{Hive: hive.URL, Credential: "bee_credential", Identity: &beewire.Identity{ID: "dev_1"}}, bindingPaired)
	runCtx, stop := context.WithCancel(context.Background())
	defer stop()
	egress := &egressConfig{}
	egress.setDrainStatus(status)
	var canceled atomic.Bool
	dc := newDrainController(status, egress, func() {
		canceled.Store(true)
		stop()
	}, time.Minute)
	status.setDrainController(dc)
	dc.connected(dc.reportState())
	syncDone := make(chan struct{})
	go func() { defer close(syncDone); dc.syncLoop(runCtx) }()
	defer func() { stop(); <-syncDone }()

	releaseStream := egress.beginStream("api.anthropic.com")
	if err := dc.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	waitForDrain(t, "first drain report", func() bool {
		dc.mu.Lock()
		defer dc.mu.Unlock()
		return dc.reported != nil && *dc.reported && !dc.needsSyncLocked()
	})
	if err := dc.SetDraining(false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-falseStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("no resume report reached Hive")
	}
	releaseStream()
	if err := dc.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	waitForDrain(t, "stopping", func() bool {
		dc.mu.Lock()
		defer dc.mu.Unlock()
		return dc.stopping
	})
	time.Sleep(100 * time.Millisecond)
	if canceled.Load() {
		t.Fatal("stop cancelled the run while a report of the opposite state was in flight")
	}
	release()
	waitForDrain(t, "corrective report and stop", canceled.Load)
	if got := trueAcks.Load(); got < 2 {
		t.Fatalf("Hive received %d draining=true reports, want a corrective one after the resume write", got)
	}
	if code := status.leaveCode(); code != beewire.CloseDrained {
		t.Fatalf("leave code = %d, want %d", code, beewire.CloseDrained)
	}
}

// A reconnect handshake records the state it carried, but does not discard a
// report whose outcome is still unknown: that request may reach Hive after
// the handshake.
func TestConnectedKeepsAmbiguousReportForReconciliation(t *testing.T) {
	status := drainStatusForTest()
	dc := newDrainController(status, nil, func() {}, time.Minute)
	status.setDrainController(dc)
	dc.mu.Lock()
	dc.needsReport = true
	dc.reported = nil
	dc.mu.Unlock()
	handshake := dc.reportState()
	handshake.Draining = false
	dc.connected(handshake)
	dc.mu.Lock()
	defer dc.mu.Unlock()
	if !dc.needsReport {
		t.Fatal("handshake cleared an ambiguous report that still needs reconciliation")
	}
	if dc.reported == nil || *dc.reported {
		t.Fatalf("reported = %v, want false from the handshake", dc.reported)
	}
}

// A handshake that left before later transitions cannot confirm a state that
// happens to match its flag: Hive may hold a newer state, so the latest
// sequence must still be reported.
func TestStaleHandshakeSequenceForcesReconciliation(t *testing.T) {
	status := drainStatusForTest()
	egress := &egressConfig{}
	egress.setDrainStatus(status)
	dc := newDrainController(status, egress, func() {}, time.Minute)
	status.setDrainController(dc)
	release := egress.beginStream("api.anthropic.com")
	defer release()
	handshake := dc.reportState() // running, seq 1
	if err := dc.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	dc.mu.Lock()
	confirmed := true
	dc.reported = &confirmed
	dc.needsReport = false
	dc.mu.Unlock()
	if err := dc.SetDraining(false); err != nil {
		t.Fatal(err)
	}

	dc.connected(handshake)
	dc.mu.Lock()
	defer dc.mu.Unlock()
	if !dc.needsSyncLocked() {
		t.Fatalf("stale handshake seq=%d confirmed local seq=%d; Hive would keep draining=true", handshake.Seq, dc.seq)
	}
}
