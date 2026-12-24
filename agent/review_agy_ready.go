package bee

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tokhive/bee/beewire"
)

// An agy review needs two things the CLI being installed does not show: a
// Google sign-in for the user Bee runs as, and agy's terminal sandbox. agy
// builds the sandbox on the operating system's own isolation; Linux systems
// that keep unprivileged users from creating user namespaces (Ubuntu's
// AppArmor default since 23.10) cannot run it. Without it agy falls back to
// asking before each command, nobody can answer in print mode, and the turn
// ends at the first command without findings.
//
// So Bee checks both before it offers agy tasks, and again every
// agyRecheckInterval once a check or a review has shown one missing. Neither
// check calls a model.

// agyRecheckInterval is how often Bee checks agy again while agy is not
// ready. Tests shorten it.
var agyRecheckInterval = 5 * time.Minute

// agyQuotaFallbackPause is how long Bee holds agy back after a quota error
// that does not say when the window resets.
var agyQuotaFallbackPause = 5 * time.Minute

// agyUsageSince is the first agy release with `agy usage`, which Bee reads the
// sign-in from. With an older agy the sign-in is not checked ahead; a review
// that fails to sign in still stops agy tasks.
var agyUsageSince = [3]int{1, 5, 22}

// agySandboxMarker starts the line agy logs when its terminal sandbox cannot
// run; the reason, with agy's suggested fix, follows it.
const agySandboxMarker = "Terminal sandbox unavailable:"

// agyProblem is why agy cannot take review tasks, and what the Provider can
// do about it. The zero value means agy is ready.
type agyProblem struct {
	Why string
	Fix string
}

func (p agyProblem) String() string {
	if p.Why == "" {
		return ""
	}
	return p.Why + "; " + p.Fix
}

const agySignInFix = "sign in to agy as the user Bee runs as (run agy once and sign in with Google)"

// agyNotSignedIn is the problem for a review or check whose agy could not
// sign in, given what agy said.
func agyNotSignedIn(detail string) agyProblem {
	why := "agy is not signed in"
	if detail = strings.TrimSpace(detail); detail != "" {
		why += ": " + detail
	}
	return agyProblem{Why: why, Fix: agySignInFix}
}

// agyNoSandbox is the problem for a machine where agy's terminal sandbox
// cannot run, given agy's reason.
func agyNoSandbox(reason string) agyProblem {
	return agyProblem{Why: "agy's terminal sandbox is unavailable: " + reason, Fix: "reviews need it; let agy run it as its reason says, and Bee checks again within " + agyRecheckInterval.String()}
}

// agyReadiness checks that agy is signed in, then that its terminal sandbox
// runs. agy reaches Google through proxy when it is set (reviewProxyEnv).
func agyReadiness(ctx context.Context, agy, proxy string) agyProblem {
	problem, _ := agyCheck(ctx, agy, proxy)
	return problem
}

// agyCheck checks that agy is signed in and its terminal sandbox runs, and
// also returns when agy's Gemini quota resets if `agy usage` reports an
// exhausted Gemini bucket and AI credit overages are not enabled.
func agyCheck(ctx context.Context, agy, proxy string) (agyProblem, time.Time) {
	problem, until, _ := agyCheckState(ctx, agy, proxy)
	return problem, until
}

// agyCheckState is agyCheck plus whether the returned pause deadline was
// synthesized from agyQuotaFallbackPause because `agy usage` did not provide a
// future reset_time.
func agyCheckState(ctx context.Context, agy, proxy string) (agyProblem, time.Time, bool) {
	res := agySignInCheck(ctx, agy, proxy)
	if res.problem.Why != "" {
		return res.problem, time.Time{}, false
	}
	return agySandbox(ctx, agy, proxy), res.pausedUntil, res.pauseFallback
}

type agyUsageAnswer struct {
	Status  string `json:"status"`
	Error   string `json:"error"`
	Command *struct {
		Data struct {
			Groups []agyUsageGroup `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

type agyUsageGroup struct {
	Name    string           `json:"name"`
	Buckets []agyUsageBucket `json:"buckets"`
}

type agyUsageBucket struct {
	ID                string   `json:"id"`
	Window            string   `json:"window"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         string   `json:"reset_time"`
}

type agyBucketPause struct {
	until    time.Time
	fallback bool
	renewed  bool
}

type agyBucketObservation struct {
	key       string
	exhausted bool
	until     time.Time
	fallback  bool
}

type agySignInCheckResult struct {
	problem        agyProblem
	confirmedAuth  bool
	buckets        []agyBucketObservation
	creditsEnabled bool
	pausedUntil    time.Time
	pauseFallback  bool
	// windows are the usage windows of the answer and answeredAt when it
	// came, for status reports.
	windows    []beewire.QuotaWindow
	answeredAt time.Time
}

// agySignInCheck asks agy for the account's quota, which needs the sign-in and
// no model call. buckets holds every Gemini bucket with a non-nil
// remaining_fraction; creditsEnabled is true when useG1Credits allows
// spillover into paid credits.
func agySignInCheck(ctx context.Context, agy, proxy string) agySignInCheckResult {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	version, ok := agyVersion(ctx, agy)
	if !ok || !versionAtLeast(version, agyUsageSince) {
		return agySignInCheckResult{}
	}
	command := withoutTerminal(exec.CommandContext(ctx, agy, "usage", "--output-format", "json"))
	command.Env = reviewProxyEnv(reviewEnv(beewire.AgentReviewAgy, os.Environ()), proxy)
	command.WaitDelay = 5 * time.Second
	var stderr strings.Builder
	command.Stderr = &limitedWriter{w: &stderr, left: 1024}
	out, err := command.Output()
	var answer agyUsageAnswer
	if json.Unmarshal(lastJSONLine(out), &answer) == nil && answer.Status != "" {
		if answer.Status == "SUCCESS" {
			now := time.Now()
			home, _ := os.UserHomeDir()
			pausedUntil, pauseFallback := agyUsageQuotaPauseState(answer, home, now)
			return agySignInCheckResult{
				buckets:        agyUsageBucketObservations(answer, now),
				creditsEnabled: agyUsesAICredits(home),
				pausedUntil:    pausedUntil,
				pauseFallback:  pauseFallback,
				windows:        agyUsageWindows(answer, now),
				answeredAt:     now,
			}
		}
		return agySignInCheckResult{
			problem:       agyNotSignedIn(answer.Error),
			confirmedAuth: agyIsAuthFailure(answer.Error),
		}
	}
	detail := strings.TrimSpace(stderr.String())
	if detail == "" && err != nil {
		detail = err.Error()
	}
	if agyIsAuthFailure(detail) {
		return agySignInCheckResult{problem: agyNotSignedIn(detail), confirmedAuth: true}
	}
	return agySignInCheckResult{problem: agyProblem{Why: "agy could not check its sign-in: " + detail, Fix: agySignInFix}}
}

// agyIsAuthFailure reports whether an `agy usage` error explicitly indicates
// missing or invalid authentication rather than a transient service error.
func agyIsAuthFailure(detail string) bool {
	lower := strings.ToLower(detail)
	for _, marker := range []string{
		"authentication failed",
		"not logged in",
		"not signed in",
		"sign in required",
		"please sign in",
		"login required",
		"invalid credentials",
		"invalid_grant",
		"unauthenticated",
		"unauthorized",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func agyBucketKey(bucket agyUsageBucket) string {
	if id := strings.ToLower(strings.TrimSpace(bucket.ID)); id != "" {
		return id
	}
	if win := strings.ToLower(strings.TrimSpace(bucket.Window)); win != "" {
		return "gemini-" + win
	}
	return "gemini"
}

func agyUsageBucketObservations(answer agyUsageAnswer, now time.Time) []agyBucketObservation {
	if answer.Command == nil {
		return nil
	}
	var out []agyBucketObservation
	for _, group := range answer.Command.Data.Groups {
		groupGemini := strings.Contains(strings.ToLower(group.Name), "gemini")
		for _, bucket := range group.Buckets {
			id := strings.ToLower(bucket.ID)
			isGemini := strings.HasPrefix(id, "gemini-") || (id == "" && groupGemini)
			if !isGemini || bucket.RemainingFraction == nil {
				continue
			}
			obs := agyBucketObservation{
				key:       agyBucketKey(bucket),
				exhausted: *bucket.RemainingFraction <= 0,
			}
			if obs.exhausted {
				parsed, err := time.Parse(time.RFC3339, bucket.ResetTime)
				if err == nil && parsed.After(now) {
					obs.until = parsed.UTC()
				} else {
					obs.until = now.Add(agyQuotaFallbackPause)
					obs.fallback = true
				}
			}
			out = append(out, obs)
		}
	}
	return out
}

// agyUsageQuotaPause returns the latest future reset time among exhausted
// Gemini quota buckets in `agy usage --output-format json`. Third-party
// (Claude/GPT) buckets are ignored because agy only runs Gemini reviews.
// Accounts with useG1Credits enabled in settings.json can spill over into
// paid AI credits, so they are not pre-emptively paused here.
func agyUsageQuotaPause(answer agyUsageAnswer, home string, now time.Time) time.Time {
	until, _ := agyUsageQuotaPauseState(answer, home, now)
	return until
}

// agyUsageQuotaPauseState is agyUsageQuotaPause plus whether the returned
// deadline was synthesized from agyQuotaFallbackPause instead of an explicit
// future reset_time from `agy usage`.
func agyUsageQuotaPauseState(answer agyUsageAnswer, home string, now time.Time) (time.Time, bool) {
	if answer.Command == nil || agyUsesAICredits(home) {
		return time.Time{}, false
	}
	var until time.Time
	exhaustedWithoutReset := false
	for _, obs := range agyUsageBucketObservations(answer, now) {
		if !obs.exhausted {
			continue
		}
		if obs.fallback {
			exhaustedWithoutReset = true
			continue
		}
		if obs.until.After(until) {
			until = obs.until
		}
	}
	if fallback := now.Add(agyQuotaFallbackPause); exhaustedWithoutReset && fallback.After(until) {
		return fallback, true
	}
	return until, false
}

func agyUsesAICredits(home string) bool {
	if home == "" {
		return false
	}
	var settings struct {
		UseG1Credits bool `json:"useG1Credits"`
	}
	return readJSONFile(filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"), &settings) && settings.UseG1Credits
}

// agyQuotaReset reports whether an agy review error indicates that the
// account's quota is reached, and when Bee should pause agy tasks until.
func agyQuotaReset(text string, now time.Time) (time.Time, bool) {
	lower := strings.ToLower(text)
	matched := false
	for _, marker := range []string{"quota reached", "quota exceeded", "usage limit", "rate limit", "resource_exhausted", "5-hour limit", "weekly limit"} {
		if strings.Contains(lower, marker) {
			matched = true
			break
		}
	}
	if !matched {
		return time.Time{}, false
	}
	if d, ok := parseAgyResetDuration(lower); ok {
		return now.Add(d), true
	}
	return now.Add(agyQuotaFallbackPause), true
}

// parseAgyResetDuration parses durations such as "Resets in 1h58m52s.",
// "Resets in 2d3h4m5s." or "refresh in 1 hour, 53 minutes." from agy output.
func parseAgyResetDuration(lower string) (time.Duration, bool) {
	rest := ""
	for _, marker := range []string{"resets in ", "refresh in "} {
		if _, after, found := strings.Cut(lower, marker); found {
			rest = after
			break
		}
	}
	if rest == "" {
		return 0, false
	}
	const maxReset = 30 * 24 * time.Hour
	var total time.Duration
	found := false
	i := 0
	for i < len(rest) {
		for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t' || rest[i] == ',') {
			i++
		}
		if strings.HasPrefix(rest[i:], "and ") {
			i += 4
			continue
		}
		startNum := i
		for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
			i++
		}
		if i == startNum {
			break
		}
		n, err := strconv.Atoi(rest[startNum:i])
		if err != nil {
			break
		}
		for i < len(rest) && rest[i] == ' ' {
			i++
		}
		startUnit := i
		for i < len(rest) && rest[i] >= 'a' && rest[i] <= 'z' {
			i++
		}
		if i == startUnit {
			break
		}
		var unit time.Duration
		switch rest[startUnit:i] {
		case "d", "day", "days":
			unit = 24 * time.Hour
		case "h", "hr", "hrs", "hour", "hours":
			unit = time.Hour
		case "m", "min", "mins", "minute", "minutes":
			unit = time.Minute
		case "s", "sec", "secs", "second", "seconds":
			unit = time.Second
		default:
			i = startNum
			goto done
		}
		part := time.Duration(n) * unit
		if n < 0 || part/unit != time.Duration(n) || total+part > maxReset {
			total = maxReset
			found = true
			goto done
		}
		total += part
		found = true
	}
done:
	return total, found && total > 0
}

// agySandbox starts agy in print mode with the review's settings and no
// input: it sets up the session, sandbox included, and ends after no turn.
// Whether the sandbox ran is only in agy's log, so the check reads that.
// The empty conversation agy saves is deleted. A check that cannot run says
// nothing: the review reports the sandbox if it is missing.
func agySandbox(ctx context.Context, agy, proxy string) agyProblem {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	dir, err := os.MkdirTemp("", "tokhive-agy-check-*")
	if err != nil {
		return agyProblem{}
	}
	defer os.RemoveAll(dir)
	logFile := filepath.Join(dir, "agy.log")
	command := withoutTerminal(exec.CommandContext(ctx, agy, "--input-format", "stream-json", "--output-format", "stream-json",
		"--settings", agyReviewSettings, "--sandbox", "--log-file", logFile))
	command.Dir = dir
	command.Env = reviewProxyEnv(reviewEnv(beewire.AgentReviewAgy, os.Environ()), proxy)
	command.WaitDelay = 5 * time.Second
	out, err := command.Output()
	if err != nil {
		slog.Debug("agy sandbox check did not finish", "module", "review", "error", err.Error())
	}
	forgetAgyConversation(reviewCleanupContext(ctx), agy, agyConversation(out))
	if reason := agySandboxUnavailable(logFile); reason != "" {
		return agyNoSandbox(reason)
	}
	return agyProblem{}
}

// agyVersion reads `agy --version`, e.g. "1.5.25".
func agyVersion(ctx context.Context, agy string) ([3]int, bool) {
	out, err := withoutTerminal(exec.CommandContext(ctx, agy, "--version")).Output()
	if err != nil {
		return [3]int{}, false
	}
	return parseVersion(string(out))
}

func parseVersion(text string) ([3]int, bool) {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return [3]int{}, false
	}
	parts := strings.SplitN(strings.TrimPrefix(fields[0], "v"), ".", 3)
	if len(parts) != 3 {
		return [3]int{}, false
	}
	var version [3]int
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil {
			return [3]int{}, false
		}
		version[i] = n
	}
	return version, true
}

func versionAtLeast(version, least [3]int) bool {
	for i := range version {
		if version[i] != least[i] {
			return version[i] > least[i]
		}
	}
	return true
}

// agySandboxUnavailable is the reason agy logged that its terminal sandbox
// cannot run, empty when it logged none.
func agySandboxUnavailable(logFile string) string {
	file, err := os.Open(logFile)
	if err != nil {
		return ""
	}
	defer file.Close()
	scanner := bufio.NewScanner(io.LimitReader(file, 4<<20))
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		if _, reason, found := strings.Cut(scanner.Text(), agySandboxMarker); found {
			return strings.TrimSpace(reason)
		}
	}
	return ""
}

// agyConversation is the conversation an agy stream-json output belongs to.
func agyConversation(out []byte) string {
	scanner := bufio.NewScanner(bytes.NewReader(out))
	scanner.Buffer(make([]byte, 64<<10), 16<<20)
	for scanner.Scan() {
		var event agyEvent
		if json.Unmarshal(scanner.Bytes(), &event) == nil {
			if id := event.conversation(); id != "" {
				return id
			}
		}
	}
	return ""
}

// agyConversationID is the form of agy's conversation ids. The id becomes a
// path, so Bee deletes no conversation whose id has another form.
var agyConversationID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// forgetAgyConversation deletes a conversation agy saved. `agy conversations
// clean` deletes the conversation but, as of agy 1.5.25, not its brain
// directory, which keeps the transcript and every tool's output, so Bee
// removes that as well. agy's conversation indexes still keep its title:
// for a review, the pull request's repository, number and title.
func forgetAgyConversation(ctx context.Context, agy, id string) {
	if !agyConversationID.MatchString(id) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	command := withoutTerminal(exec.CommandContext(ctx, agy, "conversations", "clean", "--yes", id))
	command.Env = reviewEnv(beewire.AgentReviewAgy, os.Environ())
	command.WaitDelay = 5 * time.Second
	if err := command.Run(); err != nil {
		slog.Debug("agy conversation not deleted", "module", "review", "conversation", id, "error", err.Error())
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	if err := os.RemoveAll(filepath.Join(home, ".gemini", "antigravity-cli", "brain", id)); err != nil {
		slog.Debug("agy conversation files not deleted", "module", "review", "conversation", id, "error", err.Error())
	}
}

func lastJSONLine(out []byte) []byte {
	lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
	return lines[len(lines)-1]
}

// refreshAgy checks agy when it is due: before the first claim, every
// agyRecheckInterval while it is not ready, and every agyRecheckInterval while
// a proactive usage pause is active so enabling AI credits revokes the pause.
// While something else keeps agy's tasks away (reviewBlocked), a third-party
// setting above all, agy is not run for a check whose answer would change
// nothing, as bee review status and bee doctor do not run it
// (reviewReadinessOf). The check stays due.
func (w *reviewWorker) refreshAgy(ctx context.Context) {
	agy := w.cli(beewire.AgentReviewAgy)
	if agy == "" || w.reviewBlocked(beewire.AgentReviewAgy) != "" {
		return
	}
	now := time.Now()
	w.mu.Lock()
	_, hasProactivePause, fallbackExpired := w.agyUsagePauseSummaryLocked(now)
	proactivelyPaused := !w.agyChecked.IsZero() && w.agyUnready.Why == "" && hasProactivePause
	due := w.agyChecked.IsZero() ||
		(w.agyUnready.Why != "" && now.Sub(w.agyChecked) >= agyRecheckInterval) ||
		(proactivelyPaused && (fallbackExpired || now.Sub(w.agyChecked) >= agyRecheckInterval))
	was := w.agyUnready
	w.mu.Unlock()
	if !due {
		return
	}
	if proactivelyPaused && w.checkAgy == nil {
		res := agySignInCheck(ctx, agy, w.proxy)
		if ctx.Err() != nil {
			return
		}
		checkedAt := time.Now()
		if res.problem.Why != "" {
			if res.confirmedAuth {
				w.agyBroke(res.problem)
				return
			}
			w.mu.Lock()
			w.agyChecked = checkedAt
			w.mu.Unlock()
			w.applyAgyUsageObservation(nil, false, checkedAt)
			return
		}
		w.mu.Lock()
		w.agyChecked = checkedAt
		w.mu.Unlock()
		w.applyAgyUsageObservation(res.buckets, res.creditsEnabled, checkedAt)
		w.observeQuota(beewire.AgentReviewAgy, res.windows, res.answeredAt, false)
		return
	}
	var res agySignInCheckResult
	if w.checkAgy != nil {
		res.problem = w.checkAgy(ctx)
	} else {
		res = agySignInCheck(ctx, agy, w.proxy)
		if res.problem.Why == "" {
			res.problem = agySandbox(ctx, agy, w.proxy)
		}
	}
	if ctx.Err() != nil {
		return
	}
	checkedAt := time.Now()
	if res.problem.Why == "" {
		w.applyAgyUsageObservation(res.buckets, res.creditsEnabled, checkedAt)
		w.observeQuota(beewire.AgentReviewAgy, res.windows, res.answeredAt, false)
	}
	w.mu.Lock()
	w.agyUnready, w.agyChecked = res.problem, checkedAt
	if res.problem.Why != "" {
		w.forgetAgyQuotaLocked()
	}
	if res.problem.Why == "" && was.Why != "" {
		delete(w.blockedNoted, beewire.AgentReviewAgy)
	}
	w.mu.Unlock()
	if res.problem.Why == "" && was.Why != "" {
		slog.Info("review tasks taken again for an executor", "module", "review", "executor", beewire.AgentReviewAgy)
	}
	if res.problem != was {
		w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "executors"}})
	}
}

// agyNotReady is why agy is not offered for review tasks now, empty when it
// is.
func (w *reviewWorker) agyNotReady() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.agyUnready.String()
}

// agyBroke records that a review showed agy not ready: it is not offered
// again until a check finds it ready.
func (w *reviewWorker) agyBroke(problem agyProblem) {
	w.mu.Lock()
	w.agyUnready, w.agyChecked = problem, time.Now()
	w.forgetAgyQuotaLocked()
	w.mu.Unlock()
	w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "executors"}})
}
