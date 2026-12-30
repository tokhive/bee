package beewire

import (
	"strings"
	"testing"
	"time"
)

func TestAntigravityModelFollowsTheThinkingLevelAnAccountLists(t *testing.T) {
	listed := []string{"gemini-4-carbon", "gemini-4-argon-low", "gemini-4-argon-medium", "gemini-4-argon-high", "gemini-3.8-flash-high", "gemini-3.8-flash-tiered", "gemini-4-neon", "gemini-4-neon-xhigh"}
	for _, test := range []struct{ model, level, want string }{
		// A model listed under its published name takes the level in its body.
		{"gemini-4-carbon", "", "gemini-4-carbon"},
		{"gemini-4-carbon", "low", "gemini-4-carbon"},
		// A model listed only per level is reached by the level's own name,
		// and by the documented default when the request names none.
		{"gemini-4-argon", "low", "gemini-4-argon-low"},
		{"gemini-4-argon", "high", "gemini-4-argon-high"},
		{"gemini-4-argon", "", "gemini-4-argon-medium"},
		// A level the account does not list falls to one it does.
		{"gemini-4-argon", "xhigh", "gemini-4-argon-high"},
		{"gemini-3.8-flash", "medium", "gemini-3.8-flash-high"},
		{"gemini-3.8-flash", "", "gemini-3.8-flash-high"},
		{"gemini-4-neon", "xhigh", "gemini-4-neon-xhigh"},
		{"gemini-4-neon", "", "gemini-4-neon"},
		{"gemini-4-hydrogen", "", ""},
		{"gemini-4", "", ""},
	} {
		if got := AntigravityModel(listed, nil, test.model, test.level); got != test.want {
			t.Errorf("%s at %q: got %q, want %q", test.model, test.level, got, test.want)
		}
	}
}

func TestAntigravityUserAgentNamesTheReleaseBuild(t *testing.T) {
	for _, test := range []struct{ version, build, want string }{
		// The User-Agents agy 1.5.24, 1.5.26 and 1.5.27 sent, byte for byte.
		{"1.5.24", "", "antigravity/cli/1.5.24 (aidev_client; os_type=darwin; arch=arm64; cl=1035940972; auth_method=consumer)"},
		{"1.5.26", "", "antigravity/cli/1.5.26 (aidev_client; os_type=darwin; arch=arm64; cl=1038183979; auth_method=consumer)"},
		{"1.5.27", "1039158183", "antigravity/cli/1.5.27 (aidev_client; os_type=darwin; arch=arm64; cl=1039158183; auth_method=consumer)"},
		// A release read off an installed agy is sent with the build read
		// beside it, whether or not it is recorded here.
		{"1.5.25", "1036773067", "antigravity/cli/1.5.25 (aidev_client; os_type=darwin; arch=arm64; cl=1036773067; auth_method=consumer)"},
		// A release whose build is not known, a build that is not one, or no
		// release at all, is sent as the default one rather than with a
		// build it is not.
		{"1.9.0", "", "antigravity/cli/1.5.27 (aidev_client; os_type=darwin; arch=arm64; cl=1039158183; auth_method=consumer)"},
		{"1.9.0", "12345; x=y", "antigravity/cli/1.5.27 (aidev_client; os_type=darwin; arch=arm64; cl=1039158183; auth_method=consumer)"},
		{"1.5.26", "abc", "antigravity/cli/1.5.26 (aidev_client; os_type=darwin; arch=arm64; cl=1038183979; auth_method=consumer)"},
		{"1.5.27; x", "1039158183", "antigravity/cli/1.5.27 (aidev_client; os_type=darwin; arch=arm64; cl=1039158183; auth_method=consumer)"},
		{"", "", "antigravity/cli/1.5.27 (aidev_client; os_type=darwin; arch=arm64; cl=1039158183; auth_method=consumer)"},
	} {
		if got := AntigravityUserAgent(test.version, test.build); got != test.want {
			t.Errorf("%q %q: got %q, want %q", test.version, test.build, got, test.want)
		}
	}
	if _, known := antigravityChangelists[AntigravityClientVersion]; !known {
		t.Fatalf("AntigravityClientVersion %s has no build in antigravityChangelists", AntigravityClientVersion)
	}
}

func TestGoogleCapabilities(t *testing.T) {
	now := time.Now()
	used, exhausted := 20, 100
	five := QuotaWindow{Seconds: 18000, UsedPercent: &used, ResetAt: now.Add(time.Hour)}
	week := QuotaWindow{Seconds: 604800, UsedPercent: &used, ResetAt: now.Add(24 * time.Hour)}
	c := Capabilities{Sequence: 1, ObservedAt: now, Status: "ready", Plan: "pro", Models: []string{"gemini-4-argon-medium", "gemini-4-carbon"}, Windows: []QuotaWindow{five, week}}
	if !c.ValidFor(GooglePlatform, now) {
		t.Fatal("a Pro account with both windows was rejected")
	}
	if c.ReasonFor(GooglePlatform, now, "gemini-4-argon") != "" || c.ReasonFor(GooglePlatform, now, "gemini-4-carbon") != "" {
		t.Fatal("a catalog model the account lists per level was not available")
	}
	if c.ReasonFor(GooglePlatform, now, "gemini-4-neon") != ReasonModelUnavailable {
		t.Fatal("a model the account does not list was available")
	}
	for _, plan := range SubscriptionPlans(GooglePlatform) {
		c.Plan = plan
		if !c.ValidFor(GooglePlatform, now) {
			t.Fatal("known Google plan rejected", plan)
		}
	}
	for _, plan := range []string{"", "plus", "max", "g1-pro-tier"} {
		c.Plan = plan
		if c.ValidFor(GooglePlatform, now) {
			t.Fatal("unknown Google plan accepted", plan)
		}
	}
	c.Plan = "free"
	// An account without a paid tier is refreshed weekly only.
	for _, windows := range [][]QuotaWindow{{week}, {five}, {five, week}} {
		c.Windows = windows
		if !c.ValidFor(GooglePlatform, now) {
			t.Fatalf("Google windows rejected: %+v", windows)
		}
	}
	scoped := QuotaWindow{Scope: "sonnet", Seconds: 604800, UsedPercent: &used, ResetAt: now.Add(time.Hour)}
	month := QuotaWindow{Seconds: 2592000, UsedPercent: &used, ResetAt: now.Add(time.Hour)}
	for _, windows := range [][]QuotaWindow{{}, {week, week}, {five, week, scoped}, {scoped}, {month}} {
		c.Windows = windows
		if c.ValidFor(GooglePlatform, now) {
			t.Fatalf("Google windows accepted: %+v", windows)
		}
	}
	c.Windows = []QuotaWindow{five, {Seconds: 604800, UsedPercent: &exhausted, ResetAt: now.Add(time.Hour)}}
	if !c.ValidFor(GooglePlatform, now) || c.ReasonFor(GooglePlatform, now, "gemini-4-carbon") != ReasonQuotaExhausted {
		t.Fatal("an exhausted weekly window did not stop the account")
	}
	c.Windows = []QuotaWindow{five, week}
	// Antigravity lists a model once per thinking level, so the list is long;
	// it is still bounded, and it names no client release.
	c.Models = nil
	for i := 0; i < 128; i++ {
		c.Models = append(c.Models, "gemini-model-"+strings.Repeat("x", i%7)+string(rune('a'+i%26))+string(rune('a'+i/26)))
	}
	if !c.ValidFor(GooglePlatform, now) {
		t.Fatal("128 models rejected for Google")
	}
	if c.ValidFor("openai", now) {
		t.Fatal("the Google model bound leaked to OpenAI")
	}
	c.Models = append(c.Models, "gemini-one-too-many")
	if c.ValidFor(GooglePlatform, now) {
		t.Fatal("129 models accepted")
	}
	c.Models = []string{"gemini-4-carbon", "gemini-4-neon-high"}
	c.ModelEnums = map[string]string{"gemini-4-neon-high": "MODEL_PLACEHOLDER_M532"}
	if !c.ValidFor(GooglePlatform, now) {
		t.Fatal("a model enum for a listed model was rejected")
	}
	for _, enums := range []map[string]string{{"gemini-4-argon-low": "MODEL_PLACEHOLDER_M438"}, {"gemini-4-carbon": "M532"}, {"gemini-4-carbon": "MODEL_X\n"}} {
		c.ModelEnums = enums
		if c.ValidFor(GooglePlatform, now) {
			t.Fatalf("model enums accepted: %v", enums)
		}
	}
	enums, listed := map[string]string{"gemini-4-carbon": "MODEL_PLACEHOLDER_M427"}, map[string]bool{"gemini-4-carbon": true}
	if validModelEnums("openai", "ready", enums, listed) || validModelEnums(GooglePlatform, "unknown", enums, listed) || !validModelEnums(GooglePlatform, "ready", enums, listed) {
		t.Fatal("model enums were checked against the wrong platform or status")
	}
	c.ModelEnums = nil
	c.Models, c.ClientVersion = []string{"gemini-4-carbon"}, "1.5.27"
	if c.ValidFor(GooglePlatform, now) {
		t.Fatal("a Google report named an agy release without its build")
	}
	c.ClientBuild = "1039158183"
	if !c.ValidFor(GooglePlatform, now) {
		t.Fatal("a Google report could not name the agy release and build beside it")
	}
	c.ClientVersion = ""
	if c.ValidFor(GooglePlatform, now) {
		t.Fatal("a Google report named an agy build without its release")
	}
	c.ClientVersion, c.ClientBuild = "1.5.27", "1039158183; cl=1"
	if c.ValidFor(GooglePlatform, now) {
		t.Fatal("a Google report named a build that is not one")
	}
	for _, platform := range []string{"openai", "claude"} {
		other := Capabilities{Sequence: 1, ObservedAt: now, Status: "ready", Models: []string{}, Windows: []QuotaWindow{five, week}, ClientVersion: "1.5.27", ClientBuild: "1039158183"}
		if other.ValidFor(platform, now) {
			t.Fatalf("a %s report named a build", platform)
		}
	}
}

func TestMaintenanceRequestNamesOnePlatform(t *testing.T) {
	auth := func(project string) *Authorization {
		return &Authorization{AccountID: "1234567890", AccountFingerprint: strings.Repeat("ab", 32), ExpiresAt: time.Now().Add(time.Hour), CredentialRevision: strings.Repeat("cd", 32), ProjectID: project}
	}
	if platform, got, valid := (MaintenanceRequest{Antigravity: auth("useful-project-1a2b3")}).Authorization(); platform != GooglePlatform || !valid || got.ProjectID != "useful-project-1a2b3" {
		t.Fatal("a Google authorization with its project was refused")
	}
	for _, project := range []string{"", "projects/one", "a b", strings.Repeat("p", 129)} {
		if _, _, valid := (MaintenanceRequest{Antigravity: auth(project)}).Authorization(); valid {
			t.Fatalf("a Google authorization was accepted with project %q", project)
		}
	}
	if _, _, valid := (MaintenanceRequest{Antigravity: auth("project"), Claude: auth("")}).Authorization(); valid {
		t.Fatal("one request maintained two platforms")
	}
	if _, _, valid := (MaintenanceRequest{Antigravity: auth("project"), Codex: *auth("")}).Authorization(); valid {
		t.Fatal("one request maintained two platforms")
	}
	// Only Google names a project.
	if platform, _, valid := (MaintenanceRequest{Claude: auth("project")}).Authorization(); platform != "claude" || valid {
		t.Fatal("a Claude authorization named a project")
	}
	if platform, _, valid := (MaintenanceRequest{Codex: *auth("project")}).Authorization(); platform != "openai" || valid {
		t.Fatal("an OpenAI authorization named a project")
	}
	if platform, _, valid := (MaintenanceRequest{Claude: auth("")}).Authorization(); platform != "claude" || !valid {
		t.Fatal("a Claude authorization was refused")
	}
}

func TestAntigravityHostFollowsThePlan(t *testing.T) {
	for plan, want := range map[string]string{"free": AntigravityHost, "": AntigravityHost, "pro": AntigravityDailyHost, "ultra": AntigravityDailyHost} {
		if got := AntigravityHostFor(plan); got != want {
			t.Errorf("plan %q: got %s, want %s", plan, got, want)
		}
	}
	if AccountReason(GooglePlatform, "source_unavailable") != "antigravity_source_unavailable" {
		t.Fatal("a Google account reason lost its prefix")
	}
}

func TestGoogleClaudeWindowsStopOnlyTheClaudeModels(t *testing.T) {
	now := time.Now()
	window := func(scope string, seconds, percent int) QuotaWindow {
		p := percent
		return QuotaWindow{Scope: scope, Seconds: seconds, UsedPercent: &p, ResetAt: now.Add(time.Hour)}
	}
	c := Capabilities{Sequence: 1, ObservedAt: now, Status: "ready", Plan: "ultra",
		Models:  []string{"gemini-4-carbon", "claude-opus-5-5-high", "claude-opus-4-6-thinking"},
		Windows: []QuotaWindow{window("", 18000, 20), window("", 604800, 20), window(GoogleClaudeScope, 18000, 20), window(GoogleClaudeScope, 604800, 100)}}
	if !c.ValidFor(GooglePlatform, now) {
		t.Fatal("a report with both groups' windows was rejected")
	}
	// The Claude group is used up; the Gemini models go on.
	if c.ReasonFor(GooglePlatform, now, "claude-opus-5-5") != ReasonQuotaExhausted || c.ReasonFor(GooglePlatform, now, "gemini-4-carbon") != "" {
		t.Fatal("the Claude group's windows did not stop only the Claude models")
	}
	// And the other way round.
	c.Windows = []QuotaWindow{window("", 604800, 100), window(GoogleClaudeScope, 604800, 20)}
	if !c.ValidFor(GooglePlatform, now) || c.ReasonFor(GooglePlatform, now, "gemini-4-carbon") != ReasonQuotaExhausted || c.ReasonFor(GooglePlatform, now, "claude-opus-5-5") != "" {
		t.Fatal("the Gemini group's windows did not stop only the Gemini models")
	}
	// A Claude model listed only as its thinking variant is still served.
	if c.ReasonFor(GooglePlatform, now, "claude-opus-4-6") != "" || AntigravityModel(c.Models, nil, "claude-opus-4-6", "") != "claude-opus-4-6-thinking" {
		t.Fatal("the thinking variant was not found")
	}
	for _, windows := range [][]QuotaWindow{
		{window(GoogleClaudeScope, 604800, 20), window(GoogleClaudeScope, 604800, 20)},
		{window("opus", 604800, 20)},
		{window("", 18000, 20), window("", 604800, 20), window(GoogleClaudeScope, 18000, 20), window(GoogleClaudeScope, 604800, 20), window(GoogleClaudeScope, 604800, 20)},
	} {
		c.Windows = windows
		if c.ValidFor(GooglePlatform, now) {
			t.Fatalf("Google windows accepted: %+v", windows)
		}
	}
	// A Claude account's windows keep their own scopes.
	claude := Capabilities{Sequence: 1, ObservedAt: now, Status: "ready", Plan: "pro", Models: []string{"claude-opus-5-5"}, Windows: []QuotaWindow{window("", 18000, 20), window("", 604800, 20), window(GoogleClaudeScope, 604800, 20)}}
	if claude.ValidFor("claude", now) {
		t.Fatal("the Google Claude scope was accepted on a Claude account")
	}
}

// A Google account reports the image generation models its listing names
// beside its text models. They are no thinking level of another model, sit
// under the Gemini group's windows, and are found by their own names.
func TestGoogleCapabilitiesCarryImageModels(t *testing.T) {
	now := time.Now()
	used, exhausted := 20, 100
	window := func(scope string, seconds int, percent *int) QuotaWindow {
		return QuotaWindow{Scope: scope, Seconds: seconds, UsedPercent: percent, ResetAt: now.Add(time.Hour)}
	}
	images := []string{"gemini-3.1-flash-image", "gemini-nano-banana-3"}
	c := Capabilities{
		Sequence: 1, ObservedAt: now, Status: "ready", Plan: "pro",
		Models:         []string{"claude-opus-5-5-high", "gemini-3.1-flash-image", "gemini-3.1-flash-lite", "gemini-4-neon-high", "gemini-4-neon-low", "gemini-nano-banana-3"},
		ThinkingLevels: map[string][]string{"gemini-4-neon": {"low", "high"}, "claude-opus-5-5": {"high"}},
		ModelEnums:     map[string]string{"gemini-3.1-flash-image": "MODEL_PLACEHOLDER_M21", "gemini-nano-banana-3": "MODEL_PLACEHOLDER_M470"},
		Windows:        []QuotaWindow{window("", 18000, &used), window("", 604800, &used), window(GoogleClaudeScope, 18000, &exhausted)},
	}
	if !c.ValidFor(GooglePlatform, now) || !ValidModelIDs(c.Models) {
		t.Fatal("a report with image models was rejected")
	}
	// The suffixes Hive folds a per-level name by when a listing declares none.
	known := []string{"-low", "-medium", "-high", "-xhigh", "-tiered", "-thinking"}
	for _, image := range images {
		// The Claude group's spent window does not stop an image model.
		if reason := c.ReasonFor(GooglePlatform, now, image); reason != "" {
			t.Errorf("%s: %s", image, reason)
		}
		for _, level := range []string{"", "low", "high", "xhigh"} {
			if got := AntigravityModel(c.Models, c.ThinkingLevels, image, level); got != image {
				t.Errorf("%s at %q is called as %q", image, level, got)
			}
		}
		for _, levels := range []map[string][]string{c.ThinkingLevels, nil} {
			if got := AntigravityBase(levels, known, image); got != image {
				t.Errorf("%s folds into %q", image, got)
			}
		}
	}
	// A text model is not served by the image model that shares its stem.
	if got := AntigravityModel(c.Models, c.ThinkingLevels, "gemini-3.1-flash", ""); got != "" {
		t.Fatalf("gemini-3.1-flash is called as %q", got)
	}
	// Google shows no window for image generation: the Gemini group's stop
	// an image model as they stop the group's text models.
	c.Windows = []QuotaWindow{window("", 18000, &exhausted), window("", 604800, &used)}
	if !c.ValidFor(GooglePlatform, now) || c.ReasonFor(GooglePlatform, now, "gemini-nano-banana-3") != ReasonQuotaExhausted {
		t.Fatal("an image model was offered past the Gemini group's window")
	}
}
