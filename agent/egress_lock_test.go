package bee

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// egressEdits are changes a process makes to an egress file, each to a part
// of its own, so that whatever order they come in, all of them must show.
var egressEdits = map[string]func(fields map[string]json.RawMessage, targets []string) []string{
	"add openai": func(fields map[string]json.RawMessage, targets []string) []string {
		fields["codex"] = json.RawMessage(`{"home": "/x", "store": "file"}`)
		return append(targets, "chatgpt.com:443")
	},
	"add google": func(fields map[string]json.RawMessage, targets []string) []string {
		fields["antigravity"] = json.RawMessage(`{"capabilities": true}`)
		return append(targets, platformUpstreams("google")...)
	},
	"remove claude": func(fields map[string]json.RawMessage, targets []string) []string {
		delete(fields, "claude")
		return slices.DeleteFunc(targets, func(t string) bool { return t == "api.anthropic.com:443" })
	},
	"set proxy": func(fields map[string]json.RawMessage, targets []string) []string {
		fields["connect_proxy"] = json.RawMessage(`"http://127.0.0.1:7890"`)
		return targets
	},
}

const claudeOnlyEgress = `{"targets": ["api.anthropic.com:443"], "claude": {"store": "keychain", "capabilities": true}}`

// TestEgressEditChildProcess is the other process of the tests below.
func TestEgressEditChildProcess(t *testing.T) {
	name := os.Getenv("BEE_TEST_EGRESS_EDIT")
	if name == "" {
		return
	}
	_, _ = io.WriteString(os.Stdout, "ready\n")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	err := editEgress(context.Background(), os.Getenv("BEE_TEST_EGRESS_PATH"), func(fields map[string]json.RawMessage, targets []string) []string {
		// Long enough for the other processes to read the file meanwhile.
		time.Sleep(200 * time.Millisecond)
		return egressEdits[name](fields, targets)
	})
	if err != nil {
		_, _ = io.WriteString(os.Stderr, err.Error())
		os.Exit(1)
	}
}

// editInProcesses makes the named edits at once, each in a process of its own.
func editInProcesses(t *testing.T, path string, names ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	type child struct {
		cmd    *exec.Cmd
		in     io.WriteCloser
		stderr *strings.Builder
	}
	var children []child
	for _, name := range names {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestEgressEditChildProcess$")
		cmd.Env = append(os.Environ(), "BEE_TEST_EGRESS_PATH="+path, "BEE_TEST_EGRESS_EDIT="+name)
		stderr := &strings.Builder{}
		cmd.Stderr = stderr
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
			t.Fatalf("%s: child not ready: %q %v", name, line, err)
		}
		children = append(children, child{cmd, in, stderr})
	}
	for _, c := range children {
		_, _ = io.WriteString(c.in, "go\n")
	}
	for i, c := range children {
		if err := c.cmd.Wait(); err != nil {
			t.Errorf("%s: %v: %s", names[i], err, c.stderr)
		}
	}
}

func TestProcessesEditingTheEgressFileKeepEachOthersChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress.json")
	if err := writePrivateFile(path, []byte(claudeOnlyEgress), ".fixture-*"); err != nil {
		t.Fatal(err)
	}
	editInProcesses(t, path, "add openai", "add google", "set proxy")
	fields := writtenEgress(t, path)
	for _, field := range []string{"claude", "codex", "antigravity", "connect_proxy"} {
		if fields[field] == nil {
			t.Errorf("%s was lost: %v", field, fields)
		}
	}
	if targets := anyStrings(fields["targets"]); len(targets) != 4 {
		t.Errorf("targets = %v", targets)
	}
}

// Taking out the last source deletes the file, so what keeps the edits apart
// cannot be the file itself.
func TestRemovingTheLastSourceKeepsOneAddedMeanwhile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress.json")
	if err := writePrivateFile(path, []byte(claudeOnlyEgress), ".fixture-*"); err != nil {
		t.Fatal(err)
	}
	editInProcesses(t, path, "remove claude", "add google")
	fields := writtenEgress(t, path)
	if fields["claude"] != nil || fields["antigravity"] == nil {
		t.Errorf("egress = %v", fields)
	}
}

// bee setup asks before it writes, and another menu can change the file
// while the question is open. Setup did not see that change, so it must not
// write over it.
func TestSetupKeepsAChangeMadeWhileItAsks(t *testing.T) {
	for name, before := range map[string]string{"new file": "", "existing file": claudeOnlyEgress} {
		t.Run(name, func(t *testing.T) {
			directory := t.TempDir()
			config, path := filepath.Join(directory, "bee.json"), filepath.Join(directory, "egress.json")
			if before != "" {
				if err := writePrivateFile(path, []byte(before), ".fixture-*"); err != nil {
					t.Fatal(err)
				}
			}
			input := setupInput
			t.Cleanup(func() { setupInput = input })
			setupInput = &confirmReader{answer: strings.NewReader("y\n"), change: func() {
				if err := addEgressSource(context.Background(), path, "google", &antigravitySetting{Capabilities: true}); err != nil {
					t.Error(err)
				}
			}}
			out, err := runSetup(t, "--config", config, "--platform", "openai", "--codex-home", codexHome(t, time.Now().Add(time.Hour)))
			if code, _, _, _ := Coded(err); code != "BEE-CONFIG-CHANGED" {
				t.Errorf("err = %v\n%s", err, out)
			}
			if fields := writtenEgress(t, path); fields["antigravity"] == nil || fields["codex"] != nil {
				t.Errorf("egress = %v", fields)
			}
		})
	}
}

// Adding a key joins it to the entry the others share, and needs no Bee to
// stop, so two can be added at once.
func TestKeysAddedAtOnceAreAllKept(t *testing.T) {
	config, _ := apiKeyCLIFixture(t)
	files := cliKeyFiles(config)
	const count = 8
	var wait sync.WaitGroup
	start := make(chan struct{})
	for i := range count {
		wait.Go(func() {
			<-start
			if _, err := files.add(context.Background(), apiKeyRequest{Kind: "openai_api", Key: "good-key-" + strings.Repeat(string(rune('A'+i)), 4)}); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	wait.Wait()
	views, err := files.views()
	if err != nil {
		t.Fatal(err)
	}
	if len(views) != count || slices.ContainsFunc(views, func(v apiKeyView) bool { return v.Problem != nil || v.Managed != apiKeyManagedDesktop }) {
		t.Errorf("%d keys kept of %d: %+v", len(views), count, views)
	}
}

// The same key added twice at once is still one key.
func TestAKeyAddedTwiceAtOnceIsKeptOnce(t *testing.T) {
	config, _ := apiKeyCLIFixture(t)
	files := cliKeyFiles(config)
	errs := make(chan error, 2)
	for range cap(errs) {
		go func() {
			_, err := files.add(context.Background(), apiKeyRequest{Kind: "openai_api", Key: "good-key-AAAA"})
			errs <- err
		}()
	}
	if first, second := <-errs, <-errs; (first == nil) == (second == nil) {
		t.Errorf("errors = %v, %v; required=one refused", first, second)
	} else if refused, ok := errors.AsType[*accountError](errors.Join(first, second)); !ok || refused.problem.Code != "api_key_exists" {
		t.Errorf("refused with %v, %v", first, second)
	}
	if views, err := files.views(); err != nil || len(views) != 1 {
		t.Errorf("keys = %+v, %v", views, err)
	}
}

// changeWhileHeld takes the egress lock and returns; the change is made and
// the lock let go only later, when whoever wants it already waits.
func changeWhileHeld(t *testing.T, path, name string) {
	t.Helper()
	unlock, err := lockEgress(path)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { <-done })
	go func() {
		defer close(done)
		defer unlock()
		time.Sleep(200 * time.Millisecond)
		none := func(map[string]json.RawMessage) error { return nil }
		if err := editEgressLocked(path, func() error { return nil }, none, egressEdits[name]); err != nil {
			t.Error(err)
		}
	}()
}

// The file is compared only once the lock is held, so a change still being
// written when the provider answers is seen as well.
func TestSetupSeesAChangeStillBeingWritten(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "egress.json")
	input := setupInput
	t.Cleanup(func() { setupInput = input })
	setupInput = &confirmReader{answer: strings.NewReader("y\n"), change: func() { changeWhileHeld(t, path, "add google") }}
	out, err := runSetup(t, "--config", filepath.Join(directory, "bee.json"), "--platform", "openai", "--codex-home", codexHome(t, time.Now().Add(time.Hour)))
	if code, _, _, _ := Coded(err); code != "BEE-CONFIG-CHANGED" {
		t.Errorf("err = %v\n%s", err, out)
	}
	if fields := writtenEgress(t, path); fields["antigravity"] == nil || fields["codex"] != nil {
		t.Errorf("egress = %v", fields)
	}
}

func TestMenuAccountSelectionSeesAChangeStillBeingWritten(t *testing.T) {
	t.Setenv("CODEX_HOME", codexHome(t, time.Now().Add(time.Hour)))
	fakeClaude(t, errors.New("not signed in"))
	m, out := menuFixture(t, "")
	m.in = bufio.NewReader(&confirmReader{answer: strings.NewReader("1\n1\n"), change: func() { changeWhileHeld(t, m.egressPath, "add google") }})
	err := m.configureAccounts()
	if code, _, _, _ := Coded(err); code != "BEE-CONFIG-CHANGED" {
		t.Errorf("err = %v\n%s", err, out)
	}
	if fields := writtenEgress(t, m.egressPath); fields["antigravity"] == nil || fields["codex"] != nil {
		t.Errorf("egress = %v", fields)
	}
	m.reportError(err)
	if !strings.Contains(out.String(), "没有覆盖") {
		t.Errorf("the menu does not say so in Chinese:\n%s", out)
	}
}

func TestGoogleSignInKeepsAChangeStillBeingWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress.json")
	if err := writePrivateFile(path, []byte(claudeOnlyEgress), ".fixture-*"); err != nil {
		t.Fatal(err)
	}
	changeWhileHeld(t, path, "add openai")
	if supply, err := addAntigravitySupply(context.Background(), path); err != nil || supply != antigravityAdded {
		t.Fatal(supply, err)
	}
	if fields := writtenEgress(t, path); fields["claude"] == nil || fields["codex"] == nil || fields["antigravity"] == nil {
		t.Errorf("egress = %v", fields)
	}
}

// A change that cannot get the lock says so and changes nothing. That also
// ends a change made from within another, which would otherwise wait forever
// for itself.
func TestEgressEditGivesUpOnALockThatStaysHeld(t *testing.T) {
	wait := egressLockWait
	t.Cleanup(func() { egressLockWait = wait })
	egressLockWait = 50 * time.Millisecond
	config := filepath.Join(t.TempDir(), "bee.json")
	path := defaultEgressPath(config)
	if err := writePrivateFile(path, []byte(claudeOnlyEgress), ".fixture-*"); err != nil {
		t.Fatal(err)
	}
	var nested error
	if err := editEgress(context.Background(), path, func(fields map[string]json.RawMessage, targets []string) []string {
		nested = removeEgressSource(context.Background(), path, "claude")
		return targets
	}); err != nil {
		t.Fatal(err)
	}
	if code, _, _, _ := Coded(nested); code != "BEE-CONFIG-BUSY" {
		t.Errorf("nested edit: %v", nested)
	}

	unlock, err := lockEgress(path)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	files := apiKeyFiles{configPath: config}
	for name, change := range map[string]func() error{
		"edit":     func() error { return removeEgressSource(context.Background(), path, "claude") },
		"replace":  func() error { return replaceEgress(path, before, []byte("{}")) },
		"sign-in":  func() error { _, err := addAntigravitySupply(context.Background(), path); return err },
		"models":   func() error { return files.selectModels("openai_api", []string{"gpt-6"}, false) },
		"key left": func() error { _, err := files.remove(apiKeyView{Kind: "openai_api"}); return err },
	} {
		if code, _, _, _ := Coded(change()); code != "BEE-CONFIG-BUSY" {
			t.Errorf("%s: code = %q", name, code)
		}
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Errorf("changed without the lock: %s", after)
	}
	unlock()
	if err := removeEgressSource(context.Background(), path, "claude"); err != nil {
		t.Errorf("after the lock was let go: %v", err)
	}
}

// What Bee supplies may be changed while it runs, holding the device
// configuration's lock.
func TestEgressEditWorksWhileBeeRuns(t *testing.T) {
	config := filepath.Join(t.TempDir(), "bee.json")
	unlock, err := lockDevice(config)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := addEgressSource(context.Background(), defaultEgressPath(config), "google", &antigravitySetting{}); err != nil {
		t.Fatal(err)
	}
}

// An editor does not take the lock, so holding it is no reason to skip the
// comparison: what the editor saved since the file was read stays.
func TestReplacingUnderTheLockKeepsWhatAnEditorSaved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress.json")
	if err := writePrivateFile(path, []byte(claudeOnlyEgress), ".fixture-*"); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockEgress(path)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	before, err := egressSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(path, []byte(antigravitySupplyBefore), ".fixture-*"); err != nil {
		t.Fatal(err)
	}
	if code, _, _, _ := Coded(replaceEgressLocked(path, before, []byte("{}"))); code != "BEE-CONFIG-CHANGED" {
		t.Errorf("code = %q", code)
	}
	if after, _ := os.ReadFile(path); string(after) != antigravitySupplyBefore {
		t.Errorf("egress = %s", after)
	}
}

// A file that was not there when it was read is a change even while it is
// still empty.
func TestReplacingKeepsAnEmptyFileCreatedMeanwhile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress.json")
	before, err := egressSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(path, nil, ".fixture-*"); err != nil {
		t.Fatal(err)
	}
	if code, _, _, _ := Coded(replaceEgress(path, before, []byte(claudeOnlyEgress))); code != "BEE-CONFIG-CHANGED" {
		t.Errorf("code = %q", code)
	}
	if after, err := os.ReadFile(path); err != nil || len(after) != 0 {
		t.Errorf("egress = %s, %v", after, err)
	}
}
