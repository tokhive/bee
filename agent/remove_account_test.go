package bee

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tokhive/bee/beewire"
)

// removeAccountFixture is a paired device whose egress configuration supplies
// a Codex sign-in, a Google account and two official keys, beside a Hive
// that holds fingerprint for google (none when empty) and answers a removal
// with removal.
func removeAccountFixture(t *testing.T, fingerprint string, removal int) (configPath string, deletes *atomic.Int32) {
	t.Helper()
	deletes = &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/bee/platforms/google/account":
			json.NewEncoder(w).Encode(beewire.PlatformAccount{Platform: "google", AccountFingerprint: fingerprint})
		case r.Method == "DELETE" && r.URL.Path == "/api/bee/platforms/google/account":
			deletes.Add(1)
			w.WriteHeader(removal)
			w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected Hive request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	directory := t.TempDir()
	configPath = filepath.Join(directory, "bee.json")
	if err := saveState(configPath, localState{Hive: server.URL, Credential: "bee_" + strings.Repeat("a", 43)}); err != nil {
		t.Fatal(err)
	}
	keys := map[string]string{}
	for _, name := range []string{"vertex", "claude"} {
		keys[name] = filepath.Join(directory, name+".key")
		if err := os.WriteFile(keys[name], []byte("synthetic-"+name+"-key\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	egress, _ := json.Marshal(map[string]any{
		"targets":      []string{"chatgpt.com:443", "cloudcode-pa.googleapis.com:443", "daily-cloudcode-pa.googleapis.com:443", "aiplatform.googleapis.com:443", "api.anthropic.com:443"},
		"codex":        map[string]string{"home": filepath.Join(directory, "codex"), "store": "file"},
		"capabilities": map[string]any{},
		"antigravity":  map[string]bool{"capabilities": true},
		"vertex_api":   map[string]any{"models": []string{"gemini-4-neon"}, "project": "p", "key_file": keys["vertex"]},
		"claude_api":   map[string]any{"models": []string{"claude-opus-5-5"}, "key_file": keys["claude"]},
	})
	if err := os.WriteFile(defaultEgressPath(configPath), egress, 0600); err != nil {
		t.Fatal(err)
	}
	return configPath, deletes
}

func removedEgress(t *testing.T, configPath string) (fields map[string]json.RawMessage, targets []string) {
	t.Helper()
	raw, err := os.ReadFile(defaultEgressPath(configPath))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	json.Unmarshal(fields["targets"], &targets)
	return fields, targets
}

func removeAccount(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := run(context.Background(), append([]string{"remove-account"}, args...), &out)
	return out.String(), err
}

func TestRemoveAccountCommandReleasesItAndDropsItFromEgress(t *testing.T) {
	configPath, deletes := removeAccountFixture(t, strings.Repeat("ab", 32), 200)
	out, err := removeAccount(t, "--config", configPath, "--platform", "google", "--yes")
	if err != nil {
		t.Fatalf("remove-account: %v\n%s", err, out)
	}
	if deletes.Load() != 1 {
		t.Fatalf("Hive removals = %d, want 1", deletes.Load())
	}
	fields, targets := removedEgress(t, configPath)
	if _, ok := fields["antigravity"]; ok {
		t.Errorf("antigravity left in egress.json")
	}
	for _, gone := range []string{"cloudcode-pa.googleapis.com:443", "daily-cloudcode-pa.googleapis.com:443"} {
		if slices.Contains(targets, gone) {
			t.Errorf("target %s left in egress.json", gone)
		}
	}
	// The other sources and their hosts stay.
	for _, kept := range []string{"codex", "capabilities", "vertex_api", "claude_api"} {
		if _, ok := fields[kept]; !ok {
			t.Errorf("%s removed from egress.json", kept)
		}
	}
	for _, kept := range []string{"chatgpt.com:443", "aiplatform.googleapis.com:443", "api.anthropic.com:443"} {
		if !slices.Contains(targets, kept) {
			t.Errorf("target %s removed from egress.json", kept)
		}
	}
	if !strings.Contains(out, "abababababab") || !strings.Contains(out, "Hive released the google account") {
		t.Errorf("output does not name the account and the release:\n%s", out)
	}
}

func TestRemoveAccountCommandAsksFirst(t *testing.T) {
	configPath, deletes := removeAccountFixture(t, strings.Repeat("ab", 32), 200)
	answer(t, "n\n")
	if out, err := removeAccount(t, "--config", configPath, "--platform", "google"); err != nil || !strings.Contains(out, "Nothing was changed") {
		t.Fatalf("declined removal: %v\n%s", err, out)
	}
	if fields, _ := removedEgress(t, configPath); deletes.Load() != 0 || fields["antigravity"] == nil {
		t.Fatalf("declined removal changed something: %d removals, antigravity %s", deletes.Load(), fields["antigravity"])
	}

	answer(t, "y\n")
	if out, err := removeAccount(t, "--config", configPath, "--platform", "google"); err != nil {
		t.Fatalf("confirmed removal: %v\n%s", err, out)
	}
	if fields, _ := removedEgress(t, configPath); deletes.Load() != 1 || fields["antigravity"] != nil {
		t.Fatalf("confirmed removal: %d removals, antigravity %s", deletes.Load(), fields["antigravity"])
	}
}

// A running Bee would register the account again as soon as Hive forgot
// it, so nothing is done while one holds the configuration.
func TestRemoveAccountCommandRefusesWhileBeeRuns(t *testing.T) {
	configPath, deletes := removeAccountFixture(t, strings.Repeat("ab", 32), 200)
	unlock, err := lockDevice(configPath)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := removeAccount(t, "--config", configPath, "--platform", "google", "--yes"); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("err = %v, want ErrAlreadyRunning", err)
	}
	if fields, _ := removedEgress(t, configPath); deletes.Load() != 0 || fields["antigravity"] == nil {
		t.Fatalf("removal while running changed something")
	}
}

// When Hive does not confirm, the account stays in egress.json, so this Bee
// goes on supplying what Hive still holds for it.
func TestRemoveAccountCommandKeepsEgressWhenHiveRefuses(t *testing.T) {
	configPath, deletes := removeAccountFixture(t, strings.Repeat("ab", 32), 500)
	if _, err := removeAccount(t, "--config", configPath, "--platform", "google", "--yes"); err == nil {
		t.Fatal("removal Hive refused succeeded")
	}
	if fields, _ := removedEgress(t, configPath); deletes.Load() != 1 || fields["antigravity"] == nil {
		t.Fatalf("antigravity removed from egress.json although Hive refused")
	}
}

// With nothing held in Hive, only the egress entry goes.
func TestRemoveAccountCommandWithoutAnAccountInHive(t *testing.T) {
	configPath, deletes := removeAccountFixture(t, "", 200)
	out, err := removeAccount(t, "--config", configPath, "--platform", "google")
	if err != nil {
		t.Fatalf("remove-account: %v\n%s", err, out)
	}
	if fields, _ := removedEgress(t, configPath); deletes.Load() != 0 || fields["antigravity"] != nil {
		t.Fatalf("%d removals, antigravity %s; want none and gone", deletes.Load(), fields["antigravity"])
	}
}

func TestRemoveAccountCommandNeedsAPlatform(t *testing.T) {
	if _, err := removeAccount(t, "--platform", "gemini"); err == nil || !strings.Contains(err.Error(), "--platform") {
		t.Fatalf("err = %v", err)
	}
}
