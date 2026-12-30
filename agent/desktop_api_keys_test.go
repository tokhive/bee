package bee

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
)

// appKeysHive stands in for Hive's official key routes and records what a Bee
// asks of them.
type appKeysHive struct {
	*httptest.Server
	mu     sync.Mutex
	calls  []string
	paused map[string]bool
	// refused holds the reason Hive holds a key back for, until a resume.
	refused map[string]string
	// resumed are the reasons left once a key is resumed.
	resumed []string
	// old answers as a Hive without per-key pause; unknown as one that
	// holds no such key.
	old, unknown bool
	// releasing, when set, runs while Hive is asked to forget a key.
	releasing func()
	// statusDelay slows each status answer; asking and peak count the
	// status requests in flight and the most at once.
	statusDelay  time.Duration
	asking, peak atomic.Int32
}

func (h *appKeysHive) recorded() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.calls)
}

func newAppKeysHive(t *testing.T) *appKeysHive {
	h := &appKeysHive{paused: map[string]bool{}, refused: map[string]string{}}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/public/models" {
			// The public price list Bee checks a Vertex AI key with.
			w.Write([]byte(`{"models":[{"id":"gemini-4-neon","platform":"google","kind":"text"},{"id":"gemini-4-argon","platform":"google","kind":"text"},{"id":"gemini-4-gone","platform":"google","kind":"text"},{"id":"imagen-9","platform":"google","kind":"image"},{"id":"gpt-6","platform":"openai","kind":"text"}]}`))
			return
		}
		rest, ok := strings.CutPrefix(r.URL.Path, "/api/bee/")
		if !ok {
			http.NotFound(w, r)
			return
		}
		slug, tail, _ := strings.Cut(rest, "/")
		platform := strings.ReplaceAll(slug, "-", "_")
		if r.Method == http.MethodGet && tail == "status" && h.statusDelay > 0 {
			now := h.asking.Add(1)
			for peak := h.peak.Load(); now > peak && !h.peak.CompareAndSwap(peak, now); peak = h.peak.Load() {
			}
			time.Sleep(h.statusDelay)
			h.asking.Add(-1)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && tail == "status":
			print := r.URL.Query().Get("key_fingerprint")
			supply := beewire.OfficialAPISupply{Platform: platform, KeyFingerprint: print, Ready: !h.paused[print], Reasons: []string{}, Models: []string{"gpt-6"}, UnsoldModels: []string{}, DeniedModels: []string{}}
			if h.paused[print] {
				supply.Reasons = []string{beewire.ReasonManuallyPaused}
			}
			if reason := h.refused[print]; reason != "" {
				supply.Ready, supply.Reasons = false, append(supply.Reasons, reason)
			}
			json.NewEncoder(w).Encode(supply)
		case r.Method == http.MethodPut && tail == "supply" && h.old:
			http.NotFound(w, r)
		case r.Method == http.MethodPut && tail == "supply" && h.unknown:
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":{"code":"official_api_key_not_registered","message":"no such key"}}`))
		case r.Method == http.MethodPut && tail == "supply":
			var input struct {
				KeyFingerprint string `json:"key_fingerprint"`
				Paused         bool   `json:"paused"`
			}
			json.NewDecoder(r.Body).Decode(&input)
			h.calls = append(h.calls, "PAUSE "+platform+" "+input.KeyFingerprint[:8]+" "+map[bool]string{true: "on", false: "off"}[input.Paused])
			h.paused[input.KeyFingerprint] = input.Paused
			json.NewEncoder(w).Encode(beewire.OfficialAPISupply{Platform: platform, KeyFingerprint: input.KeyFingerprint, Reasons: []string{}, Models: []string{}, UnsoldModels: []string{}, DeniedModels: []string{}})
		case r.Method == http.MethodGet && slug == "identity":
			json.NewEncoder(w).Encode(beewire.Identity{ID: "dev_1", Name: "server"})
		case r.Method == http.MethodPost && strings.HasPrefix(tail, "keys/") && strings.HasSuffix(tail, "/resume") && h.old:
			http.NotFound(w, r)
		case r.Method == http.MethodPost && strings.HasPrefix(tail, "keys/") && strings.HasSuffix(tail, "/resume") && h.unknown:
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":{"code":"official_api_key_not_registered","message":"no such key"}}`))
		case r.Method == http.MethodPost && strings.HasPrefix(tail, "keys/") && strings.HasSuffix(tail, "/resume"):
			print := strings.TrimSuffix(strings.TrimPrefix(tail, "keys/"), "/resume")
			h.calls = append(h.calls, "RESUME "+platform+" "+print[:8])
			delete(h.refused, print)
			json.NewEncoder(w).Encode(beewire.OfficialAPISupply{Platform: platform, KeyFingerprint: print, Ready: len(h.resumed) == 0, Reasons: append([]string{}, h.resumed...), Models: []string{}, UnsoldModels: []string{}, DeniedModels: []string{}})
		case r.Method == http.MethodDelete && strings.HasPrefix(tail, "keys/"):
			if h.releasing != nil {
				h.releasing()
			}
			h.calls = append(h.calls, "RELEASE "+platform+" "+strings.TrimPrefix(tail, "keys/")[:8])
			json.NewEncoder(w).Encode(map[string]string{"status": "released"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(h.Close)
	return h
}

// newKeyListing answers the providers' model listings: a key starting
// "good" lists its models, any other is refused.
func newKeyListing(t *testing.T) string {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		google := r.Header.Get("X-Goog-Api-Key")
		if anthropic := r.Header.Get("X-Api-Key"); anthropic != "" {
			key = anthropic
		} else if google != "" {
			key = google
		}
		if !strings.HasPrefix(key, "good") {
			http.Error(w, `{"error":{"message":"invalid key"}}`, http.StatusUnauthorized)
			return
		}
		// Vertex AI counts a selected model's tokens in a project; Gemini
		// lists models as models/<id>; Anthropic answers with its own header.
		if rest, ok := strings.CutPrefix(r.URL.Path, "/v1/projects/"); ok {
			project, _, _ := strings.Cut(rest, "/")
			if project != "good-project-1" {
				http.Error(w, `{"error":{"status":"PERMISSION_DENIED"}}`, http.StatusForbidden)
			} else if strings.HasSuffix(r.URL.Path, "/gemini-4-gone:countTokens") {
				http.NotFound(w, r)
			} else {
				w.Write([]byte(`{"totalTokens":1}`))
			}
			return
		}
		if r.URL.Path == "/v1beta/models" {
			w.Write([]byte(`{"models":[{"name":"models/gemini-4-neon"},{"name":"models/gemini-4-argon"}]}`))
			return
		}
		models := []string{"gpt-6", "gpt-6-mini"}
		if r.Header.Get("X-Api-Key") != "" {
			models = []string{"claude-opus-5-5", "claude-sonnet-5-5"}
		}
		if r.URL.Path == "/api/paas/v4/models" {
			models = []string{"glm-5.4", "glm-5.3"}
		} else if strings.Contains(key, "more") {
			models = []string{"gpt-6", "o5"}
		}
		data := []map[string]string{}
		for _, m := range models {
			data = append(data, map[string]string{"id": m})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func newKeysRunner(t *testing.T) (*desktopRunner, *appKeysHive) {
	hive := newAppKeysHive(t)
	r := newAccountsRunner(t, hive.URL)
	r.keyListing = newKeyListing(t)
	return r, hive
}

func TestAddOpenAIAPIKeysSharesThemAndTheirSelection(t *testing.T) {
	r, _ := newKeysRunner(t)
	ctx := context.Background()
	first, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "openai_api", Key: "  good-key-one-AAAA\n", Name: "Company"})
	if err != nil {
		t.Fatal(err)
	}
	if first.Last4 != "AAAA" || first.Name != "Company" || first.Managed != apiKeyManagedDesktop || first.KeyFingerprint != fingerprint("good-key-one-AAAA") {
		t.Fatalf("first = %+v", first)
	}
	// The person stops sharing one model; a second key keeps that choice
	// and only names the models it would add.
	if err := r.selectAPIKeyModels(ctx, "openai_api", []string{"gpt-6"}); err != nil {
		t.Fatal(err)
	}
	second, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "openai_api", Key: "good-more-BBBB"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(second.Models, []string{"gpt-6"}) || !slices.Equal(second.UnselectedModels, []string{"o5"}) {
		t.Fatalf("second = models %v, unselected %v", second.Models, second.UnselectedModels)
	}
	// Each key keeps what its listing showed, for Choose models to offer.
	listed, err := r.apiKeys(ctx)
	if err != nil || len(listed) != 2 || !slices.Equal(listed[0].ListedModels, []string{"gpt-6", "gpt-6-mini"}) || !slices.Equal(listed[1].ListedModels, []string{"gpt-6", "o5"}) {
		t.Fatalf("listed = %+v %v", listed, err)
	}
	fields := egressFields(t, r)
	entry := fields["openai_api"].(map[string]any)
	files, _ := entry["key_files"].([]any)
	if len(files) != 2 || entry["key_file"] != nil {
		t.Fatalf("openai_api = %v", entry)
	}
	if got := entry["models"]; !slices.Equal(anyStrings(got), []string{"gpt-6"}) {
		t.Fatalf("shared models = %v", got)
	}
	if !slices.Contains(anyStrings(fields["targets"]), "api.openai.com:443") {
		t.Fatalf("targets = %v", fields["targets"])
	}
	// The key is kept in a private file of its own; the record holds none.
	raw, err := os.ReadFile(apiKeyFile(r.configPath, first.ID))
	if err != nil || strings.TrimSpace(string(raw)) != "good-key-one-AAAA" {
		t.Fatalf("key file: %q %v", raw, err)
	}
	if info, _ := os.Stat(apiKeyFile(r.configPath, first.ID)); info.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode %v", info.Mode().Perm())
	}
	if stored, _ := os.ReadFile(apiKeysPath(r.configPath)); strings.Contains(string(stored), "good-key-one") {
		t.Fatal("api_keys.json holds the key")
	}

	keys, err := r.apiKeys(ctx)
	if err != nil || len(keys) != 2 {
		t.Fatalf("keys = %+v %v", keys, err)
	}
	if keys[0].Supply == nil || keys[0].Supply.KeyFingerprint != first.KeyFingerprint || !keys[0].Supply.Ready {
		t.Fatalf("supply of the first key: %+v", keys[0].Supply)
	}
	if _, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "openai_api", Key: "good-key-one-AAAA"}); refusalCode(err) != "api_key_exists" {
		t.Fatalf("the same key again: %v", err)
	}
	if _, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "openai_api", Key: "bad-key-CCCC"}); refusalCode(err) != "api_key_rejected" {
		t.Fatalf("a refused key: %v", err)
	}
	if _, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "openai_api", Key: "two words"}); refusalCode(err) != "api_key_malformed" {
		t.Fatalf("a malformed key: %v", err)
	}
	if names := r.egress.sources().names(); !slices.Equal(names, []string{"openai_api"}) {
		t.Fatalf("sources = %v", names)
	}
}

func TestZhipuTakesOneKeyOfEachKind(t *testing.T) {
	r, _ := newKeysRunner(t)
	ctx := context.Background()
	coding, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "zhipu_coding", Key: "good-coding-DDDD"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "zhipu_coding", Key: "good-coding-EEEE"}); refusalCode(err) != "api_key_kind_taken" {
		t.Fatalf("a second Coding Plan key: %v", err)
	}
	if _, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "zhipu_api", Key: "good-payg-FFFF"}); err != nil {
		t.Fatal(err)
	}
	fields := egressFields(t, r)
	if entry := fields["zhipu_coding"].(map[string]any); entry["key_file"] != apiKeyFile(r.configPath, coding.ID) || !slices.Equal(anyStrings(entry["models"]), []string{"glm-5.4", "glm-5.3"}) {
		t.Fatalf("zhipu_coding = %v", entry)
	}
	if targets := anyStrings(fields["targets"]); !slices.Equal(targets, []string{"open.bigmodel.cn:443"}) {
		t.Fatalf("targets = %v", targets)
	}
	// Removing one kind keeps the host the other still reaches.
	if err := r.removeAPIKey(ctx, coding.ID); err != nil {
		t.Fatal(err)
	}
	fields = egressFields(t, r)
	if fields["zhipu_coding"] != nil || !slices.Contains(anyStrings(fields["targets"]), "open.bigmodel.cn:443") {
		t.Fatalf("after removing the Coding Plan key: %v", fields)
	}
}

func TestPauseAndRemoveAnAPIKey(t *testing.T) {
	r, hive := newKeysRunner(t)
	ctx := context.Background()
	kept, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "openai_api", Key: "good-kept-AAAA"})
	if err != nil {
		t.Fatal(err)
	}
	gone, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "openai_api", Key: "good-gone-BBBB"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.pauseAPIKey(ctx, kept.ID, true); err != nil {
		t.Fatal(err)
	}
	keys, _ := r.apiKeys(ctx)
	if keys[0].Supply == nil || !slices.Contains(keys[0].Supply.Reasons, beewire.ReasonManuallyPaused) {
		t.Fatalf("paused key: %+v", keys[0].Supply)
	}
	if err := r.removeAPIKey(ctx, gone.ID); err != nil {
		t.Fatal(err)
	}
	want := []string{"PAUSE openai_api " + kept.KeyFingerprint[:8] + " on", "PAUSE openai_api " + gone.KeyFingerprint[:8] + " on", "RELEASE openai_api " + gone.KeyFingerprint[:8]}
	if got := hive.recorded(); !slices.Equal(got, want) {
		t.Fatalf("Hive calls = %v, want %v", got, want)
	}
	entry := egressFields(t, r)["openai_api"].(map[string]any)
	if files := anyStrings(entry["key_files"]); !slices.Equal(files, []string{apiKeyFile(r.configPath, kept.ID)}) {
		t.Fatalf("key_files after removal = %v", files)
	}
	if _, err := os.Stat(filepath.Dir(apiKeyFile(r.configPath, gone.ID))); !os.IsNotExist(err) {
		t.Fatalf("the removed key's directory stays: %v", err)
	}
	// The last key takes its entry and its upstream with it.
	if err := r.removeAPIKey(ctx, kept.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(defaultEgressPath(r.configPath)); !os.IsNotExist(err) {
		t.Fatalf("an egress configuration with nothing left stays: %v", err)
	}
	if names := r.egress.sources().names(); len(names) != 0 {
		t.Fatalf("sources = %v", names)
	}
}

func TestKeysWrittenByHandAreOnlyShown(t *testing.T) {
	r, _ := newKeysRunner(t)
	ctx := context.Background()
	handFile := filepath.Join(filepath.Dir(r.configPath), "hand.key")
	if err := os.WriteFile(handFile, []byte("good-hand-HHHH\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	egress := `{"targets":["api.openai.com:443"],"openai_api":{"key_file":"` + handFile + `","models":["gpt-6"]}}`
	if err := os.WriteFile(defaultEgressPath(r.configPath), []byte(egress), 0o600); err != nil {
		t.Fatal(err)
	}
	keys, err := r.apiKeys(ctx)
	if err != nil || len(keys) != 1 || keys[0].Managed != apiKeyManagedEgress || keys[0].Last4 != "HHHH" || keys[0].AddedAt != nil {
		t.Fatalf("keys = %+v %v", keys, err)
	}
	hand := keys[0].ID
	if _, err := r.renameAPIKey(ctx, hand, "x"); refusalCode(err) != "api_key_in_egress" {
		t.Fatalf("renaming a hand-written key: %v", err)
	}
	if err := r.removeAPIKey(ctx, hand); refusalCode(err) != "api_key_in_egress" {
		t.Fatalf("removing a hand-written key: %v", err)
	}
	if err := r.selectAPIKeyModels(ctx, "openai_api", []string{"gpt-6"}); refusalCode(err) != "api_key_in_egress" {
		t.Fatalf("selecting models of hand-written keys: %v", err)
	}
	// A key the app adds joins the one written by hand.
	added, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "openai_api", Key: "good-app-AAAA"})
	if err != nil {
		t.Fatal(err)
	}
	entry := egressFields(t, r)["openai_api"].(map[string]any)
	if files := anyStrings(entry["key_files"]); !slices.Equal(files, []string{handFile, apiKeyFile(r.configPath, added.ID)}) || entry["key_file"] != nil {
		t.Fatalf("openai_api = %v", entry)
	}
	if keys, _ = r.apiKeys(ctx); len(keys) != 2 || keys[0].ID != hand || keys[1].ID != added.ID {
		t.Fatalf("keys = %+v", keys)
	}
	if err := r.selectAPIKeyModels(ctx, "openai_api", []string{"gpt-6-mini"}); err != nil {
		t.Fatal(err)
	}
	if models := anyStrings(egressFields(t, r)["openai_api"].(map[string]any)["models"]); !slices.Equal(models, []string{"gpt-6-mini"}) {
		t.Fatalf("models = %v", models)
	}
}

func TestReplaceAndRenameAnAPIKey(t *testing.T) {
	r, _ := newKeysRunner(t)
	ctx := context.Background()
	added, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "zhipu_api", Key: "good-old-AAAA", Name: "Work"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.replaceAPIKey(ctx, added.ID, "bad-new-BBBB"); refusalCode(err) != "api_key_rejected" {
		t.Fatalf("replacing with a refused key: %v", err)
	}
	replaced, err := r.replaceAPIKey(ctx, added.ID, "good-new-CCCC")
	if err != nil {
		t.Fatal(err)
	}
	if replaced.Last4 != "CCCC" || replaced.KeyFingerprint != fingerprint("good-new-CCCC") || replaced.Name != "Work" {
		t.Fatalf("replaced = %+v", replaced)
	}
	if raw, _ := os.ReadFile(apiKeyFile(r.configPath, added.ID)); strings.TrimSpace(string(raw)) != "good-new-CCCC" {
		t.Fatal("the file does not hold the new key")
	}
	if _, err := r.renameAPIKey(ctx, added.ID, "Home"); err != nil {
		t.Fatal(err)
	}
	if keys, _ := r.apiKeys(ctx); keys[0].Name != "Home" || keys[0].Last4 != "CCCC" {
		t.Fatalf("keys = %+v", keys)
	}
}

func TestControlAPIKeyRoutes(t *testing.T) {
	r, _ := newKeysRunner(t)
	handler := (&controlServer{configPath: r.configPath, manager: r, egress: r.egress, status: r.status}).handler()
	call := func(method, path, body string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var out map[string]any
		json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	if status, out := call("POST", "/v1/api-keys/check", `{"kind":"zhipu_api","key":"good-check-AAAA"}`); status != 200 || !slices.Equal(anyStrings(out["models"]), []string{"glm-5.4", "glm-5.3"}) || out["last4"] != "AAAA" {
		t.Fatalf("check = %d %v", status, out)
	}
	if _, err := os.Stat(defaultEgressPath(r.configPath)); !os.IsNotExist(err) {
		t.Fatal("a check kept something")
	}
	status, out := call("POST", "/v1/api-keys", `{"kind":"zhipu_api","key":"good-add-BBBB","name":"Mine"}`)
	if status != 201 || out["name"] != "Mine" || out["key"] != nil {
		t.Fatalf("add = %d %v", status, out)
	}
	id := out["id"].(string)
	if status, out := call("GET", "/v1/api-keys", ""); status != 200 || len(out["keys"].([]any)) != 1 || strings.Contains(strings.ToLower(jsonOf(out)), "good-add") {
		t.Fatalf("list = %d %v", status, out)
	}
	if status, _ := call("PATCH", "/v1/api-keys/"+id, `{"name":"x","key":"y"}`); status != 400 {
		t.Fatalf("patch with both = %d", status)
	}
	if status, out := call("PATCH", "/v1/api-keys/"+id, `{"name":"Renamed"}`); status != 200 || out["name"] != "Renamed" {
		t.Fatalf("rename = %d %v", status, out)
	}
	if status, _ := call("PUT", "/v1/api-keys/"+id+"/supply", `{}`); status != 400 {
		t.Fatalf("pause without paused = %d", status)
	}
	if status, out := call("PUT", "/v1/api-keys/"+id+"/supply", `{"paused":true}`); status != 200 || out["platform"] != "zhipu_api" {
		t.Fatalf("pause = %d %v", status, out)
	}
	if status, out := call("POST", "/v1/api-keys/"+id+"/resume", ""); status != 200 || out["ready"] != true {
		t.Fatalf("resume: %d %v", status, out)
	}
	if status, _ := call("PUT", "/v1/api-keys/models", `{"kind":"zhipu_api","models":["glm-5.3"]}`); status != 200 {
		t.Fatalf("models = %d", status)
	}
	if status, _ := call("DELETE", "/v1/api-keys/"+id, ""); status != 200 {
		t.Fatalf("remove = %d", status)
	}
	if status, out := call("GET", "/v1/api-keys", ""); status != 200 || len(out["keys"].([]any)) != 0 {
		t.Fatalf("list after removal = %d %v", status, out)
	}
	cli := (&controlServer{configPath: r.configPath, egress: r.egress, status: r.status}).handler()
	rec := httptest.NewRecorder()
	cli.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/api-keys", nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("a command-line Bee manages keys: %d", rec.Code)
	}
}

func anyStrings(value any) []string {
	list, _ := value.([]any)
	out := []string{}
	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func jsonOf(value any) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func TestPauseOnAHiveThatCannot(t *testing.T) {
	r, hive := newKeysRunner(t)
	ctx := context.Background()
	added, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "openai_api", Key: "good-key-AAAA"})
	if err != nil {
		t.Fatal(err)
	}
	hive.mu.Lock()
	hive.unknown = true
	hive.mu.Unlock()
	if _, err := r.pauseAPIKey(ctx, added.ID, true); refusalCode(err) != "api_key_not_registered" {
		t.Fatalf("an unregistered key: %v", err)
	}
	hive.mu.Lock()
	hive.unknown, hive.old = false, true
	hive.mu.Unlock()
	if _, err := r.pauseAPIKey(ctx, added.ID, true); refusalCode(err) != "api_key_pause_unsupported" {
		t.Fatalf("an older Hive: %v", err)
	}
	// Removing still works: the key's source stops carrying it.
	if err := r.removeAPIKey(ctx, added.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(defaultEgressPath(r.configPath)); !os.IsNotExist(err) {
		t.Fatal("the key stays configured")
	}
}

func TestAnUnreadableKeyFileCanBeRepaired(t *testing.T) {
	r, _ := newKeysRunner(t)
	ctx := context.Background()
	lost, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "openai_api", Key: "good-lost-AAAA"})
	if err != nil {
		t.Fatal(err)
	}
	loose, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "openai_api", Key: "good-loose-BBBB"})
	if err != nil {
		t.Fatal(err)
	}
	kept, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "openai_api", Key: "good-kept-CCCC"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(apiKeyFile(r.configPath, lost.ID)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(apiKeyFile(r.configPath, loose.ID), 0o644); err != nil {
		t.Fatal(err)
	}
	keys, err := r.apiKeys(ctx)
	if err != nil || len(keys) != 3 {
		t.Fatalf("keys = %+v %v", keys, err)
	}
	if keys[0].Problem == nil || keys[1].Problem == nil || keys[2].Problem != nil {
		t.Fatalf("problems = %v %v %v", keys[0].Problem, keys[1].Problem, keys[2].Problem)
	}
	// Each keeps the name it was added with.
	if keys[0].Last4 != "AAAA" || keys[0].KeyFingerprint != lost.KeyFingerprint {
		t.Fatalf("the lost key = %+v", keys[0])
	}
	if _, err := r.replaceAPIKey(ctx, lost.ID, "good-found-DDDD"); err != nil {
		t.Fatal(err)
	}
	if err := r.removeAPIKey(ctx, loose.ID); err != nil {
		t.Fatal(err)
	}
	keys, err = r.apiKeys(ctx)
	if err != nil || len(keys) != 2 || keys[0].Problem != nil || keys[0].Last4 != "DDDD" || keys[1].ID != kept.ID {
		t.Fatalf("after the repair: %+v %v", keys, err)
	}
	// With every file readable again, the source runs.
	if names := r.egress.sources().names(); !slices.Equal(names, []string{"openai_api"}) {
		t.Fatalf("sources = %v", names)
	}
}

func TestAddingAKeyThatCannotBeRecordedKeepsTheOthers(t *testing.T) {
	r, _ := newKeysRunner(t)
	ctx := context.Background()
	handFile := filepath.Join(filepath.Dir(r.configPath), "hand.key")
	if err := os.WriteFile(handFile, []byte("good-hand-HHHH\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	egress := `{"targets":["api.openai.com:443"],"openai_api":{"key_file":"` + handFile + `","models":["gpt-6"]}}`
	if err := os.WriteFile(defaultEgressPath(r.configPath), []byte(egress), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(defaultEgressPath(r.configPath))
	if err != nil {
		t.Fatal(err)
	}
	recordAPIKeys = func(string, []apiKeyRecord) error { return errors.New("disk full") }
	t.Cleanup(func() { recordAPIKeys = writeAPIKeys })
	if _, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "openai_api", Key: "good-more-AAAA"}); err == nil {
		t.Fatal("added a key that could not be recorded")
	}
	fields := egressFields(t, r)
	entry, _ := fields["openai_api"].(map[string]any)
	files := anyStrings(entry["key_files"])
	if entry["key_file"] != nil {
		files = append(files, entry["key_file"].(string))
	}
	if !slices.Equal(files, []string{handFile}) || !slices.Equal(anyStrings(entry["models"]), []string{"gpt-6"}) || !slices.Contains(anyStrings(fields["targets"]), "api.openai.com:443") {
		t.Fatalf("egress after the failed add = %v (was %s)", fields, before)
	}
	if dirs, _ := os.ReadDir(filepath.Join(filepath.Dir(r.configPath), "accounts")); len(dirs) != 0 {
		t.Fatalf("the failed key's directory stays: %v", dirs)
	}
}

func TestAKeySourceRestartsWhateverElseIsBroken(t *testing.T) {
	r, _ := newKeysRunner(t)
	ctx := context.Background()
	add := func(kind, key string) apiKeyView {
		t.Helper()
		view, err := r.addAPIKey(ctx, apiKeyRequest{Kind: kind, Key: key})
		if err != nil {
			t.Fatal(err)
		}
		return view
	}
	running := func(name string) bool { return slices.Contains(r.egress.sources().names(), name) }
	zhipu := add("zhipu_api", "good-payg-ZZZZ")
	lost := add("openai_api", "good-lost-AAAA")
	gone := add("openai_api", "good-gone-BBBB")
	if !running("openai_api") || !running("zhipu_api") {
		t.Fatalf("sources = %v", r.egress.sources().names())
	}

	// Another kind's lost key does not stop OpenAI from taking a new key.
	if err := os.Remove(apiKeyFile(r.configPath, zhipu.ID)); err != nil {
		t.Fatal(err)
	}
	add("openai_api", "good-more-CCCC")
	if !running("openai_api") {
		t.Fatal("a lost Zhipu key stopped the OpenAI keys")
	}

	// A lost key of the same kind pauses that key alone: the source is
	// rebuilt with the others.
	if err := os.Remove(apiKeyFile(r.configPath, lost.ID)); err != nil {
		t.Fatal(err)
	}
	if err := r.selectAPIKeyModels(ctx, "openai_api", []string{"gpt-6"}); err != nil {
		t.Fatal(err)
	}
	if !running("openai_api") {
		t.Fatal("choosing models stopped the OpenAI keys")
	}

	// Removing another key leaves the readable ones supplied.
	if err := r.removeAPIKey(ctx, gone.ID); err != nil {
		t.Fatal(err)
	}
	if !running("openai_api") {
		t.Fatal("removing a key stopped the others")
	}
	entry, _ := egressFields(t, r)["openai_api"].(map[string]any)
	if files := anyStrings(entry["key_files"]); len(files) != 2 || slices.Contains(files, apiKeyFile(r.configPath, gone.ID)) {
		t.Fatalf("key files after the removal = %v", files)
	}
}

func TestALostKeyIsRestoredByPastingItAgain(t *testing.T) {
	r, _ := newKeysRunner(t)
	ctx := context.Background()
	lost, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "zhipu_api", Key: "good-same-AAAA"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "openai_api", Key: "good-other-BBBB"}); err != nil {
		t.Fatal(err)
	}
	// While its file is readable, the same key is already added.
	if _, err := r.replaceAPIKey(ctx, lost.ID, "good-same-AAAA"); refusalCode(err) != "api_key_exists" {
		t.Fatalf("replacing a readable key with itself: %v", err)
	}
	if err := os.Remove(apiKeyFile(r.configPath, lost.ID)); err != nil {
		t.Fatal(err)
	}
	// Another key's is still refused.
	if _, err := r.replaceAPIKey(ctx, lost.ID, "good-other-BBBB"); refusalCode(err) != "api_key_exists" {
		t.Fatalf("replacing with another added key: %v", err)
	}
	view, err := r.replaceAPIKey(ctx, lost.ID, "good-same-AAAA")
	if err != nil {
		t.Fatalf("restoring the lost key: %v", err)
	}
	if view.Problem != nil || view.KeyFingerprint != lost.KeyFingerprint || len(view.ListedModels) == 0 {
		t.Fatalf("restored = %+v", view)
	}
	keys, err := r.apiKeys(ctx)
	if err != nil || len(keys) != 2 {
		t.Fatalf("keys = %+v %v", keys, err)
	}
	for _, k := range keys {
		if k.Problem != nil {
			t.Fatalf("%s still has a problem: %v", k.ID, k.Problem)
		}
	}
}

func TestKeyStatusesAreAskedAFewAtATime(t *testing.T) {
	r, hive := newKeysRunner(t)
	ctx := context.Background()
	for _, key := range []string{"good-a-AAAA", "good-b-BBBB", "good-c-CCCC", "good-d-DDDD", "good-e-EEEE", "good-f-FFFF", "good-g-GGGG", "good-h-HHHH"} {
		if _, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "openai_api", Key: key}); err != nil {
			t.Fatal(err)
		}
	}
	hive.statusDelay = 100 * time.Millisecond
	keys, err := r.apiKeys(ctx)
	if err != nil || len(keys) != 8 {
		t.Fatalf("keys = %d %v", len(keys), err)
	}
	for _, k := range keys {
		if k.Supply == nil {
			t.Fatalf("%s has no status", k.Last4)
		}
	}
	if peak := hive.peak.Load(); peak < 2 || peak > 4 {
		t.Fatalf("at most %d status requests at once, want 2 to 4", peak)
	}
}

func TestResumeAnAPIKey(t *testing.T) {
	r, hive := newKeysRunner(t)
	ctx := context.Background()
	added, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "zhipu_api", Key: "good-empty-AAAA"})
	if err != nil {
		t.Fatal(err)
	}
	supply, err := r.resumeAPIKey(ctx, added.ID)
	if err != nil || !supply.Ready {
		t.Fatalf("resume: %+v %v", supply, err)
	}
	if calls := hive.recorded(); !slices.Contains(calls, "RESUME zhipu_api "+added.KeyFingerprint[:8]) {
		t.Fatalf("calls = %v", calls)
	}
	hive.mu.Lock()
	hive.unknown = true
	hive.mu.Unlock()
	if _, err := r.resumeAPIKey(ctx, added.ID); refusalCode(err) != "api_key_not_registered" {
		t.Fatalf("a key this Bee does not carry: %v", err)
	}
	hive.mu.Lock()
	hive.unknown, hive.old = false, true
	hive.mu.Unlock()
	if _, err := r.resumeAPIKey(ctx, added.ID); refusalCode(err) != "api_key_resume_unsupported" {
		t.Fatalf("an older Hive: %v", err)
	}
	if _, err := r.resumeAPIKey(ctx, "nope"); err == nil {
		t.Fatal("resumed a key that does not exist")
	}
}
