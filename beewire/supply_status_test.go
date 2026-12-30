package beewire

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSupplyStatusShowsTheCauseFirst(t *testing.T) {
	now := time.Now()
	for _, test := range []struct {
		name     string
		supply   PlatformSupply
		want     string
		reason   string
		contains string
	}{
		{"ready", PlatformSupply{Platform: "openai", Ready: true, Reasons: []string{}}, "ready", "", "Taking new work"},
		{"no reason yet", PlatformSupply{Platform: "openai", Reasons: []string{}}, "syncing", "", ""},
		// The page this came from listed all three; the sign-in is what still
		// needs fixing once the provider resumes.
		{"paused without a sign-in", PlatformSupply{Platform: "claude", Paused: true, Reasons: []string{ReasonManuallyPaused, "claude_source_unavailable", ReasonAuthorizationUnavailable}}, "expired", "claude_source_unavailable", "`claude`"},
		{"Google sign-in lost", PlatformSupply{Platform: GooglePlatform, Reasons: []string{"antigravity_source_unavailable", ReasonAuthorizationUnavailable}}, "expired", "antigravity_source_unavailable", "bee antigravity-login"},
		{"offline hides what it last knew", PlatformSupply{Platform: "openai", Reasons: []string{ReasonOffline, "codex_source_unavailable", ReasonAuthorizationUnavailable}}, "offline", ReasonOffline, "bee start"},
		{"administrator's part outlasts a pause", PlatformSupply{Platform: "openai", Reasons: []string{ReasonManuallyPaused, ReasonPlanNotConfigured}}, "pending", ReasonPlanNotConfigured, "hello@tokhive.ai"},
		{"pause outlasts an exhausted quota", PlatformSupply{Platform: "claude", Reasons: []string{ReasonManuallyPaused, ReasonQuotaExhausted}}, "paused", ReasonManuallyPaused, "bee resume --platform claude"},
		// A report that never arrives, or arrives without models, points at
		// the command that shows what the upstream answers.
		{"no report yet points at the check", PlatformSupply{Platform: GooglePlatform, Reasons: []string{ReasonCapabilitiesUnknown}}, "syncing", ReasonCapabilitiesUnknown, "bee account-status --platform google --capabilities"},
		// Google refusing Bee's own query shows as Unverified, not Syncing.
		{"a notice outranks an unknown report", PlatformSupply{Platform: GooglePlatform, Reasons: []string{ReasonCapabilitiesUnknown}, Notice: &SupplyNotice{Reason: NoticeValidationRequired, URL: "https://accounts.google.com/x"}}, "unverified", "", "verification link"},
		{"authorization alone is syncing", PlatformSupply{Platform: "openai", Reasons: []string{ReasonAuthorizationUnavailable}}, "syncing", ReasonAuthorizationUnavailable, "codex login"},
		{"a notice outranks the refusal behind it", PlatformSupply{Platform: GooglePlatform, Reasons: []string{ReasonRateLimited}, Notice: &SupplyNotice{Reason: "validation_required", URL: "https://accounts.google.com/x"}}, "unverified", "", "verification link"},
		{"a notice without a link says where to act", PlatformSupply{Platform: GooglePlatform, Reasons: []string{ReasonRateLimited}, Notice: &SupplyNotice{Reason: "terms_of_service"}}, "unverified", "", "in a browser"},
		// A Hive giving only legacy reasons says not_configured when no
		// account is registered: the provider's to fix, not the administrator's.
		{"legacy not configured is the provider's", PlatformSupply{Platform: "openai", Reasons: []string{ReasonNotConfigured}}, "expired", ReasonNotConfigured, "bee setup"},
		{"suspension outranks everything", PlatformSupply{Platform: "claude", Reasons: []string{ReasonOffline, ReasonBanned}}, "suspended", ReasonBanned, "hello@tokhive.ai"},
		{"switched account", PlatformSupply{Platform: "openai", Reasons: []string{"codex_confirmation_required"}}, "unconfirmed", "codex_confirmation_required", "bee confirm-account --platform openai --account-fingerprint"},
		{"busy is fine", PlatformSupply{Platform: "openai", Reasons: []string{ReasonConcurrencyFull}}, "busy", ReasonConcurrencyFull, ""},
		{"a newer Hive's reason", PlatformSupply{Platform: "openai", Reasons: []string{"from_a_newer_hive"}}, "blocked", "from_a_newer_hive", ""},
	} {
		s := SupplyStatusOf(test.supply, nil, now)
		if test.supply.Notice != nil && test.supply.Notice.URL == "" && strings.Contains(strings.Join(s.Steps, " "), "link") {
			t.Errorf("%s: steps name a link Google did not give: %v", test.name, s.Steps)
		}
		if test.reason == ReasonNotConfigured && s.Admin {
			t.Errorf("%s: left to the administrator: %+v", test.name, s)
		}
		if s.ID != test.want || s.Reason != test.reason || s.Label == "" || s.Summary == "" || s.Severity == "" {
			t.Errorf("%s: %+v", test.name, s)
			continue
		}
		if test.contains != "" && !strings.Contains(s.Summary+" "+strings.Join(s.Steps, " "), test.contains) {
			t.Errorf("%s: %q not in %+v", test.name, test.contains, s)
		}
	}
}

// ownReasons are the reasons Hive gives for platform: every reason but
// another platform's account reasons.
func ownReasons(platform string) []string {
	var own []string
	for _, reason := range DetailedSupplyReasons() {
		foreign := false
		for _, other := range []string{"openai", "claude", GooglePlatform} {
			for _, status := range append(slices.Clone(AccountStatuses), AccountReleased) {
				if other != platform && reason == AccountReason(other, status) {
					foreign = true
				}
			}
		}
		if !foreign {
			own = append(own, reason)
		}
	}
	return own
}

func TestEveryReasonHasAStatus(t *testing.T) {
	for _, platform := range []string{"openai", "claude", GooglePlatform} {
		for _, reason := range ownReasons(platform) {
			s := SupplyStatusOf(PlatformSupply{Platform: platform, Reasons: []string{reason}}, nil, time.Now())
			if s.ID == "blocked" {
				t.Errorf("%s on %s has no status of its own", reason, platform)
			}
		}
	}
}

func TestProviderStatusesSayWhatToDo(t *testing.T) {
	quiet := map[string]bool{"exhausted": true, "throttled": true, "busy": true, "ready": true}
	for _, platform := range []string{"openai", "claude", GooglePlatform} {
		for _, reason := range ownReasons(platform) {
			s := SupplyStatusOf(PlatformSupply{Platform: platform, Reasons: []string{reason}}, nil, time.Now())
			if !quiet[s.ID] && len(s.Steps) == 0 {
				t.Errorf("%s (%s on %s) gives no steps", s.ID, reason, platform)
			}
			if strings.Contains(strings.Join(s.Steps, " ")+s.Summary, "PLATFORM") || strings.Contains(s.Summary, "  ") {
				t.Errorf("%s: unfilled text %+v", s.ID, s)
			}
			if !strings.HasSuffix(s.DocsURL(), "#"+s.ID) {
				t.Errorf("%s: docs URL %s", s.ID, s.DocsURL())
			}
		}
	}
}

func TestExhaustedStatusSaysWhenTheQuotaResets(t *testing.T) {
	now := time.Now()
	full, half := 100, 50
	windows := []QuotaWindow{
		{Seconds: 18000, UsedPercent: &full, ResetAt: now.Add(2 * time.Hour)},
		{Seconds: 604800, UsedPercent: &full, ResetAt: now.Add(48 * time.Hour)},
		{Seconds: 604800, Scope: "sonnet", UsedPercent: &half, ResetAt: now.Add(96 * time.Hour)},
		{Seconds: 18000, UsedPercent: &full, ResetAt: now.Add(-time.Hour)},
	}
	s := SupplyStatusOf(PlatformSupply{Platform: "claude", Reasons: []string{ReasonQuotaExhausted}}, windows, now)
	if s.ID != "exhausted" || s.Until == nil || !s.Until.Equal(now.Add(48*time.Hour)) {
		t.Fatalf("exhausted until the latest full window: %+v", s)
	}
	// A full model-scoped window stops only its own models: the account
	// resumes when its own windows reset.
	scoped := []QuotaWindow{
		{Seconds: 18000, UsedPercent: &full, ResetAt: now.Add(time.Hour)},
		{Seconds: 604800, Scope: "sonnet", UsedPercent: &full, ResetAt: now.Add(144 * time.Hour)},
	}
	if s := SupplyStatusOf(PlatformSupply{Platform: "claude", Reasons: []string{ReasonQuotaExhausted}}, scoped, now); s.Until == nil || !s.Until.Equal(now.Add(time.Hour)) {
		t.Fatalf("a scoped window held back the account's reset: %+v", s)
	}
	// A Google account as a whole is metered by its Gemini group; its Claude
	// group's windows don't move the account's reset.
	google := []QuotaWindow{
		{Seconds: 18000, UsedPercent: &full, ResetAt: now.Add(2 * time.Hour)},
		{Seconds: 18000, Scope: GoogleClaudeScope, UsedPercent: &full, ResetAt: now.Add(5 * time.Hour)},
	}
	if s := SupplyStatusOf(PlatformSupply{Platform: GooglePlatform, Reasons: []string{ReasonQuotaExhausted}}, google, now); s.Until == nil || !s.Until.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("Google's Claude group moved the account's reset: %+v", s)
	}
	if s := SupplyStatusOf(PlatformSupply{Platform: "claude", Reasons: []string{ReasonQuotaExhausted}}, nil, now); s.Until != nil {
		t.Fatalf("no window, no reset time: %+v", s)
	}
}

func TestNoticeBehindAnotherStatus(t *testing.T) {
	now := time.Now()
	notice := &SupplyNotice{Reason: "validation_required", URL: "https://accounts.google.com/x"}
	offline := PlatformSupply{Platform: GooglePlatform, Reasons: []string{ReasonOffline, ReasonRateLimited}, Notice: notice}
	if s := SupplyStatusOf(offline, nil, now); s.ID != "offline" || NoticeBehind(offline, s) != "Google also asks you to verify this account." {
		t.Fatalf("offline hid the notice: %+v %q", s, NoticeBehind(offline, s))
	}
	// When the status is the notice, it is not repeated.
	refused := PlatformSupply{Platform: GooglePlatform, Reasons: []string{ReasonRateLimited}, Notice: notice}
	if s := SupplyStatusOf(refused, nil, now); s.ID != "unverified" || NoticeBehind(refused, s) != "" {
		t.Fatalf("notice repeated: %+v", s)
	}
	plain := PlatformSupply{Platform: GooglePlatform, Reasons: []string{ReasonOffline}}
	if s := SupplyStatusOf(plain, nil, now); NoticeBehind(plain, s) != "" {
		t.Fatal("a notice without one")
	}
}

func TestSupplyNoticeValid(t *testing.T) {
	for _, test := range []struct {
		notice SupplyNotice
		valid  bool
	}{
		{SupplyNotice{Reason: NoticeValidationRequired, URL: "https://accounts.google.com/v3/signin/continue?plt=x&sarp=1"}, true},
		{SupplyNotice{Reason: NoticeTermsOfService}, true},
		{SupplyNotice{Reason: "something_else", URL: "https://accounts.google.com/"}, false},
		{SupplyNotice{Reason: NoticeValidationRequired, URL: "javascript:alert(1)"}, false},
		{SupplyNotice{Reason: NoticeValidationRequired, URL: "http://accounts.google.com/"}, false},
		{SupplyNotice{Reason: NoticeValidationRequired, URL: "https://accounts.google.com/a b"}, false},
		{SupplyNotice{Reason: NoticeValidationRequired, URL: "https://accounts.google.com/" + strings.Repeat("a", 2048)}, false},
	} {
		if got := test.notice.Valid(); got != test.valid {
			t.Errorf("%+v: valid %v", test.notice, got)
		}
	}
}

func TestClaimedNamesTheHolderAndTellsReleaseApart(t *testing.T) {
	since := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	seen := time.Date(2026, 12, 20, 10, 30, 0, 0, time.UTC)
	held := SupplyStatusOf(PlatformSupply{Platform: "openai", Reasons: []string{"codex_account_in_use"},
		Holder: &AccountHolder{Email: "w***@g***.com", Since: since, BeeLastSeenAt: seen}}, nil, time.Now())
	if held.ID != "claimed" || !strings.Contains(held.Summary, "w***@g***.com since 2026-12-01 08:00 UTC") ||
		!strings.Contains(held.Summary, "last online 2026-12-20 10:30 UTC") || !strings.Contains(strings.Join(held.Steps, " "), "Release account") {
		t.Fatalf("holder not described: %+v", held)
	}
	online := AccountHolder{Email: "a***@e***.com", BeeOnline: true, BeeLastSeenAt: seen}
	if text := online.Describe(); !strings.HasSuffix(text, "its Bee is online.") || strings.Contains(text, "since") {
		t.Fatalf("online holder: %s", text)
	}
	if text := (AccountHolder{Email: "a***@e***.com"}).Describe(); !strings.HasSuffix(text, "it has no Bee online.") {
		t.Fatalf("holder without a Bee: %s", text)
	}
	released := SupplyStatusOf(PlatformSupply{Platform: "claude", Reasons: []string{"claude_account_released"}}, nil, time.Now())
	if released.ID != "claimed" || !strings.Contains(released.Summary, "administrator released") ||
		strings.Contains(strings.Join(released.Steps, " "), "remove-account") {
		t.Fatalf("release told as another Provider's claim: %+v", released)
	}
}
