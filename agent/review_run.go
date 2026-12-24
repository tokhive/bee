package bee

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tokhive/bee/beewire"
)

const (
	// reviewUnpackedLimit bounds what a repository may unpack to, whatever
	// its compressed size.
	reviewUnpackedLimit = 2 << 30
	reviewFileLimit     = 200_000
)

// reviewInstructionFiles and reviewInstructionDirs are where claude and agy
// read instructions, rules, workflows, settings or tool servers from. The
// pull request controls the checkout, so the Bee removes them wherever they
// are, whichever CLI runs; the base branch's CLAUDE.md reaches the agent
// through Hive's system prompt instead.
var (
	reviewInstructionFiles = map[string]bool{"CLAUDE.md": true, "CLAUDE.local.md": true, ".mcp.json": true, "GEMINI.md": true, "AGENTS.md": true}
	reviewInstructionDirs  = map[string]bool{".claude": true, ".gemini": true, ".agent": true, ".agents": true}
)

// review runs one task: download, clean, run claude, and collect the
// outcome. The checkout is deleted afterwards, whatever happens.
//
// The heartbeat runs from the start, so a slow download is reported too:
// Hive takes back a task it hears nothing about for 90 seconds. A stop Hive
// asks for, or the cost cap, ends the task at whatever stage it is in.
func (w *reviewWorker) review(ctx context.Context, task beewire.AgentReviewTask) beewire.AgentReviewResult {
	ctx, cancel := context.WithDeadline(ctx, task.Deadline)
	defer cancel()
	meter, err := newReviewMeter(task)
	if err != nil {
		return reviewFailure(nil, "the task's prices are invalid: "+err.Error())
	}
	w.track(task.ID, meter)
	run := newReviewRun(ctx, meter)
	heartbeat := w.heartbeat(run, task)
	result := w.prepareAndRun(ctx, run, task)
	run.cancel()
	<-heartbeat
	if outcome := run.outcome(); outcome != "" {
		if result.Usage == nil {
			result.Usage = map[string]beewire.AgentReviewUsage{}
		}
		run.mu.Lock()
		failure := run.failure
		run.mu.Unlock()
		return beewire.AgentReviewResult{Outcome: outcome, Error: failure, Usage: result.Usage}
	}
	return result
}

func (w *reviewWorker) prepareAndRun(ctx context.Context, run *reviewRun, task beewire.AgentReviewTask) beewire.AgentReviewResult {
	dir, err := os.MkdirTemp("", "tokhive-review-*")
	if err != nil {
		return reviewFailure(nil, "could not create a working directory: "+err.Error())
	}
	defer os.RemoveAll(dir)
	repo := filepath.Join(dir, "repo")
	if err := downloadRepository(run.ctx, task.ArchiveURL, task.ArchiveLimit, repo, w.proxy); err != nil {
		return reviewFailure(nil, "could not download the repository: "+err.Error())
	}
	if err := removeInstructionFiles(repo); err != nil {
		return reviewFailure(nil, "could not prepare the repository: "+err.Error())
	}
	switch task.Executor {
	case "", beewire.AgentReviewClaude:
		if claude := w.cli(beewire.AgentReviewClaude); claude != "" {
			return w.runClaude(ctx, run, task, repo, claude)
		}
	case beewire.AgentReviewAgy:
		if agy := w.cli(beewire.AgentReviewAgy); agy != "" {
			return w.runAgy(ctx, run, task, repo, agy)
		}
	}
	return reviewFailure(nil, "this Bee cannot run the "+task.Executor+" executor")
}

// reviewInterrupted says why a review's context ended before the CLI
// finished: the task's deadline, or the Bee stopping.
func reviewInterrupted(ctx context.Context) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "the review ran past its deadline"
	}
	return "the Bee stopped before the review finished"
}

// reviewRun is one task in progress: its meter, and the context a stop or
// the cap cancels, with the outcome that cancelled it.
type reviewRun struct {
	ctx    context.Context
	cancel context.CancelFunc
	meter  *reviewMeter
	mu     sync.Mutex
	why    string
	// failure says why a run halted as failed.
	failure string
}

func newReviewRun(ctx context.Context, meter *reviewMeter) *reviewRun {
	run := &reviewRun{meter: meter}
	run.ctx, run.cancel = context.WithCancel(ctx)
	return run
}

// halt ends the task with outcome; the first outcome stands.
func (r *reviewRun) halt(outcome string) {
	r.mu.Lock()
	if r.why == "" {
		r.why = outcome
	}
	r.mu.Unlock()
	r.cancel()
}

// fail ends the task as failed, for reason; the first outcome stands.
func (r *reviewRun) fail(reason string) {
	r.mu.Lock()
	if r.why == "" {
		r.why, r.failure = beewire.AgentReviewFailed, reason
	}
	r.mu.Unlock()
	r.cancel()
}

func (r *reviewRun) outcome() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.why
}

// heartbeat reports the task's progress every reviewHeartbeat until it ends,
// and halts it when Hive answers that it should stop.
func (w *reviewWorker) heartbeat(run *reviewRun, task beewire.AgentReviewTask) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(reviewHeartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-run.ctx.Done():
				return
			case <-ticker.C:
			}
			cost, usage := run.meter.snapshot()
			if answer := w.progress(run.ctx, task, cost, usage); answer.Stop {
				slog.Info("review stopped by Hive", "module", "review", "task", task.ID, "reason", answer.Reason)
				if answer.CapReached {
					run.halt(beewire.AgentReviewCapReached)
				} else {
					run.halt(beewire.AgentReviewStopped)
				}
			}
		}
	}()
	return done
}

func reviewFailure(usage map[string]beewire.AgentReviewUsage, message string) beewire.AgentReviewResult {
	if usage == nil {
		usage = map[string]beewire.AgentReviewUsage{}
	}
	return beewire.AgentReviewResult{Outcome: beewire.AgentReviewFailed, Error: message, Usage: usage}
}

// downloadRepository unpacks GitHub's tarball of one commit into dir. The
// archive's single top-level directory is dropped. Only directories and
// regular files are written: a link could point outside the checkout. A
// proxy variable in the environment is used, else proxy when it is set.
func downloadRepository(ctx context.Context, url string, limit int64, dir, proxy string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 5 * time.Minute, Transport: &http.Transport{Proxy: reviewDownloadProxy(proxy)}}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("download answered %s", response.Status)
	}
	if limit <= 0 {
		limit = 200 << 20
	}
	if response.ContentLength > limit {
		return fmt.Errorf("the repository is larger than %d MB", limit>>20)
	}
	body := &limitedReader{r: response.Body, left: limit}
	gz, err := gzip.NewReader(body)
	if err != nil {
		return err
	}
	defer gz.Close()
	archive := tar.NewReader(gz)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var written int64
	files := 0
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			if body.exceeded {
				return fmt.Errorf("the repository is larger than %d MB", limit>>20)
			}
			return err
		}
		name := path.Clean(strings.TrimPrefix(header.Name, "./"))
		// Drop the top-level directory GitHub wraps the commit in.
		_, name, _ = strings.Cut(name, "/")
		if name == "" || name == "." || strings.HasPrefix(name, "../") || path.IsAbs(name) || strings.Contains(name, "/../") {
			continue
		}
		target := filepath.Join(dir, filepath.FromSlash(name))
		if !strings.HasPrefix(target, dir+string(filepath.Separator)) {
			continue
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			files++
			written += header.Size
			if files > reviewFileLimit || written > reviewUnpackedLimit {
				return errors.New("the repository unpacks to more than the review limit")
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				return err
			}
			file, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				return err
			}
			_, err = io.Copy(file, io.LimitReader(archive, header.Size))
			if closeErr := file.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				return err
			}
		}
	}
}

type limitedReader struct {
	r        io.Reader
	left     int64
	exceeded bool
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.left <= 0 {
		l.exceeded = true
		return 0, errors.New("download limit reached")
	}
	if int64(len(p)) > l.left {
		p = p[:l.left]
	}
	n, err := l.r.Read(p)
	l.left -= int64(n)
	return n, err
}

// removeInstructionFiles deletes every reviewInstructionFiles file and
// reviewInstructionDirs directory anywhere in the checkout.
func removeInstructionFiles(repo string) error {
	var remove []string
	err := filepath.WalkDir(repo, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && reviewInstructionDirs[entry.Name()] {
			remove = append(remove, p)
			return filepath.SkipDir
		}
		if !entry.IsDir() && reviewInstructionFiles[entry.Name()] {
			remove = append(remove, p)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, p := range remove {
		if err := os.RemoveAll(p); err != nil {
			return err
		}
	}
	return nil
}

// reviewArguments run claude without a shell, its settings, MCP servers,
// plugins' customisations or session history, and with only the read-only
// file tools. --bare would cut more, but it does not read the subscription
// sign-in this feature runs on.
func reviewArguments(task beewire.AgentReviewTask) []string {
	return []string{
		"-p", "--model", task.Model,
		"--output-format", "stream-json", "--verbose",
		"--json-schema", string(task.Schema),
		"--append-system-prompt", task.SystemPrompt,
		"--restricted", "--safe-mode", "--strict-mcp-config",
		"--tools", "Read,Grep,Glob",
		"--setting-sources", "",
		"--no-session-persistence",
	}
}

// runClaude runs claude in the checkout and follows its stream: the running
// cost against the cap, a usage limit, and the result. When run is halted,
// the result it returns carries the usage so far and review reports the
// outcome that halted it.
func (w *reviewWorker) runClaude(ctx context.Context, run *reviewRun, task beewire.AgentReviewTask, repo, claude string) beewire.AgentReviewResult {
	meter := run.meter
	command := withoutTerminal(exec.CommandContext(run.ctx, claude, reviewArguments(task)...))
	command.Dir = repo
	command.Env = reviewProxyEnv(reviewEnv(beewire.AgentReviewClaude, os.Environ()), w.proxy)
	command.Stdin = strings.NewReader(task.Prompt)
	command.WaitDelay = 5 * time.Second
	var stderr strings.Builder
	command.Stderr = &limitedWriter{w: &stderr, left: 4096}
	stdout, err := command.StdoutPipe()
	if err != nil {
		return reviewFailure(nil, err.Error())
	}
	if err := command.Start(); err != nil {
		return reviewFailure(nil, "could not start claude: "+err.Error())
	}
	var final *reviewResultEvent
	firstParty := false
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64<<10), 16<<20)
	for scanner.Scan() {
		var event reviewEvent
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			continue
		}
		switch event.Type {
		case "system":
			if event.Subtype != "init" {
				continue
			}
			// claude says who serves it before it calls the model: the
			// subscription straight from Anthropic, or not.
			if event.ServedByAnthropic == nil || !*event.ServedByAnthropic || event.APIKeySource != "none" {
				served := "unknown"
				if event.ServedByAnthropic != nil {
					served = fmt.Sprint(*event.ServedByAnthropic)
				}
				reason := fmt.Sprintf("claude is not answering from the Claude subscription directly (served_by_anthropic=%s, apiKeySource=%q); remove third-party API settings and restart Bee", served, event.APIKeySource)
				w.refuse(beewire.AgentReviewClaude, reason)
				run.fail(reason)
				continue
			}
			firstParty = true
		case "assistant":
			if event.Message != nil && meter.observe(*event.Message) {
				run.halt(beewire.AgentReviewCapReached)
			}
		case "rate_limit_event":
			if window, ok := claudeEventWindow(event.RateLimit); ok {
				w.observeQuota(beewire.AgentReviewClaude, []beewire.QuotaWindow{window}, time.Now(), false)
			}
			if info := event.RateLimit; info.pausesClaude() {
				w.limited(time.Unix(info.ResetsAt, 0))
			}
		case "result":
			result := reviewResultEvent{}
			if json.Unmarshal(scanner.Bytes(), &result) == nil {
				final = &result
			}
		}
	}
	waitErr := command.Wait()
	if run.outcome() != "" {
		_, usage := meter.snapshot()
		if final != nil {
			usage = final.usage()
		}
		return beewire.AgentReviewResult{Usage: usage}
	}
	if ctx.Err() != nil {
		_, usage := meter.snapshot()
		return reviewFailure(usage, reviewInterrupted(ctx))
	}
	if final == nil {
		_, usage := meter.snapshot()
		message := "claude ended without a result"
		if waitErr != nil {
			message += ": " + waitErr.Error()
		}
		if text := strings.TrimSpace(stderr.String()); text != "" {
			message += ": " + text
		}
		return reviewFailure(usage, message)
	}
	usage := final.usage()
	if !firstParty {
		return reviewFailure(usage, "claude did not say it answered from the Claude subscription directly")
	}
	result, ok := reviewCompleted(task, usage, final.StructuredOutput)
	if final.IsError || final.Subtype != "success" || !ok {
		message := "claude did not finish the review"
		if text := strings.TrimSpace(final.Result); text != "" {
			message += ": " + text
		}
		return reviewFailure(usage, message)
	}
	return result
}

// reviewCompleted is the result of a task whose CLI finished with structured
// output: a review's comments, read here, or for any other kind the output
// as it is, which Hive reads against the schema it sent. It is not ok when
// the CLI returned no structured output, or a review's is not its comments.
func reviewCompleted(task beewire.AgentReviewTask, usage map[string]beewire.AgentReviewUsage, structured json.RawMessage) (beewire.AgentReviewResult, bool) {
	result := beewire.AgentReviewResult{Outcome: beewire.AgentReviewCompleted, Usage: usage}
	structured = bytes.TrimSpace(structured)
	if len(structured) == 0 || bytes.Equal(structured, []byte("null")) || !json.Valid(structured) {
		return result, false
	}
	if task.Kind != "" && task.Kind != beewire.AgentTaskReview {
		result.Output = slices.Clone(structured)
		return result, true
	}
	var findings struct {
		Comments []beewire.AgentReviewComment `json:"comments"`
	}
	if json.Unmarshal(structured, &findings) != nil {
		return result, false
	}
	result.Comments = findings.Comments
	return result, true
}

type limitedWriter struct {
	w    io.Writer
	left int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.left > 0 {
		chunk := p
		if len(chunk) > l.left {
			chunk = chunk[:l.left]
		}
		l.left -= len(chunk)
		_, _ = l.w.Write(chunk)
	}
	return len(p), nil
}

// reviewEvent is a line of claude's stream-json output, as far as the Bee
// reads it.
type reviewEvent struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	// ServedByAnthropic and APIKeySource are in the init event.
	ServedByAnthropic *bool            `json:"served_by_anthropic"`
	APIKeySource      string           `json:"apiKeySource"`
	Message           *reviewMessage   `json:"message"`
	RateLimit         *reviewRateLimit `json:"rate_limit_info"`
}

type reviewMessage struct {
	ID    string             `json:"id"`
	Model string             `json:"model"`
	Usage reviewMessageUsage `json:"usage"`
}

type reviewMessageUsage struct {
	Input         int64 `json:"input_tokens"`
	Output        int64 `json:"output_tokens"`
	CacheRead     int64 `json:"cache_read_input_tokens"`
	CacheCreation int64 `json:"cache_creation_input_tokens"`
	Creation      *struct {
		FiveMinutes int64 `json:"ephemeral_5m_input_tokens"`
		OneHour     int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

type reviewRateLimit struct {
	Status        string `json:"status"`
	ResetsAt      int64  `json:"resetsAt"`
	RateLimitType string `json:"rateLimitType"`
	// Utilization is the share of the window used, from 0 to 1
	// as in Anthropic's rate limit headers. It is kept
	// raw: only status reports read it, and an odd value must not lose the
	// limit.
	Utilization json.RawMessage `json:"utilization"`
}

// pausesClaude reports whether claude stops taking review tasks until
// ResetsAt: its limit is reached (rejected), whichever window, or its 5-hour
// window is near the limit. A warning for a longer window (seven_day and the
// like) is let through: claude warns there as early as a quarter of the week
// used, and waiting for that window would hold claude back for days while
// requests still go through.
func (info *reviewRateLimit) pausesClaude() bool {
	if info == nil || info.ResetsAt <= 0 {
		return false
	}
	switch info.Status {
	case "rejected":
		return true
	case "allowed_warning":
		return info.RateLimitType == "five_hour"
	}
	return false
}

type reviewResultEvent struct {
	Subtype          string          `json:"subtype"`
	IsError          bool            `json:"is_error"`
	Result           string          `json:"result"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	ModelUsage       map[string]struct {
		Input         int64  `json:"inputTokens"`
		Output        int64  `json:"outputTokens"`
		CacheRead     int64  `json:"cacheReadInputTokens"`
		CacheCreation int64  `json:"cacheCreationInputTokens"`
		FiveMinutes   int64  `json:"cacheCreationEphemeral5mInputTokens"`
		OneHour       int64  `json:"cacheCreationEphemeral1hInputTokens"`
		Canonical     string `json:"canonicalModel"`
	} `json:"modelUsage"`
}

// usage is claude's own account of the whole session, per model.
func (r reviewResultEvent) usage() map[string]beewire.AgentReviewUsage {
	out := map[string]beewire.AgentReviewUsage{}
	for name, m := range r.ModelUsage {
		if m.Canonical != "" {
			name = m.Canonical
		}
		five, hour := m.FiveMinutes, m.OneHour
		if five+hour == 0 {
			// A writer that does not split them: claude -p writes the
			// one-hour cache.
			hour = m.CacheCreation
		}
		u := out[name]
		u.Input += m.Input
		u.Output += m.Output
		u.CacheRead += m.CacheRead
		u.CacheWrite5m += five
		u.CacheWrite1h += hour
		out[name] = u
	}
	return out
}

// reviewMeter keeps a review's running usage and cost from the assistant
// messages in claude's stream. A message's usage is repeated on each of its
// content blocks, so the last one seen per message counts.
type reviewMeter struct {
	mu       sync.Mutex
	prices   map[string]reviewPrice
	fallback *reviewPrice
	cap      *big.Rat
	messages map[string]reviewMessage
}

type reviewPrice struct{ input, output, cacheRead, cacheWrite5m, cacheWrite1h *big.Rat }

func newReviewMeter(task beewire.AgentReviewTask) (*reviewMeter, error) {
	limit, ok := new(big.Rat).SetString(task.CapUSD)
	if !ok || limit.Sign() <= 0 {
		return nil, fmt.Errorf("cap %q", task.CapUSD)
	}
	m := &reviewMeter{prices: map[string]reviewPrice{}, cap: limit, messages: map[string]reviewMessage{}}
	for model, price := range task.Prices {
		parsed, err := parseReviewPrice(price)
		if err != nil {
			return nil, err
		}
		m.prices[model] = parsed
	}
	if task.DefaultPrice != nil {
		parsed, err := parseReviewPrice(*task.DefaultPrice)
		if err != nil {
			return nil, err
		}
		m.fallback = &parsed
	}
	return m, nil
}

func parseReviewPrice(p beewire.AgentReviewPrice) (reviewPrice, error) {
	read := func(value string) (*big.Rat, error) {
		if value == "" {
			return new(big.Rat), nil
		}
		r, ok := new(big.Rat).SetString(value)
		if !ok || r.Sign() < 0 {
			return nil, fmt.Errorf("price %q", value)
		}
		return r, nil
	}
	var out reviewPrice
	var err error
	for _, field := range []struct {
		target **big.Rat
		value  string
	}{{&out.input, p.Input}, {&out.output, p.Output}, {&out.cacheRead, p.CacheRead}, {&out.cacheWrite5m, p.CacheWrite5m}, {&out.cacheWrite1h, p.CacheWrite1h}} {
		if *field.target, err = read(field.value); err != nil {
			return out, err
		}
	}
	return out, nil
}

// observe records a message and reports whether the cost reached the cap.
func (m *reviewMeter) observe(message reviewMessage) bool {
	if message.ID == "" {
		return false
	}
	m.mu.Lock()
	m.messages[message.ID] = message
	m.mu.Unlock()
	cost, _ := m.total()
	return cost.Cmp(m.cap) >= 0
}

func (m *reviewMeter) total() (*big.Rat, map[string]beewire.AgentReviewUsage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	usage := map[string]beewire.AgentReviewUsage{}
	for _, message := range m.messages {
		five, hour := int64(0), message.Usage.CacheCreation
		if c := message.Usage.Creation; c != nil && c.FiveMinutes+c.OneHour > 0 {
			five, hour = c.FiveMinutes, c.OneHour
		}
		u := usage[message.Model]
		u.Input += message.Usage.Input
		u.Output += message.Usage.Output
		u.CacheRead += message.Usage.CacheRead
		u.CacheWrite5m += five
		u.CacheWrite1h += hour
		usage[message.Model] = u
	}
	cost := new(big.Rat)
	for model, u := range usage {
		price, ok := m.prices[model]
		if !ok {
			if m.fallback == nil {
				continue
			}
			price = *m.fallback
		}
		for _, item := range []struct {
			tokens int64
			price  *big.Rat
		}{{u.Input, price.input}, {u.Output, price.output}, {u.CacheRead, price.cacheRead}, {u.CacheWrite5m, price.cacheWrite5m}, {u.CacheWrite1h, price.cacheWrite1h}} {
			cost.Add(cost, new(big.Rat).Mul(big.NewRat(item.tokens, 1_000_000), item.price))
		}
	}
	return cost, usage
}

// snapshot is the running cost in dollars and the usage behind it.
func (m *reviewMeter) snapshot() (string, map[string]beewire.AgentReviewUsage) {
	cost, usage := m.total()
	return cost.FloatString(9), usage
}
