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
// that answers held for google and a removal with removal.
func removeAccountFixture(t *testing.T, held beewire.PlatformAccount, removal int) (configPath string, deletes *atomic.Int32) {
	t.Helper()
	deletes = &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/bee/platforms/google/account":
			held.Platform = "google"
			json.NewEncoder(w).Encode(held)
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
		if err := writePrivateFile(keys[name], []byte("synthetic-"+name+"-key\n"), ".fixture-*"); err != nil {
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
	if err := writePrivateFile(defaultEgressPath(configPath), egress, ".fixture-*"); err != nil {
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

var confirmedAccount = beewire.PlatformAccount{Status: "ready", AccountFingerprint: strings.Repeat("ab", 32)}

func removeAccount(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := run(context.Background(), append([]string{"remove-account"}, args...), &out)
	return out.String(), err
}

func TestRemoveAccountCommandReleasesItAndDropsItFromEgress(t *testing.T) {
	configPath, deletes := removeAccountFixture(t, confirmedAccount, 200)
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
	configPath, deletes := removeAccountFixture(t, confirmedAccount, 200)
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
	configPath, deletes := removeAccountFixture(t, confirmedAccount, 200)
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
	configPath, deletes := removeAccountFixture(t, confirmedAccount, 500)
	if _, err := removeAccount(t, "--config", configPath, "--platform", "google", "--yes"); err == nil {
		t.Fatal("removal Hive refused succeeded")
	}
	if fields, _ := removedEgress(t, configPath); deletes.Load() != 2 || fields["antigravity"] == nil {
		t.Fatalf("antigravity removed from egress.json although Hive refused")
	}
}

// With nothing held in Hive, only the egress entry goes.
func TestRemoveAccountCommandWithoutAnAccountInHive(t *testing.T) {
	configPath, deletes := removeAccountFixture(t, beewire.PlatformAccount{Status: "missing"}, 200)
	out, err := removeAccount(t, "--config", configPath, "--platform", "google", "--yes")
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

// Standard input that never answers, like /dev/null, needs --yes rather
// than reading as a no.
func TestRemoveAccountCommandNeedsYesWithoutAnAnswer(t *testing.T) {
	configPath, deletes := removeAccountFixture(t, confirmedAccount, 200)
	answer(t, "")
	if _, err := removeAccount(t, "--config", configPath, "--platform", "google"); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("err = %v, want one asking for --yes", err)
	}
	if fields, _ := removedEgress(t, configPath); deletes.Load() != 0 || fields["antigravity"] == nil {
		t.Fatalf("unanswered removal changed something")
	}
}

// An account another Provider registered is only forgotten for this device;
// the command must not claim it was released.
func TestRemoveAccountCommandOnAnAccountInUse(t *testing.T) {
	configPath, deletes := removeAccountFixture(t, beewire.PlatformAccount{Status: "account_in_use", PendingFingerprint: strings.Repeat("cd", 32)}, 200)
	out, err := removeAccount(t, "--config", configPath, "--platform", "google", "--yes")
	if err != nil {
		t.Fatalf("remove-account: %v\n%s", err, out)
	}
	if fields, _ := removedEgress(t, configPath); deletes.Load() != 1 || fields["antigravity"] != nil {
		t.Fatalf("%d removals, antigravity %s; want one and gone", deletes.Load(), fields["antigravity"])
	}
	if strings.Contains(out, "released the") || strings.Contains(out, "waiting for confirmation") || !strings.Contains(out, "registered to another Provider") {
		t.Errorf("output misdescribes an account in use:\n%s", out)
	}
}

// A typo in --egress-config must not pass for "nothing to remove" while the
// real egress.json keeps the account; it is caught before Hive forgets it.
func TestRemoveAccountCommandFailsOnAMissingEgressConfig(t *testing.T) {
	configPath, deletes := removeAccountFixture(t, confirmedAccount, 200)
	missing := filepath.Join(filepath.Dir(configPath), "egres.json")
	if _, err := removeAccount(t, "--config", configPath, "--egress-config", missing, "--platform", "google", "--yes"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("err = %v, want a missing file", err)
	}
	if fields, _ := removedEgress(t, configPath); deletes.Load() != 0 || fields["antigravity"] == nil {
		t.Fatalf("a missing --egress-config still changed something")
	}
}

// An account in use while Hive still holds this device's confirmed one:
// removing releases the confirmed account, and the output says so.
func TestRemoveAccountCommandOnAnAccountInUseWithAConfirmedOne(t *testing.T) {
	configPath, deletes := removeAccountFixture(t, beewire.PlatformAccount{Status: "account_in_use", AccountFingerprint: strings.Repeat("ab", 32), PendingFingerprint: strings.Repeat("cd", 32)}, 200)
	out, err := removeAccount(t, "--config", configPath, "--platform", "google", "--yes")
	if err != nil {
		t.Fatalf("remove-account: %v\n%s", err, out)
	}
	if deletes.Load() != 1 {
		t.Fatalf("Hive removals = %d, want 1", deletes.Load())
	}
	if !strings.Contains(out, "releases abababababab") || !strings.Contains(out, "Hive released the google account abababababab; cdcdcdcdcdcd stays registered to the other Provider") || strings.Contains(out, "does not release it") {
		t.Errorf("output does not say the confirmed account is released:\n%s", out)
	}
}

// The desktop app's record goes with the account, with the sign-in copy
// Bee kept for it, while other platforms' records stay.
func TestRemoveAccountCommandDropsTheDesktopRecord(t *testing.T) {
	configPath, _ := removeAccountFixture(t, confirmedAccount, 200)
	imported := accountRecord{ID: newAccountID(), Platform: "google", Source: accountSourceImport}
	codex := accountRecord{ID: newAccountID(), Platform: "openai", Source: accountSourceLocal}
	if err := writeAccounts(configPath, []accountRecord{imported, codex}); err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(importDirectory(configPath, imported.ID), "oauth_creds.json")
	if err := os.MkdirAll(filepath.Dir(copyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(copyPath, []byte("{}"), ".fixture-*"); err != nil {
		t.Fatal(err)
	}
	if out, err := removeAccount(t, "--config", configPath, "--platform", "google", "--yes"); err != nil || !strings.Contains(out, "desktop app's list") {
		t.Fatalf("remove-account: %v\n%s", err, out)
	}
	records, err := readAccounts(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].ID != codex.ID {
		t.Fatalf("records = %+v, want only the Codex one", records)
	}
	if _, err := os.Stat(importDirectory(configPath, imported.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("imported copy left: %v", err)
	}
}

// Without the desktop app there is no accounts.json, and none is made.
func TestRemoveAccountCommandMakesNoAccountsFile(t *testing.T) {
	configPath, _ := removeAccountFixture(t, confirmedAccount, 200)
	if out, err := removeAccount(t, "--config", configPath, "--platform", "google", "--yes"); err != nil {
		t.Fatalf("remove-account: %v\n%s", err, out)
	}
	if _, err := os.Lstat(accountsPath(configPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("accounts.json created: %v", err)
	}
}

// Local removal alone still asks, since a desktop sign-in copy cannot be
// restored; declining keeps the copy, the record and egress.json.
func TestRemoveAccountCommandAsksBeforeLocalRemoval(t *testing.T) {
	configPath, _ := removeAccountFixture(t, beewire.PlatformAccount{Status: "missing"}, 200)
	imported := accountRecord{ID: newAccountID(), Platform: "google", Source: accountSourceImport}
	if err := writeAccounts(configPath, []accountRecord{imported}); err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(importDirectory(configPath, imported.ID), "oauth_creds.json")
	if err := os.MkdirAll(filepath.Dir(copyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(copyPath, []byte("{}"), ".fixture-*"); err != nil {
		t.Fatal(err)
	}
	answer(t, "n\n")
	out, err := removeAccount(t, "--config", configPath, "--platform", "google")
	if err != nil || !strings.Contains(out, "cannot be restored") || !strings.Contains(out, "Nothing was changed") {
		t.Fatalf("declined local removal: %v\n%s", err, out)
	}
	if fields, _ := removedEgress(t, configPath); fields["antigravity"] == nil {
		t.Fatal("antigravity removed although declined")
	}
	if records, _ := readAccounts(configPath); len(records) != 1 {
		t.Fatalf("records = %+v, want the one kept", records)
	}
	if _, err := os.Stat(copyPath); err != nil {
		t.Fatalf("sign-in copy gone although declined: %v", err)
	}
}

// With nothing in Hive or on this machine there is nothing to ask about.
func TestRemoveAccountCommandWithNothingToRemove(t *testing.T) {
	configPath, deletes := removeAccountFixture(t, beewire.PlatformAccount{Status: "missing"}, 200)
	if err := os.Remove(defaultEgressPath(configPath)); err != nil {
		t.Fatal(err)
	}
	out, err := removeAccount(t, "--config", configPath, "--platform", "google")
	if err != nil || !strings.Contains(out, "nothing was changed") || deletes.Load() != 0 {
		t.Fatalf("remove-account: %v, %d removals\n%s", err, deletes.Load(), out)
	}
}

// An egress file bee run would refuse fails before Hive forgets anything,
// so Hive and the file cannot end up out of step.
func TestRemoveAccountCommandChecksEgressBeforeHive(t *testing.T) {
	configPath, deletes := removeAccountFixture(t, confirmedAccount, 200)
	path := defaultEgressPath(configPath)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	fields["unknown_field"] = json.RawMessage(`true`)
	raw, _ = json.Marshal(fields)
	if err := writePrivateFile(path, raw, ".fixture-*"); err != nil {
		t.Fatal(err)
	}
	if _, err := removeAccount(t, "--config", configPath, "--platform", "google", "--yes"); err == nil {
		t.Fatal("an invalid egress.json was accepted")
	}
	if deletes.Load() != 0 {
		t.Fatalf("Hive removals = %d, want none before egress.json is valid", deletes.Load())
	}
}

// When the inspected egress file does not supply the platform, the command
// says so and points at --egress-config instead of promising the account
// stays away.
func TestRemoveAccountCommandWarnsWhenEgressLacksThePlatform(t *testing.T) {
	configPath, deletes := removeAccountFixture(t, confirmedAccount, 200)
	if err := os.Remove(defaultEgressPath(configPath)); err != nil {
		t.Fatal(err)
	}
	out, err := removeAccount(t, "--config", configPath, "--platform", "google", "--yes")
	if err != nil || deletes.Load() != 1 {
		t.Fatalf("remove-account: %v, %d removals\n%s", err, deletes.Load(), out)
	}
	if !strings.Contains(out, "--egress-config") || strings.Contains(out, "only after bee setup") {
		t.Errorf("output does not warn about another egress file:\n%s", out)
	}
}

// Removing the only source deletes the egress file, and the command says so
// instead of telling the user to start Bee for accounts that are not there.
func TestRemoveAccountCommandRemovingTheLastSource(t *testing.T) {
	configPath, _ := removeAccountFixture(t, confirmedAccount, 200)
	only, _ := json.Marshal(map[string]any{
		"targets":     []string{"cloudcode-pa.googleapis.com:443", "daily-cloudcode-pa.googleapis.com:443"},
		"antigravity": map[string]bool{"capabilities": true},
	})
	if err := writePrivateFile(defaultEgressPath(configPath), only, ".fixture-*"); err != nil {
		t.Fatal(err)
	}
	out, err := removeAccount(t, "--config", configPath, "--platform", "google", "--yes")
	if err != nil {
		t.Fatalf("remove-account: %v\n%s", err, out)
	}
	if _, err := os.Lstat(defaultEgressPath(configPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("egress.json left: %v", err)
	}
	if !strings.Contains(out, "bee setup") || strings.Contains(out, "other accounts") {
		t.Errorf("output does not say nothing is left to supply:\n%s", out)
	}
}

// The supply file can change while the command waits for the answer, since
// Start supplying in the menu needs no device lock. What was confirmed no longer
// holds then: releasing the account beside a new entry would have Bee
// register it again.
func TestRemoveAccountCommandChangesNothingWhenTheSupplyChangedWhileAsking(t *testing.T) {
	configPath, deletes := removeAccountFixture(t, confirmedAccount, 200)
	path := defaultEgressPath(configPath)
	if err := removeEgressSource(context.Background(), path, "google"); err != nil {
		t.Fatal(err)
	}
	input := setupInput
	t.Cleanup(func() { setupInput = input })
	setupInput = &confirmReader{answer: strings.NewReader("y\n"), change: func() {
		if err := addEgressSource(context.Background(), path, "google", &antigravitySetting{Capabilities: true}); err != nil {
			t.Error(err)
		}
	}}
	out, err := removeAccount(t, "--config", configPath, "--platform", "google")
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("err = %v\n%s", err, out)
	}
	if deletes.Load() != 0 {
		t.Errorf("Hive removals = %d", deletes.Load())
	}
	if fields, _ := removedEgress(t, configPath); fields["antigravity"] == nil {
		t.Error("the new entry was removed")
	}
}

// loseRemovalReply has Hive drop the connection instead of answering the
// first removals, lost of them. It forgets the account at the first if
// commits, and answers nothing from then on if down. It answers later ones
// with then, 200 unless set.
func loseRemovalReply(t *testing.T, configPath string, lost int32, commits, down bool, then int) (deletes *atomic.Int32) {
	t.Helper()
	deletes = &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			if deletes.Add(1) <= lost || down {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(max(then, 200))
			w.Write([]byte(`{}`))
			return
		}
		if deletes.Load() > 0 && down {
			panic(http.ErrAbortHandler)
		}
		held := confirmedAccount
		if deletes.Load() > 0 && commits {
			held = beewire.PlatformAccount{Status: "not_configured"}
		}
		held.Platform = "google"
		json.NewEncoder(w).Encode(held)
	}))
	t.Cleanup(server.Close)
	state, err := readState(configPath)
	if err != nil {
		t.Fatal(err)
	}
	state.Hive = server.URL
	if err := saveState(configPath, state); err != nil {
		t.Fatal(err)
	}
	return deletes
}

// Hive may have forgotten the account although its answer was lost, or do so
// yet: removing again settles it, as Hive takes one removal at a time. That
// Hive still holds the account proves nothing while both are unanswered.
func TestRemoveAccountCommandWhenTheReplyIsLost(t *testing.T) {
	for name, test := range map[string]struct {
		lost          int32
		commits, down bool
		then          int
		want          string
	}{
		"once":                    {lost: 1},
		"twice, released":         {lost: 2, commits: true},
		"twice, held as yet":      {lost: 2, want: "whether Hive released the account is unknown"},
		"and nothing is answered": {lost: 2, down: true, want: "whether Hive released the account is unknown"},
		// A refused retry says nothing of the removal before it.
		"then 429, released":    {lost: 1, commits: true, then: 429},
		"then 429, held as yet": {lost: 1, then: 429, want: "whether Hive released the account is unknown"},
		"then 405, held as yet": {lost: 1, then: 405, want: "whether Hive released the account is unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			configPath, _ := removeAccountFixture(t, confirmedAccount, 200)
			deletes := loseRemovalReply(t, configPath, test.lost, test.commits, test.down, test.then)
			out, err := removeAccount(t, "--config", configPath, "--platform", "google", "--yes")
			if (err == nil) != (test.want == "") || err != nil && !strings.Contains(err.Error(), test.want) {
				t.Errorf("err = %v\n%s", err, out)
			}
			fields, _ := removedEgress(t, configPath)
			if deletes.Load() != 2 || (fields["antigravity"] == nil) != (test.want == "") {
				t.Errorf("removals = %d, antigravity = %s", deletes.Load(), fields["antigravity"])
			}
		})
	}
}

// whileReleasing runs change as Hive releases the account, before it answers.
func whileReleasing(t *testing.T, configPath string, change func()) (deletes *atomic.Int32) {
	t.Helper()
	deletes = &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			change()
			deletes.Add(1)
			w.Write([]byte(`{}`))
			return
		}
		held := confirmedAccount
		held.Platform = "google"
		json.NewEncoder(w).Encode(held)
	}))
	t.Cleanup(server.Close)
	state, err := readState(configPath)
	if err != nil {
		t.Fatal(err)
	}
	state.Hive = server.URL
	if err := saveState(configPath, state); err != nil {
		t.Fatal(err)
	}
	return deletes
}

// An entry added while Hive was releasing the account would register it
// again: it was not confirmed, so it stays, and the command says so.
func TestRemoveAccountCommandReportsASupplyAddedWhileReleasing(t *testing.T) {
	configPath, _ := removeAccountFixture(t, confirmedAccount, 200)
	path := defaultEgressPath(configPath)
	if err := removeEgressSource(context.Background(), path, "google"); err != nil {
		t.Fatal(err)
	}
	deletes := whileReleasing(t, configPath, func() {
		if err := addEgressSource(context.Background(), path, "google", &antigravitySetting{Capabilities: true}); err != nil {
			t.Error(err)
		}
	})
	out, err := removeAccount(t, "--config", configPath, "--platform", "google", "--yes")
	if err == nil || !strings.Contains(err.Error(), "started supplying") || deletes.Load() != 1 {
		t.Errorf("err = %v, removals = %d\n%s", err, deletes.Load(), out)
	}
	if fields, _ := removedEgress(t, configPath); fields["antigravity"] == nil {
		t.Error("the new entry was removed")
	}
}

// The entry can also be replaced while Hive releases the account. The new
// one was not confirmed, so it stays, and Bee must not start with it.
func TestRemoveAccountCommandKeepsASourceReplacedWhileReleasing(t *testing.T) {
	configPath, _ := removeAccountFixture(t, confirmedAccount, 200)
	whileReleasing(t, configPath, func() {
		if err := addEgressSource(context.Background(), defaultEgressPath(configPath), "google", &antigravitySetting{}); err != nil {
			t.Error(err)
		}
	})
	out, err := removeAccount(t, "--config", configPath, "--platform", "google", "--yes")
	if !errors.Is(err, errSourceReplaced) {
		t.Errorf("err = %v\n%s", err, out)
	}
	if fields, _ := removedEgress(t, configPath); fields["antigravity"] == nil {
		t.Error("the replacement was removed")
	}
}

// The entry is compared in the fields about to be edited: one replaced after
// the file was checked, but before it was read for the edit, is seen too.
// Bee's own changes wait for each other, but an editor's does not.
func TestEditEgressVerifiesWhatItEdits(t *testing.T) {
	configPath, _ := removeAccountFixture(t, confirmedAccount, 200)
	path := defaultEgressPath(configPath)
	replaceWhileChecking := func() error {
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return err
		}
		fields["antigravity"] = json.RawMessage(`{"capabilities": false}`)
		if raw, err = json.Marshal(fields); err != nil {
			return err
		}
		return writePrivateFile(path, raw, ".fixture-*")
	}
	var seen string
	err := editEgressVerified(path, replaceWhileChecking, func(fields map[string]json.RawMessage) (err error) {
		seen, err = sourceIn(fields, "google")
		return errors.Join(err, errSourceReplaced)
	}, func(map[string]json.RawMessage, []string) []string {
		t.Error("edited although verify refused")
		return nil
	})
	if !errors.Is(err, errSourceReplaced) || seen != `{"capabilities":false}` {
		t.Errorf("err = %v, seen = %s", err, seen)
	}
	if fields, _ := removedEgress(t, configPath); fields["antigravity"] == nil {
		t.Error("the replacement was removed")
	}
}

// Bee runs with a field name in another case but cannot edit it out, so the
// account must not be released as if the file did not supply it, nor when
// the usual spelling is there as well and only that would go.
func TestRemoveAccountCommandRefusesAnEntryItCannotEdit(t *testing.T) {
	for name, entry := range map[string]string{"alone": `"Antigravity"`, "beside the usual one": `"Antigravity": {"capabilities": true}, "antigravity"`} {
		t.Run(name, func(t *testing.T) {
			configPath, deletes := removeAccountFixture(t, confirmedAccount, 200)
			path := defaultEgressPath(configPath)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			raw = bytes.Replace(raw, []byte(`"antigravity"`), []byte(entry), 1)
			if err := writePrivateFile(path, raw, ".fixture-*"); err != nil {
				t.Fatal(err)
			}
			out, err := removeAccount(t, "--config", configPath, "--platform", "google", "--yes")
			if err == nil || !strings.Contains(err.Error(), "another spelling") || deletes.Load() != 0 {
				t.Errorf("err = %v, removals = %d\n%s", err, deletes.Load(), out)
			}
			if after, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, after) {
				t.Errorf("the file changed: %v", err)
			}
		})
	}
}
