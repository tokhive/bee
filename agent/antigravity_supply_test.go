package bee

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const antigravitySupplyBefore = `{"connect_proxy": "http://127.0.0.1:7890", "targets": ["chatgpt.com:443", "api.anthropic.com:443"], "codex": {"home": "/x", "store": "file"}, "claude": {"store": "keychain", "refresh": true, "capabilities": true}, "capabilities": {}}`

func TestAddAntigravitySupplyKeepsEverythingElse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress.json")
	if err := writePrivateFile(path, []byte(antigravitySupplyBefore), ".egress-*"); err != nil {
		t.Fatal(err)
	}
	supply, err := addAntigravitySupply(context.Background(), path)
	if err != nil || supply != antigravityAdded {
		t.Fatal(supply, err)
	}
	cfg, err := readEgress(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Antigravity == nil || !slices.Equal(configuredPlatforms(cfg), []string{"openai", "claude", "google"}) {
		t.Fatalf("platforms after the sign-in: %v", configuredPlatforms(cfg))
	}
	raw, _ := os.ReadFile(path)
	var after, before map[string]any
	json.Unmarshal(raw, &after)
	json.Unmarshal([]byte(antigravitySupplyBefore), &before)
	for key, value := range before {
		if key == "targets" {
			continue
		}
		if got, _ := json.Marshal(after[key]); string(got) != mustJSON(t, value) {
			t.Errorf("%s changed: %s", key, got)
		}
	}
	if got := mustJSON(t, after["targets"]); got != `["chatgpt.com:443","api.anthropic.com:443","cloudcode-pa.googleapis.com:443","daily-cloudcode-pa.googleapis.com:443"]` {
		t.Errorf("targets %s", got)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0600 {
		t.Errorf("mode %v", info.Mode())
	}

	// A second sign-in finds the account supplied and changes nothing.
	supply, err = addAntigravitySupply(context.Background(), path)
	if again, _ := os.ReadFile(path); err != nil || supply != antigravityAlreadySupplied || string(again) != string(raw) {
		t.Fatal(supply, err)
	}
}

func TestAddAntigravitySupplyWritesNoConfigurationOfItsOwn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress.json")
	supply, err := addAntigravitySupply(context.Background(), path)
	if _, statErr := os.Lstat(path); err != nil || supply != antigravityNotSupplied || !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal(supply, err, statErr)
	}
}

func TestAddAntigravitySupplyLeavesAHandWrittenConfigurationAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress.json")
	manual := `{"targets": ["chatgpt.com:443"], "credential": {"token": "synthetic"}}`
	if err := writePrivateFile(path, []byte(manual), ".egress-*"); err != nil {
		t.Fatal(err)
	}
	if supply, err := addAntigravitySupply(context.Background(), path); err == nil || supply != antigravityNotSupplied {
		t.Fatal(supply, err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != manual {
		t.Fatalf("configuration rewritten: %s", raw)
	}
}

func TestAntigravityLoginAddsTheAccountToSupply(t *testing.T) {
	fixture := newAntigravityLogin(t)
	fixture.login.egress = filepath.Join(t.TempDir(), "egress.json")
	if err := writePrivateFile(fixture.login.egress, []byte(antigravitySupplyBefore), ".egress-*"); err != nil {
		t.Fatal(err)
	}
	supply, err := fixture.login.report(context.Background())
	if err != nil || supply != antigravityAdded {
		t.Fatal(supply, err)
	}
	if !strings.Contains(fixture.out.String(), "Added Google to the supply configuration") || strings.Contains(fixture.out.String(), "bee setup") {
		t.Fatalf("output %s", fixture.out)
	}
	if cfg, err := readEgress(context.Background(), fixture.login.egress); err != nil || cfg.Antigravity == nil {
		t.Fatal(cfg, err)
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
