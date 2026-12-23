//go:build darwin || linux

package bee

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
)

func writeExecutable(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestReviewCLIOverridePathThenCommonDirectories(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts")
	}
	onPath, common := t.TempDir(), t.TempDir()
	reviewCLIDirs = func() []string { return []string{filepath.Join(common, "missing"), common} }
	t.Cleanup(func() { reviewCLIDirs = commonCLIDirs })
	t.Setenv("PATH", onPath)
	t.Setenv("BEE_TEST_CLI", "")

	if got := reviewCLI("tool", "BEE_TEST_CLI"); got != "" {
		t.Fatalf("nothing installed = %q", got)
	}
	// A file that does not run is not a CLI.
	if err := os.WriteFile(filepath.Join(common, "tool"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := reviewCLI("tool", "BEE_TEST_CLI"); got != "" {
		t.Fatalf("a file that does not run = %q", got)
	}
	_ = os.Remove(filepath.Join(common, "tool"))
	writeExecutable(t, filepath.Join(common, "tool"))
	if got := reviewCLI("tool", "BEE_TEST_CLI"); got != filepath.Join(common, "tool") {
		t.Fatalf("installed outside PATH = %q", got)
	}
	writeExecutable(t, filepath.Join(onPath, "tool"))
	if got := reviewCLI("tool", "BEE_TEST_CLI"); got != filepath.Join(onPath, "tool") {
		t.Fatalf("PATH comes first = %q", got)
	}
	chosen := filepath.Join(t.TempDir(), "chosen")
	writeExecutable(t, chosen)
	t.Setenv("BEE_TEST_CLI", chosen)
	if got := reviewCLI("tool", "BEE_TEST_CLI"); got != chosen {
		t.Fatalf("the override comes first = %q", got)
	}
	// An override that names nothing does not fall back to another CLI.
	t.Setenv("BEE_TEST_CLI", filepath.Join(t.TempDir(), "gone"))
	if got := reviewCLI("tool", "BEE_TEST_CLI"); got != "" {
		t.Fatalf("a missing override = %q, want nothing", got)
	}
}

func TestReviewProxyEnv(t *testing.T) {
	base := []string{"PATH=/bin", "HOME=/h"}
	if got := reviewProxyEnv(base, ""); !slices.Equal(got, base) {
		t.Fatalf("no proxy changed the environment: %v", got)
	}
	got := reviewProxyEnv(base, "http://127.0.0.1:7890")
	for _, want := range []string{"HTTPS_PROXY=http://127.0.0.1:7890", "https_proxy=http://127.0.0.1:7890", "HTTP_PROXY=http://127.0.0.1:7890", "NO_PROXY=localhost,127.0.0.1,::1"} {
		if !slices.Contains(got, want) {
			t.Fatalf("missing %s in %v", want, got)
		}
	}
	if len(base) != 2 {
		t.Fatalf("the caller's environment changed: %v", base)
	}
	own := []string{"PATH=/bin", "https_proxy=http://127.0.0.1:1080"}
	if got := reviewProxyEnv(own, "http://127.0.0.1:7890"); !slices.Equal(got, own) {
		t.Fatalf("the environment's own proxy was overridden: %v", got)
	}
	if got := reviewProxyOf(&egressConfig{ConnectProxy: "http://127.0.0.1:7890"}); got != "http://127.0.0.1:7890" {
		t.Fatalf("proxy of egress = %q", got)
	}
	if got := reviewProxyOf(&egressConfig{ConnectProxy: "http://proxy.example:7890"}); got != "" {
		t.Fatalf("a remote proxy = %q, want none", got)
	}
}

func TestReviewWorkerFindsACLIInstalledLater(t *testing.T) {
	var mu sync.Mutex
	installed := map[string]string{}
	w := &reviewWorker{wakeup: make(chan struct{}, 1), running: map[string]*reviewActive{}, find: func(name, _ string) string {
		mu.Lock()
		defer mu.Unlock()
		return installed[name]
	}}
	w.locate(context.Background())
	if w.installed() || len(w.executors()) != 0 {
		t.Fatalf("nothing installed: %v", w.executors())
	}
	mu.Lock()
	installed["claude"] = "/opt/claude-is-never-run"
	mu.Unlock()
	w.locate(context.Background())
	if got := w.executors(); !slices.Equal(got, []string{beewire.AgentReviewClaude}) {
		t.Fatalf("after installing claude: %v", got)
	}
	// A new agy is checked before it takes tasks.
	w.mu.Lock()
	w.agyChecked = time.Now()
	w.agyUnready = agyProblem{Why: "old"}
	w.mu.Unlock()
	mu.Lock()
	installed["agy"] = "/opt/agy-is-never-run"
	mu.Unlock()
	w.locate(context.Background())
	w.mu.Lock()
	checked, unready := w.agyChecked, w.agyUnready
	w.mu.Unlock()
	if !checked.IsZero() || unready.Why != "" {
		t.Fatalf("a new agy kept the old check: %v %+v", checked, unready)
	}
}

func TestControlReviewSwitchAndStatus(t *testing.T) {
	var enabled atomic.Bool
	var puts atomic.Int32
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/bee/agent-review" {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodPut {
			var body beewire.AgentReviewSwitch
			_ = json.NewDecoder(r.Body).Decode(&body)
			enabled.Store(body.Enabled)
			puts.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(beewire.AgentReviewSwitch{Enabled: enabled.Load()})
	}))
	defer hive.Close()
	egress := &egressConfig{}
	worker := &reviewWorker{claude: "/opt/claude-is-never-run", version: "2.1.400", wakeup: make(chan struct{}, 1), running: map[string]*reviewActive{}}
	worker.running["task-1"] = &reviewActive{task: beewire.AgentReviewTask{ID: "task-1", Repository: "acme/web", PullRequest: 412, Model: "claude-sonnet-5-5"}, started: time.Now()}
	egress.review = worker
	client, status, _ := startControl(t, hive.URL, egress)
	events, unsubscribe := status.subscribe()
	defer unsubscribe()

	var review controlReview
	if code := getJSON(t, client, "GET", "/v1/review", "", &review); code != 200 {
		t.Fatalf("GET /v1/review = %d", code)
	}
	if review.Enabled == nil || *review.Enabled || !review.Available || review.Concurrency != beewire.AgentReviewConcurrency {
		t.Fatalf("review = %+v", review)
	}
	if len(review.Executors) != 2 {
		t.Fatalf("executors = %+v", review.Executors)
	}
	claude, agy := review.Executors[0], review.Executors[1]
	if claude.Executor != "claude" || claude.State != reviewExecutorReady || claude.Path != "/opt/claude-is-never-run" || claude.Version != "2.1.400" {
		t.Fatalf("claude = %+v", claude)
	}
	if agy.Executor != "agy" || agy.State != reviewExecutorMissing || agy.Fix == "" {
		t.Fatalf("agy = %+v", agy)
	}
	if len(review.Running) != 1 || review.Running[0].Repository != "acme/web" || review.Running[0].Executor != "claude" {
		t.Fatalf("running = %+v", review.Running)
	}

	if code := getJSON(t, client, "PUT", "/v1/review", `{"enabled": true}`, &review); code != 200 || review.Enabled == nil || !*review.Enabled {
		t.Fatalf("PUT on = %d %+v", code, review)
	}
	worker.mu.Lock()
	on := worker.enabled
	worker.mu.Unlock()
	if !on || puts.Load() != 1 {
		t.Fatalf("the worker did not follow the switch: enabled=%v puts=%d", on, puts.Load())
	}
	select {
	case <-worker.wakeup:
	default:
		t.Fatal("turning the switch on did not wake the worker")
	}
	deadline := time.After(2 * time.Second)
	for {
		select {
		case event := <-events:
			if event.Name == "review" {
				return
			}
		case <-deadline:
			t.Fatal("no review event")
		}
	}
}

func TestControlReviewRefusesBadInputAndAnUnpairedBee(t *testing.T) {
	client, status, _ := startControl(t, "http://127.0.0.1:1", &egressConfig{})
	var failure struct {
		Error struct{ Code string } `json:"error"`
	}
	if code := getJSON(t, client, "PUT", "/v1/review", `{"on": true}`, &failure); code != 400 || failure.Error.Code != "invalid_request" {
		t.Fatalf("bad body = %d %+v", code, failure)
	}
	status.setDevice(localState{}, bindingUnpaired)
	var review controlReview
	if code := getJSON(t, client, "GET", "/v1/review", "", &review); code != 200 || review.Problem == nil || review.Problem.Code != "not_paired" || review.Enabled != nil {
		t.Fatalf("unpaired = %d %+v", code, review)
	}
	// A Bee without an egress configuration has no worker to take tasks.
	if review.Available || len(review.Executors) != 0 {
		t.Fatalf("a Bee without a worker = %+v", review)
	}
	if code := getJSON(t, client, "PUT", "/v1/review", `{"enabled": true}`, &failure); code != 409 || failure.Error.Code != "not_paired" {
		t.Fatalf("unpaired PUT = %d %+v", code, failure)
	}
}

func TestReviewWorkerClaimsOnlyWhileTheSwitchIsOn(t *testing.T) {
	var claims atomic.Int32
	var remoteEnabled atomic.Bool
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/bee/agent-review":
			if remoteEnabled.Load() {
				_, _ = w.Write([]byte(`{"enabled":true}`))
			} else {
				_, _ = w.Write([]byte(`{"enabled":false}`))
			}
			return
		case "/api/bee/agent-review/claim":
			claims.Add(1)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer hive.Close()
	w := &reviewWorker{state: localState{Hive: hive.URL, Credential: "bee_test"}, client: httpClient(), claude: "/opt/claude-is-never-run", wakeup: make(chan struct{}, 1), running: map[string]*reviewActive{}}
	w.claim(context.Background())
	if claims.Load() != 0 {
		t.Fatal("claimed with the switch off")
	}
	w.setEnabled(true)
	w.claim(context.Background())
	if claims.Load() != 1 {
		t.Fatalf("claims with the switch on = %d", claims.Load())
	}
	// A task finishing wakes the worker; that alone does not turn it on.
	w.setEnabled(false)
	w.wake()
	w.claim(context.Background())
	if claims.Load() != 1 {
		t.Fatal("claimed after the switch went off")
	}
	// A stale announcement while locally disabled forces an immediate switch
	// check and only enables claiming once Hive confirms enabled=true.
	w.announced()
	if w.switchOn(context.Background()) {
		t.Fatal("stale announcement turned claiming on while Hive still reported disabled")
	}
	w.claim(context.Background())
	if claims.Load() != 1 {
		t.Fatalf("claimed on stale announcement while Hive disabled: %d", claims.Load())
	}
	remoteEnabled.Store(true)
	w.announced()
	if !w.switchOn(context.Background()) {
		t.Fatal("announcement did not re-check and confirm enabled=true from Hive")
	}
	w.claim(context.Background())
	if claims.Load() != 2 {
		t.Fatalf("an announcement did not turn claiming on after Hive confirmation: %d", claims.Load())
	}
}
