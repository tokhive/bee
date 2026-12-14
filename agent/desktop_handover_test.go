package bee

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
)

// failClaudeRemoval makes the switch Hive refuse to forget a Claude account.
var failClaudeRemoval atomic.Bool

// switchHive answers both the pairing and the account calls.
func newSwitchHive(t *testing.T) (*accountsHive, *fakePairingHive, string) {
	t.Helper()
	failClaudeRemoval.Store(false)
	accounts, pairing := newAccountsHive(t), newFakePairingHive(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failClaudeRemoval.Load() && r.Method == "DELETE" && r.URL.Path == "/api/bee/platforms/claude/account" {
			http.Error(w, `{"error":{"code":"unavailable"}}`, http.StatusServiceUnavailable)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/bee/pairings") || r.URL.Path == "/api/bee/identity" {
			pairing.Config.Handler.ServeHTTP(w, r)
			return
		}
		accounts.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return accounts, pairing, server.URL
}

func newSwitchRunner(t *testing.T, hive string) *desktopRunner {
	t.Helper()
	r := newAccountsRunner(t, hive)
	r.pollInterval = 20 * time.Millisecond
	// A pairing a test leaves pending would keep polling a closed Hive.
	t.Cleanup(r.cancelPairing)
	return r
}

func importedAccounts(t *testing.T, r *desktopRunner) (codex, claude accountRecord) {
	t.Helper()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "auth.json"), codexAuth("codex@example.com", time.Now().Add(time.Hour), "refresh"), 0o644)
	os.WriteFile(filepath.Join(dir, ".credentials.json"), claudeCredentials("user:inference", "user:profile"), 0o644)
	codex, err := r.addAccount(context.Background(), addAccountRequest{Platform: "openai", Source: "import", File: filepath.Join(dir, "auth.json")})
	if err != nil {
		t.Fatal(err)
	}
	claude, err = r.addAccount(context.Background(), addAccountRequest{Platform: "claude", Source: "import", File: filepath.Join(dir, ".credentials.json")})
	if err != nil {
		t.Fatal(err)
	}
	return codex, claude
}

func running(r *desktopRunner, platform string) bool {
	return slices.Contains(r.egress.sources().names(), sourceName(platform))
}

// The accounts are released from the old TokHive account before the
// pairing starts; the one carried runs again once the new account is paired.
func TestSwitchCarriesAndRemovesAccounts(t *testing.T) {
	hive, pairing, url := newSwitchHive(t)
	r := newSwitchRunner(t, url)
	codex, claude := importedAccounts(t, r)

	started, err := r.startPairing(context.Background(), url, "", map[string]string{codex.ID: handoverCarry, claude.ID: handoverRemove})
	if err != nil {
		t.Fatal(err)
	}
	if started.Status != pairingPending {
		t.Fatalf("started = %+v", started)
	}
	if !hive.called("DELETE openai") || !hive.called("DELETE claude") {
		t.Fatalf("accounts not released: %v", hive.recorded())
	}
	if accounts := r.accounts(); len(accounts) != 1 || accounts[0].ID != codex.ID {
		t.Fatalf("accounts = %+v", accounts)
	}
	if _, err := os.Stat(importDirectory(r.configPath, claude.ID)); !os.IsNotExist(err) {
		t.Fatal("removed account's files left behind")
	}
	if running(r, "openai") || running(r, "claude") {
		t.Fatal("a released account still runs during the pairing")
	}

	close(pairing.approve)
	waitPairing(t, r, pairingCompleted)
	waitUntil(t, "carried account runs again", func() bool { return running(r, "openai") })
	waitUntil(t, "platform resumed", func() bool { return hive.called("PUT openai paused=false") })
	if state, _ := r.status.device(); state.Identity == nil || state.Identity.ID != "dev_new" {
		t.Fatalf("device = %+v", state)
	}
	if running(r, "claude") {
		t.Fatal("removed account runs again")
	}
}

func TestSwitchNeedsAChoiceForEveryAccount(t *testing.T) {
	hive, _, url := newSwitchHive(t)
	r := newSwitchRunner(t, url)
	codex, _ := importedAccounts(t, r)

	_, err := r.startPairing(context.Background(), url, "", map[string]string{codex.ID: handoverCarry})
	if refusalCode(err) != "accounts_unhandled" {
		t.Fatalf("start: %v", err)
	}
	if hive.called("DELETE openai") || hive.called("DELETE claude") || r.pairingStatus().Status != pairingNone {
		t.Fatal("a refused switch released accounts or started pairing")
	}
}

// One account Hive cannot release stops the switch, and the ones already
// released to carry are shared again with the old TokHive account.
func TestSwitchStopsWhenAnAccountCannotBeReleased(t *testing.T) {
	hive, _, url := newSwitchHive(t)
	r := newSwitchRunner(t, url)
	codex, claude := importedAccounts(t, r)
	// openai is released first; claude's release fails.
	failClaudeRemoval.Store(true)

	_, err := r.startPairing(context.Background(), url, "", map[string]string{codex.ID: handoverCarry, claude.ID: handoverCarry})
	if refusalCode(err) != "release_unconfirmed" || !strings.Contains(err.Error(), "claude") {
		t.Fatalf("start: %v", err)
	}
	if r.pairingStatus().Status != pairingNone {
		t.Fatal("pairing started although an account was not released")
	}
	if len(r.accounts()) != 2 {
		t.Fatal("an account was lost")
	}
	waitUntil(t, "accounts shared again", func() bool { return running(r, "openai") && running(r, "claude") })
	waitUntil(t, "platform resumed", func() bool { return hive.called("PUT openai paused=false") })
}

// A cancelled switch leaves the device with its TokHive account, and the
// carried accounts register with it again.
func TestCancelledSwitchSharesAccountsAgain(t *testing.T) {
	_, _, url := newSwitchHive(t)
	r := newSwitchRunner(t, url)
	codex, claude := importedAccounts(t, r)

	if _, err := r.startPairing(context.Background(), url, "", map[string]string{codex.ID: handoverCarry, claude.ID: handoverCarry}); err != nil {
		t.Fatal(err)
	}
	r.cancelPairing()
	waitUntil(t, "accounts shared again", func() bool { return running(r, "openai") && running(r, "claude") })
	if state, _ := r.status.device(); state.Identity == nil || state.Identity.ID != "dev_1" {
		t.Fatalf("device changed: %+v", state)
	}
}

// A device that is no longer paired cannot ask Hive, so its accounts stay.
func TestSwitchOfAnUnpairedDeviceKeepsItsAccounts(t *testing.T) {
	hive, _, url := newSwitchHive(t)
	r := newSwitchRunner(t, url)
	importedAccounts(t, r)
	state, _ := r.status.device()
	r.status.setDevice(state, bindingReplaced)

	if _, err := r.startPairing(context.Background(), url, "", nil); err != nil {
		t.Fatal(err)
	}
	if hive.called("DELETE openai") || !running(r, "openai") {
		t.Fatal("accounts of an unpaired device were released")
	}
}

func TestHiveAccountsThisComputerLacks(t *testing.T) {
	hive, _, url := newSwitchHive(t)
	r := newSwitchRunner(t, url)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "auth.json"), codexAuth("codex@example.com", time.Now().Add(time.Hour), "refresh"), 0o644)
	if _, err := r.addAccount(context.Background(), addAccountRequest{Platform: "openai", Source: "import", File: filepath.Join(dir, "auth.json")}); err != nil {
		t.Fatal(err)
	}
	hive.mu.Lock()
	hive.account = beewire.PlatformAccount{Status: "source_unavailable", AccountFingerprint: "fp_registered"}
	hive.mu.Unlock()

	found, err := r.hiveAccounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	platforms := []string{}
	for _, account := range found {
		if account.AccountFingerprint != "fp_registered" {
			t.Fatalf("account = %+v", account)
		}
		platforms = append(platforms, account.Platform)
	}
	if !slices.Equal(platforms, []string{"claude", beewire.GooglePlatform}) {
		t.Fatalf("platforms = %v", platforms)
	}

	if err := r.releaseHiveAccount(context.Background(), "openai"); refusalCode(err) != "platform_has_account" {
		t.Fatalf("release openai: %v", err)
	}
	if err := r.releaseHiveAccount(context.Background(), "claude"); err != nil {
		t.Fatal(err)
	}
	if !hive.called("DELETE claude") || hive.called("DELETE openai") {
		t.Fatalf("calls = %v", hive.recorded())
	}

	hive.mu.Lock()
	hive.account = beewire.PlatformAccount{Status: "source_unavailable"}
	hive.mu.Unlock()
	if found, _ := r.hiveAccounts(context.Background()); len(found) != 0 {
		t.Fatalf("found = %+v", found)
	}
}

func TestControlSwitchRoutes(t *testing.T) {
	hive, _, url := newSwitchHive(t)
	r := newSwitchRunner(t, url)
	codex, claude := importedAccounts(t, r)
	stop := serveControl(r.configPath, r.egress, r.status, r, io.Discard)
	defer stop()
	client := unixClient(controlSocketPath(r.configPath))

	var failure struct {
		Error struct{ Code string } `json:"error"`
	}
	if code := getJSON(t, client, "POST", "/v1/pairing", `{}`, &failure); code != 409 || failure.Error.Code != "accounts_unhandled" {
		t.Fatalf("pairing without choices: %d %+v", code, failure)
	}
	var found struct{ Accounts []hiveAccount }
	if code := getJSON(t, client, "GET", "/v1/hive-accounts", "", &found); code != 200 || len(found.Accounts) != 0 {
		t.Fatalf("hive accounts: %d %+v", code, found)
	}
	if code := getJSON(t, client, "DELETE", "/v1/hive-accounts/claude", "", &failure); code != 409 || failure.Error.Code != "platform_has_account" {
		t.Fatalf("release claude: %d %+v", code, failure)
	}
	body := `{"accounts":{"` + codex.ID + `":"carry","` + claude.ID + `":"remove"}}`
	var started pairingStatus
	if code := getJSON(t, client, "POST", "/v1/pairing", body, &started); code != 200 || started.Status != pairingPending {
		t.Fatalf("pairing: %d %+v", code, started)
	}
	if !hive.called("DELETE claude") || len(r.accounts()) != 1 {
		t.Fatal("choices not applied")
	}
}
