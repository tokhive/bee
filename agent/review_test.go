package bee

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
)

// Connection tests run Bee against test Hives that know nothing of review
// tasks, so the review worker stays off unless a test names a claude.
func init() {
	if os.Getenv("BEE_CLAUDE_BIN") == "" {
		_ = os.Setenv("BEE_CLAUDE_BIN", "bee-test-has-no-claude")
	}
}

func TestReviewMeterCountsEachMessageOnceAndStopsAtTheCap(t *testing.T) {
	meter, err := newReviewMeter(beewire.AgentReviewTask{
		CapUSD:       "0.10",
		Prices:       map[string]beewire.AgentReviewPrice{"claude-sonnet-5-5": {Input: "3", Output: "15", CacheRead: "0.3", CacheWrite5m: "3.75", CacheWrite1h: "6"}},
		DefaultPrice: &beewire.AgentReviewPrice{Input: "1", Output: "5"},
	})
	if err != nil {
		t.Fatal(err)
	}
	message := reviewMessage{ID: "msg_1", Model: "claude-sonnet-5-5", Usage: reviewMessageUsage{Input: 1000, Output: 2000, CacheRead: 30000, CacheCreation: 4000}}
	// claude repeats a message's usage on each of its content blocks.
	for range 3 {
		if meter.observe(message) {
			t.Fatal("the cap was reached early")
		}
	}
	cost, usage := meter.snapshot()
	// 1000×3 + 2000×15 + 30000×0.3 + 4000×6 per million; an unsplit cache
	// write is claude -p's one-hour write.
	if cost != "0.066000000" || usage["claude-sonnet-5-5"].CacheWrite1h != 4000 {
		t.Fatalf("cost %s usage %v", cost, usage)
	}
	// A model the task does not price takes the default price.
	if !meter.observe(reviewMessage{ID: "msg_2", Model: "claude-other", Usage: reviewMessageUsage{Output: 7000}}) {
		cost, _ = meter.snapshot()
		t.Fatalf("the cap was not reached at %s", cost)
	}
}

func TestReviewResultUsageFollowsModelUsage(t *testing.T) {
	var result reviewResultEvent
	result.ModelUsage = map[string]struct {
		Input         int64  `json:"inputTokens"`
		Output        int64  `json:"outputTokens"`
		CacheRead     int64  `json:"cacheReadInputTokens"`
		CacheCreation int64  `json:"cacheCreationInputTokens"`
		FiveMinutes   int64  `json:"cacheCreationEphemeral5mInputTokens"`
		OneHour       int64  `json:"cacheCreationEphemeral1hInputTokens"`
		Canonical     string `json:"canonicalModel"`
	}{"claude-haiku-5-5[1m]": {Input: 6, Output: 943, CacheRead: 14944, CacheCreation: 3232, OneHour: 3232, Canonical: "claude-haiku-5-5"}}
	usage := result.usage()
	if u := usage["claude-haiku-5-5"]; u.Input != 6 || u.Output != 943 || u.CacheRead != 14944 || u.CacheWrite1h != 3232 || u.CacheWrite5m != 0 {
		t.Fatalf("usage %v", usage)
	}
}

func TestReviewRemovesInstructionFilesEverywhere(t *testing.T) {
	repo := t.TempDir()
	for _, name := range []string{"CLAUDE.md", "src/CLAUDE.md", "src/CLAUDE.local.md", ".mcp.json", ".claude/settings.json", "src/.claude/agents/x.md", "src/main.go", "AGENTS.md"} {
		path := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := removeInstructionFiles(repo); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"CLAUDE.md", "src/CLAUDE.md", "src/CLAUDE.local.md", ".mcp.json", ".claude", "src/.claude"} {
		if _, err := os.Stat(filepath.Join(repo, gone)); !os.IsNotExist(err) {
			t.Fatalf("%s is still there", gone)
		}
	}
	for _, kept := range []string{"src/main.go", "AGENTS.md"} {
		if _, err := os.Stat(filepath.Join(repo, kept)); err != nil {
			t.Fatalf("%s was removed", kept)
		}
	}
}

func TestReviewCommandTakesTheActionBeforeOrAfterOptions(t *testing.T) {
	config := filepath.Join(t.TempDir(), "bee.json")
	for _, args := range [][]string{{"on", "--config", config}, {"--config", config, "on"}, {"--config", config}} {
		var out strings.Builder
		err := reviewCommand(context.Background(), args, &out)
		// The configuration is not paired, so each form gets as far as
		// reading it.
		if err == nil || !strings.Contains(err.Error(), "not paired") {
			t.Fatalf("%v: %v", args, err)
		}
	}
	for _, args := range [][]string{{"on", "off"}, {"on", "--config", config, "off"}, {"start"}} {
		if err := reviewCommand(context.Background(), args, io.Discard); err == nil || !strings.Contains(err.Error(), "usage: bee review") {
			t.Fatalf("%v: %v", args, err)
		}
	}
}

// The heartbeat starts with the task, so a slow download is reported, and a
// stop Hive asks for ends the download.
func TestReviewReportsProgressWhileDownloadingAndStopsWhenAsked(t *testing.T) {
	previous := reviewHeartbeat
	reviewHeartbeat = 20 * time.Millisecond
	t.Cleanup(func() { reviewHeartbeat = previous })
	var reports atomic.Int32
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/bee/agent-review/tasks/task-1/progress" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if reports.Add(1) < 3 {
			_, _ = io.WriteString(w, `{}`)
			return
		}
		_, _ = io.WriteString(w, `{"stop":true,"reason":"the review is no longer wanted"}`)
	}))
	t.Cleanup(hive.Close)
	// The archive never arrives.
	archive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(archive.Close)
	w := &reviewWorker{state: localState{Hive: hive.URL, Credential: "bee_test"}, client: httpClient(), claude: "claude-is-never-run"}
	task := beewire.AgentReviewTask{ID: "task-1", ArchiveURL: archive.URL, CapUSD: "2.00", Deadline: time.Now().Add(time.Minute)}
	done := make(chan beewire.AgentReviewResult, 1)
	go func() { done <- w.review(context.Background(), task) }()
	select {
	case result := <-done:
		if result.Outcome != beewire.AgentReviewStopped || result.Usage == nil {
			t.Fatalf("result: %+v", result)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the download was not stopped")
	}
	if reports.Load() < 3 {
		t.Fatalf("progress reports during the download: %d", reports.Load())
	}
}
