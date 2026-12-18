package bee

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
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
	oldPoll := drainPoll
	drainPoll = 10 * time.Millisecond
	defer func() { drainPoll = oldPoll }()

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
	oldPoll := drainPoll
	drainPoll = 10 * time.Millisecond
	defer func() { drainPoll = oldPoll }()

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
	oldPoll := drainPoll
	drainPoll = 10 * time.Millisecond
	defer func() { drainPoll = oldPoll }()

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
	oldPoll := drainPoll
	drainPoll = 10 * time.Millisecond
	defer func() { drainPoll = oldPoll }()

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
	oldPoll := drainPoll
	drainPoll = 10 * time.Millisecond
	defer func() { drainPoll = oldPoll }()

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
	oldPoll, oldSync := drainPoll, drainSyncEvery
	drainPoll, drainSyncEvery = 10*time.Millisecond, 20*time.Millisecond
	defer func() { drainPoll, drainSyncEvery = oldPoll, oldSync }()

	connected := make(chan struct{})
	closeCode := make(chan websocket.StatusCode, 1)
	var sawDrainHeader atomic.Bool
	var drainReports atomic.Int32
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
			json.NewEncoder(w).Encode(state)
			return
		}
		if r.Header.Get(beewire.DrainHeader) == "1" {
			sawDrainHeader.Store(true)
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
	waitForDrain(t, "drain report", func() bool { return drainReports.Load() > 0 })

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
