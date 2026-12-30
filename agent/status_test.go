package bee_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokhive/bee/agent"
	"github.com/tokhive/bee/beewire"
)

// officialStatusFixture writes a paired device whose egress configuration
// contributes only an official OpenAI key and an official Claude key.
func officialStatusFixture(t *testing.T, hive string) (config string) {
	t.Helper()
	directory := t.TempDir()
	config = filepath.Join(directory, "bee.json")
	state, _ := json.Marshal(map[string]any{
		"hive": hive, "name": "status", "credential": "bee_" + strings.Repeat("A", 43),
		"identity": beewire.Identity{ID: "device-1", Name: "status", OwnerEmail: "provider@example.com"},
	})
	openaiKey, claudeKey := filepath.Join(directory, "openai-api-key"), filepath.Join(directory, "claude-api-key")
	egress, _ := json.Marshal(map[string]any{
		"targets":    []string{"api.openai.com:443", "api.anthropic.com:443"},
		"openai_api": map[string]any{"key_file": openaiKey, "models": []string{"gpt-6-sol"}},
		"claude_api": map[string]any{"key_file": claudeKey, "models": []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-4-5"}},
	})
	files := map[string][]byte{config: state, filepath.Join(directory, "egress.json"): egress, openaiKey: []byte("sk-platform-status\n"), claudeKey: []byte("sk-ant-status\n")}
	for path, raw := range files {
		if err := writePrivateFixture(path, raw); err != nil {
			t.Fatal(err)
		}
	}
	return config
}

func keyFingerprint(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// statusHive answers bee status's reads; an official platform it has no
// answer for is a Hive that predates the official key status.
type statusHive map[string]beewire.OfficialAPISupply

func (h statusHive) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Path == "/api/bee/identity" {
		json.NewEncoder(w).Encode(beewire.Identity{ID: "device-1", Name: "status", OwnerEmail: "provider@example.com"})
		return
	}
	supply, ok := h[r.URL.Path]
	if !ok {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	json.NewEncoder(w).Encode(supply)
}

func runStatus(t *testing.T, hive statusHive) string {
	t.Helper()
	server := httptest.NewServer(hive)
	defer server.Close()
	var out bytes.Buffer
	if err := bee.Run(context.Background(), []string{"status", "--config", officialStatusFixture(t, server.URL)}, &out); err != nil {
		t.Fatalf("%v %s", err, out.String())
	}
	return out.String()
}

func statusLine(t *testing.T, output, name string) string {
	t.Helper()
	for _, line := range strings.Split(output, "\n") {
		if fields := strings.Fields(line); len(fields) > 0 && fields[0] == name {
			return line
		}
	}
	t.Fatalf("no %s line in:\n%s", name, output)
	return ""
}

// bee status reports each official key Hive sends work to, with its models,
// and says why one takes none.
func TestStatusReportsOfficialKeys(t *testing.T) {
	output := runStatus(t, statusHive{
		"/api/bee/claude-api/status": {Platform: "claude_api", KeyFingerprint: keyFingerprint("sk-ant-status"), Ready: true, Reasons: []string{},
			Models: []string{"claude-opus-5-5", "claude-sonnet-5-5"}, UnsoldModels: []string{"claude-haiku-4-5"}, DeniedModels: []string{}},
		"/api/bee/openai-api/status": {Platform: "openai_api", KeyFingerprint: keyFingerprint("sk-platform-status"),
			Reasons: []string{beewire.ReasonManuallyPaused, beewire.ReasonAPIKeyOutOfCredit}, Models: []string{}, DeniedModels: []string{"gpt-6-sol"}},
	})
	if !strings.Contains(output, "Supply:  openai_api, claude_api (egress.json)") {
		t.Fatalf("supply line:\n%s", output)
	}
	if line := statusLine(t, output, "claude_api"); !strings.Contains(line, "taking new work: claude-opus-5-5, claude-sonnet-5-5") {
		t.Fatalf("ready key: %q", line)
	}
	if !strings.Contains(output, "not sold by Hive: claude-haiku-4-5") {
		t.Fatalf("unsold models:\n%s", output)
	}
	line := statusLine(t, output, "openai_api")
	if !strings.Contains(line, "not taking work: paused in the console; out of credit") {
		t.Fatalf("refused key: %q", line)
	}
	if !strings.Contains(output, "refused by the vendor: gpt-6-sol") {
		t.Fatalf("denied models:\n%s", output)
	}
}

// A key Hive does not hold yet is not the one taking work, whatever Hive says
// about the key it does hold; a Hive that cannot answer says so.
func TestStatusOfficialKeyNotRegisteredOrUnknown(t *testing.T) {
	output := runStatus(t, statusHive{
		"/api/bee/claude-api/status": {Platform: "claude_api", KeyFingerprint: keyFingerprint("sk-ant-previous"), Ready: true, Reasons: []string{}, Models: []string{"claude-opus-5-5"}},
	})
	if line := statusLine(t, output, "claude_api"); !strings.Contains(line, "not taking work: Hive holds a different key") {
		t.Fatalf("another key: %q", line)
	}
	if line := statusLine(t, output, "openai_api"); !strings.Contains(line, "state unknown: this Hive does not report official API keys") {
		t.Fatalf("older Hive: %q", line)
	}
}

// supplyStatusHive answers bee status for a device that supplies OpenAI and
// Google subscriptions.
type supplyStatusHive map[string]beewire.PlatformSupply

func (h supplyStatusHive) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/api/bee/identity":
		json.NewEncoder(w).Encode(beewire.Identity{ID: "device-1", Name: "status", OwnerEmail: "provider@example.com"})
	case r.URL.Query().Get("reason_detail") != "1":
		w.WriteHeader(http.StatusBadRequest)
	default:
		supply, ok := h[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(supply)
	}
}

// bee status shows each subscription account's one status, the cause first,
// with the steps to resolve it and where they are explained.
func TestStatusShowsOneStatusPerAccount(t *testing.T) {
	output := runSupplyStatus(t, supplyStatusHive{
		"/api/bee/platforms/openai": {Platform: "openai", Ready: true, Reasons: []string{}},
		"/api/bee/platforms/google": {Platform: beewire.GooglePlatform, Paused: true,
			Reasons: []string{beewire.ReasonManuallyPaused, "antigravity_source_unavailable", beewire.ReasonAuthorizationUnavailable}},
	})
	if line := statusLine(t, output, "openai"); !strings.Contains(line, "Ready: Taking new work.") {
		t.Fatalf("ready account: %q", line)
	}
	if line := statusLine(t, output, "google"); !strings.Contains(line, "Expired: Bee can't read a valid Antigravity sign-in.") {
		t.Fatalf("lost sign-in not shown first: %q\n%s", line, output)
	}
	for _, want := range []string{"1. Run `bee antigravity-login`", "2. Keep `bee run` going", "More: " + beewire.AccountStatusDocsURL + "#expired"} {
		if !strings.Contains(output, want) {
			t.Fatalf("%q missing:\n%s", want, output)
		}
	}
	if strings.Contains(output, "Paused") || strings.Contains(output, "authorization") {
		t.Fatalf("more than one status shown:\n%s", output)
	}
}

// What Google asked of the account's owner is printed even when another
// status comes first, as only Hive sees those refusals.
func TestStatusPrintsGoogleNoticeBehindAnotherStatus(t *testing.T) {
	output := runSupplyStatus(t, supplyStatusHive{
		"/api/bee/platforms/openai": {Platform: "openai", Ready: true, Reasons: []string{}},
		"/api/bee/platforms/google": {Platform: beewire.GooglePlatform, Reasons: []string{beewire.ReasonOffline, beewire.ReasonRateLimited},
			Notice: &beewire.SupplyNotice{Reason: "terms_of_service"}},
	})
	if line := statusLine(t, output, "google"); !strings.Contains(line, "Offline:") {
		t.Fatalf("offline not shown first: %q\n%s", line, output)
	}
	// Google gave no appeal link, so the line points at what to do.
	if want := "Google has also suspended Antigravity for this account. See " + beewire.AccountStatusDocsURL + "#unverified"; !strings.Contains(output, want) {
		t.Fatalf("%q missing:\n%s", want, output)
	}
	if strings.Contains(statusLine(t, output, "openai"), "Google") {
		t.Fatalf("notice on another account:\n%s", output)
	}
}

// runSupplyStatus runs bee status against hive for a device that supplies
// OpenAI and Google subscriptions.
// The Codex sign-in is codexSample's, signed in as provider-openai@example.com.
func runSupplyStatus(t *testing.T, hive supplyStatusHive) string {
	t.Helper()
	sample := codexSample(time.Now().Add(time.Hour))
	tokens := sample["tokens"].(map[string]any)
	tokens["id_token"] = codexJWT(map[string]any{"email": "provider-openai@example.com",
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "synthetic-account", "chatgpt_user_id": "synthetic-user", "chatgpt_plan_type": "plus"}})
	codexHome := t.TempDir()
	raw, _ := json.Marshal(sample)
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	return runSupplyStatusWith(t, hive, codexHome)
}

func runSupplyStatusWith(t *testing.T, hive supplyStatusHive, codexHome string) string {
	t.Helper()
	server := httptest.NewServer(hive)
	t.Cleanup(server.Close)
	config := officialStatusFixture(t, server.URL)
	egress, _ := json.Marshal(map[string]any{
		"targets": []string{"chatgpt.com:443", "cloudcode-pa.googleapis.com:443", "daily-cloudcode-pa.googleapis.com:443"},
		"codex":   map[string]any{"home": codexHome, "store": "file"}, "antigravity": map[string]any{},
	})
	if err := writePrivateFixture(filepath.Join(filepath.Dir(config), "egress.json"), egress); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := bee.Run(context.Background(), []string{"status", "--config", config}, &out); err != nil {
		t.Fatalf("%v %s", err, out.String())
	}
	return out.String()
}

// bee status names the ChatGPT account the Codex sign-in is for, with the
// fingerprint Hive records for it, under the openai status.
func TestStatusNamesOpenAIAccount(t *testing.T) {
	output := runSupplyStatus(t, supplyStatusHive{
		"/api/bee/platforms/openai": {Platform: "openai", Ready: true, Reasons: []string{}},
		"/api/bee/platforms/google": {Platform: beewire.GooglePlatform, Ready: true, Reasons: []string{}},
	})
	lines := strings.Split(output, "\n")
	for i, line := range lines {
		if fields := strings.Fields(line); len(fields) == 0 || fields[0] != "openai" {
			continue
		}
		if i+2 >= len(lines) || strings.TrimSpace(lines[i+1]) != "Account: provider-openai@example.com, plan plus" ||
			strings.TrimSpace(lines[i+2]) != "Account fingerprint: "+syntheticCodexFingerprint() {
			t.Fatalf("account not under the openai status:\n%s", output)
		}
		if strings.Contains(output, "synthetic-account") || strings.Contains(output, "synthetic-refresh-secret") {
			t.Fatalf("raw identity or secret printed:\n%s", output)
		}
		return
	}
	t.Fatalf("no openai line:\n%s", output)
}

// A sign-in Bee cannot read leaves the account unknown and the rest of the
// status printed.
func TestStatusOpenAIAccountUnreadable(t *testing.T) {
	output := runSupplyStatusWith(t, supplyStatusHive{
		"/api/bee/platforms/openai": {Platform: "openai", Ready: true, Reasons: []string{}},
		"/api/bee/platforms/google": {Platform: beewire.GooglePlatform, Ready: true, Reasons: []string{}},
	}, t.TempDir())
	if !strings.Contains(output, "Account: unknown: ") {
		t.Fatalf("unreadable sign-in not reported:\n%s", output)
	}
	if line := statusLine(t, output, "google"); !strings.Contains(line, "Ready") {
		t.Fatalf("status cut short: %q", line)
	}
}

// bee status reports each of several OpenAI API keys on its own: its file and
// fingerprint, and what Hive says of that key.
func TestStatusReportsEachOpenAIAPIKey(t *testing.T) {
	keys := map[string]beewire.OfficialAPISupply{
		keyFingerprint("sk-platform-one"): {Platform: "openai_api", KeyFingerprint: keyFingerprint("sk-platform-one"), Ready: true, Reasons: []string{}, Models: []string{"gpt-6-sol"}},
		keyFingerprint("sk-platform-two"): {Platform: "openai_api", KeyFingerprint: keyFingerprint("sk-platform-two"), Reasons: []string{beewire.ReasonManuallyPaused}, Models: []string{}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/bee/identity":
			json.NewEncoder(w).Encode(beewire.Identity{ID: "device-1", Name: "status", OwnerEmail: "provider@example.com"})
		case "/api/bee/openai-api/status":
			json.NewEncoder(w).Encode(keys[r.URL.Query().Get("key_fingerprint")])
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()
	directory := t.TempDir()
	config := filepath.Join(directory, "bee.json")
	state, _ := json.Marshal(map[string]any{
		"hive": server.URL, "name": "status", "credential": "bee_" + strings.Repeat("A", 43),
		"identity": beewire.Identity{ID: "device-1", Name: "status", OwnerEmail: "provider@example.com"},
	})
	one, two := filepath.Join(directory, "openai-one"), filepath.Join(directory, "openai-two")
	egress, _ := json.Marshal(map[string]any{
		"targets":    []string{"api.openai.com:443"},
		"openai_api": map[string]any{"key_files": []string{one, two}, "models": []string{"gpt-6-sol"}},
	})
	for path, raw := range map[string][]byte{config: state, filepath.Join(directory, "egress.json"): egress, one: []byte("sk-platform-one\n"), two: []byte("sk-platform-two\n")} {
		if err := writePrivateFixture(path, raw); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := bee.Run(context.Background(), []string{"status", "--config", config}, &out); err != nil {
		t.Fatalf("%v %s", err, out.String())
	}
	output := out.String()
	if !strings.Contains(output, "Supply:  openai_api (2 keys) (egress.json)") {
		t.Fatalf("supply line:\n%s", output)
	}
	first := strings.Index(output, "key "+one+" (fingerprint "+keyFingerprint("sk-platform-one")[:12]+"…)")
	second := strings.Index(output, "key "+two+" (fingerprint "+keyFingerprint("sk-platform-two")[:12]+"…)")
	ready, paused := strings.Index(output, "taking new work: gpt-6-sol"), strings.Index(output, "not taking work: paused in the console")
	if first < 0 || second < 0 || !(first < ready && ready < second && second < paused) {
		t.Fatalf("each key and its state:\n%s", output)
	}
}

// A Hive that takes one OpenAI API key answers for that key whichever is asked
// about; bee status says the others are not supplied there, not that bee run
// will register them.
func TestStatusOpenAIAPIKeysOnAHiveThatTakesOne(t *testing.T) {
	held := beewire.OfficialAPISupply{Platform: "openai_api", KeyFingerprint: keyFingerprint("sk-platform-one"), Ready: true, Reasons: []string{}, Models: []string{"gpt-6-sol"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/bee/identity":
			json.NewEncoder(w).Encode(beewire.Identity{ID: "device-1", Name: "status", OwnerEmail: "provider@example.com"})
		case "/api/bee/openai-api/status":
			json.NewEncoder(w).Encode(held)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()
	directory := t.TempDir()
	config := filepath.Join(directory, "bee.json")
	state, _ := json.Marshal(map[string]any{
		"hive": server.URL, "name": "status", "credential": "bee_" + strings.Repeat("A", 43),
		"identity": beewire.Identity{ID: "device-1", Name: "status", OwnerEmail: "provider@example.com"},
	})
	one, two := filepath.Join(directory, "openai-one"), filepath.Join(directory, "openai-two")
	egress, _ := json.Marshal(map[string]any{
		"targets":    []string{"api.openai.com:443"},
		"openai_api": map[string]any{"key_files": []string{one, two}, "models": []string{"gpt-6-sol"}},
	})
	for path, raw := range map[string][]byte{config: state, filepath.Join(directory, "egress.json"): egress, one: []byte("sk-platform-one\n"), two: []byte("sk-platform-two\n")} {
		if err := writePrivateFixture(path, raw); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := bee.Run(context.Background(), []string{"status", "--config", config}, &out); err != nil {
		t.Fatalf("%v %s", err, out.String())
	}
	output := out.String()
	if !strings.Contains(output, "this Hive holds another of your OpenAI API keys and takes one per Provider; this key is not supplied") || strings.Contains(output, "bee run registers this one") {
		t.Fatalf("advice for the second key:\n%s", output)
	}
}
