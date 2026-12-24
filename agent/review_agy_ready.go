package bee

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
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

// agyQuotaRefreshInterval is how often Bee re-reads `agy usage` while agy is
// ready, so Hive sees fresh quota windows and catches quota exhaustion from
// outside Bee. Tests shorten it.
var agyQuotaRefreshInterval = 5 * time.Minute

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
	return agyCheck(ctx, agy, proxy).problem
}

// agySignInResult is the outcome of `agy usage --output-format json`.
// confirmed is true when agy returned a decodable SUCCESS or explicit
// authentication failure; timeouts, undecodable output, and transient backend
// errors leave confirmed false so periodic quota probes do not revoke a ready
// executor on a transient error. buckets holds every Gemini bucket with a
// non-nil remaining_fraction so partial responses never clear another bucket's
// active pause.
type agySignInResult struct {
	problem           agyProblem
	confirmed         bool
	confirmedAuthLoss bool
	buckets           []agyBucketObservation
	creditsEnabled    bool
	pausedUntil       time.Time
	pauseFallback     bool
	windows           []beewire.QuotaWindow
}

// agyCheck checks that agy is signed in and its terminal sandbox runs, and
// also returns when agy's Gemini quota resets (if exhausted and AI credits are
// not enabled), whether that deadline was synthesized as a fallback, plus the
// observed Gemini quota windows and per-bucket states.
func agyCheck(ctx context.Context, agy, proxy string) agySignInResult {
	res := agySignIn(ctx, agy, proxy)
	if res.problem.Why != "" {
		return agySignInResult{
			problem:           res.problem,
			confirmed:         res.confirmed,
			confirmedAuthLoss: res.confirmedAuthLoss,
		}
	}
	res.problem = agySandbox(ctx, agy, proxy)
	return res
}

type agyUsageEnvelope struct {
	Status  string          `json:"status"`
	Error   string          `json:"error"`
	Command json.RawMessage `json:"command"`
}

type agyUsageCommand struct {
	Data struct {
		Groups []agyUsageGroup `json:"groups"`
	} `json:"data"`
}

type agyUsageAnswer struct {
	Status  string           `json:"status"`
	Error   string           `json:"error"`
	Command *agyUsageCommand `json:"command"`
}

// decodeAgyUsageCommand decodes `agy usage`'s optional command payload
// defensively: an unexpected field type in one bucket or group skips only that
// bucket or group instead of invalidating sign-in recognition or sibling
// Gemini groups.
func decodeAgyUsageCommand(raw json.RawMessage) *agyUsageCommand {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	var shape struct {
		Data struct {
			Groups []json.RawMessage `json:"groups"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &shape) != nil {
		return nil
	}
	cmd := &agyUsageCommand{}
	for _, rawGroup := range shape.Data.Groups {
		var g struct {
			Name    string            `json:"name"`
			Buckets []json.RawMessage `json:"buckets"`
		}
		if json.Unmarshal(rawGroup, &g) != nil {
			continue
		}
		group := agyUsageGroup{Name: g.Name}
		for _, rawBucket := range g.Buckets {
			var b agyUsageBucket
			if json.Unmarshal(rawBucket, &b) != nil {
				continue
			}
			group.Buckets = append(group.Buckets, b)
		}
		cmd.Data.Groups = append(cmd.Data.Groups, group)
	}
	return cmd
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
	key             string
	windowKey       quotaWindowKey
	hasWindowKey    bool
	exhausted       bool
	until           time.Time
	fallback        bool
	hasFutureReset  bool
	explicitExpired bool
}

func agyObsRank(obs agyBucketObservation) int {
	switch {
	case obs.hasFutureReset:
		return 2
	case !obs.explicitExpired:
		return 1
	default:
		return 0
	}
}

// agySignIn asks agy for the account's quota, which needs the sign-in and
// no model call. When the sign-in succeeds, it also reports per-bucket Gemini
// quota observations and the Gemini quota windows for status reporting.
func agySignIn(ctx context.Context, agy, proxy string) agySignInResult {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	version, ok := agyVersion(ctx, agy)
	if !ok || !versionAtLeast(version, agyUsageSince) {
		return agySignInResult{}
	}
	command := withoutTerminal(exec.CommandContext(ctx, agy, "usage", "--output-format", "json"))
	command.Env = reviewProxyEnv(reviewEnv(beewire.AgentReviewAgy, os.Environ()), proxy)
	command.WaitDelay = 5 * time.Second
	var stderr strings.Builder
	command.Stderr = &limitedWriter{w: &stderr, left: 1024}
	out, err := command.Output()
	var env agyUsageEnvelope
	if json.Unmarshal(lastJSONLine(out), &env) == nil && env.Status != "" {
		if env.Status == "SUCCESS" {
			now := time.Now()
			home, _ := os.UserHomeDir()
			answer := agyUsageAnswer{
				Status:  env.Status,
				Error:   env.Error,
				Command: decodeAgyUsageCommand(env.Command),
			}
			pausedUntil, pauseFallback := agyUsageQuotaPauseState(answer, home, now)
			return agySignInResult{
				confirmed:      true,
				buckets:        agyUsageBucketObservations(answer, now),
				creditsEnabled: agyUsesAICredits(home),
				pausedUntil:    pausedUntil,
				pauseFallback:  pauseFallback,
				windows:        agyUsageQuotaWindows(answer, now),
			}
		}
		authFailure := agyIsAuthFailure(env.Error)
		return agySignInResult{
			problem:           agyNotSignedIn(env.Error),
			confirmed:         authFailure,
			confirmedAuthLoss: authFailure,
		}
	}
	detail := strings.TrimSpace(stderr.String())
	if detail == "" && err != nil {
		detail = err.Error()
	}
	if agyIsAuthFailure(detail) {
		return agySignInResult{problem: agyNotSignedIn(detail), confirmed: true, confirmedAuthLoss: true}
	}
	return agySignInResult{problem: agyProblem{Why: "agy could not check its sign-in: " + detail, Fix: agySignInFix}}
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
	if winKey, ok := agyBucketWindowKey(bucket); ok {
		dur := "weekly"
		if winKey.seconds == 5*3600 {
			dur = "5h"
		}
		if winKey.scope != "" {
			return "gemini-" + winKey.scope + "-" + dur
		}
		return "gemini-" + dur
	}
	if id := strings.ToLower(strings.TrimSpace(bucket.ID)); id != "" {
		return id
	}
	if win := strings.ToLower(strings.TrimSpace(bucket.Window)); win != "" {
		return "gemini-" + win
	}
	return "gemini"
}

func agyBucketWindowKey(bucket agyUsageBucket) (quotaWindowKey, bool) {
	id := strings.ToLower(strings.TrimSpace(bucket.ID))
	var seconds int
	switch {
	case strings.EqualFold(bucket.Window, "5h") || strings.HasSuffix(id, "-5h"):
		seconds = 5 * 3600
	case strings.EqualFold(bucket.Window, "weekly") || strings.HasSuffix(id, "-weekly"):
		seconds = 7 * 24 * 3600
	default:
		return quotaWindowKey{}, false
	}
	return quotaWindowKey{seconds: seconds, scope: agyBucketScope(id)}, true
}

func agyUsageBucketObservations(answer agyUsageAnswer, now time.Time) []agyBucketObservation {
	if answer.Command == nil {
		return nil
	}
	indexByKey := map[string]int{}
	var out []agyBucketObservation
	for _, group := range answer.Command.Data.Groups {
		groupGemini := strings.Contains(strings.ToLower(group.Name), "gemini")
		for _, bucket := range group.Buckets {
			id := strings.ToLower(bucket.ID)
			isGemini := strings.HasPrefix(id, "gemini-") || (id == "" && groupGemini)
			if !isGemini || bucket.RemainingFraction == nil {
				continue
			}
			parsed, parseErr := time.Parse(time.RFC3339, bucket.ResetTime)
			hasFutureReset := parseErr == nil && parsed.After(now)
			winKey, hasWinKey := agyBucketWindowKey(bucket)
			obs := agyBucketObservation{
				key:             agyBucketKey(bucket),
				windowKey:       winKey,
				hasWindowKey:    hasWinKey,
				exhausted:       *bucket.RemainingFraction <= 0,
				hasFutureReset:  hasFutureReset,
				explicitExpired: parseErr == nil && !parsed.After(now),
			}
			if obs.exhausted {
				if hasFutureReset {
					obs.until = parsed.UTC()
				} else {
					obs.until = now.Add(agyQuotaFallbackPause)
					obs.fallback = true
				}
			}
			idx, exists := indexByKey[obs.key]
			if !exists {
				indexByKey[obs.key] = len(out)
				out = append(out, obs)
				continue
			}
			prev := out[idx]
			prevRank, obsRank := agyObsRank(prev), agyObsRank(obs)
			switch {
			case obsRank > prevRank:
				// Prefer valid future-reset observations over fallback/missing-reset
				// or explicitly expired duplicates so pause state matches reported windows.
				out[idx] = obs
			case obsRank < prevRank:
				// Keep the higher-ranked observation.
			case !prev.exhausted && obs.exhausted:
				out[idx] = obs
			case prev.exhausted && !obs.exhausted:
				// Exhaustion takes precedence over availability for equal-rank duplicates.
			case prev.exhausted && obs.exhausted && obs.until.After(prev.until):
				out[idx] = obs
			}
		}
	}
	return out
}

// agyBucketScope extracts the model-specific qualifier from a Gemini bucket ID
// (e.g. "gemini-flash-5h" -> "flash") while leaving canonical general buckets
// ("gemini-5h", "gemini-weekly") unscoped so distinct buckets of the same
// duration do not overwrite each other.
func agyBucketScope(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	if !strings.HasPrefix(id, "gemini-") {
		return ""
	}
	rest := strings.TrimPrefix(id, "gemini-")
	for _, suffix := range []string{"-5h", "-weekly"} {
		if strings.HasSuffix(rest, suffix) {
			rest = strings.TrimSuffix(rest, suffix)
			break
		}
	}
	rest = strings.Trim(rest, "-")
	if rest == "" || rest == "5h" || rest == "weekly" {
		return ""
	}
	if len(rest) > 64 {
		rest = rest[:64]
	}
	return rest
}

type agyWindowCandidate struct {
	win       beewire.QuotaWindow
	remaining *float64
}

func moreLimitingAgyWindow(candidate, existing agyWindowCandidate) bool {
	switch {
	case candidate.remaining != nil && existing.remaining == nil:
		return true
	case candidate.remaining == nil && existing.remaining != nil:
		return false
	case candidate.remaining != nil && existing.remaining != nil && *candidate.remaining != *existing.remaining:
		return *candidate.remaining < *existing.remaining
	default:
		return candidate.win.ResetAt.After(existing.win.ResetAt)
	}
}

// agyUsageQuotaWindows extracts the Gemini 5-hour and weekly quota windows
// from `agy usage --output-format json` in beewire's standard QuotaWindow
// format so Hive can display them alongside supply account quotas. Windows
// without a valid future RFC3339 reset_time are omitted before deduplication
// so an expired rollover bucket cannot shadow a fresh bucket with the same
// key. Model-specific Gemini buckets retain a distinct Scope, and duplicate
// (Seconds, Scope) entries compare raw remaining fractions before rounding so
// an exhausted bucket always wins over a near-zero non-exhausted one.
func agyUsageQuotaWindows(answer agyUsageAnswer, now time.Time) []beewire.QuotaWindow {
	if answer.Command == nil {
		return nil
	}
	byKey := map[quotaWindowKey]agyWindowCandidate{}
	for _, group := range answer.Command.Data.Groups {
		groupGemini := strings.Contains(strings.ToLower(group.Name), "gemini")
		for _, bucket := range group.Buckets {
			id := strings.ToLower(bucket.ID)
			isGemini := strings.HasPrefix(id, "gemini-") || (id == "" && groupGemini)
			if !isGemini {
				continue
			}
			var seconds int
			switch {
			case strings.EqualFold(bucket.Window, "5h") || strings.HasSuffix(id, "-5h"):
				seconds = 5 * 3600
			case strings.EqualFold(bucket.Window, "weekly") || strings.HasSuffix(id, "-weekly"):
				seconds = 7 * 24 * 3600
			default:
				continue
			}
			if bucket.ResetTime == "" {
				continue
			}
			parsed, err := time.Parse(time.RFC3339, bucket.ResetTime)
			if err != nil || !parsed.After(now) {
				continue
			}
			var usedPtr *int
			var remPtr *float64
			if bucket.RemainingFraction != nil {
				rem := max(0.0, *bucket.RemainingFraction)
				remPtr = &rem
				used := int(math.Round((1 - *bucket.RemainingFraction) * 100))
				used = max(0, min(100, used))
				if *bucket.RemainingFraction > 0 {
					// agyUsageBucketObservations still treats a positive
					// remaining fraction as available, so reserve 100% for
					// an exhausted bucket.
					used = min(used, 99)
				}
				usedPtr = &used
			}
			cand := agyWindowCandidate{
				win: beewire.QuotaWindow{
					Scope:       agyBucketScope(id),
					Seconds:     seconds,
					UsedPercent: usedPtr,
					ResetAt:     parsed.UTC(),
				},
				remaining: remPtr,
			}
			key := quotaWindowKeyOf(cand.win)
			if prev, exists := byKey[key]; !exists || moreLimitingAgyWindow(cand, prev) {
				byKey[key] = cand
			}
		}
	}
	windows := make([]beewire.QuotaWindow, 0, len(byKey))
	for _, cand := range byKey {
		windows = append(windows, cand.win)
	}
	slices.SortFunc(windows, func(a, b beewire.QuotaWindow) int {
		if a.Seconds != b.Seconds {
			return a.Seconds - b.Seconds
		}
		return strings.Compare(a.Scope, b.Scope)
	})
	return windows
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
		if obs.explicitExpired {
			// A past reset time makes the reading stale; only missing or
			// invalid reset times earn a fallback pause.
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

// refreshAgy checks agy when it is due: before the first claim, and every
// agyRecheckInterval while it is not ready. Periodic quota refreshes and
// proactive-pause rechecks run asynchronously in runTelemetry
// (refreshAgyQuota) so they never block claims or overlap with refreshAgy.
func (w *reviewWorker) refreshAgy(ctx context.Context) {
	agy := w.cli(beewire.AgentReviewAgy)
	if agy == "" || w.reviewBlocked(beewire.AgentReviewAgy) != "" {
		return
	}
	now := time.Now()
	w.mu.Lock()
	due := w.agyChecked.IsZero() || (w.agyUnready.Why != "" && now.Sub(w.agyChecked) >= agyRecheckInterval)
	was := w.agyUnready
	gen := w.agyGen
	w.mu.Unlock()
	if !due {
		return
	}
	var res agySignInResult
	switch {
	case w.checkAgyResult != nil:
		res = w.checkAgyResult(ctx)
	case w.checkAgy != nil:
		res.problem = w.checkAgy(ctx)
	default:
		res = agyCheck(ctx, agy, w.proxy)
	}
	if ctx.Err() != nil {
		return
	}
	checkedAt := time.Now()
	w.mu.Lock()
	if w.agyGen != gen {
		w.mu.Unlock()
		return
	}
	w.agyUnready, w.agyChecked = res.problem, checkedAt
	w.agyGen++
	pauseChanged := false
	if res.confirmedAuthLoss {
		w.agyExecGen++
		pauseChanged = w.clearAgyQuotaStateLocked()
	} else {
		// Usage is confirmed by `agy usage` succeeding, which is independent
		// of the sandbox check that follows: a sandbox failure must not keep
		// Hive on stale windows until the next readiness retry.
		if res.confirmed || len(res.windows) > 0 {
			w.agyQuotaChecked = checkedAt
			w.mergeAgyWindowsLocked(res.windows, res.buckets, checkedAt)
		}
		if res.confirmed {
			pauseChanged = w.applyAgyUsageObservationLocked(res.buckets, res.creditsEnabled, checkedAt)
		}
	}
	if res.problem.Why == "" && was.Why != "" {
		delete(w.blockedNoted, beewire.AgentReviewAgy)
	}
	pauseCleared := pauseChanged && w.agyPauseClearedLocked()
	w.mu.Unlock()
	w.afterAgyPauseChange(pauseChanged, pauseCleared)
	if res.problem.Why == "" && was.Why != "" {
		slog.Info("review tasks taken again for an executor", "module", "review", "executor", beewire.AgentReviewAgy)
	}
	if res.problem != was {
		w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "executors"}})
		w.wakeTelemetry()
	}
}

// refreshAgyQuota re-reads `agy usage` periodically in the telemetry worker
// while agy is ready, keeping its reported quota windows current and updating
// per-bucket proactive pauses (including expired fallback pauses). Inconclusive
// probes retain readiness and bound fallback renewals so a real review can
// eventually probe runtime quota. A generation counter prevents a stale probe
// from overwriting a newer executable or readiness check. It skips the sandbox
// probe.
func (w *reviewWorker) refreshAgyQuota(ctx context.Context) {
	agy := w.cli(beewire.AgentReviewAgy)
	if agy == "" || w.reviewBlocked(beewire.AgentReviewAgy) != "" || w.checkAgy != nil {
		return
	}
	now := time.Now()
	w.mu.Lock()
	_, _, fallbackExpired := w.agyUsagePauseSummaryLocked(now)
	due := !w.agyChecked.IsZero() && w.agyUnready.Why == "" &&
		(fallbackExpired || now.Sub(w.agyQuotaChecked) >= agyQuotaRefreshInterval)
	gen := w.agyGen
	w.mu.Unlock()
	if !due {
		return
	}
	res := agySignIn(ctx, agy, w.proxy)
	if ctx.Err() != nil {
		return
	}
	checkedAt := time.Now()
	w.mu.Lock()
	if w.agyGen != gen || w.agyUnready.Why != "" {
		w.mu.Unlock()
		return
	}
	w.agyQuotaChecked = checkedAt
	if res.problem.Why != "" {
		if res.confirmedAuthLoss {
			w.agyUnready, w.agyChecked = res.problem, checkedAt
			w.agyGen++
			w.agyExecGen++
			pauseChanged := w.clearAgyQuotaStateLocked()
			w.mu.Unlock()
			if pauseChanged {
				w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "paused"}})
			}
			w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "executors"}})
			w.wakeTelemetry()
			return
		}
		pauseChanged := w.applyAgyUsageObservationLocked(nil, false, checkedAt)
		pauseCleared := pauseChanged && w.agyPauseClearedLocked()
		w.mu.Unlock()
		slog.Debug("agy usage probe inconclusive; keeping executor ready", "module", "review", "reason", res.problem.Why)
		w.afterAgyPauseChange(pauseChanged, pauseCleared)
		return
	}
	if !res.confirmed {
		pauseChanged := w.applyAgyUsageObservationLocked(nil, false, checkedAt)
		pauseCleared := pauseChanged && w.agyPauseClearedLocked()
		w.mu.Unlock()
		w.afterAgyPauseChange(pauseChanged, pauseCleared)
		return
	}
	w.mergeAgyWindowsLocked(res.windows, res.buckets, checkedAt)
	pauseChanged := w.applyAgyUsageObservationLocked(res.buckets, res.creditsEnabled, checkedAt)
	pauseCleared := pauseChanged && w.agyPauseClearedLocked()
	w.mu.Unlock()
	w.afterAgyPauseChange(pauseChanged, pauseCleared)
}

// agyPauseClearedLocked reports whether agy has no active pause and no
// pending recheck right now, using the same test as agyLimitedReason so an
// expired deadline does not count as an active pause. The caller holds w.mu.
func (w *reviewWorker) agyPauseClearedLockedForTest() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.agyPauseClearedLocked()
}

func (w *reviewWorker) agyPauseClearedLocked() bool {
	now := time.Now()
	until, pending := w.agyEffectivePauseStateLocked(now)
	return !now.Before(until) && !pending
}

// afterAgyPauseChange publishes a pause change and, when the effective pause
// and any pending recheck are gone, wakes the claim loop so a task that was
// held back while agy was paused is claimed without waiting for the next
// announcement or 30-second poll.
func (w *reviewWorker) afterAgyPauseChange(changed, cleared bool) {
	if !changed {
		return
	}
	w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "paused"}})
	w.wakeTelemetry()
	if cleared {
		w.wake()
	}
}

// agyNotReady is why agy is not offered for review tasks now, empty when it
// is.
func (w *reviewWorker) agyNotReady() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.agyUnready.String()
}

func (w *reviewWorker) clearAgyQuotaStateLocked() bool {
	hadPause := !w.agyPausedUntil.IsZero() || len(w.agyUsagePauses) > 0
	w.agyWindows = nil
	w.agyUsagePauses = nil
	w.agyPausedUntil = time.Time{}
	return hadPause
}

// agyBroke records that a review showed agy not ready: it is not offered
// again until a check finds it ready.
func (w *reviewWorker) agyBroke(problem agyProblem) {
	w.agyBrokeAuth(problem, false)
}

// agyBrokeAuth is agyBroke with an explicit confirmedAuthLoss flag: only
// confirmed authentication loss clears account-specific quota windows and
// pauses, while inconclusive auth errors and sandbox failures retain them.
func (w *reviewWorker) agyBrokeAuth(problem agyProblem, confirmedAuthLoss bool) {
	w.agyBrokeAuthWithGen(problem, confirmedAuthLoss, 0, false)
}

func (w *reviewWorker) agyBrokeAuthFor(problem agyProblem, confirmedAuthLoss bool, agyGen uint64) {
	w.agyBrokeAuthWithGen(problem, confirmedAuthLoss, agyGen, true)
}

func (w *reviewWorker) agyBrokeAuthWithGen(problem agyProblem, confirmedAuthLoss bool, execGen uint64, checkGen bool) {
	w.mu.Lock()
	if checkGen && w.agyExecGen != execGen {
		w.mu.Unlock()
		return
	}
	w.agyUnready, w.agyChecked = problem, time.Now()
	w.agyGen++
	pauseChanged := false
	if confirmedAuthLoss {
		w.agyExecGen++
		pauseChanged = w.clearAgyQuotaStateLocked()
	}
	w.mu.Unlock()
	w.afterAgyPauseChange(pauseChanged, false)
	w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "executors"}})
	w.wakeTelemetry()
}
