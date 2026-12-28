// Command mock-bee stands in for bee run --desktop while the desktop app is
// developed: it serves the same control interface on the same socket path, with
// canned scenarios instead of a real Hive or real accounts.
//
//	go run ./desktop/mock-bee -config /tmp/beedev/bee.json -scenario sharing
//	go run ./desktop/mock-bee -config /tmp/beedev/bee.json -switch paused
//
// The second form tells a running mock to switch scenario. -list prints them.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	bee "github.com/tokhive/bee/agent"
	"github.com/tokhive/bee/beewire"
)

type device struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	OwnerEmail string `json:"owner_email"`
}

type problem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type pairing struct {
	Status              string    `json:"status"`
	UserCode            string    `json:"user_code,omitempty"`
	VerificationURL     string    `json:"verification_url,omitempty"`
	ExpiresAt           time.Time `json:"expires_at,omitzero"`
	WaitingForOldDevice bool      `json:"waiting_for_old_device,omitempty"`
	Problem             *problem  `json:"problem,omitempty"`
}

type source struct {
	Name     string `json:"name"`
	Platform string `json:"platform,omitempty"`
}

type account struct {
	ID          string    `json:"id"`
	Platform    string    `json:"platform"`
	Source      string    `json:"source"`
	Email       string    `json:"email,omitempty"`
	Plan        string    `json:"plan,omitempty"`
	Fingerprint string    `json:"fingerprint,omitempty"`
	AddedAt     time.Time `json:"added_at"`
}

type overview struct {
	Version    string    `json:"version"`
	PID        int       `json:"pid"`
	Mode       string    `json:"mode"`
	Hive       string    `json:"hive"`
	Binding    string    `json:"binding"`
	Device     *device   `json:"device"`
	Pairing    *pairing  `json:"pairing,omitempty"`
	Connection string    `json:"connection"`
	Problem    *problem  `json:"problem,omitempty"`
	Sources    []source  `json:"sources"`
	Accounts   []account `json:"accounts,omitempty"`
}

type window struct {
	Scope       string    `json:"scope,omitempty"`
	Seconds     int       `json:"seconds"`
	UsedPercent *int      `json:"used_percent"`
	ResetAt     time.Time `json:"reset_at"`
}

type platformState struct {
	// Status is what a real Bee gives: beewire.SupplyStatusOf over the supply,
	// or "unsubmitted" when Bee could not hand over the credential.
	Status  beewire.SupplyStatus `json:"status"`
	Sharing struct {
		State  string `json:"state"`
		Reason string `json:"reason,omitempty"`
	} `json:"sharing"`
	Supply struct {
		Platform string                `json:"platform"`
		Paused   bool                  `json:"paused"`
		Ready    bool                  `json:"ready"`
		Reasons  []string              `json:"reasons"`
		Notice   *beewire.SupplyNotice `json:"notice,omitempty"`
	} `json:"supply"`
	Capabilities struct {
		Status     string    `json:"status"`
		Plan       string    `json:"plan,omitempty"`
		Models     []string  `json:"models"`
		ObservedAt time.Time `json:"observed_at"`
		Windows    []window  `json:"windows"`
	} `json:"capabilities"`
	SubmissionProblem *problem `json:"submission_problem,omitempty"`
}

type login struct {
	Platform    string   `json:"platform"`
	Available   bool     `json:"available"`
	Email       string   `json:"email,omitempty"`
	Plan        string   `json:"plan,omitempty"`
	Fingerprint string   `json:"fingerprint,omitempty"`
	Problem     *problem `json:"problem,omitempty"`
}

// world is everything the mock reports; a scenario sets it.
type world struct {
	// mode is "desktop" (bee run --desktop) or "cli" (bee run): a Bee run
	// from the command line neither pairs nor manages accounts.
	mode string
	// proxy is the saved connect_proxy and activeProxy the one in use; a
	// real Bee uses a new one only after it restarts.
	proxy, activeProxy string
	// hiveDirect keeps Hive off the saved proxy; activeHiveDirect is the
	// choice in use.
	hiveDirect, activeHiveDirect bool
	binding                      string
	connection                   string
	problem                      *problem
	accounts                     []account
	// apiKeys are the official API keys the app shows (see apikeys.go).
	apiKeys []apiKey
	// logins are the official clients' sign-ins on this machine.
	logins map[string]login
	// pairWith is how a pairing ends: "confirm" a few seconds after it
	// starts, "expire" quickly, or "unreachable" when Hive cannot be reached.
	pairWith string
	// failOps makes pause, resume, remove and confirm fail as an
	// unreachable Hive would, leaving everything as it was.
	failOps bool
	// authorizeWith is how a browser sign-in ends: "browser" a few seconds
	// after it starts, "manual" once an address is pasted, or "other" with
	// another account than the one signed in again.
	authorizeWith string
	// stats is how the dashboard's figures come back (see stats.go).
	stats string
	// hiveOnly are accounts Hive registered for the TokHive account that
	// this computer has no sign-in for.
	hiveOnly []hiveAccount
	// state maps a platform to its sharing state and reason.
	state map[string][2]string
	// notice maps a platform to what the upstream asked of its owner.
	notice map[string]*beewire.SupplyNotice
	// unsubmitted maps a platform to what kept Bee from handing Hive its
	// credential.
	unsubmitted map[string]*problem
	paused      map[string]bool
	quota       map[string][]window
	// review is GET /v1/review for a paired Bee.
	review review
}

// review is Agent mode PR review as GET /v1/review answers it.
type review struct {
	Enabled     bool             `json:"enabled"`
	Available   bool             `json:"available"`
	Executors   []reviewExecutor `json:"executors"`
	Running     []reviewTask     `json:"running"`
	Concurrency int              `json:"concurrency"`
	PausedUntil *time.Time       `json:"paused_until,omitempty"`
}

type reviewExecutor struct {
	Executor string   `json:"executor"`
	State    string   `json:"state"`
	Path     string   `json:"path,omitempty"`
	Version  string   `json:"version,omitempty"`
	Reason   string   `json:"reason,omitempty"`
	Fix      string   `json:"fix,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

type reviewTask struct {
	ID          string    `json:"id"`
	Executor    string    `json:"executor"`
	Repository  string    `json:"repository"`
	PullRequest int       `json:"pull_request"`
	Model       string    `json:"model"`
	StartedAt   time.Time `json:"started_at"`
	CostUSD     string    `json:"cost_usd,omitempty"`
}

type hiveAccount struct {
	Platform           string `json:"platform"`
	AccountFingerprint string `json:"account_fingerprint"`
	Status             string `json:"status"`
}

func percent(n int) *int { return &n }

func baseWorld() world {
	added := time.Now().Add(-96 * time.Hour).UTC()
	now := time.Now()
	return world{
		mode: "desktop", binding: "paired", connection: "connected", pairWith: "confirm", authorizeWith: "browser",
		logins: map[string]login{
			"claude": {Platform: "claude", Available: true, Email: "b.lee@gmail.com", Plan: "max", Fingerprint: "3f9a12c0" + strings.Repeat("0", 56)},
			"openai": {Platform: "openai", Problem: &problem{"BEE-SETUP-CODEX-NOT-FOUND", "no Codex sign-in found"}},
			"google": {Platform: "google", Problem: &problem{"BEE-ANTIGRAVITY-SOURCE", "no Google sign-in kept by Bee"}},
		},
		accounts: []account{
			{ID: "acc_claude0001", Platform: "claude", Source: "local", Email: "b.lee@gmail.com", Plan: "max", Fingerprint: "3f9a12c0" + strings.Repeat("0", 56), AddedAt: added},
			{ID: "acc_openai0001", Platform: "openai", Source: "import", Email: "c.wu@outlook.com", Plan: "plus", Fingerprint: "81d0e7aa" + strings.Repeat("0", 56), AddedAt: added.Add(48 * time.Hour)},
			{ID: "acc_google0001", Platform: "google", Source: "oauth", Email: "g.zhao@gmail.com", Plan: "pro", Fingerprint: "c41e9b72" + strings.Repeat("0", 56), AddedAt: added.Add(72 * time.Hour)},
		},
		apiKeys: baseKeys(),
		state:   map[string][2]string{"claude": {"sharing", ""}, "openai": {"sharing", ""}, "google": {"sharing", ""}},
		notice:  map[string]*beewire.SupplyNotice{},
		paused:  map[string]bool{},
		quota: map[string][]window{
			"claude": {{Seconds: 18000, UsedPercent: percent(42), ResetAt: now.Add(2 * time.Hour)}, {Seconds: 604800, UsedPercent: percent(18), ResetAt: now.Add(72 * time.Hour)}, {Scope: "opus", Seconds: 604800, UsedPercent: percent(33), ResetAt: now.Add(72 * time.Hour)}},
			"openai": {{Seconds: 18000, UsedPercent: percent(10), ResetAt: now.Add(3 * time.Hour)}, {Seconds: 604800, UsedPercent: percent(64), ResetAt: now.Add(96 * time.Hour)}},
			"google": {{Seconds: 18000, UsedPercent: percent(28), ResetAt: now.Add(4 * time.Hour)}, {Scope: "claude", Seconds: 18000, UsedPercent: percent(71), ResetAt: now.Add(90 * time.Minute)}},
		},
		review: review{
			Available:   true,
			Concurrency: 2,
			Executors: []reviewExecutor{
				{Executor: "claude", State: "ready", Path: "/Users/a/.local/bin/claude", Version: "2.1.3"},
				{Executor: "agy", State: "missing", Fix: "Install the Antigravity CLI: curl -fsSL https://antigravity.google/cli/install.sh | sh"},
			},
			Running: []reviewTask{},
		},
	}
}

var scenarios = map[string]func(*world){
	"sharing":  func(w *world) {},
	"unpaired": func(w *world) { w.binding, w.connection, w.accounts, w.apiKeys = "unpaired", "disconnected", nil, nil },
	"empty":    func(w *world) { w.accounts, w.apiKeys, w.stats = nil, nil, "zero" },
	// Only official API keys, no subscription account.
	"keysonly": func(w *world) { w.accounts = nil },
	// No API key yet, to add the first.
	"nokeys": func(w *world) { w.apiKeys = nil },
	"syncing": func(w *world) {
		w.accounts = w.accounts[:1]
		w.state["claude"] = [2]string{"syncing", "capabilities_unknown"}
	},
	"paused": func(w *world) { w.paused["claude"], w.paused["openai"] = true, true },
	"quota": func(w *world) {
		w.state["openai"] = [2]string{"waiting", "quota_exhausted"}
		w.quota["openai"][1].UsedPercent = percent(100)
	},
	"auth":       func(w *world) { w.state["claude"] = [2]string{"action", "claude_authorization_rejected"} },
	"authimport": func(w *world) { w.state["openai"] = [2]string{"action", "codex_authorization_rejected"} },
	"switched": func(w *world) {
		w.state["claude"] = [2]string{"action", "claude_confirmation_required"}
		w.logins["claude"] = login{Platform: "claude", Available: true, Email: "d.kim@gmail.com", Plan: "max", Fingerprint: "5b20e4d1" + strings.Repeat("0", 56)}
	},
	"inuse":      func(w *world) { w.state["openai"] = [2]string{"action", "codex_account_in_use"} },
	"googleauth": func(w *world) { w.state["google"] = [2]string{"action", "antigravity_authorization_rejected"} },
	"nogoogle":   func(w *world) { w.accounts = w.accounts[:2] },
	"authmanual": func(w *world) { w.accounts, w.authorizeWith = w.accounts[:2], "manual" },
	"authother": func(w *world) {
		w.state["google"], w.authorizeWith = [2]string{"action", "antigravity_authorization_rejected"}, "other"
	},
	// No official client signed in here and no account yet: the browser is
	// the way to add one.
	"noclients": func(w *world) {
		w.accounts = nil
		w.logins["claude"] = login{Platform: "claude", Problem: &problem{"BEE-CLAUDE-SOURCE", "no Claude Code sign-in found"}}
	},
	// An OpenAI account Bee signed in to in the browser, whose sign-in OpenAI
	// no longer accepts.
	"authoauth": func(w *world) {
		w.accounts[1].Source = "oauth"
		w.state["openai"] = [2]string{"action", "codex_authorization_rejected"}
	},
	// Credentials Bee read but could not hand over: an OpenAI account and a
	// Kimi key while this Bee does not trust Hive's secure environment, and a
	// Claude account while Hive cannot be reached.
	"unsubmitted": func(w *world) {
		w.accounts[1].Source = "oauth"
		w.state["openai"], w.state["claude"] = [2]string{"action", "codex_source_unavailable"}, [2]string{"action", "claude_source_unavailable"}
		untrusted := &problem{"submission_untrusted_tee", `untrusted TEE release: credentials were not submitted; waiting for a signed TEE release catalog that admits it: TEE inbox attestation: untrusted TEE release: attested image "snp-app:` + strings.Repeat("7b6e22d0", 8) + `" is not one this release trusts`}
		w.unsubmitted = map[string]*problem{"openai": untrusted, "claude": {"submission_unreachable", "dial tcp: connection refused"}}
		kimi := keyPrint("kimi")
		w.apiKeys = []apiKey{{ID: "acc_key0005", Kind: "kimi_coding", Last4: "k1Mi", KeyFingerprint: kimi, Managed: "desktop", Models: []string{"k3"},
			Supply: supplyOf("kimi_coding", kimi, []string{"k3"}, beewire.ReasonQuotaUnknown, beewire.ReasonOffline), Usage: usageOf("kimi_coding", false), SubmissionProblem: untrusted}}
	},
	"restricted": func(w *world) { w.state["openai"] = [2]string{"restricted", "banned"} },
	// The other statuses of docs.tokhive.ai/provider/account-status.
	"busy":        func(w *world) { w.state["claude"] = [2]string{"waiting", "concurrency_full"} },
	"throttled":   func(w *world) { w.state["claude"] = [2]string{"waiting", "rate_limited"} },
	"unsupported": func(w *world) { w.state["openai"] = [2]string{"action", "model_unavailable"} },
	"pending":     func(w *world) { w.state["openai"] = [2]string{"restricted", "plan_not_configured"} },
	"replacing":   func(w *world) { w.state["claude"] = [2]string{"waiting", "device_draining"} },
	"blocked":     func(w *world) { w.state["claude"] = [2]string{"waiting", "something_new"} },
	"unverified": func(w *world) {
		w.notice["google"] = &beewire.SupplyNotice{Reason: "validation_required", URL: "https://accounts.google.com/signin/continue", At: time.Now().UTC()}
	},
	"appeal": func(w *world) {
		w.notice["google"] = &beewire.SupplyNotice{Reason: "terms_of_service", URL: "https://support.google.com/accounts", At: time.Now().UTC()}
	},
	"reconnect": func(w *world) {
		w.connection, w.problem, w.stats = "connecting", &problem{"BEE-HIVE-UNREACHABLE", "Bee cannot connect to Hive"}, "stale"
	},
	// The dashboard with a Hive too old to give figures, and with none yet
	// while Hive cannot be reached.
	"statsold":  func(w *world) { w.stats = "unsupported" },
	"statsdown": func(w *world) { w.stats = "down" },
	"replaced":  func(w *world) { w.binding, w.connection = "replaced", "disconnected" },
	"invalid":   func(w *world) { w.binding, w.connection = "invalid", "disconnected" },
	"opfail":    func(w *world) { w.failOps = true },
	"cli":       func(w *world) { w.mode = "cli" },
	"orphan": func(w *world) {
		w.accounts = w.accounts[:1]
		w.hiveOnly = []hiveAccount{{Platform: "openai", AccountFingerprint: "e57087c41b01" + strings.Repeat("0", 52), Status: "source_unavailable"}}
	},
	// PR review on, with one review in progress.
	"review": func(w *world) {
		w.review.Enabled = true
		w.review.Running = []reviewTask{{ID: "rt_1", Executor: "claude", Repository: "acme/web", PullRequest: 42, Model: "claude-sonnet-5-5", StartedAt: time.Now().Add(-6 * time.Minute).UTC(), CostUSD: "0.84"}}
	},
	// PR review on, but a setting in Claude Code's configuration refuses it.
	"reviewblocked": func(w *world) {
		w.review.Enabled = true
		w.review.Executors[0] = reviewExecutor{Executor: "claude", State: "blocked", Path: "/Users/a/.local/bin/claude", Version: "2.1.3",
			Reason: "ANTHROPIC_BASE_URL in ~/.claude/settings.json sends Claude Code to another API.", Fix: "Remove ANTHROPIC_BASE_URL from ~/.claude/settings.json."}
	},
	// PR review on and held back by Claude's usage limit.
	"reviewpaused": func(w *world) {
		until := time.Now().Add(90 * time.Minute).UTC()
		w.review.Enabled, w.review.PausedUntil = true, &until
	},
	"pairexpired": func(w *world) {
		w.binding, w.connection, w.accounts, w.pairWith = "unpaired", "disconnected", nil, "expire"
	},
	"pairoffline": func(w *world) {
		w.binding, w.connection, w.accounts, w.pairWith = "unpaired", "disconnected", nil, "unreachable"
	},
}

func scenarioNames() []string {
	names := make([]string, 0, len(scenarios))
	for name := range scenarios {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

type mock struct {
	mu       sync.Mutex
	scenario string
	w        world
	pairing  *pairing
	// authorizing is the latest browser sign-in.
	authorizing *authorization
	subs        map[chan string]struct{}
}

type authorization struct {
	ID          string    `json:"id"`
	Platform    string    `json:"platform"`
	Status      string    `json:"status"`
	URL         string    `json:"url,omitempty"`
	ExpiresAt   time.Time `json:"expires_at"`
	Manual      bool      `json:"manual"`
	CodeURL     string    `json:"code_url,omitempty"`
	AccountID   string    `json:"account_id,omitempty"`
	Email       string    `json:"email,omitempty"`
	Plan        string    `json:"plan,omitempty"`
	Fingerprint string    `json:"fingerprint,omitempty"`
	Problem     *problem  `json:"problem,omitempty"`
}

func (m *mock) set(name string) error {
	apply, ok := scenarios[name]
	if !ok {
		return fmt.Errorf("unknown scenario %q; one of %s", name, strings.Join(scenarioNames(), ", "))
	}
	w := baseWorld()
	apply(&w)
	m.mu.Lock()
	m.scenario, m.w, m.pairing, m.authorizing = name, w, nil, nil
	m.mu.Unlock()
	m.publish("overview")
	log.Printf("scenario %s", name)
	return nil
}

func (m *mock) publish(event string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for ch := range m.subs {
		select {
		case ch <- event:
		default:
		}
	}
}

func (m *mock) overview() overview {
	m.mu.Lock()
	defer m.mu.Unlock()
	o := overview{Version: "mock", PID: os.Getpid(), Mode: m.w.mode, Hive: "https://console.tokhive.ai", Binding: m.w.binding,
		Connection: m.w.connection, Problem: m.w.problem, Sources: []source{}}
	if m.w.mode == "desktop" {
		o.Pairing, o.Accounts = m.pairing, append([]account{}, m.w.accounts...)
	}
	// Like Bee, which knows no Hive address until a device is linked.
	if m.w.binding == "unpaired" {
		o.Hive = ""
	}
	if m.w.binding != "unpaired" {
		o.Device = &device{ID: "dev_mock", Name: "MacBook", OwnerEmail: "a.chen@gmail.com"}
	}
	for _, a := range m.w.accounts {
		o.Sources = append(o.Sources, source{Name: a.Platform, Platform: a.Platform})
	}
	return o
}

func (m *mock) platform(name string) (platformState, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var p platformState
	if !slices.ContainsFunc(m.w.accounts, func(a account) bool { return a.Platform == name }) {
		return p, false
	}
	state := m.w.state[name]
	p.Sharing.State, p.Sharing.Reason = state[0], state[1]
	p.Supply.Platform, p.Supply.Paused, p.Supply.Reasons = name, m.w.paused[name], []string{}
	if state[1] != "" {
		p.Supply.Reasons = append(p.Supply.Reasons, state[1])
	}
	if m.w.paused[name] {
		p.Supply.Reasons = append(p.Supply.Reasons, "manually_paused")
		if state[0] == "sharing" {
			p.Sharing.State, p.Sharing.Reason = "paused", "manually_paused"
		}
	}
	p.Supply.Ready = len(p.Supply.Reasons) == 0
	p.Capabilities.Status, p.Capabilities.Models, p.Capabilities.ObservedAt = "ready", []string{}, time.Now().Add(-2*time.Minute).UTC()
	for _, a := range m.w.accounts {
		if a.Platform == name {
			p.Capabilities.Plan = a.Plan
		}
	}
	p.Capabilities.Windows = m.w.quota[name]
	if state[0] == "syncing" {
		p.Capabilities.Status, p.Capabilities.Windows = "unknown", []window{}
	}
	p.Supply.Notice = m.w.notice[name]
	supply := beewire.PlatformSupply{Platform: name, Paused: p.Supply.Paused, Ready: p.Supply.Ready, Reasons: p.Supply.Reasons, Notice: p.Supply.Notice}
	var windows []beewire.QuotaWindow
	for _, w := range p.Capabilities.Windows {
		windows = append(windows, beewire.QuotaWindow(w))
	}
	p.Status = beewire.SupplyStatusOf(supply, windows, time.Now())
	if why := m.w.unsubmitted[name]; why != nil && p.Status.ID == "expired" {
		// A pause stands beside the missing credential, as in a real Bee.
		rest := supply
		rest.Reasons = slices.DeleteFunc(slices.Clone(rest.Reasons), func(reason string) bool { return reason == state[1] })
		if behind := beewire.SupplyStatusOf(rest, windows, time.Now()); behind.ID == "paused" {
			p.Status = behind
		} else {
			p.Status = beewire.SupplyStatus{ID: "unsubmitted", Label: "Unsubmitted", Severity: beewire.SeverityWarning, Reason: why.Code}
			p.SubmissionProblem = why
		}
	}
	return p, true
}

const accountsUnavailable = "this Bee was started from the command line; choose accounts with bee setup"

// desktop answers as a Bee run from the command line does when the scenario
// is one, and reports whether the request may go on.
func (m *mock) desktop(w http.ResponseWriter, code, message string) bool {
	m.mu.Lock()
	mode := m.w.mode
	m.mu.Unlock()
	if mode != "desktop" {
		refuse(w, 409, code, message)
		return false
	}
	return true
}

var loopbackProxy = regexp.MustCompile(`^http://(127\.0\.0\.1|\[::1\]):[0-9]{1,5}$`)

// network is GET /v1/network as a Bee of this scenario's mode answers it.
func (m *mock) network() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	editable := m.w.mode == "desktop"
	source := ""
	if m.w.proxy != "" {
		source = "desktop"
	}
	return map[string]any{
		"connect_proxy": m.w.proxy, "active_proxy": m.w.activeProxy, "source": source, "hive_via_proxy": !m.w.hiveDirect,
		"editable": editable, "env_override": false,
		"restart_required": editable && (m.w.proxy != m.w.activeProxy || (m.w.proxy != "" && !m.w.hiveDirect) != (m.w.activeProxy != "" && !m.w.activeHiveDirect)),
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func refuse(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": problem{code, message}})
}

// finishAuthorize ends a pending sign-in as the scenario says: a new account
// is added, or the one signed in again shares again.
func (m *mock) finishAuthorize(a *authorization) {
	m.mu.Lock()
	if m.authorizing != a || a.Status != "pending" {
		m.mu.Unlock()
		return
	}
	email, plan, fingerprint := "h.lin@gmail.com", map[string]string{"openai": "pro", "claude": "max", "google": "ultra"}[a.Platform], "9e7d5a31"+strings.Repeat("0", 56)
	switch {
	case m.w.authorizeWith == "other" && a.AccountID != "":
		code := "BEE-OAUTH-OTHER-ACCOUNT"
		if a.Platform == "google" {
			code = "BEE-ANTIGRAVITY-OTHER-ACCOUNT"
		}
		a.Status, a.Problem = "failed", &problem{code, "mock: the browser signed in to a different account"}
	case a.AccountID != "":
		// The same account: it keeps its id, and Bee keeps its sign-in now.
		i := slices.IndexFunc(m.w.accounts, func(x account) bool { return x.ID == a.AccountID })
		if i >= 0 {
			email, plan, fingerprint = m.w.accounts[i].Email, m.w.accounts[i].Plan, m.w.accounts[i].Fingerprint
			m.w.accounts[i].Source = "oauth"
		}
		a.Status = "completed"
		m.w.state[a.Platform] = [2]string{"syncing", "capabilities_unknown"}
	default:
		record := account{ID: fmt.Sprintf("acc_%s%d", a.Platform, time.Now().Unix()), Platform: a.Platform, Source: "oauth", Email: email, Plan: plan, Fingerprint: fingerprint, AddedAt: time.Now().UTC()}
		m.w.accounts = append(m.w.accounts, record)
		a.Status, a.AccountID = "completed", record.ID
		m.w.state[a.Platform] = [2]string{"syncing", "capabilities_unknown"}
	}
	if a.Status == "completed" {
		a.Email, a.Plan, a.Fingerprint = email, plan, fingerprint
		platform := a.Platform
		go func() {
			time.Sleep(3 * time.Second)
			m.mu.Lock()
			m.w.state[platform] = [2]string{"sharing", ""}
			m.mu.Unlock()
			m.publish("supply")
		}()
	}
	m.mu.Unlock()
	m.publish("authorize")
	m.publish("accounts")
}

func (m *mock) handler() http.Handler {
	mux := http.NewServeMux()
	m.apiKeyRoutes(mux)
	mux.HandleFunc("GET /v1/overview", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, m.overview()) })
	mux.HandleFunc("GET /v1/platforms/{platform}", func(w http.ResponseWriter, r *http.Request) {
		if p, ok := m.platform(r.PathValue("platform")); ok {
			writeJSON(w, 200, p)
			return
		}
		refuse(w, 404, "unknown_platform", "no account on this platform in the mock")
	})
	mux.HandleFunc("PUT /v1/platforms/{platform}/supply", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Paused *bool `json:"paused"`
		}
		if json.NewDecoder(r.Body).Decode(&input) != nil || input.Paused == nil {
			refuse(w, 400, "invalid_request", `body must be {"paused": true|false}`)
			return
		}
		time.Sleep(400 * time.Millisecond)
		m.mu.Lock()
		if m.w.failOps {
			m.mu.Unlock()
			refuse(w, 502, "supply_unconfirmed", "mock: Hive did not answer")
			return
		}
		m.w.paused[r.PathValue("platform")] = *input.Paused
		m.mu.Unlock()
		p, _ := m.platform(r.PathValue("platform"))
		m.publish("supply")
		writeJSON(w, 200, p.Supply)
	})
	mux.HandleFunc("POST /v1/pairing", func(w http.ResponseWriter, r *http.Request) {
		if !m.desktop(w, "pairing_unavailable", "this Bee was started from the command line; pair it with bee login") {
			return
		}
		var input struct {
			Hive     string            `json:"hive"`
			Name     string            `json:"name"`
			Accounts map[string]string `json:"accounts"`
		}
		json.NewDecoder(r.Body).Decode(&input)
		m.mu.Lock()
		outcome := m.w.pairWith
		// A paired device releases every account from its TokHive account first.
		if m.w.binding == "paired" && len(m.w.accounts) > 0 {
			for _, a := range m.w.accounts {
				if c := input.Accounts[a.ID]; c != "carry" && c != "remove" {
					m.mu.Unlock()
					refuse(w, 409, "accounts_unhandled", `say for every account whether to "carry" it to the new TokHive account or "remove" it`)
					return
				}
			}
			if m.w.failOps {
				m.mu.Unlock()
				time.Sleep(time.Second)
				refuse(w, 502, "release_unconfirmed", m.w.accounts[0].Platform+": mock: Hive did not confirm the release")
				return
			}
			m.w.accounts = slices.DeleteFunc(m.w.accounts, func(a account) bool { return input.Accounts[a.ID] == "remove" })
			defer m.publish("accounts")
		}
		m.mu.Unlock()
		if outcome == "unreachable" {
			time.Sleep(time.Second)
			refuse(w, 502, "BEE-HIVE-UNREACHABLE", "mock: cannot reach Hive")
			return
		}
		lifetime := 10 * time.Minute
		if outcome == "expire" {
			lifetime = 15 * time.Second
		}
		p := &pairing{Status: "pending", UserCode: "ABCD-EFGH", VerificationURL: "https://console.tokhive.ai/devices/pair?code=ABCD-EFGH", ExpiresAt: time.Now().Add(lifetime).UTC()}
		m.mu.Lock()
		m.pairing = p
		m.mu.Unlock()
		m.publish("pairing")
		if outcome == "expire" {
			time.AfterFunc(lifetime, func() {
				m.mu.Lock()
				if m.pairing == p {
					m.pairing = &pairing{Status: "expired", Problem: &problem{"pairing_expired", "the code expired before it was confirmed"}}
				}
				m.mu.Unlock()
				m.publish("pairing")
			})
			writeJSON(w, 200, p)
			return
		}
		// The person confirms in the browser a few seconds later.
		time.AfterFunc(5*time.Second, func() {
			m.mu.Lock()
			if m.pairing == p {
				m.pairing = &pairing{Status: "completed"}
				m.w.binding, m.w.connection = "paired", "connected"
			}
			m.mu.Unlock()
			m.publish("binding")
		})
		writeJSON(w, 200, p)
	})
	mux.HandleFunc("GET /v1/pairing", func(w http.ResponseWriter, r *http.Request) {
		if !m.desktop(w, "pairing_unavailable", "this Bee was started from the command line; pair it with bee login") {
			return
		}
		m.mu.Lock()
		p := m.pairing
		m.mu.Unlock()
		if p == nil {
			p = &pairing{}
		}
		writeJSON(w, 200, p)
	})
	mux.HandleFunc("DELETE /v1/pairing", func(w http.ResponseWriter, r *http.Request) {
		if !m.desktop(w, "pairing_unavailable", "this Bee was started from the command line; pair it with bee login") {
			return
		}
		m.mu.Lock()
		m.pairing = &pairing{Status: "cancelled"}
		m.mu.Unlock()
		m.publish("pairing")
		writeJSON(w, 200, pairing{Status: "cancelled"})
	})
	mux.HandleFunc("GET /v1/accounts", func(w http.ResponseWriter, r *http.Request) {
		if m.desktop(w, "accounts_unavailable", accountsUnavailable) {
			writeJSON(w, 200, map[string]any{"accounts": m.overview().Accounts})
		}
	})
	mux.HandleFunc("GET /v1/platforms/{platform}/login", func(w http.ResponseWriter, r *http.Request) {
		if !m.desktop(w, "accounts_unavailable", accountsUnavailable) {
			return
		}
		time.Sleep(300 * time.Millisecond)
		m.mu.Lock()
		found, ok := m.w.logins[r.PathValue("platform")]
		m.mu.Unlock()
		if !ok {
			refuse(w, 404, "unknown_platform", "platform must be openai, claude or google")
			return
		}
		writeJSON(w, 200, found)
	})
	mux.HandleFunc("POST /v1/accounts", func(w http.ResponseWriter, r *http.Request) {
		if !m.desktop(w, "accounts_unavailable", accountsUnavailable) {
			return
		}
		var input struct{ Platform, Source, File string }
		if json.NewDecoder(r.Body).Decode(&input) != nil {
			refuse(w, 400, "invalid_request", "bad body")
			return
		}
		time.Sleep(600 * time.Millisecond)
		m.mu.Lock()
		defer m.mu.Unlock()
		if slices.ContainsFunc(m.w.accounts, func(a account) bool { return a.Platform == input.Platform }) {
			refuse(w, 409, "platform_has_account", "this version shares one account per platform; remove the current one first")
			return
		}
		a := account{ID: fmt.Sprintf("acc_%s%d", input.Platform, time.Now().Unix()), Platform: input.Platform, Source: input.Source, AddedAt: time.Now().UTC()}
		switch input.Source {
		case "local":
			found := m.w.logins[input.Platform]
			if !found.Available {
				writeJSON(w, 422, map[string]any{"error": found.Problem})
				return
			}
			a.Email, a.Plan, a.Fingerprint = found.Email, found.Plan, found.Fingerprint
		case "import":
			// The file is judged by its name: the platform's credential file
			// imports, and a name with "expired" or "scope" fails as such.
			want := map[string]string{"openai": "auth.json", "claude": ".credentials.json"}[input.Platform]
			name := filepath.Base(input.File)
			switch {
			case input.File == "":
				refuse(w, 400, "invalid_request", "file is required to import an account")
				return
			case strings.Contains(name, "expired"):
				refuse(w, 422, "import_expired", "mock: this sign-in has expired")
				return
			case strings.Contains(name, "scope"):
				refuse(w, 422, "import_scope", "mock: this sign-in lacks a required permission")
				return
			case name != want:
				refuse(w, 422, "import_invalid", "mock: not a "+want)
				return
			}
			a.Email = map[string]string{"openai": "f.import@outlook.com", "claude": "e.import@gmail.com"}[input.Platform]
			a.Plan, a.Fingerprint = "pro", "a7c3f019"+strings.Repeat("0", 56)
		default:
			refuse(w, 400, "invalid_request", `source must be "local" or "import"`)
			return
		}
		m.w.accounts = append(m.w.accounts, a)
		m.w.state[input.Platform] = [2]string{"syncing", "capabilities_unknown"}
		go func() {
			time.Sleep(3 * time.Second)
			m.mu.Lock()
			m.w.state[input.Platform] = [2]string{"sharing", ""}
			m.mu.Unlock()
			m.publish("supply")
		}()
		go m.publish("accounts")
		writeJSON(w, 201, a)
	})
	mux.HandleFunc("GET /v1/hive-accounts", func(w http.ResponseWriter, r *http.Request) {
		if !m.desktop(w, "accounts_unavailable", accountsUnavailable) {
			return
		}
		m.mu.Lock()
		found := []hiveAccount{}
		if m.w.binding == "paired" {
			for _, a := range m.w.hiveOnly {
				if !slices.ContainsFunc(m.w.accounts, func(x account) bool { return x.Platform == a.Platform }) {
					found = append(found, a)
				}
			}
		}
		m.mu.Unlock()
		writeJSON(w, 200, map[string]any{"accounts": found})
	})
	mux.HandleFunc("DELETE /v1/hive-accounts/{platform}", func(w http.ResponseWriter, r *http.Request) {
		if !m.desktop(w, "accounts_unavailable", accountsUnavailable) {
			return
		}
		time.Sleep(600 * time.Millisecond)
		platform := r.PathValue("platform")
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.w.failOps {
			refuse(w, 502, "removal_unconfirmed", "mock: Hive did not confirm the release")
			return
		}
		if slices.ContainsFunc(m.w.accounts, func(a account) bool { return a.Platform == platform }) {
			refuse(w, 409, "platform_has_account", "this computer shares an account on this platform; remove it instead")
			return
		}
		m.w.hiveOnly = slices.DeleteFunc(m.w.hiveOnly, func(a hiveAccount) bool { return a.Platform == platform })
		writeJSON(w, 200, map[string]string{"released": platform})
	})
	mux.HandleFunc("DELETE /v1/accounts/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !m.desktop(w, "accounts_unavailable", accountsUnavailable) {
			return
		}
		time.Sleep(600 * time.Millisecond)
		m.mu.Lock()
		if m.w.failOps {
			m.mu.Unlock()
			refuse(w, 502, "pause_unconfirmed", "mock: Hive did not confirm the pause")
			return
		}
		i := slices.IndexFunc(m.w.accounts, func(a account) bool { return a.ID == r.PathValue("id") })
		if i >= 0 {
			m.w.accounts = slices.Delete(m.w.accounts, i, i+1)
		}
		m.mu.Unlock()
		if i < 0 {
			refuse(w, 404, "not_found", "no account with this id")
			return
		}
		m.publish("accounts")
		writeJSON(w, 200, map[string]string{"removed": r.PathValue("id")})
	})
	mux.HandleFunc("POST /v1/accounts/{id}/confirm", func(w http.ResponseWriter, r *http.Request) {
		if !m.desktop(w, "accounts_unavailable", accountsUnavailable) {
			return
		}
		time.Sleep(600 * time.Millisecond)
		m.mu.Lock()
		defer m.mu.Unlock()
		i := slices.IndexFunc(m.w.accounts, func(a account) bool { return a.ID == r.PathValue("id") })
		switch {
		case i < 0:
			refuse(w, 404, "not_found", "no account with this id")
			return
		case m.w.failOps:
			refuse(w, 502, "confirmation_unconfirmed", "mock: Hive did not confirm the switch")
			return
		}
		a := &m.w.accounts[i]
		if !strings.HasSuffix(m.w.state[a.Platform][1], "_confirmation_required") {
			refuse(w, 409, "no_pending_switch", "Hive is not waiting for an account switch on this platform")
			return
		}
		found := m.w.logins[a.Platform]
		a.Email, a.Plan, a.Fingerprint = found.Email, found.Plan, found.Fingerprint
		m.w.state[a.Platform] = [2]string{"syncing", "capabilities_unknown"}
		platform := a.Platform
		go func() {
			time.Sleep(3 * time.Second)
			m.mu.Lock()
			m.w.state[platform] = [2]string{"sharing", ""}
			m.mu.Unlock()
			m.publish("supply")
		}()
		go m.publish("accounts")
		writeJSON(w, 200, map[string]any{"platform": platform, "status": "confirmed", "account_fingerprint": found.Fingerprint})
	})
	mux.HandleFunc("POST /v1/platforms/{platform}/authorize", func(w http.ResponseWriter, r *http.Request) {
		if !m.desktop(w, "accounts_unavailable", accountsUnavailable) {
			return
		}
		var input struct {
			AccountID string `json:"account_id"`
		}
		json.NewDecoder(r.Body).Decode(&input)
		platform := r.PathValue("platform")
		link, ok := map[string]string{
			"openai": "https://auth.openai.com/oauth/authorize?mock=1",
			"claude": "https://claude.com/cai/oauth/authorize?mock=1",
			"google": "http://localhost:51121/mock-google-sign-in",
		}[platform]
		if !ok {
			refuse(w, 404, "unknown_platform", "platform must be openai, claude or google")
			return
		}
		time.Sleep(300 * time.Millisecond)
		m.mu.Lock()
		has := slices.ContainsFunc(m.w.accounts, func(a account) bool {
			return a.Platform == platform && (input.AccountID == "" || a.ID == input.AccountID)
		})
		if input.AccountID == "" && has {
			m.mu.Unlock()
			refuse(w, 409, "platform_has_account", "this version shares one account per platform; sign the current one in again, or remove it first")
			return
		}
		if input.AccountID != "" && !has {
			m.mu.Unlock()
			refuse(w, 404, "not_found", "no "+platform+" account with this id")
			return
		}
		a := &authorization{ID: fmt.Sprintf("auth_%d", time.Now().UnixNano()), Platform: platform, Status: "pending", AccountID: input.AccountID,
			URL: link, ExpiresAt: time.Now().Add(10 * time.Minute).UTC(), Manual: m.w.authorizeWith == "manual"}
		if platform == "claude" {
			a.CodeURL = "https://claude.com/cai/oauth/authorize?mock=1&redirect_uri=https%3A%2F%2Fplatform.claude.com%2Foauth%2Fcode%2Fcallback"
		}
		m.authorizing = a
		with := m.w.authorizeWith
		snapshot := *a
		m.mu.Unlock()
		m.publish("authorize")
		if with != "manual" {
			// The person signs in in the browser a few seconds later.
			time.AfterFunc(6*time.Second, func() { m.finishAuthorize(a) })
		}
		writeJSON(w, 200, snapshot)
	})
	mux.HandleFunc("GET /v1/platforms/{platform}/authorize/{id}", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		a := m.authorizing
		var snapshot authorization
		if a != nil {
			snapshot = *a
		}
		m.mu.Unlock()
		if a == nil || a.ID != r.PathValue("id") {
			refuse(w, 404, "not_found", "no such authorization; start a new one")
			return
		}
		writeJSON(w, 200, snapshot)
	})
	mux.HandleFunc("POST /v1/platforms/{platform}/authorize/{id}/code", func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Code string }
		if json.NewDecoder(r.Body).Decode(&input) != nil || input.Code == "" {
			refuse(w, 400, "invalid_request", `body must be {"code": "..."}`)
			return
		}
		m.mu.Lock()
		a := m.authorizing
		m.mu.Unlock()
		if a == nil || a.ID != r.PathValue("id") {
			refuse(w, 404, "not_found", "no such authorization; start a new one")
			return
		}
		if a.Status != "pending" {
			refuse(w, 409, "authorize_finished", "this authorization has already ended")
			return
		}
		// The address the browser ended on carries code=, and Claude's page
		// shows code#state; nothing else is a reply.
		if !strings.Contains(input.Code, "code=") && !(a.Platform == "claude" && strings.Contains(input.Code, "#")) {
			code := "BEE-OAUTH-LOGIN"
			if a.Platform == "google" {
				code = "BEE-ANTIGRAVITY-LOGIN"
			}
			refuse(w, 422, code, "mock: what was pasted is neither the address nor an authorization code")
			return
		}
		m.finishAuthorize(a)
		m.mu.Lock()
		snapshot := *a
		m.mu.Unlock()
		writeJSON(w, 200, snapshot)
	})
	mux.HandleFunc("DELETE /v1/platforms/{platform}/authorize/{id}", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		a := m.authorizing
		if a != nil && a.ID == r.PathValue("id") && a.Status == "pending" {
			a.Status = "cancelled"
		}
		var snapshot authorization
		if a != nil {
			snapshot = *a
		}
		m.mu.Unlock()
		if a == nil || a.ID != r.PathValue("id") {
			refuse(w, 404, "not_found", "no such authorization; start a new one")
			return
		}
		m.publish("authorize")
		writeJSON(w, 200, snapshot)
	})
	// The real catalog, so the window shows Bee's own words.
	mux.HandleFunc("GET /v1/network", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, m.network()) })
	mux.HandleFunc("PUT /v1/network", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ConnectProxy *string `json:"connect_proxy"`
			HiveViaProxy *bool   `json:"hive_via_proxy"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil || in.ConnectProxy == nil {
			refuse(w, 400, "invalid_request", `body must be {"connect_proxy": "http://127.0.0.1:7890", "hive_via_proxy": true}, or an empty string for no proxy`)
			return
		}
		if !m.desktop(w, "network_unavailable", "this Bee was started from the command line; set connect_proxy with bee setup") {
			return
		}
		if *in.ConnectProxy != "" && !loopbackProxy.MatchString(*in.ConnectProxy) {
			refuse(w, 400, "invalid_proxy", "the proxy must be an unauthenticated HTTP proxy at a loopback IP address and port")
			return
		}
		m.mu.Lock()
		m.w.proxy = *in.ConnectProxy
		if in.HiveViaProxy != nil {
			m.w.hiveDirect = !*in.HiveViaProxy
		}
		if m.w.proxy == "" {
			m.w.hiveDirect = false
		}
		m.mu.Unlock()
		writeJSON(w, 200, m.network())
	})
	// Port 1 has nobody listening, port 9 refuses and port 8 refuses Hive;
	// anything else works.
	mux.HandleFunc("POST /v1/network/check", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ConnectProxy *string `json:"connect_proxy"`
			HiveViaProxy bool    `json:"hive_via_proxy"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil || in.ConnectProxy == nil {
			refuse(w, 400, "invalid_request", `body must be {"connect_proxy": "http://127.0.0.1:7890", "hive_via_proxy": true}, or an empty string to try without a proxy`)
			return
		}
		if *in.ConnectProxy != "" && !loopbackProxy.MatchString(*in.ConnectProxy) {
			refuse(w, 400, "invalid_proxy", "the proxy must be an unauthenticated HTTP proxy at a loopback IP address and port")
			return
		}
		// Port 8 reaches the official service but not Hive.
		result := map[string]any{"ok": true, "target": "chatgpt.com:443"}
		hive := map[string]any{"ok": true, "target": "tokhive.com:443"}
		switch {
		case strings.HasSuffix(*in.ConnectProxy, ":1"):
			result, hive = map[string]any{"ok": false, "target": "chatgpt.com:443", "problem": problem{"proxy_unreachable", "nothing answers at the proxy's address"}}, nil
		case strings.HasSuffix(*in.ConnectProxy, ":9"):
			result = map[string]any{"ok": false, "target": "chatgpt.com:443", "problem": problem{"proxy_refused", "the proxy answered, but would not open a connection"}}
			hive = map[string]any{"ok": false, "target": "tokhive.com:443", "problem": problem{"hive_refused", "the proxy would not open a connection to Hive"}}
		case strings.HasSuffix(*in.ConnectProxy, ":8"):
			hive = map[string]any{"ok": false, "target": "tokhive.com:443", "problem": problem{"hive_refused", "the proxy would not open a connection to Hive"}}
		}
		if hive != nil && *in.ConnectProxy != "" && in.HiveViaProxy {
			result["hive"] = hive
		}
		writeJSON(w, 200, result)
	})
	mux.HandleFunc("GET /v1/review", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.w.binding != "paired" {
			writeJSON(w, 200, map[string]any{"problem": problem{"not_paired", "this Bee is not paired"}, "available": false, "executors": []any{}, "running": []any{}, "concurrency": 0})
			return
		}
		writeJSON(w, 200, m.w.review)
	})
	mux.HandleFunc("PUT /v1/review", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Enabled *bool `json:"enabled"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil || in.Enabled == nil {
			refuse(w, 400, "invalid_request", `body must be {"enabled": true} or {"enabled": false}`)
			return
		}
		m.mu.Lock()
		if m.w.binding != "paired" {
			m.mu.Unlock()
			refuse(w, 409, "not_paired", "this Bee is not paired")
			return
		}
		if m.w.failOps {
			m.mu.Unlock()
			refuse(w, 502, "review_unconfirmed", "Hive did not confirm the change")
			return
		}
		m.w.review.Enabled = *in.Enabled
		answer := m.w.review
		m.mu.Unlock()
		m.publish("review")
		writeJSON(w, 200, answer)
	})
	mux.HandleFunc("GET /v1/stats/{kind}", m.stats)
	mux.HandleFunc("GET /v1/explanations", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, bee.ExplanationCatalog())
	})
	mux.HandleFunc("GET /v1/diagnostics", func(w http.ResponseWriter, r *http.Request) {
		o := m.overview()
		if o.Device != nil {
			o.Device.OwnerEmail = "a***@gmail.com"
		}
		for i := range o.Accounts {
			o.Accounts[i].Email = o.Accounts[i].Email[:1] + "***"
		}
		writeJSON(w, 200, map[string]any{"generated_at": time.Now().UTC(), "mock": true, "overview": o, "checks": []any{}})
	})
	mux.HandleFunc("GET /v1/events", func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		ch := make(chan string, 16)
		m.mu.Lock()
		m.subs[ch] = struct{}{}
		m.mu.Unlock()
		defer func() { m.mu.Lock(); delete(m.subs, ch); m.mu.Unlock() }()
		w.Header().Set("Content-Type", "text/event-stream")
		raw, _ := json.Marshal(m.overview())
		fmt.Fprintf(w, "event: overview\ndata: %s\n\n", raw)
		flusher.Flush()
		keepalive := time.NewTicker(15 * time.Second)
		defer keepalive.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-keepalive.C:
				io.WriteString(w, ": keepalive\n\n")
			case name := <-ch:
				fmt.Fprintf(w, "event: %s\ndata: {}\n\n", name)
			}
			flusher.Flush()
		}
	})
	// Development only: switch scenario while running.
	mux.HandleFunc("POST /mock/scenario", func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Name string }
		json.NewDecoder(r.Body).Decode(&input)
		if err := m.set(input.Name); err != nil {
			refuse(w, 400, "unknown_scenario", err.Error())
			return
		}
		writeJSON(w, 200, map[string]string{"scenario": input.Name})
	})
	return mux
}

func controlClient(path string) *http.Client {
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialControl(ctx, path)
	}}}
}

func main() {
	config := flag.String("config", "", "device configuration path whose control socket to serve (required)")
	scenario := flag.String("scenario", "sharing", "scenario to start with")
	switchTo := flag.String("switch", "", "tell the mock serving -config to switch to this scenario, then exit")
	list := flag.Bool("list", false, "list scenarios")
	verbose := flag.Bool("v", false, "log every request")
	flag.Parse()
	if *list {
		fmt.Println(strings.Join(scenarioNames(), "\n"))
		return
	}
	if *config == "" {
		log.Fatal("-config is required")
	}
	path := controlPath(*config)
	if *switchTo != "" {
		body, _ := json.Marshal(map[string]string{"name": *switchTo})
		res, err := controlClient(path).Post("http://bee/mock/scenario", "application/json", bytes.NewReader(body))
		if err != nil {
			log.Fatal(err)
		}
		raw, _ := io.ReadAll(res.Body)
		fmt.Println(strings.TrimSpace(string(raw)))
		if res.StatusCode != 200 {
			os.Exit(1)
		}
		return
	}
	m := &mock{subs: map[chan string]struct{}{}}
	if err := m.set(*scenario); err != nil {
		log.Fatal(err)
	}
	listener, err := listenControl(path)
	if err != nil {
		log.Fatal(err)
	}
	handler := m.handler()
	if *verbose {
		inner := handler
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.Printf("%s %s", r.Method, r.URL.Path)
			inner.ServeHTTP(w, r)
		})
	}
	server := &http.Server{Handler: handler}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		server.Close()
	}()
	log.Printf("mock Bee serving %s; scenarios: %s", path, strings.Join(scenarioNames(), ", "))
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	removeControl(path)
}
