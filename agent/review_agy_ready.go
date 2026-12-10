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
	if problem := agySignIn(ctx, agy, proxy); problem.Why != "" {
		return problem
	}
	return agySandbox(ctx, agy, proxy)
}

// agySignIn asks agy for the account's quota, which needs the sign-in and
// no model call.
func agySignIn(ctx context.Context, agy, proxy string) agyProblem {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	version, ok := agyVersion(ctx, agy)
	if !ok || !versionAtLeast(version, agyUsageSince) {
		return agyProblem{}
	}
	command := withoutTerminal(exec.CommandContext(ctx, agy, "usage", "--output-format", "json"))
	command.Env = reviewProxyEnv(reviewEnv(beewire.AgentReviewAgy, os.Environ()), proxy)
	command.WaitDelay = 5 * time.Second
	var stderr strings.Builder
	command.Stderr = &limitedWriter{w: &stderr, left: 1024}
	out, err := command.Output()
	var answer struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	if json.Unmarshal(lastJSONLine(out), &answer) == nil && answer.Status != "" {
		if answer.Status == "SUCCESS" {
			return agyProblem{}
		}
		return agyNotSignedIn(answer.Error)
	}
	detail := strings.TrimSpace(stderr.String())
	if detail == "" && err != nil {
		detail = err.Error()
	}
	return agyProblem{Why: "agy could not check its sign-in: " + detail, Fix: agySignInFix}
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
	forgetAgyConversation(context.WithoutCancel(ctx), agy, agyConversation(out))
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
// agyRecheckInterval while it is not ready. While something else keeps agy's
// tasks away (reviewBlocked), a third-party setting above all, agy is not run
// for a check whose answer would change nothing, as bee review status and
// bee doctor do not run it (reviewReadinessOf). The check stays due.
func (w *reviewWorker) refreshAgy(ctx context.Context) {
	agy := w.cli(beewire.AgentReviewAgy)
	if agy == "" || w.reviewBlocked(beewire.AgentReviewAgy) != "" {
		return
	}
	w.mu.Lock()
	due := w.agyChecked.IsZero() || w.agyUnready.Why != "" && time.Since(w.agyChecked) >= agyRecheckInterval
	was := w.agyUnready
	w.mu.Unlock()
	if !due {
		return
	}
	var problem agyProblem
	if w.checkAgy != nil {
		problem = w.checkAgy(ctx)
	} else {
		problem = agyReadiness(ctx, agy, w.proxy)
	}
	if ctx.Err() != nil {
		return
	}
	w.mu.Lock()
	w.agyUnready, w.agyChecked = problem, time.Now()
	if problem.Why == "" && was.Why != "" {
		delete(w.blockedNoted, beewire.AgentReviewAgy)
	}
	w.mu.Unlock()
	if problem.Why == "" && was.Why != "" {
		slog.Info("review tasks taken again for an executor", "module", "review", "executor", beewire.AgentReviewAgy)
	}
	if problem != was {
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
	w.mu.Unlock()
	w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "executors"}})
}
