package beewire

import (
	"encoding/json"
	"time"
)

// Agent mode PR review (hive ADR 0053, 2026-12-02): Hive hands a pull request
// to a Bee whose Provider turned on review tasks, and the Bee reviews it with
// the Provider's own Claude Code sign-in (`claude -p`), read only. The Bee
// sees the repository's code; this is the deliberate exception to the
// ciphertext-only boundary, limited to repositories whose owner chose Agent
// mode.
//
// The exchange is pull based, like credential maintenance: Hive opens a
// ControlAgentReview stream to say a task is waiting, and the Bee claims,
// reports progress on, and finishes tasks over HTTPS.

// ControlAgentReview tells the Bee a review task is waiting. A Bee names it in
// ControlsHeader only while it can run tasks; Hive never opens it on an older
// Bee.
const ControlAgentReview = "agent_review"

// AgentReviewConcurrency is how many tasks one Bee runs at once.
const AgentReviewConcurrency = 3

// Agent review executors: the coding agent CLI a task runs with. The model
// decides it: Claude models run with Claude Code, Gemini models with the
// Antigravity CLI.
const (
	AgentReviewClaude = "claude"
	AgentReviewAgy    = "agy"
)

// Agent task kinds: what a task asks the CLI to do. Hive writes each kind's
// prompt and output schema, so the Bee runs every kind the same way and only
// the shape of the result differs: a review's is its Comments, any other
// kind's is Output.
const (
	// AgentTaskReview is a pull request review.
	AgentTaskReview = "review"
	// AgentTaskSecurity is a step of a security scan of a pull request
	// (hive docs/plans/security-scan.md): finding candidate vulnerabilities,
	// or checking the ones found.
	AgentTaskSecurity = "security"
)

// AgentReviewSwitch turns review tasks on or off for the Provider. It is set
// separately from every platform's supply switch: sharing Claude supply does
// not take review tasks, and taking review tasks does not share Claude
// supply.
type AgentReviewSwitch struct {
	Enabled bool `json:"enabled"`
}

// AgentReviewClaim asks Hive for a task. Running lists the tasks the Bee is
// still running, so Hive counts them rather than trusting its own record of
// a Bee that restarted.
//
// Executors are the CLIs this Bee can run tasks with. A Bee from before agy
// support sends none, which Hive reads as claude alone.
//
// Kinds are the task kinds this Bee runs. A Bee from before task kinds sends
// none, which Hive reads as AgentTaskReview alone: it would drop any other
// kind's result.
type AgentReviewClaim struct {
	Running       []string `json:"running"`
	ClaudeVersion string   `json:"claude_version"`
	Executors     []string `json:"executors,omitempty"`
	Kinds         []string `json:"kinds,omitempty"`
}

// AgentReviewClaimResponse carries the task the Bee now holds, or none.
type AgentReviewClaimResponse struct {
	Task *AgentReviewTask `json:"task,omitempty"`
}

// AgentReviewTask is one pull request to review.
//
// ArchiveURL is GitHub's temporary download link for the head commit's
// tarball; for a private repository it stops working five minutes after Hive
// fetched it, so the Bee downloads it first. The Bee gets no GitHub
// credential.
//
// Hive writes the prompt, the appended system prompt and the findings
// schema, so their wording can change without a Bee release. The Bee passes
// them to claude as they are.
type AgentReviewTask struct {
	ID string `json:"id"`
	// Kind is what the task is for, AgentTaskReview when empty. The result
	// of any other kind is AgentReviewResult.Output.
	Kind string `json:"kind,omitempty"`
	// Executor is the CLI to run, AgentReviewClaude when empty.
	Executor     string          `json:"executor,omitempty"`
	Repository   string          `json:"repository"`
	PullRequest  int             `json:"pull_request"`
	BaseSHA      string          `json:"base_sha"`
	HeadSHA      string          `json:"head_sha"`
	ArchiveURL   string          `json:"archive_url"`
	ArchiveLimit int64           `json:"archive_limit"`
	Model        string          `json:"model"`
	Prompt       string          `json:"prompt"`
	SystemPrompt string          `json:"system_prompt"`
	Schema       json.RawMessage `json:"schema"`
	// CapUSD is the most the review may cost the buyer, in US dollars at
	// Prices. The Bee stops claude once the cost reaches it.
	CapUSD string `json:"cap_usd"`
	// Prices are the buyer's prices per million tokens for each model the
	// review may use. DefaultPrice applies to a model missing from Prices;
	// without it such a model costs nothing.
	Prices       map[string]AgentReviewPrice `json:"prices"`
	DefaultPrice *AgentReviewPrice           `json:"default_price,omitempty"`
	Deadline     time.Time                   `json:"deadline"`
}

// AgentReviewPrice is US dollars per million tokens. A field left empty
// costs nothing.
type AgentReviewPrice struct {
	Input        string `json:"input,omitempty"`
	Output       string `json:"output,omitempty"`
	CacheRead    string `json:"cache_read,omitempty"`
	CacheWrite5m string `json:"cache_write_5m,omitempty"`
	CacheWrite1h string `json:"cache_write_1h,omitempty"`
}

// AgentReviewUsage is one model's tokens, from claude's modelUsage. Input
// excludes cache reads and writes, as claude reports it.
type AgentReviewUsage struct {
	Input        int64 `json:"input_tokens"`
	Output       int64 `json:"output_tokens"`
	CacheRead    int64 `json:"cache_read_tokens"`
	CacheWrite5m int64 `json:"cache_write_5m_tokens"`
	CacheWrite1h int64 `json:"cache_write_1h_tokens"`
}

// AgentReviewProgress is the Bee's heartbeat for a running task, with what it
// has used so far.
type AgentReviewProgress struct {
	CostUSD string                      `json:"cost_usd"`
	Usage   map[string]AgentReviewUsage `json:"usage"`
}

// AgentReviewProgressResponse tells the Bee whether to go on. Stop is set
// once the task no longer needs a result: a newer push replaced it, it timed
// out, or Hive handed it to another Bee.
type AgentReviewProgressResponse struct {
	Stop   bool   `json:"stop,omitempty"`
	Reason string `json:"reason,omitempty"`
	// CapReached says Hive stopped the task at its cost cap, which the Bee
	// reports as AgentReviewCapReached.
	CapReached bool `json:"cap_reached,omitempty"`
}

// Agent review outcomes.
const (
	// AgentReviewCompleted: claude finished and Comments are its findings.
	AgentReviewCompleted = "completed"
	// AgentReviewCapReached: the Bee stopped claude at CapUSD.
	AgentReviewCapReached = "cap_reached"
	// AgentReviewStopped: the Bee stopped claude because Hive said to.
	AgentReviewStopped = "stopped"
	// AgentReviewFailed: the review could not run or finish on this Bee.
	// Hive gives the task to another Bee once.
	AgentReviewFailed = "failed"
)

// AgentReviewResult ends a task. Usage is everything claude used, whatever
// the outcome. A completed review carries its findings as Comments; a
// completed task of another kind carries Output, the structured output as
// the CLI returned it under the task's Schema, for Hive to read.
type AgentReviewResult struct {
	Outcome  string                      `json:"outcome"`
	Error    string                      `json:"error,omitempty"`
	Usage    map[string]AgentReviewUsage `json:"usage"`
	Comments []AgentReviewComment        `json:"comments,omitempty"`
	Output   json.RawMessage             `json:"output,omitempty"`
}

// AgentReviewComment is one finding, in the shape Hive posts to GitHub.
type AgentReviewComment struct {
	Path           string `json:"path"`
	Content        string `json:"content"`
	SuggestionCode string `json:"suggestion_code,omitempty"`
	ExistingCode   string `json:"existing_code,omitempty"`
	StartLine      int    `json:"start_line"`
	EndLine        int    `json:"end_line"`
	Category       string `json:"category,omitempty"`
	Severity       string `json:"severity,omitempty"`
}

// AgentReviewExecutorState values a Bee reports for each coding-agent CLI it
// checks or runs.
const (
	AgentReviewStateReady     = "ready"
	AgentReviewStatePaused    = "paused"
	AgentReviewStateNotReady  = "not_ready"
	AgentReviewStateBlocked   = "blocked"
	AgentReviewStateMissing   = "missing"
	AgentReviewStateUnchecked = "unchecked"
)

// AgentReviewStatusReport is what a Bee periodically reports to Hive about
// its headless coding-agent CLIs (claude, agy): whether each is ready,
// paused, not_ready, blocked or missing, its CLI version, why it cannot take
// tasks, and its observed quota windows.
type AgentReviewStatusReport struct {
	Executors   []AgentReviewExecutorStatus `json:"executors"`
	Kinds       []string                    `json:"kinds,omitempty"`
	Concurrency int                         `json:"concurrency,omitempty"`
	ObservedAt  time.Time                   `json:"observed_at"`
}

// AgentReviewExecutorStatus is one review CLI's current readiness and quota
// on a Bee.
type AgentReviewExecutorStatus struct {
	Executor    string        `json:"executor"`
	State       string        `json:"state"`
	Version     string        `json:"version,omitempty"`
	Reason      string        `json:"reason,omitempty"`
	Fix         string        `json:"fix,omitempty"`
	PausedUntil *time.Time    `json:"paused_until,omitempty"`
	Windows     []QuotaWindow `json:"windows,omitempty"`
	ObservedAt  *time.Time    `json:"observed_at,omitempty"`
}

// Valid reports whether r is a well-formed review status report.
func (r AgentReviewStatusReport) Valid() bool {
	if r.ObservedAt.IsZero() || len(r.Executors) > 8 || len(r.Kinds) > 8 {
		return false
	}
	if r.Concurrency < 0 || r.Concurrency > 64 {
		return false
	}
	for _, kind := range r.Kinds {
		if kind != AgentTaskReview && kind != AgentTaskSecurity {
			return false
		}
	}
	seen := map[string]bool{}
	for _, e := range r.Executors {
		if (e.Executor != AgentReviewClaude && e.Executor != AgentReviewAgy) || seen[e.Executor] {
			return false
		}
		seen[e.Executor] = true
		switch e.State {
		case AgentReviewStateReady, AgentReviewStatePaused, AgentReviewStateNotReady, AgentReviewStateBlocked, AgentReviewStateMissing, AgentReviewStateUnchecked:
		default:
			return false
		}
		if len(e.Version) > 64 || len(e.Reason) > 1000 || len(e.Fix) > 1000 || len(e.Windows) > 16 {
			return false
		}
		for _, w := range e.Windows {
			if w.Seconds <= 0 || w.ResetAt.IsZero() || len(w.Scope) > 64 {
				return false
			}
			if w.UsedPercent != nil && (*w.UsedPercent < 0 || *w.UsedPercent > 10000) {
				return false
			}
		}
	}
	return true
}
