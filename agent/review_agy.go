package bee

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/tokhive/bee/beewire"
)

// agyReviewSettings are the settings a review passes to agy. An empty
// modelProvider keeps agy on the Google sign-in, whatever the Provider set
// in their own settings.json (modelProvider "gemini" would take a Gemini API
// key and any endpoint). An empty permissions.allow replaces whatever the
// Provider allowed: in print mode agy then denies every tool that needs
// permission (commands, writes, reads outside the checkout, MCP calls).
const agyReviewSettings = `{"modelProvider":"","permissions":{"allow":[]}}`

// agyArguments run agy in print mode, reading the prompt from stdin (a diff
// can exceed the length of one argument on Linux), with Hive's findings
// schema, terminal restrictions and no slash commands or skills.
func agyArguments(task beewire.AgentReviewTask) []string {
	return []string{
		"--model", task.Model,
		"--input-format", "stream-json", "--output-format", "stream-json",
		"--json-schema", string(task.Schema),
		"--settings", agyReviewSettings,
		"--disable-slash-commands", "--sandbox",
	}
}

// agyPrompt is the one user message agy reads. agy has no option to append
// to its system prompt, so Hive's system prompt comes first in the message.
func agyPrompt(task beewire.AgentReviewTask) ([]byte, error) {
	content := task.Prompt
	if task.SystemPrompt != "" {
		content = "Review instructions:\n\n" + task.SystemPrompt + "\n\n---\n\n" + task.Prompt
	}
	line, err := json.Marshal(map[string]any{"event": "user", "message": map[string]any{"content": content}})
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

// runAgy runs agy in the checkout and follows its stream like runClaude: the
// usage of each model response against the cap, and the result. agy's log
// goes beside the checkout, where a failed review reads whether the
// terminal sandbox ran. The conversation agy saves holds the pull request's
// code, so it is deleted once agy has ended.
func (w *reviewWorker) runAgy(ctx context.Context, run *reviewRun, task beewire.AgentReviewTask, repo, agy string, agyGen uint64) beewire.AgentReviewResult {
	meter := run.meter
	input, err := agyPrompt(task)
	if err != nil {
		return reviewFailure(nil, err.Error())
	}
	logFile := filepath.Join(filepath.Dir(repo), "agy.log")
	command := withoutTerminal(exec.CommandContext(run.ctx, agy, append(agyArguments(task), "--log-file", logFile)...))
	command.Dir = repo
	command.Env = reviewProxyEnv(reviewEnv(beewire.AgentReviewAgy, os.Environ()), w.proxy)
	command.Stdin = strings.NewReader(string(input))
	command.WaitDelay = 5 * time.Second
	var stderr strings.Builder
	command.Stderr = &limitedWriter{w: &stderr, left: 4096}
	stdout, err := command.StdoutPipe()
	if err != nil {
		return reviewFailure(nil, err.Error())
	}
	if err := command.Start(); err != nil {
		return reviewFailure(nil, "could not start agy: "+err.Error())
	}
	var final *agyResult
	// toolError is the last tool call agy reported failing: when a review
	// ends without findings, it is usually why.
	var toolError string
	var conversation string
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64<<10), 16<<20)
	for scanner.Scan() {
		var event agyEvent
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			continue
		}
		if conversation == "" {
			conversation = event.conversation()
		}
		switch event.Event {
		case "step_update":
			step := event.Step
			if step != nil && step.Type == "tool" && step.State == "ERROR" && step.Tool != nil && step.Tool.Error != nil {
				toolError = strings.TrimSpace(step.Tool.Error.Message)
			}
			if step == nil || step.State != "DONE" || step.Type != "agent_response" || step.Usage == nil {
				continue
			}
			id := fmt.Sprintf("%s/%d", step.Conversation, step.Index)
			if meter.observe(reviewMessage{ID: id, Model: task.Model, Usage: step.Usage.message()}) {
				run.halt(beewire.AgentReviewCapReached)
			}
		case "result":
			final = event.Result
		}
	}
	waitErr := command.Wait()
	defer forgetAgyConversation(reviewCleanupContext(ctx), agy, conversation)
	if run.outcome() != "" {
		_, usage := meter.snapshot()
		if final != nil && final.Usage != nil {
			usage = map[string]beewire.AgentReviewUsage{task.Model: final.Usage.review()}
		}
		return beewire.AgentReviewResult{Usage: usage}
	}
	if ctx.Err() != nil {
		_, usage := meter.snapshot()
		return reviewFailure(usage, reviewInterrupted(ctx))
	}
	if final == nil {
		_, usage := meter.snapshot()
		message := "agy ended without a result"
		if reason := agySandboxUnavailable(logFile); reason != "" {
			problem := agyNoSandbox(reason)
			w.agyBrokeAuthFor(problem, false, agyGen)
			return reviewFailure(usage, message+": "+problem.Why)
		}
		if waitErr != nil {
			message += ": " + waitErr.Error()
		}
		if text := strings.TrimSpace(stderr.String()); text != "" {
			message += ": " + text
		}
		return reviewFailure(usage, message)
	}
	usage := map[string]beewire.AgentReviewUsage{}
	if final.Usage != nil {
		usage[task.Model] = final.Usage.review()
	}
	result, ok := reviewCompleted(task, usage, final.Structured)
	if final.Status != "SUCCESS" || !ok {
		message := "agy did not finish the review"
		text := strings.TrimSpace(final.Error)
		authFailure := agyIsAuthFailure(text)
		switch reason := agySandboxUnavailable(logFile); {
		case final.Status == "ERROR" && (authFailure || strings.Contains(strings.ToLower(text), "authenticat")):
			// The sign-in failed: the next review would fail the same way.
			problem := agyNotSignedIn(text)
			w.agyBrokeAuthFor(problem, authFailure, agyGen)
			return reviewFailure(usage, message+": "+problem.Why)
		case reason != "":
			// Without its sandbox agy asks before each command, nobody can
			// answer, and the turn ends at the first one.
			problem := agyNoSandbox(reason)
			w.agyBrokeAuthFor(problem, false, agyGen)
			return reviewFailure(usage, message+": "+problem.Why)
		}
		if final.Status == "ERROR" {
			if until, limited := agyQuotaReset(text, time.Now()); limited {
				w.agyLimitedFor(until, agyGen)
			}
		}
		if final.Status != "" && final.Status != "SUCCESS" {
			message += ": " + strings.ToLower(final.Status)
		}
		if text != "" {
			message += ": " + text
		}
		if toolError != "" {
			message += ": the last tool call failed: " + toolError
		}
		return reviewFailure(usage, message)
	}
	return result
}

// agyEvent is a line of agy's stream-json output, as far as the Bee reads
// it.
type agyEvent struct {
	Event string `json:"event"`
	// Conversation is set on the init event; steps and the result carry
	// their own.
	Conversation string     `json:"conversation_id"`
	Step         *agyStep   `json:"step_update"`
	Result       *agyResult `json:"result"`
}

// conversation is the conversation an event belongs to, empty when it does
// not say.
func (e agyEvent) conversation() string {
	switch {
	case e.Conversation != "":
		return e.Conversation
	case e.Step != nil:
		return e.Step.Conversation
	case e.Result != nil:
		return e.Result.Conversation
	}
	return ""
}

type agyStep struct {
	Conversation string    `json:"conversation_id"`
	Index        int       `json:"step_index"`
	State        string    `json:"state"`
	Type         string    `json:"step_type"`
	Usage        *agyUsage `json:"usage"`
	Tool         *agyTool  `json:"tool_info"`
}

// agyTool is a tool call in a step, as far as a failure goes.
type agyTool struct {
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

type agyResult struct {
	Conversation string          `json:"conversation_id"`
	Status       string          `json:"status"`
	Error        string          `json:"error"`
	Usage        *agyUsage       `json:"usage"`
	Structured   json.RawMessage `json:"structured_output"`
}

// agyUsage is agy's token count. input_tokens excludes cache reads, and
// thinking tokens are counted apart from output tokens; the Gemini API bills
// thinking as output, so they are added to it.
type agyUsage struct {
	Input     int64 `json:"input_tokens"`
	Output    int64 `json:"output_tokens"`
	Thinking  int64 `json:"thinking_tokens"`
	CacheRead int64 `json:"cache_read_tokens"`
}

func (u agyUsage) review() beewire.AgentReviewUsage {
	return beewire.AgentReviewUsage{Input: u.Input, Output: u.Output + u.Thinking, CacheRead: u.CacheRead}
}

func (u agyUsage) message() reviewMessageUsage {
	return reviewMessageUsage{Input: u.Input, Output: u.Output + u.Thinking, CacheRead: u.CacheRead}
}
