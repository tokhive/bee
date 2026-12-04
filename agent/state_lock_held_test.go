package bee

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A second Bee on the same device configuration is told so in the words
// install.sh waits for, not with the lock's own error.
func TestAnotherBeeHoldingTheConfigurationIsNamed(t *testing.T) {
	config := filepath.Join(t.TempDir(), "bee.json")
	unlock, err := lockState(config)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	for _, command := range []string{"login", "run"} {
		var out bytes.Buffer
		err := Run(context.Background(), []string{command, "--config", config}, &out)
		if err == nil {
			t.Fatalf("%s ran beside the Bee holding its configuration", command)
		}
		if !errors.Is(err, ErrAlreadyRunning) {
			t.Fatalf("%s: %v is not ErrAlreadyRunning, so bee run would log it", command, err)
		}
		lines := strings.Split(err.Error(), "\n")
		if lines[0] != beeAlreadyRunningLine || len(lines) < 2 || !strings.Contains(lines[1], "bee status") {
			t.Fatalf("%s: %q", command, err)
		}
	}
	// A lock that cannot be taken for another reason keeps its own words.
	if _, err := lockDevice(filepath.Join(t.TempDir(), "missing", "\x00", "bee.json")); err == nil || strings.Contains(err.Error(), beeAlreadyRunningLine) {
		t.Fatalf("unrelated lock failure: %v", err)
	}
}

// install.sh offers to hand a running Bee over to the background service only
// when bee login prints this exact line; its test double prints it too.
func TestInstallerMatchesTheLineBeePrints(t *testing.T) {
	for path, want := range map[string]string{
		"../install.sh":              "grep -Fxq '" + beeAlreadyRunningLine + "'",
		"../scripts/test-install.py": "print('" + beeAlreadyRunningLine + "'",
	} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), want) {
			t.Errorf("%s no longer contains %q", path, want)
		}
	}
}
