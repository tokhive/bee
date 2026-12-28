package bee

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
)

// antigravityCapturedQuota is a retrieveUserQuotaSummary response as a
// consumer Ultra account received it on 2026-11-04.
const antigravityCapturedQuota = `{"groups":[
 {"buckets":[{"bucketId":"gemini-weekly","displayName":"Weekly Limit Remaining","window":"weekly","resetTime":"2026-11-11T15:52:48Z","remainingFraction":0.75},
             {"bucketId":"gemini-5h","displayName":"Five Hour Limit Remaining","window":"5h","resetTime":"2026-11-04T20:52:48Z","remainingFraction":0.4}],
  "displayName":"Gemini Models","description":"Models within this group: Gemini Flash, Gemini Pro"},
 {"buckets":[{"bucketId":"3p-weekly","window":"weekly","resetTime":"2026-11-11T15:52:48Z","remainingFraction":1},{"bucketId":"3p-5h","window":"5h","remainingFraction":1}],
  "displayName":"Claude and GPT models"}],
 "description":"Within each group, models share a weekly limit and a 5-hour limit."}`

func antigravityQuotaFrom(t *testing.T, raw string) antigravityQuota {
	t.Helper()
	var summary antigravityQuota
	if err := json.Unmarshal([]byte(raw), &summary); err != nil {
		t.Fatal(err)
	}
	return summary
}

func TestAntigravityQuotaReadsTheGeminiAndClaudeWindows(t *testing.T) {
	observed := time.Date(2026, 11, 4, 16, 0, 0, 0, time.UTC)
	windows, reason := parseAntigravityQuota(antigravityQuotaFrom(t, antigravityCapturedQuota), observed)
	if reason != "" || len(windows) != 4 {
		t.Fatal(reason, windows)
	}
	five, week := windows[0], windows[1]
	// The Claude group, scoped: its five-hour window has not started, so it
	// names no reset and cannot reset later than a full window from now.
	claudeFive, claudeWeek := windows[2], windows[3]
	if claudeFive.Scope != beewire.GoogleClaudeScope || claudeFive.Seconds != 18000 || *claudeFive.UsedPercent != 0 || !claudeFive.ResetAt.Equal(observed.Add(5*time.Hour)) ||
		claudeWeek.Scope != beewire.GoogleClaudeScope || claudeWeek.Seconds != 604800 || *claudeWeek.UsedPercent != 0 || !claudeWeek.ResetAt.Equal(time.Date(2026, 11, 11, 15, 52, 48, 0, time.UTC)) {
		t.Fatalf("Claude windows %+v %+v", claudeFive, claudeWeek)
	}
	if five.Seconds != 18000 || *five.UsedPercent != 60 || !five.ResetAt.Equal(time.Date(2026, 11, 4, 20, 52, 48, 0, time.UTC)) || five.Scope != "" {
		t.Fatalf("five-hour window %+v used=%d", five, *five.UsedPercent)
	}
	if week.Seconds != 604800 || *week.UsedPercent != 25 || !week.ResetAt.Equal(time.Date(2026, 11, 11, 15, 52, 48, 0, time.UTC)) || week.Scope != "" {
		t.Fatalf("weekly window %+v used=%d", week, *week.UsedPercent)
	}
	snapshot := beewire.Capabilities{Sequence: 1, ObservedAt: observed, Status: "ready", Plan: "ultra", Models: []string{"gemini-4-carbon"}, Windows: windows}
	if !snapshot.ValidFor(beewire.GooglePlatform, observed) {
		t.Fatal("the captured windows do not make a report Hive accepts")
	}

	for name, test := range map[string]struct {
		body string
		used []int
	}{
		// A window nothing has used has not started and names no reset.
		"idle":      {`{"groups":[{"buckets":[{"bucketId":"gemini-5h","window":"5h","remainingFraction":1},{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":1}]}]}`, []int{0, 0}},
		"exhausted": {`{"groups":[{"buckets":[{"bucketId":"gemini-5h","window":"5h","resetTime":"2026-11-04T17:00:00Z"},{"bucketId":"gemini-weekly","window":"weekly","resetTime":"2026-11-08T00:00:00Z","remainingFraction":0.004}]}]}`, []int{100, 100}},
		"weekly":    {`{"groups":[{"buckets":[{"bucketId":"gemini-weekly","window":"weekly","resetTime":"2026-11-08T00:00:00Z","remainingFraction":0.5},{"bucketId":"gemini-monthly","window":"monthly","remainingFraction":0.1}]}]}`, []int{50}},
		// An account offered only the partner models still reports them.
		"claude only": {`{"groups":[{"buckets":[{"bucketId":"3p-weekly","window":"weekly","resetTime":"2026-11-08T00:00:00Z","remainingFraction":0.5}]}]}`, []int{50}},
		"clamped":     {`{"groups":[{"buckets":[{"bucketId":"gemini-5h","window":"5h","resetTime":"2026-11-04T17:00:00Z","remainingFraction":1.4},{"bucketId":"gemini-weekly","window":"weekly","resetTime":"2026-11-08T00:00:00Z","remainingFraction":-3}]}]}`, []int{0, 100}},
	} {
		windows, reason := parseAntigravityQuota(antigravityQuotaFrom(t, test.body), observed)
		if reason != "" || len(windows) != len(test.used) {
			t.Fatalf("%s: %s %v", name, reason, windows)
		}
		for i, window := range windows {
			if *window.UsedPercent != test.used[i] || !window.ResetAt.After(observed) || window.ResetAt.After(observed.Add(time.Duration(window.Seconds)*time.Second)) {
				t.Fatalf("%s: window %d used=%d reset=%s", name, i, *window.UsedPercent, window.ResetAt)
			}
		}
	}
	for name, body := range map[string]string{
		"no groups":           `{}`,
		"no group supplied":   `{"groups":[{"buckets":[{"bucketId":"image-5h","window":"5h","remainingFraction":1}]}]}`,
		"Claude window twice": `{"groups":[{"buckets":[{"bucketId":"3p-5h","window":"5h","remainingFraction":1},{"bucketId":"3p-claude-5h","window":"5h","remainingFraction":0.2}]}]}`,
		"empty group":         `{"groups":[{"displayName":"Gemini Models","buckets":[]}]}`,
		"unknown windows":     `{"groups":[{"buckets":[{"bucketId":"gemini-daily","window":"daily","remainingFraction":1}]}]}`,
		"reset in past":       `{"groups":[{"buckets":[{"bucketId":"gemini-5h","window":"5h","resetTime":"2026-11-04T15:59:59Z","remainingFraction":0.5}]}]}`,
		"unreadable time":     `{"groups":[{"buckets":[{"bucketId":"gemini-5h","window":"5h","resetTime":"soon","remainingFraction":0.5}]}]}`,
		"window twice":        `{"groups":[{"buckets":[{"bucketId":"gemini-5h","window":"5h","remainingFraction":1},{"bucketId":"gemini-flash-5h","window":"5h","remainingFraction":0.2}]}]}`,
	} {
		if windows, reason := parseAntigravityQuota(antigravityQuotaFrom(t, body), observed); reason == "" || windows != nil {
			t.Fatalf("%s was read as quota: %v", name, windows)
		}
	}
}

// antigravityQuotaNow is the captured response with reset times that lie
// ahead of the test's clock.
func antigravityQuotaNow() string {
	now := time.Now().UTC()
	body := strings.ReplaceAll(antigravityCapturedQuota, "2026-11-11T15:52:48Z", now.Add(100*time.Hour).Format(time.RFC3339))
	return strings.ReplaceAll(body, "2026-11-04T20:52:48Z", now.Add(3*time.Hour).Format(time.RFC3339))
}

const antigravityTestModels = `{"models":{
 "gemini-4-argon-high":{"displayName":"Gemini 4 Argon","quotaInfo":{"remainingFraction":0.4,"resetTime":"2026-11-04T20:52:48Z"},"supportsThinking":true},
 "gemini-4-argon-low":{"quotaInfo":{"remainingFraction":0.4}},
 "gemini-4-carbon":{"quotaInfo":{"remainingFraction":0.4}},
 "gemini-3.8-flash-tiered":{},
 "gemini-3.1-flash-image":{"supportsImages":true,"model":"MODEL_PLACEHOLDER_M21","quotaInfo":{"remainingFraction":0.4}},
 "gemini-nano-banana-3":{"model":"MODEL_PLACEHOLDER_M470","quotaInfo":{"remainingFraction":0.4}},
 "claude-sonnet-4-5":{"quotaInfo":{"remainingFraction":1}},
 "gpt-oss-120b-medium":{},
 "tab_flash_lite_preview":{},
 "gemini-bad model":{}},
 "imageGenerationModelIds":["gemini-nano-banana-3","gemini-3.1-flash-image"],
 "deprecatedModelIds":{"gemini-3-pro-high":{"newModelId":"gemini-pro-agent"}}}`

func antigravityCapabilityGoogle(t *testing.T, base string) *googleFake {
	t.Helper()
	check := func(r *http.Request, body string, wantBody string) {
		agy := installedAgy(r.Context())
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+antigravityTestAccess || r.Header.Get("Content-Type") != "application/json" ||
			r.Header.Get("User-Agent") != beewire.AntigravityUserAgent(agy.version, agy.build) {
			t.Errorf("%s headers %v", r.URL.Path, r.Header)
		}
		if wantBody != "" && body != wantBody {
			t.Errorf("%s body %s", r.URL.Path, body)
		}
	}
	return &googleFake{t: t, answer: map[string]func(*http.Request, string) (int, string){
		base + "loadCodeAssist": func(r *http.Request, body string) (int, string) {
			check(r, body, "")
			return 200, antigravityTestLoad
		},
		base + "fetchAvailableModels": func(r *http.Request, body string) (int, string) {
			check(r, body, `{"project":"synthetic-project-1"}`)
			return 200, antigravityTestModels
		},
		base + "retrieveUserQuotaSummary": func(r *http.Request, body string) (int, string) {
			check(r, body, `{"project":"synthetic-project-1"}`)
			return 200, antigravityQuotaNow()
		},
	}}
}

func TestAntigravityCapabilitiesReportModelsPlanAndWindows(t *testing.T) {
	// A Pro account is served from daily, and only daily is asked.
	credential := antigravitySample(time.Now().Add(time.Hour))
	google := antigravityCapabilityGoogle(t, googleDaily)
	var source antigravityCapabilitySource
	snapshot := source.observe(context.Background(), credential, 7, google)
	if snapshot.Status != "ready" || source.failure != "" || source.problem != nil {
		t.Fatal(snapshot.Status, source.failure, source.problem)
	}
	// The image generation models the listing names are reported beside the
	// text models, each with its enum.
	if want := []string{"claude-sonnet-4-5", "gemini-3.1-flash-image", "gemini-3.8-flash-tiered", "gemini-4-argon-high", "gemini-4-argon-low", "gemini-4-carbon", "gemini-nano-banana-3"}; !slices.Equal(snapshot.Models, want) {
		t.Fatalf("models %v, want %v", snapshot.Models, want)
	}
	if snapshot.ModelEnums["gemini-3.1-flash-image"] != "MODEL_PLACEHOLDER_M21" || snapshot.ModelEnums["gemini-nano-banana-3"] != "MODEL_PLACEHOLDER_M470" {
		t.Fatalf("image model enums %v", snapshot.ModelEnums)
	}
	if snapshot.Plan != "pro" || snapshot.ClientVersion != "" || snapshot.Sequence != 7 || snapshot.Credits != nil || len(snapshot.Windows) != 4 ||
		snapshot.Windows[0].Seconds != 18000 || *snapshot.Windows[0].UsedPercent != 60 || snapshot.Windows[1].Seconds != 604800 || *snapshot.Windows[1].UsedPercent != 25 {
		t.Fatalf("snapshot %+v", snapshot)
	}
	if !snapshot.ValidFor(beewire.GooglePlatform, time.Now()) || snapshot.ReasonFor(beewire.GooglePlatform, time.Now(), "gemini-4-argon") != "" || snapshot.ReasonFor(beewire.GooglePlatform, time.Now(), "gemini-4-neon") != beewire.ReasonModelUnavailable {
		t.Fatal("Hive would not take the report, or not find a catalog model in it")
	}
	for _, image := range []string{"gemini-3.1-flash-image", "gemini-nano-banana-3"} {
		if reason := snapshot.ReasonFor(beewire.GooglePlatform, time.Now(), image); reason != "" {
			t.Fatalf("Hive would not find %s in the report: %s", image, reason)
		}
	}
	if len(google.calls) != 3 {
		t.Fatalf("queries %v", google.calls)
	}
	// Within the usage interval nothing is asked again; after it only the quota is.
	if again := source.observe(context.Background(), credential, 8, google); again.Status != "ready" || again.Sequence != 8 || len(google.calls) != 3 {
		t.Fatal("a current observation was queried again", google.calls)
	}
	source.cachedAt = source.cachedAt.Add(-capabilityTTL)
	later := source.observe(context.Background(), credential, 9, google)
	if later.Status != "ready" || len(google.calls) != 4 || google.count(googleDaily+"retrieveUserQuotaSummary") != 2 || !later.MetadataObservedAt.Equal(snapshot.MetadataObservedAt) || !slices.Equal(later.Models, snapshot.Models) {
		t.Fatalf("usage refresh: %v", google.calls)
	}
	// The command reads the same thing and prints no token.
	_, store := antigravityFixture(t, credential)
	var out bytes.Buffer
	if err := inspectAntigravityCapabilities(context.Background(), store, google, &out); err != nil || !strings.Contains(out.String(), `"plan":"pro"`) {
		t.Fatal(err, out.String())
	}
	assertNoAntigravitySecrets(t, out.String())
}

// A change of the agy on this machine reads the metadata again, within the
// time it would otherwise be kept: Google lists models by the client's
// release, and Hive sends the account's requests as the release reported with
// them. That includes an agy read only after a first report went without one.
func TestAntigravityCapabilitiesReadTheMetadataAgainForANewAgy(t *testing.T) {
	current := agyRelease{}
	installedAgy = func(context.Context) agyRelease { return current }
	t.Cleanup(func() { installedAgy = func(context.Context) agyRelease { return agyRelease{} } })
	credential := antigravitySample(time.Now().Add(time.Hour))
	google := antigravityCapabilityGoogle(t, googleDaily)
	var source antigravityCapabilitySource
	first := source.observe(context.Background(), credential, 1, google)
	if first.Status != "ready" || first.ClientVersion != "" || len(google.calls) != 3 {
		t.Fatalf("first observation %+v, queries %v", first, google.calls)
	}
	for i, release := range []agyRelease{{"1.5.27", "1039158183"}, {"1.5.28", "1040000001"}} {
		current = release
		source.metadataAt = source.metadataAt.Add(-time.Minute)
		stale := source.metadataAt
		calls := len(google.calls)
		snapshot := source.observe(context.Background(), credential, int64(2+2*i), google)
		if snapshot.Status != "ready" || snapshot.ClientVersion != release.version || snapshot.ClientBuild != release.build || !snapshot.MetadataObservedAt.After(stale) ||
			len(google.calls) != calls+3 || google.count(googleDaily+"fetchAvailableModels") != 2+i {
			t.Fatalf("agy %+v: snapshot %+v, queries %v", release, snapshot, google.calls[calls:])
		}
		// The same agy again reuses what was read.
		if again := source.observe(context.Background(), credential, int64(3+2*i), google); again.ClientVersion != release.version || len(google.calls) != calls+3 {
			t.Fatalf("agy %+v unchanged: %+v, queries %v", release, again, google.calls[calls:])
		}
	}
}

func TestAntigravityCapabilitiesUseTheEndpointOfThePlan(t *testing.T) {
	// A free account is served from production.
	free := antigravitySample(time.Now().Add(time.Hour))
	free.Tier, free.Plan = "free-tier", "free"
	google := antigravityCapabilityGoogle(t, googleProd)
	google.answer[googleProd+"loadCodeAssist"] = googleAnswer(200, `{"cloudaicompanionProject":"synthetic-project-1","currentTier":{"id":"free-tier"}}`)
	var source antigravityCapabilitySource
	if snapshot := source.observe(context.Background(), free, 1, google); snapshot.Status != "ready" || snapshot.Plan != "free" {
		t.Fatal(snapshot.Status, source.failure)
	}

	// The stored plan is from the last refresh. Google names the plan the
	// account has now, and models and quota are read where that one is served.
	google = antigravityCapabilityGoogle(t, googleDaily)
	google.answer[googleProd+"loadCodeAssist"] = googleAnswer(200, `{"cloudaicompanionProject":"synthetic-project-1","paidTier":{"id":"g1-ultra-tier"}}`)
	source = antigravityCapabilitySource{}
	snapshot := source.observe(context.Background(), free, 1, google)
	if snapshot.Status != "ready" || snapshot.Plan != "ultra" || google.count(googleProd+"loadCodeAssist") != 1 || google.count(googleDaily+"fetchAvailableModels") != 1 || google.count(googleDaily+"retrieveUserQuotaSummary") != 1 {
		t.Fatal(snapshot.Status, source.failure, google.calls)
	}
	// The metadata stays current until the stored plan changes, not on every
	// observation the stored plan still lags behind.
	source.cachedAt = source.cachedAt.Add(-capabilityTTL)
	if again := source.observe(context.Background(), free, 2, google); again.Status != "ready" || google.count(googleProd+"loadCodeAssist") != 1 {
		t.Fatal("metadata was read again although nothing changed", google.calls)
	}
}

func TestAntigravityCapabilitiesAreUnknownWhenTheAnswerIsNot(t *testing.T) {
	credential := antigravitySample(time.Now().Add(time.Hour))
	for name, change := range map[string]func(*googleFake){
		"no group supplied from": func(g *googleFake) {
			g.answer[googleDaily+"retrieveUserQuotaSummary"] = googleAnswer(200, `{"groups":[{"buckets":[{"bucketId":"image-5h","window":"5h","remainingFraction":1}]}]}`)
		},
		"empty quota":    func(g *googleFake) { g.answer[googleDaily+"retrieveUserQuotaSummary"] = googleAnswer(200, `{}`) },
		"quota not JSON": func(g *googleFake) { g.answer[googleDaily+"retrieveUserQuotaSummary"] = googleAnswer(200, `<html>`) },
		"no models":      func(g *googleFake) { g.answer[googleDaily+"fetchAvailableModels"] = googleAnswer(200, `{}`) },
		"server error": func(g *googleFake) {
			g.answer[googleDaily+"fetchAvailableModels"] = googleAnswer(503, `{"error":{"code":503}}`)
		},
		"unreachable": func(g *googleFake) { g.answer[googleDaily+"loadCodeAssist"] = googleAnswer(0, "") },
		"unknown tier": func(g *googleFake) {
			g.answer[googleDaily+"loadCodeAssist"] = googleAnswer(200, `{"cloudaicompanionProject":"synthetic-project-1","currentTier":{"id":"standard-tier"}}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			google := antigravityCapabilityGoogle(t, googleDaily)
			change(google)
			var source antigravityCapabilitySource
			snapshot := source.observe(context.Background(), credential, 1, google)
			if snapshot.Status != "unknown" || source.failure == "" || len(snapshot.Models) != 0 || len(snapshot.Windows) != 0 || snapshot.Plan != "" || !snapshot.ValidFor(beewire.GooglePlatform, time.Now()) {
				t.Fatalf("status=%s failure=%q", snapshot.Status, source.failure)
			}
			assertNoAntigravitySecrets(t, source.failure)
			// No answer from one endpoint is not made up for on the other.
			for _, call := range google.calls {
				if strings.HasPrefix(call, googleProd) {
					t.Fatal("a quota query crossed to the other endpoint", call)
				}
			}
			if code, _, _, _ := Coded(source.problem); (name == "unknown tier") != (code == "BEE-ANTIGRAVITY-TIER") {
				t.Fatal("problem", code)
			}
		})
	}
	// A token that has run out is not offered to Google at all.
	var source antigravityCapabilitySource
	if snapshot := source.observe(context.Background(), antigravitySample(time.Now().Add(-time.Minute)), 1, &googleFake{t: t}); snapshot.Status != "unknown" || !strings.Contains(source.failure, "expired") {
		t.Fatal(snapshot.Status, source.failure)
	}
}

func TestAntigravityCapabilitiesHonourGooglesCooldown(t *testing.T) {
	credential := antigravitySample(time.Now().Add(time.Hour))
	for name, test := range map[string]struct {
		body     string
		min, max time.Duration
	}{
		// The bodies Google sends, as sub2api recorded them.
		"quota reset":   {`{"error":{"code":429,"message":"You have exhausted your capacity on this model. Your quota will reset after 2h.","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","metadata":{"quotaResetDelay":"2h0m0s"}}]}}`, 59 * time.Minute, time.Hour},
		"retry info":    {`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"model":"gemini-3-pro-high"},"reason":"RATE_LIMIT_EXCEEDED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"39s"}]}}`, 38 * time.Second, 39 * time.Second},
		"moments":       {`{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"cloudcode-pa.googleapis.com","metadata":{"model":"claude-sonnet-4-5","quotaResetDelay":"201.506475ms"},"reason":"RATE_LIMIT_EXCEEDED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0.201506475s"}],"message":"You have exhausted your capacity on this model.","status":"RESOURCE_EXHAUSTED"}}`, 29 * time.Second, 30 * time.Second},
		"names no time": {`{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`, capabilityBackoff - time.Second, capabilityBackoff},
		"not JSON":      {`Too Many Requests`, capabilityBackoff - time.Second, capabilityBackoff},
	} {
		t.Run(name, func(t *testing.T) {
			google := antigravityCapabilityGoogle(t, googleDaily)
			google.answer[googleDaily+"retrieveUserQuotaSummary"] = googleAnswer(429, test.body)
			source := antigravityCapabilitySource{cooldown: cooldownStore{path: filepath.Join(t.TempDir(), "capability-cooldown.json")}}
			snapshot := source.observe(context.Background(), credential, 1, google)
			if snapshot.Status != "rate_limited" || snapshot.RetryAt == nil || !snapshot.ValidFor(beewire.GooglePlatform, time.Now()) {
				t.Fatal(snapshot.Status, source.failure)
			}
			if wait := time.Until(*snapshot.RetryAt); wait < test.min || wait > test.max {
				t.Fatalf("cooldown %s, want %s..%s", wait, test.min, test.max)
			}
			queries := len(google.calls)
			if again := source.observe(context.Background(), credential, 2, google); again.Status != "rate_limited" || len(google.calls) != queries {
				t.Fatal("the endpoint was queried during its cooldown")
			}
			// A restart serves the same cooldown, for this account only.
			restarted := antigravityCapabilitySource{cooldown: source.cooldown}
			if again := restarted.observe(context.Background(), credential, 1, google); again.Status != "rate_limited" || len(google.calls) != queries || !again.RetryAt.Equal(*snapshot.RetryAt) {
				t.Fatal("a restart did not adopt the cooldown")
			}
			other := credential
			other.UserID = "998877665544332211009"
			google.answer[googleDaily+"retrieveUserQuotaSummary"] = googleAnswer(200, antigravityQuotaNow())
			another := antigravityCapabilitySource{cooldown: source.cooldown}
			if ready := another.observe(context.Background(), other, 1, google); ready.Status != "ready" {
				t.Fatal("another account inherited the cooldown", another.failure)
			}
		})
	}
}

// bee account-status --capabilities, bee antigravity-status --capabilities and
// the menu's check share the running Bee's cooldown for the account: they do
// not ask Google while the Bee is waiting one out, and a 429 they meet is one
// the Bee then waits out too.
func TestAntigravityCapabilityCheckSharesTheRunningBeesCooldown(t *testing.T) {
	limited := `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"300s"}]}}`
	credential := antigravitySample(time.Now().Add(time.Hour))
	// running is the Google source of a Bee started with this directory.
	running := func(directory string) *antigravitySource {
		cfg := &egressConfig{Antigravity: &antigravitySource{Capabilities: true}}
		cfg.useStateDirectory(directory)
		return cfg.Antigravity
	}

	// The running Bee is told to wait; the check does not ask Google.
	directory, store := antigravityFixture(t, credential)
	google := antigravityCapabilityGoogle(t, googleDaily)
	google.answer[googleDaily+"retrieveUserQuotaSummary"] = googleAnswer(429, limited)
	bee := running(directory)
	if snapshot := bee.capabilities.observe(context.Background(), credential, 1, google); snapshot.Status != "rate_limited" {
		t.Fatal(snapshot.Status, bee.capabilities.failure)
	}
	asked := len(google.calls)
	if _, err := readAntigravityCapabilities(context.Background(), store, google); err == nil || !strings.Contains(err.Error(), "Google is limiting account queries; try again after") {
		t.Fatal("the check ignored the running Bee's cooldown:", err)
	}
	if len(google.calls) != asked {
		t.Fatalf("the check asked Google during the cooldown: %v", google.calls[asked:])
	}

	// The check is told to wait; a Bee started afterwards does not ask Google.
	directory, store = antigravityFixture(t, credential)
	google = antigravityCapabilityGoogle(t, googleDaily)
	google.answer[googleDaily+"retrieveUserQuotaSummary"] = googleAnswer(429, limited)
	if _, err := readAntigravityCapabilities(context.Background(), store, google); err == nil || !strings.Contains(err.Error(), "Google is limiting account queries; try again after") {
		t.Fatal("the check did not report Google's limit:", err)
	}
	asked = len(google.calls)
	bee = running(directory)
	snapshot := bee.capabilities.observe(context.Background(), credential, 1, google)
	if snapshot.Status != "rate_limited" || snapshot.RetryAt == nil || time.Until(*snapshot.RetryAt) < 4*time.Minute || len(google.calls) != asked {
		t.Fatalf("the Bee did not serve the cooldown the check met: %s, asked %v", snapshot.Status, google.calls[asked:])
	}
}

func TestAntigravityCapabilitiesNameWhyGoogleRefusesTheAccount(t *testing.T) {
	credential := antigravitySample(time.Now().Add(time.Hour))
	for name, test := range map[string]struct {
		body, code, cause, detail string
	}{
		"disabled":     {`{"error":{"code":403,"message":"Gemini has been disabled in this account for violation of Terms of Service. If you believe this is an error, please appeal.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","domain":"cloudcode-pa.googleapis.com","metadata":{"appeal_url":"https://support.google.com/accounts/troubleshooter/2402620?ref=synthetic&x=1"}}]}}`, "BEE-ANTIGRAVITY-DISABLED", "Google has disabled Antigravity for this account", "https://support.google.com/accounts/troubleshooter/2402620?ref=synthetic&x=1"},
		"verification": {`{"error":{"code":403,"message":"Verify your account to continue.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED","metadata":{"validation_url":"https://accounts.google.com/signin/continue?sarp=1&scc=1"}}]}}`, "BEE-ANTIGRAVITY-VERIFY", "Google asks you to verify this account", "https://accounts.google.com/signin/continue?sarp=1&scc=1"},
		"link in text": {`{"error":{"code":403,"message":"Please verify your account at https://accounts.google.com/verify?t=synthetic to continue","status":"PERMISSION_DENIED"}}`, "BEE-ANTIGRAVITY-VERIFY", "verify this account", "https://accounts.google.com/verify?t=synthetic"},
		"forbidden":    {`{"error":{"code":403,"message":"The caller does not have permission","status":"PERMISSION_DENIED","details":[{"reason":"SUBSCRIPTION_REQUIRED","metadata":{"appeal_url":"javascript:alert(1)"}}]}}`, "BEE-ANTIGRAVITY-FORBIDDEN", "Google refused this account's Antigravity request", "HTTP 403"},
	} {
		t.Run(name, func(t *testing.T) {
			google := antigravityCapabilityGoogle(t, googleDaily)
			google.answer[googleDaily+"fetchAvailableModels"] = googleAnswer(403, test.body)
			var source antigravityCapabilitySource
			snapshot := source.observe(context.Background(), credential, 1, google)
			code, summary, fix, _ := Coded(source.problem)
			if snapshot.Status != "unknown" || !snapshot.ValidFor(beewire.GooglePlatform, time.Now()) || code != test.code || !strings.Contains(summary, test.cause) || !strings.Contains(summary, test.detail) || fix == "" {
				t.Fatalf("status=%s problem=%v", snapshot.Status, source.problem)
			}
			// What Google names is offered to open only when it is an address.
			if strings.Contains(summary, "javascript:alert(1) (") {
				t.Fatal("something that is no address was offered to open")
			}
			// The operator is shown it once, in the catalog's words.
			var out bytes.Buffer
			source.announce(&out)
			source.announce(&out)
			if strings.Count(out.String(), test.cause) != 1 {
				t.Fatalf("announced %q", out.String())
			}
			assertNoAntigravitySecrets(t, out.String()+summary)
			if source.wantsRefresh(antigravityDigest(credential.AccessToken), time.Now()) {
				t.Fatal("a refused account asked for a refresh")
			}
			// The command returns the same problem.
			_, store := antigravityFixture(t, credential)
			if _, err := readAntigravityCapabilities(context.Background(), store, google); err == nil || !strings.Contains(err.Error(), test.code) {
				t.Fatal("antigravity-status --capabilities hid the refusal", err)
			}
		})
	}
}

// Google answering 401 to a token that has time left is the token going
// stale, which a refresh mends: Hive is asked for one, once.
func TestAntigravityCapabilitiesAskForARefreshOnAStaleToken(t *testing.T) {
	credential := antigravitySample(time.Now().Add(time.Hour))
	directory, _ := antigravityFixture(t, credential)
	hive := newAntigravityHive(t, credential, "")
	reports := 0
	hive.capabilityReport = func(report beewire.CapabilityReport) int {
		reports++
		if report.Status != "unknown" || report.Lease != "lease" || report.AccountGeneration != 1 || report.AccountFingerprint != credential.fingerprint() || report.CredentialRevision != antigravityDigest(credential.AccessToken) {
			t.Errorf("report %+v", report)
		}
		return 200
	}
	google := antigravityCapabilityGoogle(t, googleDaily)
	google.answer[googleDaily+"loadCodeAssist"] = googleAnswer(401, `{"error":{"code":401,"message":"Invalid bearer token","status":"UNAUTHENTICATED"}}`)
	source := &antigravitySource{directory: directory, Capabilities: true, transport: google}
	var output bytes.Buffer
	if err := source.synchronize(context.Background(), hive.state(), "lease", &output, true); err != nil {
		t.Fatal(err)
	}
	if reports != 1 || hive.maintained.RefreshRequired || !source.capabilities.wantsRefresh(antigravityDigest(credential.AccessToken), time.Now()) {
		t.Fatal("the stale token was not noticed", reports)
	}
	if err := source.synchronize(context.Background(), hive.state(), "lease", &output, false); err != nil || !hive.maintained.RefreshRequired || hive.maintenances.Load() != 2 {
		t.Fatal("Hive was not asked to refresh the stale token", err)
	}
	for range 2 {
		if err := source.synchronize(context.Background(), hive.state(), "lease", &output, true); err != nil || hive.maintained.RefreshRequired {
			t.Fatal("the same token asked for a refresh twice", err)
		}
	}
	assertNoAntigravitySecrets(t, output.String())
}

// Hive holds the credential by the time a capability report fails, so the
// failure is not one of submitting it.
func TestAntigravityFailedReportIsNotASubmissionProblem(t *testing.T) {
	credential := antigravitySample(time.Now().Add(time.Hour))
	directory, _ := antigravityFixture(t, credential)
	hive := newAntigravityHive(t, credential, "")
	hive.capabilityReport = func(beewire.CapabilityReport) int { return 503 }
	source := &antigravitySource{directory: directory, Capabilities: true, transport: antigravityCapabilityGoogle(t, googleDaily)}
	if err := source.synchronize(context.Background(), hive.state(), "lease", io.Discard, true); err == nil || submissionProblemOf(err) != nil {
		t.Fatalf("a failed report: %v, taken for %+v", err, submissionProblemOf(err))
	}
}

func TestAntigravityRuntimeReportsCapabilitiesToHive(t *testing.T) {
	credential := antigravitySample(time.Now().Add(time.Hour))
	directory, _ := antigravityFixture(t, credential)
	hive := newAntigravityHive(t, credential, "")
	hive.account.SourceValidUntil = time.Now().Add(45 * time.Second)
	var reports []beewire.CapabilityReport
	hive.capabilityReport = func(report beewire.CapabilityReport) int {
		reports = append(reports, report)
		return 200
	}
	google := antigravityCapabilityGoogle(t, googleDaily)
	cfg := &egressConfig{Targets: []string{beewire.AntigravityHost, beewire.AntigravityDailyHost}, Antigravity: &antigravitySource{Capabilities: true, transport: google}}
	cfg.useStateDirectory(directory)
	sources := cfg.fileSources()
	if len(sources) != 1 || sources[0].name != "antigravity" || sources[0].platform != beewire.GooglePlatform || sources[0].label() != "Google" || sources[0].wanted == nil {
		t.Fatalf("sources %+v", sources)
	}
	var output bytes.Buffer
	if err := sources[0].synchronize(context.Background(), hive.state(), "lease", &output, true); err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0].Status != "ready" || reports[0].Plan != "pro" || len(reports[0].Models) != 7 || len(reports[0].Windows) != 4 || reports[0].ClientVersion != "" || reports[0].ReuseMetadata ||
		!slices.Contains(reports[0].Models, "gemini-3.1-flash-image") || !slices.Contains(reports[0].Models, "gemini-nano-banana-3") ||
		reports[0].AccountFingerprint != credential.fingerprint() || reports[0].CredentialRevision != antigravityDigest(credential.AccessToken) || !reports[0].ValidFor(beewire.GooglePlatform, time.Now()) {
		t.Fatalf("reports %+v", reports)
	}
	// A quiet cycle idles; Hive asking for a report is answered once the
	// last attempt is far enough back, with the metadata Hive already has.
	if err := sources[0].synchronize(context.Background(), hive.state(), "lease", &output, false); err != nil || len(reports) != 1 || hive.maintenances.Load() != 1 {
		t.Fatal("a quiet cycle talked to Hive", err, len(reports))
	}
	cfg.control(beewire.Control{Control: beewire.ControlCapabilities, Platform: beewire.GooglePlatform})
	if !cfg.antigravityCapabilityWanted.Load() {
		t.Fatal("Hive's capability request did not reach the source")
	}
	cfg.Antigravity.lastCapabilityAttempt = time.Now().Add(-11 * time.Second)
	if err := cfg.Antigravity.synchronize(context.Background(), hive.state(), "lease", &output, false); err != nil || len(reports) != 2 || !reports[1].ReuseMetadata || reports[1].Plan != "" || len(reports[1].Models) != 0 || len(reports[1].Windows) != 4 || cfg.antigravityCapabilityWanted.Load() {
		t.Fatalf("requested report: %v %+v", err, reports)
	}
	assertNoAntigravitySecrets(t, output.String())
}

func TestAntigravityModelsAreTheGeminiClaudeAndImageModels(t *testing.T) {
	listed := map[string]json.RawMessage{"gemini-pro-agent": nil, "gemini-2.5-flash": nil, "Gemini-upper": nil, "gemini-": nil, "claude-opus-4-5": nil, "models/gemini-2.5-pro": nil, "gpt-oss-120b-medium": nil, "tab_flash_lite_preview": nil}
	if got := antigravityModels(listed, nil); !slices.Equal(got, []string{"claude-opus-4-5", "gemini-", "gemini-2.5-flash", "gemini-pro-agent"}) {
		t.Fatal(got)
	}
	// An image generation model is one the listing names, whatever it is
	// called: gemini-nano-banana-3 and nano-banana-4 have no "image" in them.
	// A model the listing does not name is not made one by "image" in its
	// name, and is reported as the Gemini model it is. A name the listing
	// has no model for, or one that is no model ID, is not reported.
	listed = map[string]json.RawMessage{"gemini-4-carbon": nil, "gemini-3.1-flash-image": nil, "gemini-nano-banana-3": nil, "nano-banana-4": nil, "gemini-4-image-reader": nil, "models/imagen-9": nil, "gpt-oss-120b-medium": nil}
	images := []string{"gemini-nano-banana-3", "gemini-3.1-flash-image", "nano-banana-4", "models/imagen-9", "imagen-unlisted"}
	if got := antigravityModels(listed, images); !slices.Equal(got, []string{"gemini-3.1-flash-image", "gemini-4-carbon", "gemini-4-image-reader", "gemini-nano-banana-3", "nano-banana-4"}) {
		t.Fatal(got)
	}
	// Without the listing's word only the name's prefix is left to go by.
	if got := antigravityModels(listed, nil); !slices.Equal(got, []string{"gemini-3.1-flash-image", "gemini-4-carbon", "gemini-4-image-reader", "gemini-nano-banana-3"}) {
		t.Fatal(got)
	}
	for i := range 200 {
		listed[fmt.Sprintf("gemini-synthetic-%03d", i)] = nil
	}
	got := antigravityModels(listed, images)
	if len(got) != 128 || !slices.IsSorted(got) || !beewire.ValidModelIDs(got) {
		t.Fatal("the listing is not bounded to what a report may carry", len(got))
	}
	if got := antigravityModels(map[string]json.RawMessage{}, images); got == nil || len(got) != 0 {
		t.Fatal("an empty listing", got)
	}
}

func TestAntigravityImageModelsAreTheOnesTheListingNames(t *testing.T) {
	if got := antigravityImageModels(json.RawMessage(`["gemini-nano-banana-3","gemini-3.1-flash-image"]`)); !slices.Equal(got, []string{"gemini-nano-banana-3", "gemini-3.1-flash-image"}) {
		t.Fatal(got)
	}
	// A listing without the field, or with one that is not a list of names,
	// names no image model.
	for _, raw := range []string{``, `null`, `[]`, `{}`, `"gemini-nano-banana-3"`, `["gemini-nano-banana-3",3]`, `[`} {
		if got := antigravityImageModels(json.RawMessage(raw)); len(got) != 0 {
			t.Fatalf("%q named %v", raw, got)
		}
	}
	// Such a field does not cost the account the rest of its report.
	google := antigravityCapabilityGoogle(t, googleDaily)
	google.answer[googleDaily+"fetchAvailableModels"] = googleAnswer(200, `{"models":{"gemini-4-carbon":{},"nano-banana-4":{},"gemini-3.1-flash-image":{}},"imageGenerationModelIds":{"nano-banana-4":true}}`)
	var source antigravityCapabilitySource
	snapshot := source.observe(context.Background(), antigravitySample(time.Now().Add(time.Hour)), 1, google)
	if snapshot.Status != "ready" || !slices.Equal(snapshot.Models, []string{"gemini-3.1-flash-image", "gemini-4-carbon"}) {
		t.Fatalf("status=%s failure=%q models=%v", snapshot.Status, source.failure, snapshot.Models)
	}
}

// Google refusing Bee's own query of an account, asking its owner to verify
// it or appeal, reaches Hive with the report, so the Provider is told before
// any request reaches the account; a query Google answers carries none.
func TestAntigravityReportCarriesGooglesNotice(t *testing.T) {
	credential := antigravitySample(time.Now().Add(time.Hour))
	for name, test := range map[string]struct {
		body, reason, url string
	}{
		"verification": {`{"error":{"code":403,"message":"Verify your account to continue.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED","metadata":{"validation_url":"https://accounts.google.com/v3/signin/continue?plt=synthetic&sarp=1"}}]}}`, beewire.NoticeValidationRequired, "https://accounts.google.com/v3/signin/continue?plt=synthetic&sarp=1"},
		"suspension":   {`{"error":{"code":403,"message":"Gemini has been disabled in this account for violation of Terms of Service.","status":"PERMISSION_DENIED","details":[{"reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://support.google.com/accounts/troubleshooter/2402620?ref=synthetic"}}]}}`, beewire.NoticeTermsOfService, "https://support.google.com/accounts/troubleshooter/2402620?ref=synthetic"},
		"no address":   {`{"error":{"code":403,"message":"Verify your account to continue.","status":"PERMISSION_DENIED","details":[{"reason":"VALIDATION_REQUIRED","metadata":{"validation_url":"javascript:alert(1)"}}]}}`, beewire.NoticeValidationRequired, ""},
		"forbidden":    {`{"error":{"code":403,"message":"The caller does not have permission","status":"PERMISSION_DENIED"}}`, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			directory, _ := antigravityFixture(t, credential)
			hive := newAntigravityHive(t, credential, "")
			var reports []beewire.CapabilityReport
			hive.capabilityReport = func(report beewire.CapabilityReport) int {
				reports = append(reports, report)
				return 200
			}
			google := antigravityCapabilityGoogle(t, googleDaily)
			google.answer[googleDaily+"retrieveUserQuotaSummary"] = googleAnswer(403, test.body)
			source := &antigravitySource{directory: directory, Capabilities: true, transport: google}
			var output bytes.Buffer
			if err := source.synchronize(context.Background(), hive.state(), "lease", &output, true); err != nil {
				t.Fatal(err)
			}
			if len(reports) != 1 || reports[0].Status != "unknown" {
				t.Fatalf("reports %+v", reports)
			}
			notice := reports[0].Notice
			switch {
			case test.reason == "" && notice != nil:
				t.Fatalf("a refusal that asked nothing of the owner sent %+v", notice)
			case test.reason != "" && (notice == nil || notice.Reason != test.reason || notice.URL != test.url || notice.At.IsZero() || !notice.Valid()):
				t.Fatalf("notice %+v", notice)
			}
			if test.url != "" && !strings.Contains(output.String(), test.url) {
				t.Fatalf("the operator was not shown the address: %s", output.String())
			}
			// Once Google answers, the next report carries no notice.
			google.answer[googleDaily+"retrieveUserQuotaSummary"] = antigravityCapabilityGoogle(t, googleDaily).answer[googleDaily+"retrieveUserQuotaSummary"]
			if err := source.synchronize(context.Background(), hive.state(), "lease", &output, true); err != nil {
				t.Fatal(err)
			}
			if len(reports) != 2 || reports[1].Status != "ready" || reports[1].Notice != nil {
				t.Fatalf("after Google answered: %+v", reports[1:])
			}
		})
	}
}

// The address Google gives for verifying an account is printed on a line of
// its own, where it can be copied whole, and kept as a field of the JSON.
func TestAccountStatusShowsGooglesAddressOnItsOwnLine(t *testing.T) {
	const link = "https://accounts.google.com/v3/signin/continue?plt=synthetic&sarp=1"
	err := antigravityProblem(&antigravityFailure{call: "retrieveUserQuotaSummary", status: 403, detail: `{"error":{"code":403}}`, refusal: "validation", link: link})
	report := newReportError(err)
	if report.Code != "BEE-ANTIGRAVITY-VERIFY" || report.Link != link {
		t.Fatalf("report %+v", report)
	}
	if text := formatReportError(report); !strings.Contains(text, "\n                Link: "+link+"\n") || !strings.Contains(text, "Fix: ") {
		t.Fatalf("formatted %q", text)
	}
	raw, _ := json.Marshal(report)
	var decoded struct {
		Link string `json:"link"`
	}
	if json.Unmarshal(raw, &decoded) != nil || decoded.Link != link {
		t.Fatalf("json %s", raw)
	}
	// A refusal without an address prints no line for it.
	if text := formatReportError(newReportError(antigravityProblem(&antigravityFailure{call: "loadCodeAssist", status: 403, refusal: "forbidden"}))); strings.Contains(text, "Link:") {
		t.Fatalf("formatted %q", text)
	}
}
