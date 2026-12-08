package bee

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/tokhive/bee/beewire"
)

// An Agent mode review must be answered by the model the buyer chose, from
// its vendor: the Provider's Claude subscription straight from Anthropic, or
// the Provider's Google sign-in for agy. A third-party API key or endpoint
// could serve any model under that name, so the Bee keeps third-party
// settings out of the reviews it runs and refuses them where it cannot.
//
// claude can say who served it (served_by_anthropic in its first event), so
// its settings files only bring a warning: the review flags ignore them, the
// Bee drops the environment variables, and the first event is checked on
// every run. agy says nothing of the kind, so any third-party setting it
// could read stops the Bee taking agy tasks.

// claudeEnvPrefixes are the environment variables that point claude at
// another endpoint, key, cloud or model mapping. The Bee drops them from
// claude's environment.
var claudeEnvPrefixes = []string{"ANTHROPIC_", "CLAUDE_CODE_USE_", "AWS_BEARER_TOKEN_BEDROCK"}

// agyEnvNames are the environment variables that move agy off the Google
// sign-in: a Gemini API key and endpoint, Vertex or application default
// credentials, or a gateway.
var agyEnvNames = []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_GEMINI_BASE_URL", "AGY_ADC_AUTH", "GOOGLE_GENAI_USE_VERTEXAI", "GOOGLE_APPLICATION_CREDENTIALS", "AGY_LLM_GATEWAY_MODELS"}

// claudeManagedSettings are the administrator's settings files, which claude
// applies even with --restricted.
var claudeManagedSettings = map[string][]string{
	"darwin": {"/Library/Application Support/ClaudeCode/managed-settings.json"},
	"linux":  {"/etc/claude-code/managed-settings.json"},
}[runtime.GOOS]

// reviewEnv is the environment a review CLI runs in: the Bee's own, less the
// variables that could send it elsewhere.
func reviewEnv(executor string, environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		if executor == beewire.AgentReviewAgy && slices.Contains(agyEnvNames, name) {
			continue
		}
		if executor != beewire.AgentReviewAgy && slices.ContainsFunc(claudeEnvPrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// reviewSetting is a third-party setting found for one executor. Blocking
// ones stop the Bee taking that executor's tasks.
type reviewSetting struct {
	Where    string
	Blocking bool
}

// reviewSettings looks for third-party settings a review CLI could read:
// environment variables, the user's settings file and, for claude, the
// administrator's, given the Bee's environment and the user's home.
func reviewSettings(executor string, environ []string, home string) []reviewSetting {
	env := map[string]string{}
	var names []string
	for _, entry := range environ {
		name, value, _ := strings.Cut(entry, "=")
		if value != "" {
			env[name] = value
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var found []reviewSetting
	if executor == beewire.AgentReviewAgy {
		for _, name := range agyEnvNames {
			if env[name] != "" {
				found = append(found, reviewSetting{Where: "environment variable " + name, Blocking: true})
			}
		}
		path := filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
		var settings struct {
			ModelProvider string `json:"modelProvider"`
		}
		if readJSONFile(path, &settings) && settings.ModelProvider != "" {
			found = append(found, reviewSetting{Where: fmt.Sprintf("modelProvider %q in %s", settings.ModelProvider, path), Blocking: true})
		}
		return found
	}
	for _, name := range names {
		if slices.ContainsFunc(claudeEnvPrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) {
			found = append(found, reviewSetting{Where: "environment variable " + name})
		}
	}
	dir := env["CLAUDE_CONFIG_DIR"]
	if dir == "" {
		dir = filepath.Join(home, ".claude")
	}
	if where := claudeThirdParty(filepath.Join(dir, "settings.json")); where != "" {
		found = append(found, reviewSetting{Where: where})
	}
	for _, path := range claudeManagedSettings {
		if where := claudeThirdParty(path); where != "" {
			found = append(found, reviewSetting{Where: where + " (administrator settings, which claude applies to reviews too)", Blocking: true})
		}
	}
	return found
}

// claudeThirdParty names what in a claude settings file could send claude to
// another endpoint or key, empty for nothing.
func claudeThirdParty(path string) string {
	var settings struct {
		Env          map[string]string `json:"env"`
		APIKeyHelper string            `json:"apiKeyHelper"`
	}
	if !readJSONFile(path, &settings) {
		return ""
	}
	var what []string
	for name, value := range settings.Env {
		if value != "" && slices.ContainsFunc(claudeEnvPrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) {
			what = append(what, name)
		}
	}
	sort.Strings(what)
	if settings.APIKeyHelper != "" {
		what = append(what, "apiKeyHelper")
	}
	if len(what) == 0 {
		return ""
	}
	return strings.Join(what, ", ") + " in " + path
}

func readJSONFile(path string, target any) bool {
	data, err := os.ReadFile(path)
	return err == nil && json.Unmarshal(data, target) == nil
}

// reviewBlocked is why the Bee does not take an executor's tasks, empty when
// it does: a third-party setting it found, or claude answering from
// elsewhere during an earlier review.
func (w *reviewWorker) reviewBlocked(executor string) string {
	w.mu.Lock()
	refused := w.refused[executor]
	w.mu.Unlock()
	if refused != "" {
		return refused
	}
	home, _ := os.UserHomeDir()
	for _, setting := range reviewSettings(executor, os.Environ(), home) {
		if setting.Blocking {
			return "third-party setting " + setting.Where
		}
	}
	return ""
}

// refuse stops the Bee taking an executor's tasks until it restarts.
func (w *reviewWorker) refuse(executor, reason string) {
	w.mu.Lock()
	if w.refused == nil {
		w.refused = map[string]string{}
	}
	w.refused[executor] = reason
	w.mu.Unlock()
	w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "executors"}})
}

// reviewReadiness is one executor as bee review status and bee doctor show
// it: whether its CLI is installed, whether third-party settings stop it,
// the settings that only bring a warning and, for agy, whether it is signed
// in with a sandbox that runs (agyReadiness).
type reviewReadiness struct {
	Executor  string
	Path      string
	Blocked   string
	Warnings  []string
	Installed bool
	NotReady  agyProblem
}

func reviewReadinessOf(ctx context.Context, proxy string) []reviewReadiness {
	home, _ := os.UserHomeDir()
	var out []reviewReadiness
	for _, executor := range []string{beewire.AgentReviewClaude, beewire.AgentReviewAgy} {
		r := reviewReadiness{Executor: executor}
		name, override := "claude", "BEE_CLAUDE_BIN"
		if executor == beewire.AgentReviewAgy {
			name, override = "agy", "BEE_AGY_BIN"
		}
		r.Path = reviewCLI(name, override)
		r.Installed = r.Path != ""
		for _, setting := range reviewSettings(executor, os.Environ(), home) {
			if setting.Blocking && r.Blocked == "" {
				r.Blocked = "third-party setting " + setting.Where
			} else if !setting.Blocking {
				r.Warnings = append(r.Warnings, setting.Where)
			}
		}
		if executor == beewire.AgentReviewAgy && r.Installed && r.Blocked == "" {
			r.NotReady = agyReadiness(ctx, r.Path, proxy)
		}
		out = append(out, r)
	}
	return out
}

// reviewExecutorLabel names an executor for people.
func reviewExecutorLabel(executor string) string {
	if executor == beewire.AgentReviewAgy {
		return "Gemini models (agy)"
	}
	return "Claude models (claude)"
}
