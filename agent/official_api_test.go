package bee

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
	"github.com/tokhive/tee/tee"
)

// officialHive records what a Bee registers and reports for official keys.
type officialHive struct {
	mu         sync.Mutex
	inbox      tee.InboxPublic
	registered []beewire.CredentialRegistration
	reports    map[string][]beewire.OfficialAPIStatus
	// keyQuota is a Hive that takes a Coding Plan key's quota.
	keyQuota bool
}

func (h *officialHive) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch r.URL.Path {
	case "/api/bee/credential-key":
		json.NewEncoder(w).Encode(h.inbox)
	case "/api/bee/credentials":
		var input beewire.CredentialRegistration
		json.NewDecoder(r.Body).Decode(&input)
		h.registered = append(h.registered, input)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"status": "registered", "key_quota": h.keyQuota})
	case "/api/bee/openai-api/status", "/api/bee/claude-api/status", "/api/bee/gemini-api/status", "/api/bee/vertex-api/status", "/api/bee/zhipu-api/status", "/api/bee/zhipu-coding/status", "/api/bee/kimi-api/status", "/api/bee/kimi-coding/status", "/api/bee/deepseek-api/status":
		var input beewire.OfficialAPIStatus
		json.NewDecoder(r.Body).Decode(&input)
		h.reports[r.URL.Path] = append(h.reports[r.URL.Path], input)
		io.WriteString(w, `{"status":"reported"}`)
	default:
		http.NotFound(w, r)
	}
}

func TestClaudeAPISynchronization(t *testing.T) {
	inbox, err := tee.GenerateInboxKey()
	if err != nil {
		t.Fatal(err)
	}
	hive := &officialHive{inbox: inbox.Public(), reports: map[string][]beewire.OfficialAPIStatus{}}
	server := httptest.NewServer(hive)
	defer server.Close()
	// The Claude listing is paged and names an older alias by its snapshot.
	var pages []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("X-Api-Key") != "sk-ant-platform" || r.Header.Get("Anthropic-Version") != "2023-06-01" || r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		pages = append(pages, r.URL.RawQuery)
		if r.URL.Query().Get("after_id") == "" {
			io.WriteString(w, `{"data":[{"id":"claude-opus-5-5"},{"id":"claude-unselected"}],"has_more":true,"last_id":"claude-unselected"}`)
			return
		}
		io.WriteString(w, `{"data":[{"id":"claude-haiku-4-5-20251001"},{"id":"claude-sonnet-4-5-not-a-date"}],"has_more":false,"last_id":"claude-sonnet-4-5-not-a-date"}`)
	}))
	defer upstream.Close()
	cfg := &egressConfig{
		Targets:    []string{"127.0.0.1:1"},
		InboxKeyID: "",
		ClaudeAPI:  &officialAPISource{KeyFile: writeKey(t, "sk-ant-platform", 0600), Models: []string{"claude-opus-5-5", "claude-haiku-4-5", "claude-sonnet-4-5"}, LocalURL: upstream.URL},
	}
	cfg.ClaudeAPI.platform = &claudeAPI
	if err := cfg.ClaudeAPI.validate(true); err != nil {
		t.Fatal(err)
	}
	state := localState{Hive: server.URL, Credential: "device-secret", Identity: &beewire.Identity{ID: "device-1"}}
	var out strings.Builder
	if err := cfg.synchronizeClaudeAPI(context.Background(), state, "lease-1", &out, true); err != nil {
		t.Fatal(err)
	}
	if len(hive.registered) != 1 {
		t.Fatalf("registered %d times", len(hive.registered))
	}
	registration := hive.registered[0]
	if registration.ClaudeAPI == nil || registration.OpenAIAPI != nil || registration.ClaudeAPI.KeyFingerprint != fingerprint("sk-ant-platform") {
		t.Fatalf("registration: %+v", registration)
	}
	opened, provider, err := inbox.Open(registration.Envelope)
	if err != nil || provider != beewire.ProviderID("device-1") || opened.Header != "x-api-key" || opened.Scheme != "" || opened.Token != "sk-ant-platform" {
		t.Fatalf("envelope does not carry the key in x-api-key: %+v %v", opened.Header, err)
	}
	reports := hive.reports["/api/bee/claude-api/status"]
	if len(reports) != 1 || !reports[0].Ready || strings.Join(reports[0].Models, ",") != "claude-opus-5-5,claude-haiku-4-5" {
		t.Fatalf("report: %+v", reports)
	}
	if len(pages) != 2 || !strings.Contains(pages[1], "after_id=claude-unselected") {
		t.Fatalf("pages: %v", pages)
	}
	if len(hive.reports["/api/bee/openai-api/status"]) != 0 {
		t.Fatal("a Claude key reported as an OpenAI key")
	}
}

func TestGeminiAPISynchronization(t *testing.T) {
	inbox, err := tee.GenerateInboxKey()
	if err != nil {
		t.Fatal(err)
	}
	hive := &officialHive{inbox: inbox.Public(), reports: map[string][]beewire.OfficialAPIStatus{}}
	server := httptest.NewServer(hive)
	defer server.Close()
	// Google names each model "models/<id>" and pages with a token.
	var pages []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models" || r.Header.Get("X-Goog-Api-Key") != "AIza-studio-key" || r.Header.Get("Authorization") != "" || r.URL.Query().Get("key") != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		pages = append(pages, r.URL.RawQuery)
		if r.URL.Query().Get("pageToken") == "" {
			io.WriteString(w, `{"models":[{"name":"models/gemini-4-neon"},{"name":"models/gemini-embedding-2"}],"nextPageToken":"page-2"}`)
			return
		}
		io.WriteString(w, `{"models":[{"name":"models/gemini-4-argon"},{"name":"models/gemini-4-argon-preview"}]}`)
	}))
	defer upstream.Close()
	cfg := &egressConfig{
		Targets:   []string{"127.0.0.1:1"},
		GeminiAPI: &officialAPISource{KeyFile: writeKey(t, "AIza-studio-key", 0600), Models: []string{"gemini-4-neon", "gemini-4-argon", "gemini-4-carbon"}, LocalURL: upstream.URL},
	}
	cfg.GeminiAPI.platform = &geminiAPI
	if err := cfg.GeminiAPI.validate(true); err != nil {
		t.Fatal(err)
	}
	state := localState{Hive: server.URL, Credential: "device-secret", Identity: &beewire.Identity{ID: "device-1"}}
	var out strings.Builder
	if err := cfg.synchronizeGeminiAPI(context.Background(), state, "lease-1", &out, true); err != nil {
		t.Fatal(err)
	}
	if len(hive.registered) != 1 {
		t.Fatalf("registered %d times", len(hive.registered))
	}
	registration := hive.registered[0]
	if registration.GeminiAPI == nil || registration.ClaudeAPI != nil || registration.OpenAIAPI != nil || registration.GeminiAPI.KeyFingerprint != fingerprint("AIza-studio-key") {
		t.Fatalf("registration: %+v", registration)
	}
	opened, provider, err := inbox.Open(registration.Envelope)
	if err != nil || provider != beewire.ProviderID("device-1") || opened.Header != "x-goog-api-key" || opened.Scheme != "" || opened.Token != "AIza-studio-key" {
		t.Fatalf("envelope does not carry the key in x-goog-api-key: %+v %v", opened.Header, err)
	}
	reports := hive.reports["/api/bee/gemini-api/status"]
	if len(reports) != 1 || !reports[0].Ready || strings.Join(reports[0].Models, ",") != "gemini-4-neon,gemini-4-argon" {
		t.Fatalf("report: %+v", reports)
	}
	if len(pages) != 2 || !strings.Contains(pages[0], "pageSize=1000") || !strings.Contains(pages[1], "pageToken=page-2") {
		t.Fatalf("pages: %v", pages)
	}
	if len(hive.reports["/api/bee/openai-api/status"])+len(hive.reports["/api/bee/claude-api/status"]) != 0 {
		t.Fatal("a Gemini key reported as another platform's key")
	}
}

func TestGeminiAPIConfigNeedsItsTarget(t *testing.T) {
	cfg := &egressConfig{Targets: []string{"chatgpt.com:443"}, GeminiAPI: &officialAPISource{KeyFile: writeKey(t, "AIza-studio-key", 0600), Models: []string{"gemini-4-neon"}}}
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "generativelanguage.googleapis.com:443") {
		t.Fatalf("missing target accepted: %v", err)
	}
	cfg.Targets = []string{"generativelanguage.googleapis.com:443"}
	if err := cfg.validate(); err != nil {
		t.Fatalf("Gemini API configuration rejected: %v", err)
	}
	if cfg.GeminiAPI.spec() != &geminiAPI {
		t.Fatal("gemini_api is not treated as a Gemini key")
	}
	empty := &egressConfig{Targets: []string{"generativelanguage.googleapis.com:443"}, GeminiAPI: &officialAPISource{KeyFile: cfg.GeminiAPI.KeyFile}}
	if err := empty.validate(); err == nil || !strings.Contains(err.Error(), "BEE-CONFIG-GEMINI-API") {
		t.Fatalf("empty model selection accepted: %v", err)
	}
}

func TestClaudeAPIConfigNeedsItsTarget(t *testing.T) {
	cfg := &egressConfig{Targets: []string{"chatgpt.com:443"}, ClaudeAPI: &officialAPISource{KeyFile: writeKey(t, "sk-ant-platform", 0600), Models: []string{"claude-opus-5-5"}}}
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "api.anthropic.com:443") {
		t.Fatalf("missing target accepted: %v", err)
	}
	cfg.Targets = []string{"api.anthropic.com:443"}
	if err := cfg.validate(); err != nil {
		t.Fatalf("Claude API configuration rejected: %v", err)
	}
	if cfg.ClaudeAPI.spec() != &claudeAPI {
		t.Fatal("claude_api is not treated as a Claude key")
	}
	empty := &egressConfig{Targets: []string{"api.anthropic.com:443"}, ClaudeAPI: &officialAPISource{KeyFile: cfg.ClaudeAPI.KeyFile}}
	if err := empty.validate(); err == nil || !strings.Contains(err.Error(), "BEE-CONFIG-CLAUDE-API") {
		t.Fatalf("empty model selection accepted: %v", err)
	}
}

// Vertex AI lists models to OAuth callers only, so a Vertex key probes each
// selected model with countTokens: a model that counts, or is rate limited,
// is listed; one Google does not serve to the key is not.
func TestVertexAPISynchronization(t *testing.T) {
	inbox, err := tee.GenerateInboxKey()
	if err != nil {
		t.Fatal(err)
	}
	hive := &officialHive{inbox: inbox.Public(), reports: map[string][]beewire.OfficialAPIStatus{}}
	server := httptest.NewServer(hive)
	defer server.Close()
	var mu sync.Mutex
	var probes []string
	answer := map[string]int{"gemini-4-neon": 200, "gemini-4-argon": 429, "gemini-4-carbon": 404}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		model, ok := strings.CutPrefix(r.URL.Path, "/v1/projects/my-project-123456/locations/global/publishers/google/models/")
		model, counts := strings.CutSuffix(model, ":countTokens")
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || !ok || !counts || r.Header.Get("Authorization") != "" || r.URL.RawQuery != "" || !strings.Contains(string(body), `"contents"`) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		probes = append(probes, model)
		if r.Header.Get("X-Goog-Api-Key") != "AQ.vertex-key" {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"API_KEY_INVALID"}]}}`)
			return
		}
		w.WriteHeader(answer[model])
		io.WriteString(w, `{"totalTokens":1}`)
	}))
	defer upstream.Close()
	cfg := &egressConfig{
		Targets:   []string{"127.0.0.1:1"},
		VertexAPI: &officialAPISource{KeyFile: writeKey(t, "AQ.vertex-key", 0600), Models: []string{"gemini-4-neon", "gemini-4-argon", "gemini-4-carbon"}, Project: "my-project-123456", LocalURL: upstream.URL},
	}
	cfg.VertexAPI.platform = &vertexAPI
	if err := cfg.VertexAPI.validate(true); err != nil {
		t.Fatal(err)
	}
	state := localState{Hive: server.URL, Credential: "device-secret", Identity: &beewire.Identity{ID: "device-1"}}
	var out strings.Builder
	if err := cfg.synchronizeVertexAPI(context.Background(), state, "lease-1", &out, true); err != nil {
		t.Fatal(err)
	}
	if len(hive.registered) != 1 {
		t.Fatalf("registered %d times", len(hive.registered))
	}
	registration := hive.registered[0]
	if registration.VertexAPI == nil || registration.GeminiAPI != nil || registration.VertexAPI.KeyFingerprint != fingerprint("AQ.vertex-key") {
		t.Fatalf("registration: %+v", registration)
	}
	opened, provider, err := inbox.Open(registration.Envelope)
	if err != nil || provider != beewire.ProviderID("device-1") || opened.Header != "x-goog-api-key" || opened.Scheme != "" || opened.Token != "AQ.vertex-key" {
		t.Fatalf("envelope does not carry the key in x-goog-api-key: %+v %v", opened.Header, err)
	}
	reports := hive.reports["/api/bee/vertex-api/status"]
	if len(reports) != 1 || !reports[0].Ready || strings.Join(reports[0].Models, ",") != "gemini-4-neon,gemini-4-argon" {
		t.Fatalf("report: %+v", reports)
	}
	if strings.Join(probes, ",") != "gemini-4-neon,gemini-4-argon,gemini-4-carbon" {
		t.Fatalf("probes: %v", probes)
	}
	if len(hive.reports["/api/bee/gemini-api/status"]) != 0 {
		t.Fatal("a Vertex key reported as a Gemini API key")
	}

	// The next re-seal reports the probed models again without asking Google.
	cfg.VertexAPI.reportedAt = cfg.VertexAPI.reportedAt.Add(-10 * time.Second)
	if err := cfg.synchronizeVertexAPI(context.Background(), state, "lease-1", &out, false); err != nil {
		t.Fatal(err)
	}
	if reports = hive.reports["/api/bee/vertex-api/status"]; len(reports) != 2 || strings.Join(reports[1].Models, ",") != "gemini-4-neon,gemini-4-argon" || len(probes) != 3 {
		t.Fatalf("second cycle: %+v, probes %v", reports, probes)
	}

	// A new key is probed at once; one Google refuses for every model is not
	// ready.
	if err := os.WriteFile(cfg.VertexAPI.KeyFile, []byte("AQ.refused-key"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.synchronizeVertexAPI(context.Background(), state, "lease-1", &out, true); err != nil {
		t.Fatal(err)
	}
	if reports = hive.reports["/api/bee/vertex-api/status"]; len(reports) != 3 || reports[2].Ready || len(reports[2].Models) != 0 || len(probes) != 6 {
		t.Fatalf("refused key: %+v, probes %v", reports, probes)
	}
	if !strings.Contains(out.String(), "Vertex AI API model access unavailable (model check answered HTTP 400)") {
		t.Fatalf("message: %s", out.String())
	}
}

func TestVertexAPIConfigNeedsItsTarget(t *testing.T) {
	cfg := &egressConfig{Targets: []string{"generativelanguage.googleapis.com:443"}, VertexAPI: &officialAPISource{KeyFile: writeKey(t, "AQ.vertex-key", 0600), Models: []string{"gemini-4-neon"}, Project: "my-project-123456"}}
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "aiplatform.googleapis.com:443") {
		t.Fatalf("missing target accepted: %v", err)
	}
	cfg.Targets = []string{"aiplatform.googleapis.com:443"}
	if err := cfg.validate(); err != nil {
		t.Fatalf("Vertex AI API configuration rejected: %v", err)
	}
	if cfg.VertexAPI.spec() != &vertexAPI {
		t.Fatal("vertex_api is not treated as a Vertex AI key")
	}
	empty := &egressConfig{Targets: []string{"aiplatform.googleapis.com:443"}, VertexAPI: &officialAPISource{KeyFile: cfg.VertexAPI.KeyFile, Project: "my-project-123456"}}
	if err := empty.validate(); err == nil || !strings.Contains(err.Error(), "BEE-CONFIG-VERTEX-API") {
		t.Fatalf("empty model selection accepted: %v", err)
	}
	noProject := &egressConfig{Targets: []string{"aiplatform.googleapis.com:443"}, VertexAPI: &officialAPISource{KeyFile: cfg.VertexAPI.KeyFile, Models: []string{"gemini-4-neon"}}}
	if err := noProject.validate(); err == nil || !strings.Contains(err.Error(), "BEE-CONFIG-VERTEX-API") || !strings.Contains(err.Error(), "project") {
		t.Fatalf("a Vertex AI key without a project accepted: %v", err)
	}
}

// A Vertex key probes and registers under its project's global location,
// where Google offers every model it serves globally, never express mode's
// path, which Google routes to a region of its choosing.
func TestVertexAPIProject(t *testing.T) {
	inbox, err := tee.GenerateInboxKey()
	if err != nil {
		t.Fatal(err)
	}
	hive := &officialHive{inbox: inbox.Public(), reports: map[string][]beewire.OfficialAPIStatus{}}
	server := httptest.NewServer(hive)
	defer server.Close()
	var mu sync.Mutex
	var paths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		paths = append(paths, r.URL.Path)
		if !strings.HasPrefix(r.URL.Path, "/v1/projects/my-project-123456/locations/global/publishers/google/models/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		io.WriteString(w, `{"totalTokens":1}`)
	}))
	defer upstream.Close()
	cfg := &egressConfig{
		Targets:   []string{"127.0.0.1:1"},
		VertexAPI: &officialAPISource{KeyFile: writeKey(t, "AQ.vertex-key", 0600), Models: []string{"gemini-4-neon", "gemini-4-carbon"}, Project: "my-project-123456", LocalURL: upstream.URL},
	}
	cfg.VertexAPI.platform = &vertexAPI
	if err := cfg.VertexAPI.validate(true); err != nil {
		t.Fatal(err)
	}
	state := localState{Hive: server.URL, Credential: "device-secret", Identity: &beewire.Identity{ID: "device-1"}}
	var out strings.Builder
	if err := cfg.synchronizeVertexAPI(context.Background(), state, "lease-1", &out, true); err != nil {
		t.Fatal(err)
	}
	if want := "/v1/projects/my-project-123456/locations/global/publishers/google/models/gemini-4-neon:countTokens,/v1/projects/my-project-123456/locations/global/publishers/google/models/gemini-4-carbon:countTokens"; strings.Join(paths, ",") != want {
		t.Fatalf("probes: %v", paths)
	}
	if len(hive.registered) != 1 || hive.registered[0].VertexAPI == nil || hive.registered[0].VertexAPI.Project != "my-project-123456" || !hive.registered[0].VertexAPI.Valid() {
		t.Fatalf("registration does not carry the project: %+v", hive.registered)
	}
	if reports := hive.reports["/api/bee/vertex-api/status"]; len(reports) != 1 || strings.Join(reports[0].Models, ",") != "gemini-4-neon,gemini-4-carbon" {
		t.Fatalf("report: %+v", reports)
	}
}

func TestVertexAPIProjectValidation(t *testing.T) {
	key := writeKey(t, "AQ.vertex-key", 0600)
	for _, project := range []string{"my-project-123456", "474117881709", "example.com:my-project"} {
		source := &officialAPISource{KeyFile: key, Models: []string{"gemini-4-neon"}, Project: project, platform: &vertexAPI}
		if err := source.validate(true); err != nil {
			t.Fatalf("project %q rejected: %v", project, err)
		}
	}
	for _, project := range []string{"", "a/b", "../x", "-x", "x y", strings.Repeat("a", 129)} {
		source := &officialAPISource{KeyFile: key, Models: []string{"gemini-4-neon"}, Project: project, platform: &vertexAPI}
		if err := source.validate(true); err == nil || !strings.Contains(err.Error(), "BEE-CONFIG-VERTEX-API") {
			t.Fatalf("project %q accepted: %v", project, err)
		}
	}
	gemini := &officialAPISource{KeyFile: key, Models: []string{"gemini-4-neon"}, Project: "my-project-123456", platform: &geminiAPI}
	if err := gemini.validate(true); err == nil || !strings.Contains(err.Error(), "BEE-CONFIG-GEMINI-API") {
		t.Fatalf("a Gemini API key took a project: %v", err)
	}
	if (beewire.OfficialAPIKey{KeyFingerprint: fingerprint("k"), Project: "a/b"}).Valid() {
		t.Fatal("a registration with an unsafe project is valid")
	}
}

// Zhipu bills by the key, so the two kinds are two sources: each registers
// as a vendor key of its own mode and reports to its own status, and both
// list models from the same endpoint with a bearer token.
func TestZhipuSynchronization(t *testing.T) {
	inbox, err := tee.GenerateInboxKey()
	if err != nil {
		t.Fatal(err)
	}
	hive := &officialHive{inbox: inbox.Public(), reports: map[string][]beewire.OfficialAPIStatus{}}
	server := httptest.NewServer(hive)
	defer server.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if r.URL.Path != "/api/paas/v4/models" || auth != "Bearer zhipu-payg.key" && auth != "Bearer zhipu-coding.key" {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":{"code":"1000","message":"身份验证失败。"}}`)
			return
		}
		io.WriteString(w, `{"object":"list","data":[{"id":"glm-5.4","object":"model"},{"id":"glm-5.3-flash","object":"model"},{"id":"glm-4.5","object":"model"}]}`)
	}))
	defer upstream.Close()
	cfg := &egressConfig{
		Targets:     []string{"127.0.0.1:1"},
		ZhipuAPI:    &officialAPISource{KeyFile: writeKey(t, "zhipu-payg.key", 0600), Models: []string{"glm-5.4", "glm-4.5", "glm-9"}, LocalURL: upstream.URL},
		ZhipuCoding: &officialAPISource{KeyFile: writeKey(t, "zhipu-coding.key", 0600), Models: []string{"glm-5.4", "glm-5.3-flash"}, LocalURL: upstream.URL},
	}
	cfg.ZhipuAPI.platform, cfg.ZhipuCoding.platform = &zhipuAPI, &zhipuCoding
	for _, source := range cfg.officialAPIs() {
		if err := source.validate(true); err != nil {
			t.Fatal(err)
		}
	}
	state := localState{Hive: server.URL, Credential: "device-secret", Identity: &beewire.Identity{ID: "device-1"}}
	var out strings.Builder
	if err := cfg.synchronizeZhipuAPI(context.Background(), state, "lease-1", &out, true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.synchronizeZhipuCoding(context.Background(), state, "lease-1", &out, true); err != nil {
		t.Fatal(err)
	}
	if len(hive.registered) != 2 {
		t.Fatalf("registered %d times", len(hive.registered))
	}
	for i, want := range []struct{ mode, platform, key string }{{"payg", "zhipu_api", "zhipu-payg.key"}, {"coding", "zhipu_coding", "zhipu-coding.key"}} {
		registration := hive.registered[i]
		vendor := registration.VendorAPI
		if vendor == nil || registration.OpenAIAPI != nil || !vendor.Valid() || vendor.Vendor != "zhipu" || vendor.Region != "cn" || vendor.Mode != want.mode || vendor.Platform() != want.platform || vendor.KeyFingerprint != fingerprint(want.key) {
			t.Fatalf("registration %d: %+v", i, vendor)
		}
		opened, provider, err := inbox.Open(registration.Envelope)
		if err != nil || provider != beewire.ProviderID("device-1") || opened.Header != "authorization" || opened.Scheme != "Bearer" || opened.Token != want.key {
			t.Fatalf("envelope %d does not carry the key as a bearer token: %+v %v", i, opened.Header, err)
		}
	}
	payg, coding := hive.reports["/api/bee/zhipu-api/status"], hive.reports["/api/bee/zhipu-coding/status"]
	if len(payg) != 1 || !payg[0].Ready || strings.Join(payg[0].Models, ",") != "glm-5.4,glm-4.5" {
		t.Fatalf("pay-as-you-go report: %+v", payg)
	}
	if len(coding) != 1 || !coding[0].Ready || strings.Join(coding[0].Models, ",") != "glm-5.4,glm-5.3-flash" {
		t.Fatalf("Coding Plan report: %+v", coding)
	}
	if !strings.Contains(out.String(), "Zhipu API key synchronized") || !strings.Contains(out.String(), "Zhipu Coding Plan key synchronized") {
		t.Fatalf("messages: %s", out.String())
	}
}

func TestZhipuConfigNeedsItsTarget(t *testing.T) {
	cfg := &egressConfig{Targets: []string{"api.openai.com:443"}, ZhipuCoding: &officialAPISource{KeyFile: writeKey(t, "zhipu-coding.key", 0600), Models: []string{"glm-5.4"}}}
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "open.bigmodel.cn:443") {
		t.Fatalf("missing target accepted: %v", err)
	}
	cfg.Targets = []string{"open.bigmodel.cn:443"}
	if err := cfg.validate(); err != nil {
		t.Fatalf("Zhipu configuration rejected: %v", err)
	}
	if cfg.ZhipuCoding.spec() != &zhipuCoding {
		t.Fatal("zhipu_coding is not treated as a Coding Plan key")
	}
	project := &egressConfig{Targets: []string{"open.bigmodel.cn:443"}, ZhipuAPI: &officialAPISource{KeyFile: cfg.ZhipuCoding.KeyFile, Models: []string{"glm-5.4"}, Project: "p"}}
	if err := project.validate(); err == nil || !strings.Contains(err.Error(), "BEE-CONFIG-ZHIPU-API") {
		t.Fatalf("a Zhipu key with a project accepted: %v", err)
	}
}

// The key is re-sealed every 10 seconds, but the provider is not asked for its
// models that often: an answer is reused for a minute, and a listing that
// failed is left alone for 30 seconds, then twice as long each time it fails
// again. A new key, or a forced cycle, is asked at once. Every official key
// shares this, Vertex AI's probes included.
func TestOfficialAPIListingIsNotAskedOnEveryReseal(t *testing.T) {
	for _, platform := range []*officialAPIPlatform{&openaiAPI, &claudeAPI, &geminiAPI, &vertexAPI, &zhipuAPI, &zhipuCoding, &kimiCoding, &kimiAPI} {
		t.Run(platform.name, func(t *testing.T) {
			inbox, err := tee.GenerateInboxKey()
			if err != nil {
				t.Fatal(err)
			}
			hive := &officialHive{inbox: inbox.Public(), reports: map[string][]beewire.OfficialAPIStatus{}}
			server := httptest.NewServer(hive)
			defer server.Close()
			var asked, status atomic.Int32
			status.Store(http.StatusServiceUnavailable)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked.Add(1)
				if answer := int(status.Load()); answer != http.StatusOK {
					w.WriteHeader(answer)
					io.WriteString(w, `{"error":"synthetic outage"}`)
					return
				}
				switch {
				case strings.HasSuffix(r.URL.Path, ":countTokens"):
					io.WriteString(w, `{"totalTokens":1}`)
				case r.URL.Path == "/v1beta/models":
					io.WriteString(w, `{"models":[{"name":"models/test-model-1"}]}`)
				default:
					io.WriteString(w, `{"data":[{"id":"test-model-1"}]}`)
				}
			}))
			defer upstream.Close()
			source := &officialAPISource{KeyFile: writeKey(t, "synthetic-official-key-1", 0600), Models: []string{"test-model-1"}, LocalURL: upstream.URL, platform: platform}
			if platform.probe != nil {
				source.Project = "my-project-123456"
			}
			if err := source.validate(true); err != nil {
				t.Fatal(err)
			}
			var logs lockedLog
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(previous)
			state := localState{Hive: server.URL, Credential: "device-secret", Identity: &beewire.Identity{ID: "device-1"}}
			var out strings.Builder
			// reseal runs the re-seal due 10 seconds after the last one and
			// returns what Hive was told.
			reseal := func(force bool) beewire.OfficialAPIStatus {
				t.Helper()
				source.reportedAt = source.reportedAt.Add(-10 * time.Second)
				if err := source.synchronize(context.Background(), state, "lease-1", &out, force, ""); err != nil {
					t.Fatal(err)
				}
				hive.mu.Lock()
				defer hive.mu.Unlock()
				reports := hive.reports[platform.statusPath]
				return reports[len(reports)-1]
			}
			// waits checks when the provider is asked next.
			waits := func(want time.Duration) {
				t.Helper()
				if wait := time.Until(source.listedUntil); wait > want || wait < want-5*time.Second {
					t.Fatalf("asked again in %s, want %s", wait, want)
				}
			}

			// A failed listing is reported with its cause, and the re-seals
			// within its wait do not ask again.
			if report := reseal(true); report.Ready || len(report.Models) != 0 || asked.Load() != 1 {
				t.Fatalf("failing listing: %+v, asked %d", report, asked.Load())
			}
			if !strings.Contains(out.String(), "model access unavailable (model ") || !strings.Contains(out.String(), "answered HTTP 503); supply paused") {
				t.Fatalf("message: %s", out.String())
			}
			waits(30 * time.Second)
			if report := reseal(false); report.Ready || asked.Load() != 1 {
				t.Fatalf("a failed listing was asked again within its wait: %+v, asked %d", report, asked.Load())
			}
			// A second failure in a row waits twice as long.
			source.listedUntil = time.Now()
			if report := reseal(false); report.Ready || asked.Load() != 2 {
				t.Fatalf("a listing whose wait was over was not asked again: asked %d", asked.Load())
			}
			waits(time.Minute)
			text := logs.String()
			if !strings.Contains(text, "level=WARN") || !strings.Contains(text, "answered HTTP 503") || !strings.Contains(text, "platform="+platform.name) {
				t.Fatalf("the failed listing was not logged: %s", text)
			}
			if strings.Contains(text, "synthetic-official-key") || strings.Contains(text, "synthetic outage") {
				t.Fatalf("the log shows the key or the provider's answer: %s", text)
			}

			// The provider answers: the models are reported, the run of
			// failures is over, and the answer is reused for a minute.
			status.Store(http.StatusOK)
			source.listedUntil = time.Now()
			if report := reseal(false); !report.Ready || !slices.Equal(report.Models, []string{"test-model-1"}) || asked.Load() != 3 || source.listFailures != 0 {
				t.Fatalf("answering listing: %+v, asked %d, failures %d", report, asked.Load(), source.listFailures)
			}
			waits(time.Minute)
			if report := reseal(false); !report.Ready || !slices.Equal(report.Models, []string{"test-model-1"}) || asked.Load() != 3 {
				t.Fatalf("an answer was not reused within the minute: %+v, asked %d", report, asked.Load())
			}
			// A forced cycle asks at once.
			if reseal(true); asked.Load() != 4 {
				t.Fatalf("a forced cycle did not ask again: asked %d", asked.Load())
			}
			// So does a new key, whose failures count from the first wait.
			status.Store(http.StatusUnauthorized)
			if err := os.WriteFile(source.KeyFile, []byte("synthetic-official-key-2"), 0600); err != nil {
				t.Fatal(err)
			}
			if report := reseal(false); report.Ready || asked.Load() != 5 || source.listFailures != 1 {
				t.Fatalf("a new key was not asked at once: %+v, asked %d, failures %d", report, asked.Load(), source.listFailures)
			}
			waits(30 * time.Second)
		})
	}
}

func TestOfficialListingWaitDoublesUpToTenMinutes(t *testing.T) {
	// Indexed by the failures in a row; none is an answer, reused a minute.
	for failures, want := range []time.Duration{time.Minute, 30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute} {
		if got := officialListingWait(failures); got != want {
			t.Errorf("after %d failures the listing waits %s, want %s", failures, got, want)
		}
	}
	if got := officialListingWait(math.MaxInt); got != 10*time.Minute {
		t.Errorf("a long outage waits %s, want 10m0s", got)
	}
}

// A listing that got no answer says whether the provider could not be reached
// or ran out of time.
func TestOfficialAPIListingSaysWhyItGotNoAnswer(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	source := &officialAPISource{KeyFile: writeKey(t, "synthetic-official-key", 0600), Models: []string{"test-model-1"}, LocalURL: closed.URL, platform: &geminiAPI}
	if models, failure := source.listModels(context.Background(), "synthetic-official-key", false); models != nil || failure != "model listing unreachable" {
		t.Fatalf("closed listing: %v %q", models, failure)
	}
	timedOut := &url.Error{Op: "Get", URL: closed.URL, Err: context.DeadlineExceeded}
	if failure := unanswered("model listing", timedOut); failure != "model listing timed out" {
		t.Fatalf("deadline: %q", failure)
	}
	if failure := unanswered("model check", errors.New("connection refused")); failure != "model check unreachable" {
		t.Fatalf("refused: %q", failure)
	}
}

// A Coding Plan key's quota goes with its status to a Hive that takes it,
// read beside the synchronization; a pay-as-you-go key's never does, and a
// Hive that does not say it takes one gets none.
func TestZhipuCodingReportsQuota(t *testing.T) {
	inbox, err := tee.GenerateInboxKey()
	if err != nil {
		t.Fatal(err)
	}
	var quotaReads atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/paas/v4/models":
			io.WriteString(w, `{"object":"list","data":[{"id":"glm-5.4","object":"model"}]}`)
		case zhipuQuotaPath:
			if r.Header.Get("Authorization") != "zhipu-coding.key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			quotaReads.Add(1)
			io.WriteString(w, zhipuQuotaBody)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	for _, takes := range []bool{true, false} {
		hive := &officialHive{inbox: inbox.Public(), reports: map[string][]beewire.OfficialAPIStatus{}, keyQuota: takes}
		server := httptest.NewServer(hive)
		cfg := &egressConfig{
			Targets:     []string{"127.0.0.1:1"},
			ZhipuAPI:    &officialAPISource{KeyFile: writeKey(t, "zhipu-payg.key", 0600), Models: []string{"glm-5.4"}, LocalURL: upstream.URL},
			ZhipuCoding: &officialAPISource{KeyFile: writeKey(t, "zhipu-coding.key", 0600), Models: []string{"glm-5.4"}, LocalURL: upstream.URL},
		}
		cfg.ZhipuAPI.platform, cfg.ZhipuCoding.platform = &zhipuAPI, &zhipuCoding
		state := localState{Hive: server.URL, Credential: "device-secret", Identity: &beewire.Identity{ID: "device-1"}}
		var out strings.Builder
		sync := func() {
			if err := cfg.synchronizeZhipuCoding(context.Background(), state, "lease-1", &out, true); err != nil {
				t.Fatal(err)
			}
			if err := cfg.synchronizeZhipuAPI(context.Background(), state, "lease-1", &out, true); err != nil {
				t.Fatal(err)
			}
		}
		sync()
		if takes {
			// The first report goes before the read answers.
			deadline := time.Now().Add(5 * time.Second)
			for {
				cfg.ZhipuCoding.quota.mu.Lock()
				done := cfg.ZhipuCoding.quota.quota != nil
				cfg.ZhipuCoding.quota.mu.Unlock()
				if done || time.Now().After(deadline) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		sync()
		server.Close()
		coding, payg := hive.reports["/api/bee/zhipu-coding/status"], hive.reports["/api/bee/zhipu-api/status"]
		if len(coding) != 2 || len(payg) != 2 || payg[0].Quota != nil || payg[1].Quota != nil {
			t.Fatalf("takes %v: reports %+v %+v", takes, coding, payg)
		}
		if !takes {
			if coding[0].Quota != nil || coding[1].Quota != nil {
				t.Fatalf("a Hive that takes no quota got %+v", coding[1].Quota)
			}
			continue
		}
		if coding[0].Quota != nil {
			t.Fatalf("first report waited for the quota: %+v", coding[0].Quota)
		}
		quota := coding[1].Quota
		if quota == nil || !quota.Valid() || quota.Plan != "lite" || len(quota.Windows) != 2 || quota.Windows[0].Seconds != 18000 || *quota.Windows[1].UsedPercent != 30 {
			t.Fatalf("quota = %+v", quota)
		}
	}
	// Read once, kept for keyUsageInterval; never read for a Hive that takes none.
	if n := quotaReads.Load(); n != 1 {
		t.Fatalf("quota read %d times", n)
	}
}
