package beewire

import "strings"

// Reasons Hive gives in PlatformSupply.Reasons for a platform that cannot take
// new work. Hive produces them and the Bee explains them to its provider, so
// both sides name them from this list; a reason missing here is one the Bee
// can only print raw.
const (
	ReasonManuallyPaused           = "manually_paused"
	ReasonBanned                   = "banned"
	ReasonDeviceDraining           = "device_draining"
	ReasonOffline                  = "offline"
	ReasonNotConfigured            = "not_configured"
	ReasonModelUnavailable         = "model_unavailable"
	ReasonAuthorizationUnavailable = "authorization_unavailable"
	ReasonCapabilitiesUnknown      = "capabilities_unknown"
	ReasonRateLimited              = "rate_limited"
	ReasonQuotaUnknown             = "quota_unknown"
	ReasonQuotaExhausted           = "quota_exhausted"
	ReasonPlanNotConfigured        = "plan_not_configured"
	ReasonConcurrencyFull          = "concurrency_full"
	ReasonAccountNotRegistered     = "account_not_registered"
	ReasonMarketNotOpen            = "market_not_open"
	ReasonSupplyNotEnabled         = "supply_not_enabled"
	ReasonSupplyDeviceRestricted   = "supply_device_restricted"
	ReasonAccountNotAdmitted       = "account_not_admitted"
)

// Reasons only an official key gives, in OfficialAPISupply.Reasons.
const (
	// ReasonAPIKeyNotRegistered: Hive holds no key for the Provider.
	ReasonAPIKeyNotRegistered = "api_key_not_registered"
	// ReasonAPIKeyUnverified: no Bee has read the key's model listing since
	// the key was registered or retried.
	ReasonAPIKeyUnverified = "api_key_unverified"
	// ReasonAPIKeyNoModels: the listing shows none of the selected models
	// that Hive sells and the upstream has not refused.
	ReasonAPIKeyNoModels = "api_key_no_models"
	// ReasonAPIKeyInvalid: the upstream rejected the key.
	ReasonAPIKeyInvalid = "api_key_invalid"
	// ReasonAPIKeyOutOfCredit: the upstream refused a call for lack of credit.
	ReasonAPIKeyOutOfCredit = "api_key_out_of_credit"
)

// AccountReason is the supply reason for an account status other than ready
// or not_configured, prefixed by platform: codex_ for openai, claude_ for
// claude, antigravity_ for google.
func AccountReason(platform, status string) string {
	switch platform {
	case "claude":
		return "claude_" + status
	case GooglePlatform:
		return "antigravity_" + status
	}
	return "codex_" + status
}

// AccountStatuses are the account states that surface as an AccountReason.
var AccountStatuses = []string{"source_unavailable", "confirmation_required", "authorization_rejected", "account_in_use"}

// AccountReleased is the account status of a Provider an administrator
// released an account from: the release bars that Provider from registering
// the account again, whether or not anyone else holds it. Hive reports its
// reason only to clients that ask for the detailed reasons, and the
// account_in_use one to others, which do not know it; a PlatformAccount
// carries it as account_in_use with Released set.
const AccountReleased = "account_released"

// SupplyReasons lists the legacy reasons Hive reports without reason_detail=1.
func SupplyReasons() []string {
	reasons := []string{
		ReasonManuallyPaused, ReasonBanned, ReasonDeviceDraining, ReasonOffline,
		ReasonNotConfigured, ReasonModelUnavailable, ReasonAuthorizationUnavailable,
		ReasonCapabilitiesUnknown, ReasonRateLimited, ReasonQuotaUnknown,
		ReasonQuotaExhausted, ReasonPlanNotConfigured,
		ReasonConcurrencyFull,
	}
	for _, platform := range []string{"openai", "claude"} {
		for _, status := range AccountStatuses {
			reasons = append(reasons, AccountReason(platform, status))
		}
	}
	return reasons
}

// DetailedSupplyReasons includes legacy reasons and the precise blockers available
// with reason_detail=1. SupplyReasons stays unchanged for older clients. A
// Google account's reasons are detailed ones: every Bee that has such an
// account asks for the detail.
func DetailedSupplyReasons() []string {
	reasons := append(SupplyReasons(), ReasonAccountNotRegistered, ReasonMarketNotOpen,
		ReasonSupplyNotEnabled, ReasonSupplyDeviceRestricted, ReasonAccountNotAdmitted)
	for _, status := range AccountStatuses {
		reasons = append(reasons, AccountReason(GooglePlatform, status))
	}
	for _, platform := range []string{"openai", "claude", GooglePlatform} {
		reasons = append(reasons, AccountReason(platform, AccountReleased))
	}
	return reasons
}

// ReasonExplanation says why a platform does not take work and what to do,
// and whether the provider or the market's administrator acts on it. Bee's
// terminal and Hive's device page both read it from here, so the two say the
// same thing.
type ReasonExplanation struct {
	Reason string `json:"reason"`
	Cause  string `json:"cause"`
	Fix    string `json:"fix"`
	Admin  bool   `json:"admin,omitempty"`
}

// ExplainReason explains reason for platform; ok is false for a reason this
// build does not know.
func ExplainReason(reason, platform string) (ReasonExplanation, bool) {
	e, ok := reasonExplanations[reason]
	e.Reason = reason
	e.Fix = strings.ReplaceAll(e.Fix, "PLATFORM", platform)
	return e, ok
}

var reasonExplanations = map[string]ReasonExplanation{
	AccountReason("openai", "account_in_use"): {
		Cause: "this OpenAI subscription account is registered to another Provider",
		Fix:   "use a different account, or have the Provider holding it release it: in Bee, or on the Devices page of the TokHive console; disconnecting or pausing Bee does not release account ownership",
	},
	AccountReason("claude", "account_in_use"): {
		Cause: "this Claude subscription account is registered to another Provider",
		Fix:   "use a different account, or have the Provider holding it release it: in Bee, or on the Devices page of the TokHive console; disconnecting or pausing Bee does not release account ownership",
	},
	AccountReason("openai", AccountReleased): {
		Cause: "an administrator released this OpenAI subscription account from you, which bars you from registering it again",
		Fix:   "use a different account, or contact TokHive support if you think the release was a mistake",
	},
	AccountReason("claude", AccountReleased): {
		Cause: "an administrator released this Claude subscription account from you, which bars you from registering it again",
		Fix:   "use a different account, or contact TokHive support if you think the release was a mistake",
	},
	AccountReason(GooglePlatform, AccountReleased): {
		Cause: "an administrator released this Google account from you, which bars you from registering it again",
		Fix:   "use a different account, or contact TokHive support if you think the release was a mistake",
	},
	ReasonAccountNotRegistered: {
		Cause: "Hive has no registered account for this platform",
		Fix:   "check the selected platform account in Bee and keep bee run connected to register it with Hive",
	},
	ReasonMarketNotOpen: {
		Cause: "the market has no tradable models for this platform",
		Fix:   "ask the market administrator to publish an eligible platform model",
		Admin: true,
	},
	ReasonSupplyNotEnabled: {
		Cause: "this device has no valid static supply and dynamic supply is not configured for this platform",
		Fix:   "ask the market administrator to configure supply for this device and platform",
		Admin: true,
	},
	ReasonSupplyDeviceRestricted: {
		Cause: "this owner's static platform supply is assigned to another device",
		Fix:   "ask the market administrator to check the platform's device assignment",
		Admin: true,
	},
	ReasonAccountNotAdmitted: {
		Cause: "this account is not admitted to the platform's dynamic supply",
		Fix:   "ask the market administrator to check this account's supply admission",
		Admin: true,
	},
	ReasonManuallyPaused: {
		Cause: "supply is paused on this Bee",
		Fix:   "run bee resume --platform PLATFORM when you want to take work again",
	},
	ReasonBanned: {
		Cause: "an administrator has banned this platform's supply",
		Fix:   "contact the market administrator",
		Admin: true,
	},
	ReasonDeviceDraining: {
		Cause: "this device is being replaced and finishes only work it already has",
		Fix:   "run the new Bee; it takes over once this one is drained",
	},
	ReasonOffline: {
		Cause: "Hive does not see this Bee connected",
		Fix:   "start bee run and check that it reaches Hive",
	},
	ReasonNotConfigured: {
		Cause: "no account is registered for this platform, or the market does not offer it",
		Fix:   "configure the platform's official account source in the egress configuration and restart bee run; if it is configured, ask the administrator whether the market offers this platform",
	},
	ReasonModelUnavailable: {
		Cause: "none of the market's models is available to this account",
		Fix:   "check the account's plan in the official client; if it should qualify, ask the administrator which models the market offers",
	},
	ReasonAuthorizationUnavailable: {
		Cause: "Hive holds no usable encrypted authorization from this Bee",
		Fix:   "keep bee run connected; if this persists, sign in again in the official client",
	},
	ReasonCapabilitiesUnknown: {
		Cause: "Hive has no current report of this account's models and quota",
		Fix:   "keep bee run connected with capability reporting enabled; the report arrives within a few minutes",
	},
	ReasonRateLimited: {
		Cause: "the upstream platform is rate limiting this account",
		Fix:   "wait; supply resumes after the upstream cooldown",
	},
	ReasonQuotaUnknown: {
		Cause: "this account's quota window could not be read",
		Fix:   "keep bee run connected; Bee retries the quota query",
	},
	ReasonQuotaExhausted: {
		Cause: "this account's subscription quota is used up",
		Fix:   "wait for the quota window to reset",
	},
	ReasonPlanNotConfigured: {
		Cause: "the market has no concurrency limit for this account's plan",
		Fix:   "ask the administrator to set one for the plan",
		Admin: true,
	},
	ReasonConcurrencyFull: {
		Cause: "the account is running as many requests as its plan allows",
		Fix:   "nothing to do; new work is admitted as running requests finish",
	},
	AccountReason("openai", "source_unavailable"): {
		Cause: "Bee cannot currently read the Codex sign-in",
		Fix:   "sign in again in the official Codex client; the running Bee synchronizes automatically",
	},
	AccountReason("openai", "confirmation_required"): {
		Cause: "the Codex sign-in changed to a different account",
		Fix:   "run bee account-status --platform openai, then bee confirm-account with the shown fingerprint",
	},
	AccountReason("openai", "authorization_rejected"): {
		Cause: "OpenAI rejected this account's authorization",
		Fix:   "sign in again in the official Codex client",
	},
	AccountReason("claude", "source_unavailable"): {
		Cause: "Bee cannot currently read the Claude Code sign-in",
		Fix:   "sign in again in Claude Code; the running Bee synchronizes automatically",
	},
	AccountReason("claude", "confirmation_required"): {
		Cause: "the Claude Code sign-in changed to a different account",
		Fix:   "run bee account-status --platform claude, then bee confirm-account with the shown fingerprint",
	},
	AccountReason("claude", "authorization_rejected"): {
		Cause: "Anthropic rejected this account's authorization",
		Fix:   "sign in again in Claude Code",
	},
	AccountReason(GooglePlatform, "account_in_use"): {
		Cause: "this Google account is registered to another Provider",
		Fix:   "use a different account, or have the Provider holding it release it: in Bee, or on the Devices page of the TokHive console; disconnecting or pausing Bee does not release account ownership",
	},
	AccountReason(GooglePlatform, "source_unavailable"): {
		Cause: "Bee cannot currently use its Antigravity sign-in",
		Fix:   "run bee antigravity-login to sign in again; the running Bee synchronizes automatically",
	},
	AccountReason(GooglePlatform, "confirmation_required"): {
		Cause: "the Antigravity sign-in changed to a different Google account",
		Fix:   "run bee account-status --platform google, then bee confirm-account with the shown fingerprint",
	},
	AccountReason(GooglePlatform, "authorization_rejected"): {
		Cause: "Google rejected this account's authorization",
		Fix:   "run bee antigravity-login to sign in again; if Google has disabled Antigravity for the account, it cannot supply",
	},
}
