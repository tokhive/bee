package bee

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
	"github.com/tokhive/tee/tee"
)

// keysHive records the OpenAI API keys a Bee registers and reports. maxKeys
// is how many it says it takes, none for a Hive that takes one; refused are
// fingerprints it refuses as one too many.
type keysHive struct {
	mu      sync.Mutex
	inbox   tee.InboxPublic
	maxKeys int
	refused map[string]bool
	failing map[string]bool
	// statusFailures are how many more status reports of a key fail.
	statusFailures map[string]int
	registered     []string
	reported       []string
	// withdrawn are keys reported without models.
	withdrawn []string
}

func (h *keysHive) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch r.URL.Path {
	case "/api/bee/credential-key":
		json.NewEncoder(w).Encode(h.inbox)
	case "/api/bee/credentials":
		var input beewire.CredentialRegistration
		json.NewDecoder(r.Body).Decode(&input)
		if h.failing[input.OpenAIAPI.KeyFingerprint] {
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"error":{"code":"unavailable","message":"key registration unconfirmed"}}`)
			return
		}
		if h.refused[input.OpenAIAPI.KeyFingerprint] {
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":{"code":"too_many_official_api_keys","message":"too many"}}`)
			return
		}
		h.registered = append(h.registered, input.OpenAIAPI.KeyFingerprint)
		w.WriteHeader(http.StatusCreated)
		if h.maxKeys > 0 {
			json.NewEncoder(w).Encode(map[string]any{"status": "registered", "max_keys": h.maxKeys})
		} else {
			io.WriteString(w, `{"status":"registered"}`)
		}
	case "/api/bee/openai-api/status":
		var input beewire.OfficialAPIStatus
		json.NewDecoder(r.Body).Decode(&input)
		if h.statusFailures[input.KeyFingerprint] > 0 {
			h.statusFailures[input.KeyFingerprint]--
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"error":{"code":"unavailable","message":"status unconfirmed"}}`)
			return
		}
		h.reported = append(h.reported, input.KeyFingerprint)
		if len(input.Models) == 0 {
			h.withdrawn = append(h.withdrawn, input.KeyFingerprint)
		}
		io.WriteString(w, `{"status":"reported"}`)
	default:
		http.NotFound(w, r)
	}
}

// openaiKeysConfig writes an egress file whose openai_api names a key file
// for each key, and reads it.
func openaiKeysConfig(t *testing.T, upstream string, keys ...string) *egressConfig {
	t.Helper()
	directory := t.TempDir()
	var files []string
	for i, key := range keys {
		file := filepath.Join(directory, "openai-key-"+string(rune('a'+i)))
		if err := os.WriteFile(file, []byte(key+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	raw, _ := json.Marshal(map[string]any{
		"targets":    []string{"127.0.0.1:1"},
		"openai_api": map[string]any{"key_files": files, "models": []string{"gpt-6-sol"}, "local_url": upstream},
	})
	path := filepath.Join(directory, "egress.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := readEgress(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func keysFixture(t *testing.T, maxKeys int) (*keysHive, localState, string) {
	t.Helper()
	inbox, err := tee.GenerateInboxKey()
	if err != nil {
		t.Fatal(err)
	}
	hive := &keysHive{inbox: inbox.Public(), maxKeys: maxKeys, refused: map[string]bool{}, failing: map[string]bool{}, statusFailures: map[string]int{}}
	server := httptest.NewServer(hive)
	t.Cleanup(server.Close)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[{"id":"gpt-6-sol"}]}`)
	}))
	t.Cleanup(upstream.Close)
	return hive, localState{Hive: server.URL, Credential: "device-secret", Identity: &beewire.Identity{ID: "device-1"}}, upstream.URL
}

// Each of openai_api's key_files is a key of its own, with the models they
// share, registered and reported under its own fingerprint.
func TestOpenAIAPIKeyFilesAreEachSupplied(t *testing.T) {
	hive, state, upstream := keysFixture(t, 32)
	cfg := openaiKeysConfig(t, upstream, "sk-platform-a", "sk-platform-b", "sk-platform-c")
	keys := cfg.officialAPIs()
	if len(keys) != 3 || keys[1].KeyFile == keys[0].KeyFile || strings.Join(keys[2].Models, ",") != "gpt-6-sol" || !keys[0].multi {
		t.Fatalf("sources: %+v", keys)
	}
	var out strings.Builder
	// The first cycle learns from the first registration that Hive takes
	// several keys, and goes on to the rest.
	if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, false); err != nil {
		t.Fatal(err)
	}
	want := fingerprint("sk-platform-a") + "," + fingerprint("sk-platform-b") + "," + fingerprint("sk-platform-c")
	if strings.Join(hive.registered, ",") != want || strings.Join(hive.reported, ",") != want {
		t.Fatalf("registered %v reported %v", hive.registered, hive.reported)
	}
	if !strings.Contains(out.String(), "OpenAI API key in "+keys[1].KeyFile+" synchronized") {
		t.Fatalf("output names each key:\n%s", out.String())
	}
}

// A Hive that takes one OpenAI API key from a Provider would hold only the
// last one registered; so only the first is offered to it.
func TestOpenAIAPIKeyFilesOnAHiveThatTakesOne(t *testing.T) {
	hive, state, upstream := keysFixture(t, 0)
	cfg := openaiKeysConfig(t, upstream, "sk-platform-a", "sk-platform-b")
	var out strings.Builder
	for range 2 {
		if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, true); err != nil {
			t.Fatal(err)
		}
	}
	for _, print := range hive.registered {
		if print != fingerprint("sk-platform-a") {
			t.Fatalf("registered %v", hive.registered)
		}
	}
	if len(hive.registered) != 2 || !strings.Contains(out.String(), "this Hive takes one OpenAI API key from a Provider") {
		t.Fatalf("registered %v:\n%s", hive.registered, out.String())
	}
}

// A key Hive refuses as one too many for the Provider leaves the others
// supplied, and is not offered again at once.
func TestOpenAIAPIKeyRefusedAsTooMany(t *testing.T) {
	hive, state, upstream := keysFixture(t, 32)
	hive.refused[fingerprint("sk-platform-b")] = true
	cfg := openaiKeysConfig(t, upstream, "sk-platform-a", "sk-platform-b", "sk-platform-c")
	var out strings.Builder
	if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, false); err != nil {
		t.Fatal(err)
	}
	if strings.Join(hive.registered, ",") != fingerprint("sk-platform-a")+","+fingerprint("sk-platform-c") {
		t.Fatalf("registered %v", hive.registered)
	}
	if !strings.Contains(out.String(), "Hive holds the most OpenAI API keys one Provider may supply") {
		t.Fatalf("refusal not said:\n%s", out.String())
	}
	delete(hive.refused, fingerprint("sk-platform-b"))
	// The next cycle, past the re-seal interval, re-seals the others only.
	for _, key := range cfg.openaiAPIKeys() {
		key.reportedAt = key.reportedAt.Add(-11 * time.Second)
	}
	if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, false); err != nil {
		t.Fatal(err)
	}
	for _, print := range hive.registered {
		if print == fingerprint("sk-platform-b") {
			t.Fatal("a refused key was offered again within the minute")
		}
	}
}

// Two key files holding the same key are one key, refused when the
// configuration is read; key_files is for openai_api alone, in place of
// key_file, and names at most 16 distinct files.
func TestOpenAIAPIKeyFilesRules(t *testing.T) {
	directory := t.TempDir()
	write := func(name, key string) string {
		path := filepath.Join(directory, name)
		if err := os.WriteFile(path, []byte(key), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	a, b, same := write("a", "sk-platform-a"), write("b", "sk-platform-b"), write("same", "sk-platform-a")
	many := []string{}
	for i := range 17 {
		many = append(many, write("k"+string(rune('a'+i)), "sk-platform-many-"+string(rune('a'+i))))
	}
	for name, test := range map[string]struct {
		field  string
		source map[string]any
		want   string
	}{
		"both":      {"openai_api", map[string]any{"key_file": a, "key_files": []string{b}, "models": []string{"m"}}, "not both"},
		"repeated":  {"openai_api", map[string]any{"key_files": []string{a, a}, "models": []string{"m"}}, "twice"},
		"same key":  {"openai_api", map[string]any{"key_files": []string{a, same}, "models": []string{"m"}}, "holds the same key as"},
		"too many":  {"openai_api", map[string]any{"key_files": many, "models": []string{"m"}}, "1 to 16"},
		"empty":     {"openai_api", map[string]any{"key_files": []string{}, "models": []string{"m"}}, "1 to 16"},
		"claude":    {"claude_api", map[string]any{"key_files": []string{a}, "models": []string{"m"}}, "only openai_api takes key_files"},
		"key wrong": {"openai_api", map[string]any{"key_files": []string{a, filepath.Join(directory, "missing")}, "models": []string{"m"}}, "does not exist"},
	} {
		raw, _ := json.Marshal(map[string]any{"targets": []string{"127.0.0.1:1"}, test.field: test.source})
		path := filepath.Join(t.TempDir(), "egress.json")
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readEgress(context.Background(), path); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// One key_files entry is one key, printed as a single key is.
	raw, _ := json.Marshal(map[string]any{"targets": []string{"127.0.0.1:1"}, "openai_api": map[string]any{"key_files": []string{a}, "models": []string{"m"}}})
	path := filepath.Join(t.TempDir(), "egress.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := readEgress(context.Background(), path)
	if err != nil || len(cfg.officialAPIs()) != 1 || cfg.officialAPIs()[0].multi || cfg.officialAPIs()[0].KeyFile != a {
		t.Fatalf("one key file: %v", err)
	}
	// Setup keeps key_files as they are.
	if kept := keptAPIKey(cfg.OpenAIAPI); kept.KeyFile != "" || len(kept.KeyFiles) != 1 || kept.KeyFiles[0] != a {
		t.Fatalf("setup kept %+v", kept)
	}
}

// A key replaced in its file is reported without models before the new key
// registers, so Hive, which may hold both, stops sending it work at once.
func TestOpenAIAPIReplacedKeyStopsAtOnce(t *testing.T) {
	hive, state, upstream := keysFixture(t, 32)
	cfg := openaiKeysConfig(t, upstream, "sk-platform-a", "sk-platform-b")
	var out strings.Builder
	if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, false); err != nil {
		t.Fatal(err)
	}
	replaced := cfg.openaiAPIKeys()[0].KeyFile
	if err := os.WriteFile(replaced, []byte("sk-platform-c"), 0600); err != nil {
		t.Fatal(err)
	}
	hive.reported = nil
	if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, false); err != nil {
		t.Fatal(err)
	}
	if len(hive.reported) < 2 || hive.reported[0] != fingerprint("sk-platform-a") || hive.reported[1] != fingerprint("sk-platform-c") {
		t.Fatalf("reported %v", hive.reported)
	}
}

// On a Hive that takes one key, a cycle in which offering the first key
// failed does not offer the second, which would replace the first.
func TestOpenAIAPIOneKeyHiveKeepsTheFirstThroughAFailure(t *testing.T) {
	hive, state, upstream := keysFixture(t, 0)
	cfg := openaiKeysConfig(t, upstream, "sk-platform-a", "sk-platform-b")
	var out strings.Builder
	if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, true); err != nil {
		t.Fatal(err)
	}
	hive.failing[fingerprint("sk-platform-a")] = true
	if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, true); err != nil {
		t.Fatal(err)
	}
	for _, print := range hive.registered {
		if print == fingerprint("sk-platform-b") {
			t.Fatalf("the second key was offered to a one-key Hive: %v", hive.registered)
		}
	}
}

// One key's failure is said under that key alone, and the others go on.
func TestOpenAIAPIKeyFailureIsReportedUnderThatKey(t *testing.T) {
	hive, state, upstream := keysFixture(t, 32)
	hive.failing[fingerprint("sk-platform-b")] = true
	cfg := openaiKeysConfig(t, upstream, "sk-platform-a", "sk-platform-b", "sk-platform-c")
	var out strings.Builder
	if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, false); err != nil {
		t.Fatalf("a key's failure stopped the source: %v", err)
	}
	if strings.Join(hive.registered, ",") != fingerprint("sk-platform-a")+","+fingerprint("sk-platform-c") {
		t.Fatalf("registered %v", hive.registered)
	}
	keys := cfg.openaiAPIKeys()
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.Contains(line, "unconfirmed") && !strings.Contains(line, keys[1].KeyFile) {
			t.Fatalf("failure reported under another key: %q", line)
		}
	}
	if keys[0].lastState != "ready" || keys[1].lastState != "sync_unconfirmed" || keys[2].lastState != "ready" {
		t.Fatalf("states %q %q %q", keys[0].lastState, keys[1].lastState, keys[2].lastState)
	}
}

// A file changed to hold another file's key withdraws the key it held.
func TestOpenAIAPIKeyFileTurnedDuplicateWithdrawsItsKey(t *testing.T) {
	hive, state, upstream := keysFixture(t, 32)
	cfg := openaiKeysConfig(t, upstream, "sk-platform-a", "sk-platform-b")
	var out strings.Builder
	if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, false); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.openaiAPIKeys()[1].KeyFile, []byte("sk-platform-a"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, false); err != nil {
		t.Fatal(err)
	}
	if strings.Join(hive.withdrawn, ",") != fingerprint("sk-platform-b") {
		t.Fatalf("withdrawn %v", hive.withdrawn)
	}
	// Withdrawn once, not on every cycle.
	if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, false); err != nil {
		t.Fatal(err)
	}
	if len(hive.withdrawn) != 1 {
		t.Fatalf("withdrawn %v", hive.withdrawn)
	}
}

// Moving one key file over another retires the key that was overwritten; the
// moved key, now the other file's, is not withdrawn for its old file being
// gone.
func TestOpenAIAPIKeyFileMovedOverAnother(t *testing.T) {
	hive, state, upstream := keysFixture(t, 32)
	cfg := openaiKeysConfig(t, upstream, "sk-platform-a", "sk-platform-b")
	var out strings.Builder
	if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, false); err != nil {
		t.Fatal(err)
	}
	keys := cfg.openaiAPIKeys()
	if err := os.Rename(keys[0].KeyFile, keys[1].KeyFile); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, false); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(hive.withdrawn, ",") != fingerprint("sk-platform-b") {
		t.Fatalf("withdrawn %v, want only the overwritten key", hive.withdrawn)
	}
}

// A cycle the Bee's stopping cuts short says nothing of the keys it reached.
func TestOpenAIAPIKeysStoppingIsNotAFailure(t *testing.T) {
	_, state, upstream := keysFixture(t, 32)
	cfg := openaiKeysConfig(t, upstream, "sk-platform-a", "sk-platform-b")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out strings.Builder
	if err := cfg.synchronizeOpenAIAPI(ctx, state, "lease-1", &out, true); err == nil {
		t.Fatal("a stopped cycle reported success")
	}
	if strings.Contains(out.String(), "unconfirmed") {
		t.Fatalf("stopping reported as a failure:\n%s", out.String())
	}
}

// Keys moved between files that are still read are not withdrawn while
// another file supplies them: rewriting a=A, b=B as a=B, b=C retires only A,
// and swapping two files retires nothing.
func TestOpenAIAPIKeysRewrittenAcrossFiles(t *testing.T) {
	for _, c := range []struct {
		name, a, b, withdrawn string
	}{
		{"shifted", "sk-platform-b", "sk-platform-c", fingerprint("sk-platform-a")},
		{"swapped", "sk-platform-b", "sk-platform-a", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			hive, state, upstream := keysFixture(t, 32)
			cfg := openaiKeysConfig(t, upstream, "sk-platform-a", "sk-platform-b")
			var out strings.Builder
			if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, false); err != nil {
				t.Fatal(err)
			}
			keys := cfg.openaiAPIKeys()
			for path, key := range map[string]string{keys[0].KeyFile: c.a, keys[1].KeyFile: c.b} {
				if err := os.WriteFile(path, []byte(key), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for range 3 {
				if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, false); err != nil {
					t.Fatal(err)
				}
			}
			if strings.Join(hive.withdrawn, ",") != c.withdrawn {
				t.Fatalf("withdrawn %v, want %q", hive.withdrawn, c.withdrawn)
			}
		})
	}
}

// A first key Hive keeps refusing does not keep the others from being
// offered, and on a Hive that takes one, the next key is the one supplied.
func TestOpenAIAPIFirstKeyRefusedFromTheStart(t *testing.T) {
	for _, c := range []struct {
		name       string
		maxKeys    int
		registered string
	}{
		{"several", 32, fingerprint("sk-platform-b") + "," + fingerprint("sk-platform-c")},
		{"one", 0, fingerprint("sk-platform-b")},
	} {
		t.Run(c.name, func(t *testing.T) {
			hive, state, upstream := keysFixture(t, c.maxKeys)
			hive.failing[fingerprint("sk-platform-a")] = true
			cfg := openaiKeysConfig(t, upstream, "sk-platform-a", "sk-platform-b", "sk-platform-c")
			var out strings.Builder
			for range 2 {
				if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, false); err != nil {
					t.Fatal(err)
				}
			}
			if got := strings.Join(slices.Compact(hive.registered), ","); got != c.registered {
				t.Fatalf("registered %v", hive.registered)
			}
		})
	}
}

// A replaced key's withdrawal Hive did not take is sent again, though the
// new key in its file registered meanwhile.
func TestOpenAIAPIReplacedKeyWithdrawalIsRetried(t *testing.T) {
	hive, state, upstream := keysFixture(t, 32)
	cfg := openaiKeysConfig(t, upstream, "sk-platform-a", "sk-platform-b")
	var out strings.Builder
	if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, false); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.openaiAPIKeys()[1].KeyFile, []byte("sk-platform-c"), 0600); err != nil {
		t.Fatal(err)
	}
	hive.statusFailures[fingerprint("sk-platform-b")] = 1
	for range 2 {
		if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, false); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(hive.withdrawn, ",") != fingerprint("sk-platform-b") {
		t.Fatalf("withdrawn %v", hive.withdrawn)
	}
	if !slices.Contains(hive.registered, fingerprint("sk-platform-c")) {
		t.Fatalf("the new key waited on the withdrawal: %v", hive.registered)
	}
}

// The desktop app's Bee starts with key files it cannot read: each such key
// is paused under its own name and the others are supplied.
func TestDesktopEgressLeavesUnreadableKeysToTheirSources(t *testing.T) {
	hive, state, upstream := keysFixture(t, 32)
	files := openaiKeysConfig(t, upstream, "sk-platform-a", "sk-platform-b", "sk-platform-c").openaiAPIKeys()
	path := filepath.Join(filepath.Dir(files[0].KeyFile), "egress.json")
	if err := os.Remove(files[1].KeyFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(files[2].KeyFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readEgress(context.Background(), path); err == nil {
		t.Fatal("bee run reads a configuration whose key files cannot be read")
	}
	cfg, err := readEgressKeysLater(path)
	if err != nil {
		t.Fatalf("the desktop Bee refuses to start: %v", err)
	}
	var out strings.Builder
	if err := cfg.synchronizeOpenAIAPI(context.Background(), state, "lease-1", &out, false); err != nil {
		t.Fatalf("an unreadable key stopped the source: %v", err)
	}
	if strings.Join(hive.registered, ",") != fingerprint("sk-platform-a") {
		t.Fatalf("registered %v", hive.registered)
	}
	keys := cfg.openaiAPIKeys()
	if keys[0].lastState != "ready" || keys[1].lastState != "source_unavailable" || keys[2].lastState != "source_unavailable" {
		t.Fatalf("states %q %q %q", keys[0].lastState, keys[1].lastState, keys[2].lastState)
	}
	// Nor does it keep an account source from being added or removed.
	if err := removeEgressSource(context.Background(), path, "claude"); err != nil {
		t.Fatalf("editing the configuration: %v", err)
	}
}
