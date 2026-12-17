package beewire

import (
	"testing"
	"time"
)

func TestCapabilityUsageAndMetadataExpireIndependently(t *testing.T) {
	now := time.Now()
	used := 10
	for _, platform := range []string{"openai", "claude"} {
		c := Capabilities{Sequence: 1, Status: "ready", Plan: "pro", ObservedAt: now.Add(-5 * time.Minute), MetadataObservedAt: now.Add(-4 * time.Hour), Models: []string{}, Windows: []QuotaWindow{{Seconds: 18000, UsedPercent: &used, ResetAt: now.Add(time.Hour)}, {Seconds: 604800, UsedPercent: &used, ResetAt: now.Add(time.Hour)}}}
		if !c.ValidFor(platform, now) || c.ReasonFor(platform, now, "") != "" {
			t.Fatal("five-minute snapshot expired", platform)
		}
		c.ObservedAt = now.Add(-6 * time.Minute)
		if c.ValidFor(platform, now) || c.ReasonFor(platform, now, "") != "capabilities_unknown" {
			t.Fatal("six-minute snapshot accepted", platform)
		}
		c.ObservedAt = now
		c.MetadataObservedAt = now.Add(-CapabilityMetadataInterval - CapabilityLifetime)
		if c.ValidFor(platform, now) || c.ReasonFor(platform, now, "") != "capabilities_unknown" {
			t.Fatal("fresh usage revived expired metadata", platform)
		}
	}
}

func TestCapabilityPlatformWindowsAndModelScopes(t *testing.T) {
	now := time.Now()
	used, exhausted := 20, 100
	five := QuotaWindow{Seconds: 18000, UsedPercent: &used, ResetAt: now.Add(time.Hour)}
	week := QuotaWindow{Seconds: 604800, UsedPercent: &used, ResetAt: now.Add(24 * time.Hour)}
	c := Capabilities{Sequence: 1, ObservedAt: now, Status: "ready", Plan: "pro", Models: []string{"claude-sonnet-4-6", "claude-haiku-4-5-20251001"}, Windows: []QuotaWindow{week}}
	if !c.Valid(now) || c.ValidFor("claude", now) {
		t.Fatal("ChatGPT Pro exception leaked to Claude")
	}
	c.Windows = []QuotaWindow{five, week, {Scope: "sonnet", Seconds: 604800, UsedPercent: &exhausted, ResetAt: now.Add(time.Hour)}}
	if !c.ValidFor("claude", now) || c.Valid(now) {
		t.Fatal("scoped Claude quota accepted on wrong platform")
	}
	if c.Reason(now, "claude-sonnet-4-6") != "quota_exhausted" || c.Reason(now, "claude-haiku-4-5-20251001") != "" || c.Reason(now, "") != "" {
		t.Fatal("model scope blocked wrong model")
	}
	c.Windows[2].Scope = "oauth_apps"
	if c.Reason(now, "claude-haiku-4-5-20251001") != "quota_exhausted" {
		t.Fatal("OAuth application quota did not block all models")
	}
	c.Windows[2].Scope = "sonnet"
	c.Windows[2].UsedPercent = &used
	c.Windows[2].ResetAt = now.Add(-time.Second)
	if c.Reason(now, "claude-sonnet-4-6") != "quota_unknown" || c.Reason(now, "claude-haiku-4-5-20251001") != "" {
		t.Fatal("reset was treated as automatic quota recovery")
	}
	if !c.ValidFor("claude", now) {
		t.Fatal("local scoped uncertainty invalidated unrelated models")
	}
	for _, platform := range []string{"openai", "unknown"} {
		if c.ValidFor(platform, now) {
			t.Fatal("expired quota snapshot accepted", platform)
		}
	}
	c.Windows = []QuotaWindow{five, week}
	for _, plan := range []string{"free", "max", "ultra", "team", "enterprise"} {
		c.Plan = plan
		if !c.ValidFor("claude", now) {
			t.Fatal("known Claude plan rejected", plan)
		}
	}
	for _, plan := range []string{"", "unknown", "max20x", "plus"} {
		c.Plan = plan
		if c.ValidFor("claude", now) {
			t.Fatal("unknown Claude plan accepted", plan)
		}
	}
	// Ultra has no five-hour limit: its weekly window alone is enough, with
	// or without scoped weekly windows, while every other plan needs both.
	scoped := QuotaWindow{Scope: "sonnet", Seconds: 604800, UsedPercent: &used, ResetAt: now.Add(time.Hour)}
	for _, windows := range [][]QuotaWindow{{week}, {week, scoped}, {five, week}} {
		c.Plan, c.Windows = "ultra", windows
		if !c.ValidFor("claude", now) {
			t.Fatalf("Ultra windows rejected: %+v", windows)
		}
	}
	for _, plan := range []string{"free", "pro", "max", "team", "enterprise"} {
		c.Plan, c.Windows = plan, []QuotaWindow{week}
		if c.ValidFor("claude", now) {
			t.Fatal("weekly-only window accepted for", plan)
		}
	}
	for _, windows := range [][]QuotaWindow{{five}, {scoped}, {five, scoped}} {
		c.Plan, c.Windows = "ultra", windows
		if c.ValidFor("claude", now) {
			t.Fatalf("Ultra accepted without its weekly window: %+v", windows)
		}
	}
	c.Plan, c.Windows = "max", []QuotaWindow{five, week}
	c.Windows = append(c.Windows, week)
	if c.ValidFor("claude", now) {
		t.Fatal("duplicate window accepted")
	}
}

func TestOpenAISingleWindowPlans(t *testing.T) {
	now := time.Now()
	used := 0
	window := func(seconds int) QuotaWindow {
		return QuotaWindow{Seconds: seconds, UsedPercent: &used, ResetAt: now.Add(time.Hour)}
	}
	for _, test := range []struct {
		plan    string
		windows []int
		want    bool
	}{
		{"free", []int{2592000}, true},
		{"free", []int{18000, 604800}, true},
		{"free", []int{604800}, false},
		{"free", []int{18000, 2592000}, false},
		{"free", []int{2592000, 2592000}, false},
		{"pro", []int{604800}, true},
		{"pro", []int{2592000}, false},
		{"plus", []int{2592000}, false},
		{"go", []int{2592000}, true},
		{"go", []int{18000, 604800}, true},
		{"go", []int{604800}, false},
		{"prolite", []int{604800}, true},
		{"promax", []int{604800}, true},
		{"promax", []int{2592000}, false},
		{"", []int{2592000}, false},
	} {
		c := Capabilities{Sequence: 1, ObservedAt: now, Status: "ready", Plan: test.plan, Models: []string{}}
		for _, seconds := range test.windows {
			c.Windows = append(c.Windows, window(seconds))
		}
		if c.Valid(now) != test.want {
			t.Errorf("plan %q windows %v: valid=%v want %v", test.plan, test.windows, !test.want, test.want)
		}
	}
	c := Capabilities{Sequence: 1, ObservedAt: now, Status: "ready", Plan: "pro", Models: []string{"claude-sonnet-4-6"}, Windows: []QuotaWindow{window(2592000)}}
	if c.ValidFor("claude", now) {
		t.Fatal("OpenAI Free window accepted for Claude")
	}
}

func TestCapabilityClientVersionOnlyOnReadyReports(t *testing.T) {
	now := time.Now()
	used := 10
	windows := []QuotaWindow{{Seconds: 18000, UsedPercent: &used, ResetAt: now.Add(time.Hour)}, {Seconds: 604800, UsedPercent: &used, ResetAt: now.Add(time.Hour)}}
	c := Capabilities{Sequence: 1, Status: "ready", Plan: "plus", ObservedAt: now, Models: []string{}, Windows: windows}
	for _, version := range []string{"0.161.0", "0.163.0-alpha.2"} {
		c.ClientVersion = version
		if !c.ValidFor("openai", now) {
			t.Fatalf("version %q refused", version)
		}
	}
	for _, version := range []string{"0.161", "v0.161.0", "0.161.0\r\nX: 1", "0.161.0 beta"} {
		c.ClientVersion = version
		if c.ValidFor("openai", now) {
			t.Fatalf("version %q accepted", version)
		}
	}
	c.ClientVersion, c.Plan = "2.1.303", "pro"
	if !c.ValidFor("claude", now) {
		t.Fatal("a Claude report refused its Claude Code release")
	}
	unknown := Capabilities{Sequence: 1, Status: "unknown", ObservedAt: now, Models: []string{}, Windows: []QuotaWindow{}, ClientVersion: "0.161.0"}
	if unknown.ValidFor("openai", now) {
		t.Fatal("an unknown report carried a version")
	}
}

// A ready OpenAI report may name the machine's Codex platform; it is checked
// for a shape a header can carry, not for which system it names.
func TestCapabilityClientPlatformOnlyOnReadyOpenAIReports(t *testing.T) {
	now := time.Now()
	used := 10
	windows := []QuotaWindow{{Seconds: 18000, UsedPercent: &used, ResetAt: now.Add(time.Hour)}, {Seconds: 604800, UsedPercent: &used, ResetAt: now.Add(time.Hour)}}
	c := Capabilities{Sequence: 1, Status: "ready", Plan: "plus", ObservedAt: now, Models: []string{}, Windows: windows}
	for _, platform := range []string{"(Mac OS 27.2.1; arm64) unknown", "(Ubuntu 22.4.0; x86_64) xterm-256color", "(Pop!_OS 24.4.0; x86_64) iTerm.app/3.7.7", "(Unknown Unknown; unknown) unknown"} {
		c.ClientPlatform = platform
		if !c.ValidFor("openai", now) {
			t.Fatalf("platform %q refused", platform)
		}
	}
	for _, platform := range []string{"Mac OS 27.2.1; arm64", "(Mac OS 27.2.1; arm64)", "(Mac OS 27.2.1; arm64) un known", "(Mac OS 27.2.1; arm64) unknown\r\nX: 1", "(Mac OS (27); arm64) unknown", "(Mac OS 27.2.1; arm64) caf\u00e9"} {
		c.ClientPlatform = platform
		if c.ValidFor("openai", now) {
			t.Fatalf("platform %q accepted", platform)
		}
	}
	c.ClientPlatform, c.Plan = "(Mac OS 27.2.1; arm64) unknown", "pro"
	if c.ValidFor("claude", now) {
		t.Fatal("a Claude report carried a Codex platform")
	}
	unknown := Capabilities{Sequence: 1, Status: "unknown", ObservedAt: now, Models: []string{}, Windows: []QuotaWindow{}, ClientPlatform: "(Mac OS 27.2.1; arm64) unknown"}
	if unknown.ValidFor("openai", now) {
		t.Fatal("an unknown report carried a platform")
	}
}

func TestCapabilityCreditsOnlyOnReadyOpenAIReports(t *testing.T) {
	now := time.Now()
	used := 10
	windows := []QuotaWindow{{Seconds: 18000, UsedPercent: &used, ResetAt: now.Add(time.Hour)}, {Seconds: 604800, UsedPercent: &used, ResetAt: now.Add(time.Hour)}}
	c := Capabilities{Sequence: 1, Status: "ready", Plan: "plus", ObservedAt: now, Models: []string{}, Windows: windows, Credits: &Credits{HasCredits: true}}
	if !c.ValidFor("openai", now) {
		t.Fatal("a ready OpenAI report refused its credits")
	}
	c.Plan = "pro"
	if c.ValidFor("claude", now) {
		t.Fatal("a Claude report carried OpenAI credits")
	}
	unknown := Capabilities{Sequence: 1, Status: "unknown", ObservedAt: now, Models: []string{}, Windows: []QuotaWindow{}, Credits: &Credits{}}
	if unknown.ValidFor("openai", now) {
		t.Fatal("an unknown report carried credits")
	}
}

// An OpenAI account out of subscription quota keeps serving from paid credits
// it can still spend; without them, or on Claude, exhaustion stops it.
func TestOpenAICreditsCoverExhaustedQuota(t *testing.T) {
	now := time.Now()
	used, full := 10, 100
	c := Capabilities{Sequence: 1, Status: "ready", Plan: "plus", ObservedAt: now, Models: []string{"gpt-test"}, Windows: []QuotaWindow{
		{Seconds: 18000, UsedPercent: &used, ResetAt: now.Add(time.Hour)},
		{Seconds: 604800, UsedPercent: &full, ResetAt: now.Add(time.Hour)},
	}}
	for _, test := range []struct {
		name    string
		credits *Credits
		want    string
	}{
		{"no credits reported", nil, ReasonQuotaExhausted},
		{"no balance", &Credits{}, ReasonQuotaExhausted},
		{"balance", &Credits{HasCredits: true}, ""},
		{"unlimited", &Credits{Unlimited: true}, ""},
		{"overage limit reached", &Credits{HasCredits: true, OverageReached: true}, ReasonQuotaExhausted},
	} {
		c.Credits = test.credits
		if !c.ValidFor("openai", now) {
			t.Fatalf("%s: report refused", test.name)
		}
		if got := c.ReasonFor("openai", now, "gpt-test"); got != test.want {
			t.Fatalf("%s: reason %q, want %q", test.name, got, test.want)
		}
	}
	c.Credits = &Credits{HasCredits: true}
	if got := c.ReasonFor("openai", now, "gpt-other"); got != ReasonModelUnavailable {
		t.Fatalf("credits supplied an unlisted model: %q", got)
	}
	if got := c.ReasonFor("openai", now.Add(2*time.Hour), "gpt-test"); got == "" {
		t.Fatal("credits kept a stale report serving")
	}
	if got := c.ReasonFor("claude", now, ""); got != ReasonQuotaExhausted {
		t.Fatalf("credits covered a Claude account: %q", got)
	}
}

// Only a Google report that is not ready carries what Google asked of the
// account's owner, and only a notice Hive can show.
func TestCapabilityNoticeOnlyOnGoogleReportsNotReady(t *testing.T) {
	now := time.Now()
	verify := &SupplyNotice{Reason: NoticeValidationRequired, URL: "https://accounts.google.com/v3/signin/continue?plt=x", At: now}
	unknown := Capabilities{Sequence: 1, Status: "unknown", ObservedAt: now, Models: []string{}, Windows: []QuotaWindow{}, Notice: verify}
	if !unknown.ValidFor(GooglePlatform, now) {
		t.Fatal("an unknown Google report refused its notice")
	}
	for _, platform := range []string{"openai", "claude"} {
		if unknown.ValidFor(platform, now) {
			t.Fatalf("a %s report carried a notice", platform)
		}
	}
	for _, notice := range []SupplyNotice{{Reason: "something_else"}, {Reason: NoticeValidationRequired, URL: "javascript:alert(1)"}} {
		bad := unknown
		bad.Notice = &notice
		if bad.ValidFor(GooglePlatform, now) {
			t.Fatalf("notice %+v accepted", notice)
		}
	}
	limited := now.Add(time.Minute)
	rateLimited := Capabilities{Sequence: 1, Status: "rate_limited", ObservedAt: now, Models: []string{}, Windows: []QuotaWindow{}, RetryAt: &limited, Notice: verify}
	if !rateLimited.ValidFor(GooglePlatform, now) {
		t.Fatal("a rate-limited Google report refused its notice")
	}
}
