package beewire

import (
	"slices"
	"strings"
	"time"
)

// AccountStatusDocsURL is the public page that explains each supply status
// and how to resolve it; a status's ID is its anchor there.
const AccountStatusDocsURL = "https://docs.tokhive.ai/provider/account-status"

// Severities of a SupplyStatus, from fine to needs fixing.
const (
	SeverityOK      = "ok"
	SeverityInfo    = "info"
	SeverityWarning = "warning"
	SeverityError   = "error"
)

// SupplyStatus is the one status a platform's supply shows: Hive may give
// several reasons at once, and the provider should see the one to act on
// first, what it means and what to do. Bee's terminal and Hive's device page
// both take it from SupplyStatusOf, so the two always say the same thing.
type SupplyStatus struct {
	// ID names the status, such as "expired"; it is the anchor on
	// AccountStatusDocsURL.
	ID string `json:"id"`
	// Label is the status as shown, a single word such as "Expired".
	Label    string `json:"label"`
	Severity string `json:"severity"`
	// Summary says in one sentence what the status means.
	Summary string `json:"summary"`
	// Steps say what to do, in order. Commands are written in backticks.
	Steps []string `json:"steps,omitempty"`
	// Admin is whether the marketplace administrator, not the provider,
	// resolves it.
	Admin bool `json:"admin,omitempty"`
	// Reason is the reason the status was chosen for, empty for ready.
	Reason string `json:"reason,omitempty"`
	// URL is where the upstream asked the owner to act, for an unverified
	// account.
	URL string `json:"url,omitempty"`
	// Until is when an exhausted quota resets: the latest reset of the
	// windows that are used up.
	Until *time.Time `json:"until,omitempty"`
}

// DocsURL is where the status is explained in full.
func (s SupplyStatus) DocsURL() string {
	return AccountStatusDocsURL + "#" + s.ID
}

// NoticeBehind is what the upstream asked of the account's owner, in one
// sentence, when another status comes before Unverified: a suspension, a
// replacement, an offline Bee or an account another Provider claimed. Only
// Hive sees those refusals, so the provider may learn of them nowhere else. It is empty when there is no notice or the
// status already carries it.
func NoticeBehind(supply PlatformSupply, s SupplyStatus) string {
	if supply.Notice == nil || s.ID == "unverified" {
		return ""
	}
	switch supply.Notice.Reason {
	case "validation_required":
		return "Google also asks you to verify this account."
	case "terms_of_service":
		return "Google has also suspended Antigravity for this account."
	}
	return "The upstream also asked: " + supply.Notice.Reason + "."
}

var signInClients = map[string]string{"openai": "Codex", "claude": "Claude Code", GooglePlatform: "Antigravity"}
var upstreamNames = map[string]string{"openai": "OpenAI", "claude": "Anthropic", GooglePlatform: "Google"}

// signInSteps say how to renew the sign-in Bee supplies on platform.
func signInSteps(platform string) []string {
	var first string
	switch platform {
	case "claude":
		first = "Run `claude` as the user that runs Bee and sign in with `/login`, using the account you supply. On macOS, unlock the Keychain if it is locked, and allow Bee when macOS asks to use it."
	case GooglePlatform:
		first = "Run `bee antigravity-login` as the user that runs Bee and sign in with the Google account you supply."
	default:
		first = "Run `codex login` as the user that runs Bee and sign in with the account you supply."
	}
	return []string{first, "Keep `bee run` going: it picks up the new sign-in by itself within a few seconds."}
}

// A statusRule names one status and the reasons that lead to it.
// SupplyStatusOf takes the first rule a reason matches, so the rules run from
// what blocks supply longest, or needs someone to act, to what clears by
// itself. A reason that follows from another, such as
// authorization_unavailable after a lost sign-in or a lost connection, sits
// below its cause, so the provider sees the cause.
type statusRule struct {
	id, label, severity string
	admin               bool
	reasons             func(platform string) []string
	describe            func(s *SupplyStatus, platform string, supply PlatformSupply)
}

func reasons(list ...string) func(string) []string {
	return func(string) []string { return list }
}

func accountReasons(status string) func(string) []string {
	return func(platform string) []string { return []string{AccountReason(platform, status)} }
}

var statusRules = []statusRule{
	{
		id: "suspended", label: "Suspended", severity: SeverityError, admin: true,
		reasons: reasons(ReasonBanned),
		describe: func(s *SupplyStatus, _ string, _ PlatformSupply) {
			s.Summary = "An administrator has suspended this account's supply."
			s.Steps = []string{"Email hello@tokhive.ai to ask about the suspension. Work already running finishes and is paid."}
		},
	},
	{
		id: "replacing", label: "Replacing", severity: SeverityInfo,
		reasons: reasons(ReasonDeviceDraining),
		describe: func(s *SupplyStatus, _ string, _ PlatformSupply) {
			s.Summary = "This device is being replaced and only finishes the work it has."
			s.Steps = []string{"Keep the new Bee running: it takes over once this one has finished."}
		},
	},
	{
		id: "offline", label: "Offline", severity: SeverityError,
		reasons: reasons(ReasonOffline),
		describe: func(s *SupplyStatus, _ string, _ PlatformSupply) {
			s.Summary = "Hive can't reach this Bee."
			s.Steps = []string{
				"Start Bee with `bee start`, or restart the Bee service if you installed one.",
				"Check that this machine is online and can reach Hive.",
				"If it still doesn't connect, run `bee doctor` and follow what it reports.",
			}
		},
	},
	{
		id: "claimed", label: "Claimed", severity: SeverityError,
		reasons: func(platform string) []string {
			return []string{AccountReason(platform, "account_in_use"), AccountReason(platform, AccountReleased)}
		},
		describe: func(s *SupplyStatus, platform string, supply PlatformSupply) {
			useAnother := "Sign in to " + signInClients[platform] + " with an account no other Provider supplies, then confirm it with `bee account-status --platform " + platform + "` and `bee confirm-account` if Bee asks."
			if s.Reason == AccountReason(platform, AccountReleased) {
				// No other Provider need hold it: the release itself bars
				// this one, so asking someone to release it would lead nowhere.
				s.Summary = "An administrator released this account from you, which bars you from registering it again."
				s.Steps = []string{useAnother, "If you think the release was a mistake, email hello@tokhive.ai."}
				return
			}
			s.Summary = "Another Provider has registered this account, and an account supplies for one Provider only."
			if supply.Holder != nil {
				s.Summary += " " + supply.Holder.Describe()
			}
			s.Steps = []string{
				useAnother,
				"Or have the Provider who registered this account release it: in that Provider's Bee remove the account (`bee remove-account --platform " + platform + "`), or, while its Bee is offline, sign in to the TokHive console as that Provider, open Devices and choose Release account. This Bee retries by itself once the account is free. Pausing or disconnecting a Bee does not free it.",
			}
		},
	},
	{
		id: "unverified", label: "Unverified", severity: SeverityError,
		describe: func(s *SupplyStatus, _ string, supply PlatformSupply) {
			notice := supply.Notice
			s.URL = notice.URL
			// Google does not always give a link; without one, the steps say
			// where to act instead of pointing at a link that isn't there.
			linked := notice.URL != ""
			switch notice.Reason {
			case "validation_required":
				s.Summary = "Google asks you to verify this account before it serves again."
				if linked {
					s.Steps = []string{"Open the verification link while signed in to that Google account and complete Google's check."}
				} else {
					s.Steps = []string{"Sign in to that Google account in a browser and complete the check Google asks for."}
				}
			case "terms_of_service":
				s.Summary = "Google has suspended Antigravity for this account."
				if linked {
					s.Steps = []string{"Open the appeal link and follow Google's appeal. Until Google lifts the suspension, the account can't supply."}
				} else {
					s.Steps = []string{"Sign in to that Google account in a browser and follow the appeal Google offers. Until Google lifts the suspension, the account can't supply."}
				}
			default:
				s.Summary = "The upstream asked: " + notice.Reason + "."
				if linked {
					s.Steps = []string{"Open the link the upstream gave and do what it asks."}
				} else {
					s.Steps = []string{"Sign in to that Google account in a browser and do what Google asks."}
				}
			}
			s.Steps = append(s.Steps, "If Google signed you out, run `bee antigravity-login` again afterwards.")
		},
	},
	{
		id: "rejected", label: "Rejected", severity: SeverityError,
		reasons: accountReasons("authorization_rejected"),
		describe: func(s *SupplyStatus, platform string, _ PlatformSupply) {
			s.Summary = upstreamName(platform) + " rejected this account's sign-in."
			last := "If the account or its plan has been disabled, it can't supply: sign in with another account."
			if platform == GooglePlatform {
				last = "If Google has disabled Antigravity for the account, it can't supply: use another Google account."
			}
			s.Steps = append(signInSteps(platform), last)
		},
	},
	{
		id: "expired", label: "Expired", severity: SeverityError,
		reasons: func(platform string) []string {
			return []string{AccountReason(platform, "source_unavailable"), ReasonAccountNotRegistered, ReasonNotConfigured}
		},
		describe: func(s *SupplyStatus, platform string, _ PlatformSupply) {
			switch s.Reason {
			case ReasonAccountNotRegistered:
				s.Summary = "No account is signed in for this platform on this Bee."
				s.Steps = signInSteps(platform)
			case ReasonNotConfigured:
				// A Hive that gives only the legacy reasons says this both when
				// no account is registered and when the market does not offer
				// the platform; the first is the provider's to fix.
				s.Summary = "No account is registered for this platform, or the marketplace doesn't offer it."
				s.Steps = []string{
					"Run `bee setup` and choose this platform, then restart `bee run`.",
					signInSteps(platform)[0],
					"If it is set up and signed in and this stays, the marketplace may not offer this platform yet: email hello@tokhive.ai.",
				}
			default:
				s.Summary = "Bee can't read a valid " + signInClients[platform] + " sign-in."
				s.Steps = signInSteps(platform)
			}
		},
	},
	{
		id: "unconfirmed", label: "Unconfirmed", severity: SeverityError,
		reasons: accountReasons("confirmation_required"),
		describe: func(s *SupplyStatus, platform string, _ PlatformSupply) {
			s.Summary = "The " + signInClients[platform] + " sign-in switched to a different account."
			s.Steps = []string{
				"Run `bee account-status --platform " + platform + "` to see the account it switched to.",
				"If that is the account you mean to supply, run `bee confirm-account --platform " + platform + " --account-fingerprint FP` with the fingerprint shown.",
				"If not, sign back in to " + signInClients[platform] + " with the original account.",
			}
		},
	},
	{
		id: "pending", label: "Pending", severity: SeverityWarning, admin: true,
		reasons: reasons(ReasonMarketNotOpen, ReasonSupplyNotEnabled, ReasonSupplyDeviceRestricted, ReasonAccountNotAdmitted, ReasonPlanNotConfigured),
		describe: func(s *SupplyStatus, _ string, _ PlatformSupply) {
			switch s.Reason {
			case ReasonPlanNotConfigured:
				s.Summary = "The administrator hasn't set a concurrency limit for this account's plan yet."
			case ReasonMarketNotOpen:
				s.Summary = "The marketplace doesn't sell this platform yet."
			default:
				s.Summary = "The marketplace hasn't enabled supply for this account yet."
			}
			s.Steps = []string{"Nothing to do on your side: the marketplace administrator enables it. To ask about it, email hello@tokhive.ai."}
		},
	},
	{
		id: "unsupported", label: "Unsupported", severity: SeverityError,
		reasons: reasons(ReasonModelUnavailable),
		describe: func(s *SupplyStatus, platform string, _ PlatformSupply) {
			s.Summary = "This account's plan has none of the models the marketplace sells."
			s.Steps = []string{
				"Check the account's plan in " + signInClients[platform] + ".",
				"Switch to a plan the marketplace supports. If your plan should qualify, email hello@tokhive.ai.",
			}
		},
	},
	{
		id: "paused", label: "Paused", severity: SeverityInfo,
		reasons: reasons(ReasonManuallyPaused),
		describe: func(s *SupplyStatus, platform string, _ PlatformSupply) {
			s.Summary = "You paused supply on this account."
			s.Steps = []string{"Run `bee resume --platform " + platform + "` when you want it to take work again."}
		},
	},
	{
		id: "syncing", label: "Syncing", severity: SeverityInfo,
		reasons: reasons(ReasonAuthorizationUnavailable, ReasonCapabilitiesUnknown, ReasonQuotaUnknown),
		describe: func(s *SupplyStatus, platform string, _ PlatformSupply) {
			if s.Reason == ReasonAuthorizationUnavailable {
				s.Summary = "Bee hasn't synced this account's sign-in with Hive yet."
				s.Steps = []string{
					"Keep `bee run` going: this usually clears within a few minutes.",
					"If it lasts longer than 10 minutes, sign in again. " + signInSteps(platform)[0],
				}
				return
			}
			s.Summary = "Bee hasn't reported this account's models and quota yet."
			s.Steps = []string{
				"Keep `bee run` going: a report usually arrives within a few minutes.",
				"If it lasts longer than 10 minutes, run `bee account-status --platform " + platform + " --capabilities` on the Bee's machine to see what the upstream answers.",
			}
		},
	},
	{
		id: "exhausted", label: "Exhausted", severity: SeverityWarning,
		reasons: reasons(ReasonQuotaExhausted),
		describe: func(s *SupplyStatus, _ string, _ PlatformSupply) {
			s.Summary = "The subscription quota is used up; supply resumes when it resets."
		},
	},
	{
		id: "throttled", label: "Throttled", severity: SeverityWarning,
		reasons: reasons(ReasonRateLimited),
		describe: func(s *SupplyStatus, _ string, _ PlatformSupply) {
			s.Summary = "The upstream is rate limiting this account; supply resumes after the cooldown."
		},
	},
	{
		id: "busy", label: "Busy", severity: SeverityOK,
		reasons: reasons(ReasonConcurrencyFull),
		describe: func(s *SupplyStatus, _ string, _ PlatformSupply) {
			s.Summary = "Running as many requests as the plan allows; new work arrives as they finish."
		},
	},
}

func upstreamName(platform string) string {
	if name, ok := upstreamNames[platform]; ok {
		return name
	}
	return "The upstream"
}

// SupplyStatusOf reduces a platform's supply state to the one status the
// provider should act on first. windows are the account's quota windows, read
// for when an exhausted quota resets; now is the time they are read at.
func SupplyStatusOf(supply PlatformSupply, windows []QuotaWindow, now time.Time) SupplyStatus {
	platform := supply.Platform
	for _, rule := range statusRules {
		var reason string
		if rule.reasons == nil {
			if supply.Notice == nil {
				continue
			}
		} else if reason = firstReason(supply.Reasons, rule.reasons(platform)); reason == "" {
			continue
		}
		s := SupplyStatus{ID: rule.id, Label: rule.label, Severity: rule.severity, Admin: rule.admin, Reason: reason}
		rule.describe(&s, platform, supply)
		if rule.id == "exhausted" {
			s.Until = exhaustedUntil(platform, windows, now)
		}
		return s
	}
	if len(supply.Reasons) > 0 {
		// A reason newer than this build: say what the catalog says, or the
		// reason itself.
		s := SupplyStatus{ID: "blocked", Label: "Blocked", Severity: SeverityWarning, Reason: supply.Reasons[0], Summary: supply.Reasons[0]}
		if e, ok := ExplainReason(s.Reason, platform); ok {
			s.Summary, s.Admin = capitalize(e.Cause)+".", e.Admin
			s.Steps = []string{capitalize(e.Fix) + "."}
		}
		return s
	}
	if !supply.Ready {
		return SupplyStatus{ID: "syncing", Label: "Syncing", Severity: SeverityInfo,
			Summary: "Bee hasn't reported this account's models and quota yet.",
			Steps:   []string{"Keep `bee run` going: a report usually arrives within a few minutes."}}
	}
	return SupplyStatus{ID: "ready", Label: "Ready", Severity: SeverityOK, Summary: "Taking new work."}
}

// SupplyStatuses lists the IDs SupplyStatusOf can give, in order.
func SupplyStatuses() []string {
	ids := []string{}
	for _, rule := range statusRules {
		ids = append(ids, rule.id)
	}
	return append(ids, "blocked", "ready")
}

func firstReason(have, want []string) string {
	for _, reason := range want {
		if slices.Contains(have, reason) {
			return reason
		}
	}
	return ""
}

// exhaustedUntil is when an exhausted account takes work again: the latest
// reset of the full windows that limit the account as a whole, the windows
// Hive's quota_exhausted comes from. A model-scoped window, such as Claude's
// weekly sonnet window, stops only its own models and is left out.
func exhaustedUntil(platform string, windows []QuotaWindow, now time.Time) *time.Time {
	var until *time.Time
	for _, w := range windows {
		reset := w.ResetAt
		if !WindowApplies(platform, w, "") {
			continue
		}
		if w.UsedPercent != nil && *w.UsedPercent >= 100 && reset.After(now) && (until == nil || reset.After(*until)) {
			until = &reset
		}
	}
	return until
}

func capitalize(text string) string {
	if text == "" {
		return text
	}
	return strings.ToUpper(text[:1]) + text[1:]
}
