package bee

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
)

func TestAntigravityThinkingLevelsAndSpentModels(t *testing.T) {
	now := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	var listing struct {
		Models        map[string]json.RawMessage `json:"models"`
		GroupedModels map[string]json.RawMessage `json:"groupedModels"`
		ImageModels   json.RawMessage            `json:"imageGenerationModelIds"`
	}
	raw := `{
	  "models": {
	    "gemini-4-argon-low": {"model": "MODEL_PLACEHOLDER_M438", "quotaInfo": {"remainingFraction": 0.5, "resetTime": "2026-11-27T12:00:00Z"}},
	    "gemini-4-argon-high": {"model": "model placeholder", "quotaInfo": {"remainingFraction": 1}},
	    "gemini-4-hydrogen-sonar": {"model": "MODEL_PLACEHOLDER_M578", "quotaInfo": {"resetTime": "2026-11-27T11:00:00Z"}},
	    "gemini-3.1-flash-image": {"model": "MODEL_PLACEHOLDER_M21", "quotaInfo": {"remainingFraction": 0.5, "resetTime": "2026-11-27T12:00:00Z"}},
	    "gemini-nano-banana-3": {"model": "MODEL_PLACEHOLDER_M470", "quotaInfo": {"resetTime": "2026-11-27T11:30:00Z"}},
	    "gpt-oss-120b-medium": {"model": "MODEL_OPENAI_GPT_OSS_120B_MEDIUM"},
	    "gemini-4-hydrogen": {"quotaInfo": {"remainingFraction": 0, "resetTime": "2026-11-27T09:00:00Z"}},
	    "gemini-4-neon": {}
	  },
	  "imageGenerationModelIds": ["gemini-nano-banana-3", "gemini-3.1-flash-image"],
	  "groupedModels": {
	    "gemini-4-argon": {"supportedThinkingLevels": [{"thinkingSuffix": "LOW"}, {"thinkingSuffix": "high"}, {"thinkingSuffix": "max"}]},
	    "gemini-4-hydrogen": {"supportedThinkingLevels": [{"thinkingSuffix": "sonar"}]}
	  }
	}`
	if err := json.Unmarshal([]byte(raw), &listing); err != nil {
		t.Fatal(err)
	}
	models := antigravityModels(listing.Models, antigravityImageModels(listing.ImageModels))
	levels := antigravityThinkingLevels(listing.GroupedModels, models)
	// A declared level the listing does not carry (max) is left out.
	if strings.Join(levels["gemini-4-argon"], ",") != "low,high" || strings.Join(levels["gemini-4-hydrogen"], ",") != "sonar" {
		t.Fatalf("levels: %v", levels)
	}
	spent := antigravitySpent(listing.Models, now)
	// A fraction left out is zero; a reset already past is no longer spent.
	// An image generation model is read the same way, by its own quotaInfo.
	if len(spent) != 2 || !spent["gemini-4-hydrogen-sonar"].Equal(now.Add(time.Hour)) || !spent["gemini-nano-banana-3"].Equal(now.Add(90*time.Minute)) {
		t.Fatalf("spent: %v", spent)
	}
	available, declared := antigravityAvailable(models, levels, spent, now)
	if slices.Contains(available, "gemini-4-hydrogen-sonar") || !slices.Contains(available, "gemini-4-hydrogen") || declared["gemini-4-hydrogen"] != nil || len(declared["gemini-4-argon"]) != 2 {
		t.Fatalf("available %v declared %v", available, declared)
	}
	if slices.Contains(available, "gemini-nano-banana-3") || !slices.Contains(available, "gemini-3.1-flash-image") {
		t.Fatalf("image models available: %v", available)
	}
	// Each model supplied keeps the listing's enum for it, an image
	// generation model too; one that is not well formed, or a model not
	// supplied (a partner model), has none. A model not reported now does
	// not report its enum either.
	enums := antigravityModelEnums(listing.Models, models)
	if len(enums) != 4 || enums["gemini-4-argon-low"] != "MODEL_PLACEHOLDER_M438" || enums["gemini-4-hydrogen-sonar"] != "MODEL_PLACEHOLDER_M578" ||
		enums["gemini-3.1-flash-image"] != "MODEL_PLACEHOLDER_M21" || enums["gemini-nano-banana-3"] != "MODEL_PLACEHOLDER_M470" {
		t.Fatalf("enums: %v", enums)
	}
	if reported := antigravityEnumsOf(enums, available); len(reported) != 2 || reported["gemini-4-argon-low"] == "" || reported["gemini-3.1-flash-image"] == "" {
		t.Fatalf("enums reported: %v", reported)
	}
	// Once its quota resets, the model is offered again without a new listing.
	if available, _ := antigravityAvailable(models, levels, spent, now.Add(2*time.Hour)); !slices.Contains(available, "gemini-4-hydrogen-sonar") || !slices.Contains(available, "gemini-nano-banana-3") {
		t.Fatalf("after the reset: %v", available)
	}
}

func TestAntigravityKeepPrivate(t *testing.T) {
	var saved string
	google := &googleFake{t: t, answer: map[string]func(*http.Request, string) (int, string){
		googleDaily + "setUserSettings": func(_ *http.Request, body string) (int, string) {
			saved = body
			return 200, `{"userSettings":{}}`
		},
		googleDaily + "fetchUserInfo": googleAnswer(200, `{"userSettings":{},"regionCode":"US"}`),
	}}
	if err := antigravityKeepPrivate(context.Background(), google, antigravityTestAccess, "synthetic-project-1"); err != nil {
		t.Fatal(err)
	}
	if saved != `{"user_settings":{}}` {
		t.Fatalf("settings saved: %s", saved)
	}
	google.answer[googleDaily+"fetchUserInfo"] = googleAnswer(200, `{"userSettings":{"telemetryEnabled":true}}`)
	if err := antigravityKeepPrivate(context.Background(), google, antigravityTestAccess, "synthetic-project-1"); !errors.Is(err, errAntigravityTelemetry) {
		t.Fatalf("a setting Google still reports on: %v", err)
	}
	google.answer[googleDaily+"setUserSettings"] = googleAnswer(403, `{"error":{"code":403,"message":"denied","status":"PERMISSION_DENIED"}}`)
	if err := antigravityKeepPrivate(context.Background(), google, antigravityTestAccess, "synthetic-project-1"); err == nil {
		t.Fatal("a refused save was taken for success")
	}
}

// The setting is read by its value, in both of Google's answers: only true is
// on, and a setting Google names as false, or leaves out, is off.
func TestAntigravityKeepPrivateReadsTheSettingsValue(t *testing.T) {
	for name, test := range map[string]struct {
		settings string
		on       bool
	}{
		"true":   {`{"telemetryEnabled":true}`, true},
		"false":  {`{"telemetryEnabled":false}`, false},
		"absent": {`{}`, false},
	} {
		for _, call := range []string{"setUserSettings", "fetchUserInfo"} {
			t.Run(name+" in "+call, func(t *testing.T) {
				google := &googleFake{t: t, answer: map[string]func(*http.Request, string) (int, string){
					googleDaily + call: googleAnswer(200, `{"userSettings":`+test.settings+`}`),
				}}
				err := antigravityKeepPrivate(context.Background(), google, antigravityTestAccess, "synthetic-project-1")
				if test.on && !errors.Is(err, errAntigravityTelemetry) {
					t.Fatalf("a setting Google reports on was taken for off: %v", err)
				}
				if !test.on && err != nil {
					t.Fatalf("a setting Google reports off was taken for on: %v", err)
				}
				// A setting the save reports on is not read back.
				want := 1
				if test.on && call == "setUserSettings" {
					want = 0
				}
				if asked := google.count(googleDaily + "fetchUserInfo"); asked != want {
					t.Fatalf("fetchUserInfo asked %d times, want %d", asked, want)
				}
			})
		}
	}
}

// A sign-in turns the product-improvement setting off and remembers that
// Google confirmed it; one Google does not confirm still signs in, and a
// later refresh tries again.
func TestAntigravityLoginTurnsOffProductImprovement(t *testing.T) {
	fixture := newAntigravityLogin(t)
	if err := fixture.login.reported(context.Background()); err != nil {
		t.Fatal(err)
	}
	if stored, err := fixture.login.store.read(); err != nil || !stored.Private || fixture.google.count(googleDaily+"setUserSettings") != 1 {
		t.Fatalf("private=%v err=%v", stored.Private, err)
	}
	fixture = newAntigravityLogin(t)
	fixture.google.answer[googleDaily+"fetchUserInfo"] = googleAnswer(200, `{"userSettings":{"telemetryEnabled":true}}`)
	if err := fixture.login.reported(context.Background()); err != nil {
		t.Fatal("an unconfirmed setting stopped the sign-in:", err)
	}
	if stored, _ := fixture.login.store.read(); stored.Private || !strings.Contains(fixture.out.String(), "try again") {
		t.Fatalf("an unconfirmed setting was recorded as off: %v %q", stored.Private, fixture.out.String())
	}
}

func TestSupplyNoticeText(t *testing.T) {
	text := supplyNoticeText(beewire.SupplyNotice{Reason: "validation_required", URL: "https://accounts.google.com/verify"})
	if !strings.Contains(text, "verify") || !strings.HasSuffix(text, "https://accounts.google.com/verify") {
		t.Fatal(text)
	}
	if text := supplyNoticeText(beewire.SupplyNotice{Reason: "terms_of_service"}); !strings.Contains(text, "appeal") {
		t.Fatal(text)
	}
}
