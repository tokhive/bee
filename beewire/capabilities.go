package beewire

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

const CapabilityUsageInterval = 5 * time.Minute
const CapabilityMetadataInterval = 5 * time.Hour
const CapabilityLifetime = CapabilityUsageInterval + time.Minute

func CapabilityLifetimeFor(platform string) time.Duration {
	return CapabilityLifetime
}

type QuotaWindow struct {
	Scope       string    `json:"scope,omitempty"`
	Seconds     int       `json:"seconds"`
	UsedPercent *int      `json:"used_percent"`
	ResetAt     time.Time `json:"reset_at"`
}

type Capabilities struct {
	Sequence           int64         `json:"sequence"`
	ObservedAt         time.Time     `json:"observed_at"`
	Status             string        `json:"status"`
	Plan               string        `json:"plan,omitempty"`
	Models             []string      `json:"models"`
	MetadataObservedAt time.Time     `json:"metadata_observed_at,omitzero"`
	Windows            []QuotaWindow `json:"windows"`
	RetryAt            *time.Time    `json:"retry_at,omitempty"`

	// ClientVersion is the official client release the account runs (Codex
	// for OpenAI, Claude Code for Claude), and the one Hive sends this
	// account's requests as. Only a ready report carries it; it is metadata,
	// reported and reused with the models.
	ClientVersion string `json:"client_version,omitempty"`

	// ClientBuild, for a Google account, is the build of the Antigravity CLI
	// release in ClientVersion: the changelist its User-Agent names (cl=),
	// read with the release off the agy on the Provider's machine. A Google
	// report carries both or neither (ValidClientBuild).
	ClientBuild string `json:"client_build,omitempty"`

	// ClientPlatform, for an OpenAI account, is the platform part of the
	// User-Agent a Codex on the Provider's machine writes, such as
	// "(Mac OS 27.2.1; arm64) unknown": the machine Bee's own requests for
	// the account (capability queries, sign-in, refresh) already name. Hive
	// sends the account's relayed requests with it, so the upstream sees the
	// account used from one machine. Only a ready report carries it; it is
	// metadata, reported and reused with the models. Hive uses it only in a
	// shape a Codex writes.
	ClientPlatform string `json:"client_platform,omitempty"`

	// Credits is the paid balance an OpenAI account holds beside its
	// subscription, which the upstream may draw on once the subscription
	// quota runs out. Only a ready OpenAI report carries it. While the balance
	// can still be drawn on, an exhausted quota window does not stop the
	// account being scheduled.
	Credits *Credits `json:"credits,omitempty"`

	// ThinkingLevels, for a Google account, names the thinking levels the
	// upstream lists each model under: the model gemini-4-argon with levels
	// low and high is listed as gemini-4-argon-low and gemini-4-argon-high.
	// It comes from the listing's own declaration (supportedThinkingLevels),
	// so a level Hive has no name for is still found. A report without it is
	// read by the level names Hive knows.
	ThinkingLevels map[string][]string `json:"thinking_levels,omitempty"`

	// ModelEnums, for a Google account, is the upstream's enum for each
	// model it lists (MODEL_PLACEHOLDER_M532 for gemini-4-neon-high), which
	// the Antigravity CLI names in its request labels and Hive names the same
	// way. A model without one is sent without it.
	ModelEnums map[string]string `json:"model_enums,omitempty"`

	// Notice, on a Google report that is not ready, is what Google asked of
	// the account's owner while refusing Bee's own query of the account: to
	// verify it, or to appeal its suspension. Hive keeps it with the snapshot
	// and shows it as it shows one from a refused request, so the Provider
	// learns of it before any request reaches the account; the next report
	// replaces it.
	Notice *SupplyNotice `json:"notice,omitempty"`
}

// Credits is what the usage report says about an account's paid balance.
type Credits struct {
	HasCredits     bool `json:"has_credits"`
	Unlimited      bool `json:"unlimited"`
	OverageReached bool `json:"overage_limit_reached"`
}

// Spendable reports whether the upstream can still draw on the balance: there
// is one, or it is unlimited, and its overage limit has not been reached.
func (c *Credits) Spendable() bool {
	return c != nil && (c.HasCredits || c.Unlimited) && !c.OverageReached
}

type CapabilityReport struct {
	Capabilities
	ReuseMetadata      bool   `json:"reuse_metadata,omitempty"`
	Lease              string `json:"lease"`
	AccountGeneration  int64  `json:"account_generation"`
	AccountFingerprint string `json:"account_fingerprint"`
	CredentialRevision string `json:"credential_revision"`
}

func (r CapabilityReport) MarshalJSON() ([]byte, error) {
	type report CapabilityReport
	if !r.ReuseMetadata {
		return json.Marshal(report(r))
	}
	return json.Marshal(struct {
		report
		Models []string `json:"models,omitempty"`
	}{report: report(r), Models: r.Models})
}

var capabilityModelID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`)

// thinkingSuffix is a thinking level as an upstream names it in a model ID.
var thinkingSuffix = regexp.MustCompile(`^[a-z0-9]{1,16}$`)

// validThinkingLevels checks a report's thinking levels: a ready Google
// report only, at most one entry per listed model, each level a short name,
// and every model-level name among the listed models.
func validThinkingLevels(platform, status string, levels map[string][]string, listed map[string]bool) bool {
	if len(levels) == 0 {
		return true
	}
	if platform != GooglePlatform || status != "ready" || len(levels) > maxCapabilityModels(platform) {
		return false
	}
	for model, suffixes := range levels {
		if !capabilityModelID.MatchString(model) || len(suffixes) == 0 || len(suffixes) > 8 {
			return false
		}
		seen := map[string]bool{}
		for _, suffix := range suffixes {
			if !thinkingSuffix.MatchString(suffix) || seen[suffix] || !listed[model+"-"+suffix] {
				return false
			}
			seen[suffix] = true
		}
	}
	return true
}

// modelEnum is a model enum as Antigravity's listing names it.
var modelEnum = regexp.MustCompile(`^MODEL_[A-Z0-9_]{1,64}$`)

// ValidModelEnum reports whether enum is a model enum fit to send in a label.
func ValidModelEnum(enum string) bool { return modelEnum.MatchString(enum) }

// validModelEnums checks a report's model enums: a ready Google report only,
// each for a listed model and well formed.
func validModelEnums(platform, status string, enums map[string]string, listed map[string]bool) bool {
	if len(enums) == 0 {
		return true
	}
	if platform != GooglePlatform || status != "ready" || len(enums) > maxCapabilityModels(platform) {
		return false
	}
	for model, enum := range enums {
		if !listed[model] || !ValidModelEnum(enum) {
			return false
		}
	}
	return true
}

var clientVersion = regexp.MustCompile(`^[0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,6}(-[0-9A-Za-z.]{1,32})?$`)

// ValidClientVersion reports whether version is an official client release
// number, such as 0.161.0, 2.1.303 or 0.163.0-alpha.2, fit to send as a header.
func ValidClientVersion(version string) bool { return clientVersion.MatchString(version) }

// clientPlatform is the shape of a Codex User-Agent's platform part: the
// system, its version and the architecture in parentheses, then the terminal
// token, which Codex writes without spaces or parentheses.
var clientPlatform = regexp.MustCompile(`^\([^()]{1,100}\) [^() ]{1,64}$`)

// ValidClientPlatform reports whether platform has the shape of a Codex
// User-Agent's platform part, in printable ASCII, fit to send in a header.
func ValidClientPlatform(platform string) bool {
	for i := 0; i < len(platform); i++ {
		if platform[i] < ' ' || platform[i] > '~' {
			return false
		}
	}
	return clientPlatform.MatchString(platform)
}

// ValidCodexClientVersion is ValidClientVersion, kept for callers that
// predate Claude reporting a release.
func ValidCodexClientVersion(version string) bool { return ValidClientVersion(version) }

// Claude's plans follow the names Anthropic sells since 2026-10-30: Free, Pro,
// Max (formerly Max 5x), Ultra (formerly Max 20x), Team and Enterprise.
//
// Google's are the tiers Antigravity reports for a personal account: no paid
// tier, Google AI Pro and Google AI Ultra.
var subscriptionPlans = map[string][]string{
	"openai":       {"free", "go", "plus", "pro", "prolite", "promax", "team", "business", "enterprise", "edu"},
	"claude":       {"free", "pro", "max", "ultra", "team", "enterprise"},
	GooglePlatform: {"free", "pro", "ultra"},
}

// SubscriptionPlans lists the plans a ready capability report may name for a
// platform. An OpenAI report may also omit its plan; that is not a plan.
func SubscriptionPlans(platform string) []string {
	return append([]string(nil), subscriptionPlans[platform]...)
}

// openAISingleWindow is the one quota window an OpenAI plan may report alone:
// the Pro tiers (pro, prolite, promax) have only the weekly window, Free and Go
// only a 30-day one. Every other plan reports both the five-hour and the weekly
// window.
var openAISingleWindow = map[string]int{"pro": 604800, "prolite": 604800, "promax": 604800, "free": 2592000, "go": 2592000}

// OpenAISingleWindow returns the length in seconds of the only quota window an
// OpenAI plan reports, or 0 when the plan reports two windows.
func OpenAISingleWindow(plan string) int { return openAISingleWindow[plan] }

// ClaudeWeeklyOnly reports whether a Claude plan may report its general
// seven-day window without the five-hour one. Ultra has no five-hour limit,
// so its usage response leaves five_hour null; every other Claude plan
// reports both.
func ClaudeWeeklyOnly(plan string) bool { return plan == "ultra" }

// KnownPlan reports whether plan is one SubscriptionPlans lists for platform.
func KnownPlan(platform, plan string) bool {
	for _, known := range subscriptionPlans[platform] {
		if known == plan {
			return true
		}
	}
	return false
}

func (c Capabilities) Valid(now time.Time) bool {
	return c.ValidFor("openai", now)
}

// maxCapabilityModels bounds a report's model list. Antigravity lists a model
// once per thinking level, so a Google account names several times as many.
func maxCapabilityModels(platform string) int {
	if platform == GooglePlatform {
		return 128
	}
	return 32
}

func (c Capabilities) ValidFor(platform string, now time.Time) bool {
	if platform != "openai" && platform != "claude" && platform != GooglePlatform {
		return false
	}
	if c.Sequence < 1 || c.ObservedAt.After(now.Add(5*time.Second)) || !now.Before(c.ObservedAt.Add(CapabilityLifetimeFor(platform))) || len(c.Models) > maxCapabilityModels(platform) {
		return false
	}
	if c.ClientVersion != "" && (c.Status != "ready" || !ValidClientVersion(c.ClientVersion)) {
		return false
	}
	if c.Credits != nil && (c.Status != "ready" || platform != "openai") {
		return false
	}
	if c.ClientPlatform != "" && (c.Status != "ready" || platform != "openai" || !ValidClientPlatform(c.ClientPlatform)) {
		return false
	}
	if c.ClientBuild != "" && (c.Status != "ready" || platform != GooglePlatform || !ValidClientBuild(c.ClientBuild)) {
		return false
	}
	// A notice is what Google asked while refusing the query, so only a
	// Google report that is not ready carries one, and only one Hive can show.
	if c.Notice != nil && (platform != GooglePlatform || c.Status == "ready" || !c.Notice.Valid()) {
		return false
	}
	seen := map[string]bool{}
	for _, model := range c.Models {
		if !capabilityModelID.MatchString(model) || seen[model] || platform == "claude" && ClaudeModelFamily(model) == "" {
			return false
		}
		seen[model] = true
	}
	if !validThinkingLevels(platform, c.Status, c.ThinkingLevels, seen) || !validModelEnums(platform, c.Status, c.ModelEnums, seen) {
		return false
	}
	if c.Status == "unknown" {
		return len(c.Windows) == 0 && len(c.Models) == 0 && c.RetryAt == nil && c.Plan == ""
	}
	if c.Status == "rate_limited" {
		return len(c.Windows) == 0 && len(c.Models) == 0 && c.Plan == "" && c.RetryAt != nil && c.RetryAt.After(now) && !c.RetryAt.After(now.Add(time.Hour))
	}
	if c.Status != "ready" || c.RetryAt != nil {
		return false
	}
	if !c.MetadataObservedAt.IsZero() && (c.MetadataObservedAt.After(now.Add(5*time.Second)) || !now.Before(c.MetadataObservedAt.Add(CapabilityMetadataInterval+CapabilityLifetimeFor(platform)))) {
		return false
	}
	if platform == "openai" {
		single := OpenAISingleWindow(c.Plan)
		if len(c.Windows) != 2 && !(single != 0 && len(c.Windows) == 1 && c.Windows[0].Seconds == single) {
			return false
		}
		if c.Plan != "" && !KnownPlan(platform, c.Plan) {
			return false
		}
	} else if platform == GooglePlatform {
		// Per group, the five-hour window, the weekly one, or both: a plan
		// without a paid tier is refreshed weekly only. The Gemini group's
		// windows are unscoped and the Claude group's are scoped "claude".
		// The agy release and its build come together: a release alone
		// cannot say which build to send.
		if len(c.Windows) < 1 || len(c.Windows) > 4 || !KnownPlan(platform, c.Plan) || (c.ClientVersion == "") != (c.ClientBuild == "") {
			return false
		}
	} else {
		least := 2
		if ClaudeWeeklyOnly(c.Plan) {
			least = 1
		}
		if len(c.Windows) < least || len(c.Windows) > 5 {
			return false
		}
		if !KnownPlan(platform, c.Plan) {
			return false
		}
	}
	windows := map[int]bool{}
	scopes := map[string]bool{}
	claudeWindows := map[int]bool{}
	for _, window := range c.Windows {
		modelScoped := platform == "claude" && (window.Scope == "sonnet" || window.Scope == "opus")
		if (window.Seconds != 18000 && window.Seconds != 604800 && (platform != "openai" || len(c.Windows) != 1 || window.Seconds != OpenAISingleWindow(c.Plan))) || window.UsedPercent == nil || *window.UsedPercent < 0 || *window.UsedPercent > 10000 || window.ResetAt.IsZero() || !modelScoped && !window.ResetAt.After(c.ObservedAt) || window.ResetAt.After(c.ObservedAt.Add(time.Duration(window.Seconds)*time.Second+time.Minute)) {
			return false
		}
		if window.Scope == "" {
			if windows[window.Seconds] {
				return false
			}
			windows[window.Seconds] = true
		} else if platform == GooglePlatform {
			if window.Scope != GoogleClaudeScope || claudeWindows[window.Seconds] {
				return false
			}
			claudeWindows[window.Seconds] = true
		} else {
			if platform != "claude" || window.Seconds != 604800 || scopes[window.Scope] || window.Scope != "opus" && window.Scope != "sonnet" && window.Scope != "oauth_apps" {
				return false
			}
			scopes[window.Scope] = true
		}
	}
	return platform != "claude" || windows[604800] && (windows[18000] || ClaudeWeeklyOnly(c.Plan))
}

func (c Capabilities) Reason(now time.Time, model string) string {
	return c.ReasonFor("openai", now, model)
}

func (c Capabilities) ReasonFor(platform string, now time.Time, model string) string {
	if !now.Before(c.ObservedAt.Add(CapabilityLifetimeFor(platform))) || !c.MetadataObservedAt.IsZero() && !now.Before(c.MetadataObservedAt.Add(CapabilityMetadataInterval+CapabilityLifetimeFor(platform))) {
		return ReasonCapabilitiesUnknown
	}
	if c.Status == "rate_limited" && c.RetryAt != nil && now.Before(*c.RetryAt) {
		return ReasonRateLimited
	}
	if c.Status != "ready" {
		return ReasonCapabilitiesUnknown
	}
	for _, window := range c.Windows {
		if !WindowApplies(platform, window, model) {
			continue
		}
		if window.UsedPercent == nil {
			return ReasonQuotaUnknown
		}
		if !now.Before(window.ResetAt) {
			return ReasonQuotaUnknown
		}
		// An OpenAI account out of subscription quota is served from its
		// paid credits for as long as it has any to spend.
		if *window.UsedPercent >= 100 && !(platform == "openai" && c.Credits.Spendable()) {
			return ReasonQuotaExhausted
		}
	}
	if model != "" {
		if platform == GooglePlatform {
			// The account lists upstream names, which may carry a thinking
			// level the catalog's name does not.
			if AntigravityModel(c.Models, c.ThinkingLevels, model, "") != "" {
				return ""
			}
			return ReasonModelUnavailable
		}
		for _, supported := range c.Models {
			if supported == model {
				return ""
			}
		}
		return ReasonModelUnavailable
	}
	return ""
}

// WindowApplies reports whether a quota window limits model on platform; an
// empty model asks about the account as a whole. A Claude account's opus and
// sonnet windows limit only that family. A Google account meters its Gemini
// models and its Claude models apart: each group's windows stop only that
// group's models, and the account as a whole is metered by its Gemini group.
func WindowApplies(platform string, window QuotaWindow, model string) bool {
	if window.Scope == "opus" || window.Scope == "sonnet" {
		if model == "" || ClaudeModelFamily(model) != window.Scope {
			return false
		}
	}
	if platform == GooglePlatform && (window.Scope == GoogleClaudeScope) != (model != "" && GoogleClaudeModel(model)) {
		return false
	}
	return true
}

// Unknown families require new quota mapping before discovery can expose them.
func ClaudeModelFamily(model string) string {
	for _, family := range []string{"haiku", "sonnet", "opus"} {
		if strings.HasPrefix(model, "claude-"+family+"-") && capabilityModelID.MatchString(model) {
			return family
		}
	}
	return ""
}
