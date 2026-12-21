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

// syntheticCodexFingerprint is the fingerprint of codexSample's account.
func syntheticCodexFingerprint() string {
	hash := sha256.Sum256([]byte("synthetic-account\x00synthetic-user"))
	return hex.EncodeToString(hash[:])
}

// accountStatusFixture is a paired device whose egress configuration supplies
// a Codex sign-in, beside a Hive that answers the account query with account.
func accountStatusFixture(t *testing.T, account beewire.PlatformAccount, paired bool, codexExpires time.Time) (configPath string) {
	t.Helper()
	directory := t.TempDir()
	codexHome := filepath.Join(directory, "codex")
	if err := os.Mkdir(codexHome, 0700); err != nil {
		t.Fatal(err)
	}
	if !codexExpires.IsZero() {
		raw, _ := json.Marshal(codexSample(codexExpires))
		if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/api/bee/platforms/"+account.Platform+"/account" {
			t.Errorf("unexpected Hive request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(account)
	}))
	t.Cleanup(server.Close)
	configPath = filepath.Join(directory, "bee.json")
	if paired {
		config, _ := json.Marshal(map[string]any{"hive": server.URL, "credential": "bee_" + strings.Repeat("a", 43), "identity": map[string]string{"id": "device"}})
		if err := writePrivateFixture(configPath, config); err != nil {
			t.Fatal(err)
		}
	}
	egress, _ := json.Marshal(map[string]any{"targets": []string{"chatgpt.com:443"}, "codex": map[string]string{"home": codexHome, "store": "file"}})
	if err := writePrivateFixture(filepath.Join(directory, "egress.json"), egress); err != nil {
		t.Fatal(err)
	}
	return configPath
}

func TestAccountStatusShowsTheLocalAccountBesideHives(t *testing.T) {
	fingerprint := syntheticCodexFingerprint()
	other := strings.Repeat("b", 64)
	for _, tc := range []struct {
		name    string
		account beewire.PlatformAccount
		want    []string
	}{
		{"confirmed", beewire.PlatformAccount{Platform: "openai", Status: "ready", AccountFingerprint: fingerprint, Generation: 2},
			[]string{"authorization synchronized", "✓ The account signed in here is the one Hive has confirmed."}},
		{"pending", beewire.PlatformAccount{Platform: "openai", Status: "confirmation_required", AccountFingerprint: other, PendingFingerprint: fingerprint, ConfirmationID: "confirmation-id-secret", Generation: 2},
			[]string{"awaiting explicit confirmation", "bee confirm-account --platform openai --config CONFIG --account-fingerprint " + fingerprint}},
		{"other", beewire.PlatformAccount{Platform: "openai", Status: "ready", AccountFingerprint: other, Generation: 2},
			[]string{"an account Hive has not seen"}},
		{"unregistered", beewire.PlatformAccount{Platform: "openai", Status: "not_configured"},
			[]string{"no registered account", "Hive holds no account for openai yet"}},
		{"in use", beewire.PlatformAccount{Platform: "openai", Status: "account_in_use", PendingFingerprint: fingerprint},
			[]string{"another Provider", "different account"}},
		{"in use by a known holder", beewire.PlatformAccount{Platform: "openai", Status: "account_in_use", PendingFingerprint: fingerprint,
			Holder: &beewire.AccountHolder{Email: "w***@g***.com", Since: time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)}},
			[]string{"held by the TokHive account w***@g***.com since 2026-12-01 08:00 UTC", "it has no Bee online", "Devices page of the TokHive console"}},
		{"released", beewire.PlatformAccount{Platform: "openai", Status: "account_in_use", PendingFingerprint: fingerprint, Released: true},
			[]string{"administrator released this account from you", "hello@tokhive.ai"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := accountStatusFixture(t, tc.account, true, time.Now().Add(time.Hour))
			var out bytes.Buffer
			if err := bee.Run(context.Background(), []string{"account-status", "--config", config}, &out); err != nil {
				t.Fatal(err, out.String())
			}
			for _, want := range append([]string{"openai", "Codex sign-in in", "plus", fingerprint}, tc.want...) {
				// A suggested command repeats a non-default --config.
				want = strings.ReplaceAll(want, "CONFIG", config)
				if !strings.Contains(out.String(), want) {
					t.Fatalf("missing %q:\n%s", want, out.String())
				}
			}
			// Hive accepts the pending account only while it waits for
			// confirmation; an account another Provider holds can't be.
			if tc.account.Status == "account_in_use" && strings.Contains(out.String(), "bee confirm-account") {
				t.Fatalf("suggested confirming an account in use:\n%s", out.String())
			}
			if strings.Contains(out.String(), "synthetic-") || strings.Contains(out.String(), "confirmation-id-secret") {
				t.Fatalf("report exposed raw identity or the confirmation id:\n%s", out.String())
			}
		})
	}
}

// Hive's integration suite asks bee account-status for the account state
// while the local sign-in is unavailable, and expects it to succeed: that is
// exactly when a provider needs it.
func TestAccountStatusSucceedsWhileTheLocalSignInIsUnavailable(t *testing.T) {
	config := accountStatusFixture(t, beewire.PlatformAccount{Platform: "openai", Status: "source_unavailable", AccountFingerprint: syntheticCodexFingerprint()}, true, time.Time{})
	var out bytes.Buffer
	if err := bee.Run(context.Background(), []string{"account-status", "--platform", "openai", "--config", config}, &out); err != nil {
		t.Fatal(err, out.String())
	}
	for _, want := range []string{"Problem:", "waiting for official authorization recovery or synchronization"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q:\n%s", want, out.String())
		}
	}
}

func TestAccountStatusReportsAnExpiredCodexTokenAsAState(t *testing.T) {
	config := accountStatusFixture(t, beewire.PlatformAccount{Platform: "openai", Status: "ready", AccountFingerprint: syntheticCodexFingerprint()}, true, time.Now().Add(-time.Minute))
	var out bytes.Buffer
	if err := bee.Run(context.Background(), []string{"account-status", "--config", config}, &out); err != nil {
		t.Fatal(err, out.String())
	}
	if !strings.Contains(out.String(), "access token expired (Hive renews it while bee run is connected)") {
		t.Fatal(out.String())
	}
}

func TestAccountStatusWithoutPairingStillShowsTheLocalSignIn(t *testing.T) {
	config := accountStatusFixture(t, beewire.PlatformAccount{Platform: "openai"}, false, time.Now().Add(time.Hour))
	var out bytes.Buffer
	err := bee.Run(context.Background(), []string{"account-status", "--config", config}, &out)
	if err == nil {
		t.Fatal("an unpaired device reported success")
	}
	for _, want := range []string{syntheticCodexFingerprint(), "BEE-DEVICE-NOT-PAIRED"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q:\n%s", want, out.String())
		}
	}
}

func TestAccountStatusJSON(t *testing.T) {
	fingerprint := syntheticCodexFingerprint()
	config := accountStatusFixture(t, beewire.PlatformAccount{Platform: "openai", Status: "confirmation_required", AccountFingerprint: strings.Repeat("b", 64), PendingFingerprint: fingerprint, ConfirmationID: "confirmation-id-secret", Generation: 3}, true, time.Now().Add(time.Hour))
	var out bytes.Buffer
	if err := bee.Run(context.Background(), []string{"account-status", "--platform", "openai", "--json", "--config", config}, &out); err != nil {
		t.Fatal(err)
	}
	var report struct {
		Platform string         `json:"platform"`
		Local    map[string]any `json:"local"`
		Hive     struct {
			Status  string `json:"status"`
			Pending string `json:"pending_fingerprint"`
		} `json:"hive"`
		Match string `json:"match"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err, out.String())
	}
	if report.Platform != "openai" || report.Local["account_fingerprint"] != fingerprint || report.Local["status"] != "available" || report.Hive.Status != "confirmation_required" || report.Hive.Pending != fingerprint || report.Match != "pending" {
		t.Fatalf("report: %s", out.String())
	}
	if strings.Contains(out.String(), "confirmation-id-secret") {
		t.Fatal("JSON exposed the confirmation id")
	}
}

func TestAccountStatusNeedsAPlatformWithoutEgress(t *testing.T) {
	var out bytes.Buffer
	err := bee.Run(context.Background(), []string{"account-status", "--config", filepath.Join(t.TempDir(), "bee.json")}, &out)
	if err == nil || !strings.Contains(err.Error(), "--platform") {
		t.Fatalf("err = %v", err)
	}
}

// A check that fails leaves what was read locally in the report.
func TestAccountStatusKeepsTheLocalSignInWhenACheckFails(t *testing.T) {
	config := accountStatusFixture(t, beewire.PlatformAccount{Platform: "openai", Status: "ready", AccountFingerprint: syntheticCodexFingerprint()}, true, time.Now().Add(-time.Minute))
	var out bytes.Buffer
	// An expired token fails the OpenAI check before anything is sent.
	if err := bee.Run(context.Background(), []string{"account-status", "--verify", "--config", config}, &out); err == nil {
		t.Fatal("a failed check reported success")
	}
	for _, want := range []string{"access token expired", syntheticCodexFingerprint(), "Check failed:", "✓ The account signed in here is the one Hive has confirmed."} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q:\n%s", want, out.String())
		}
	}
}

// A broken egress.json is reported, not mistaken for one with no account.
func TestAccountStatusReportsABrokenEgressConfiguration(t *testing.T) {
	config := accountStatusFixture(t, beewire.PlatformAccount{Platform: "openai", Status: "ready", AccountFingerprint: syntheticCodexFingerprint()}, true, time.Now().Add(time.Hour))
	if err := writePrivateFixture(filepath.Join(filepath.Dir(config), "egress.json"), []byte(`{"targets": [`)); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := bee.Run(context.Background(), []string{"account-status", "--config", config}, &out)
	if err == nil || !strings.Contains(err.Error(), "egress.json could not be read") || !strings.Contains(err.Error(), "BEE-CONFIG-SYNTAX") {
		t.Fatalf("err = %v", err)
	}
	out.Reset()
	t.Setenv("CODEX_HOME", t.TempDir())
	if err := bee.Run(context.Background(), []string{"account-status", "--platform", "openai", "--json", "--config", config}, &out); err != nil {
		t.Fatal(err, out.String())
	}
	var report struct {
		EgressError *struct {
			Code string `json:"code"`
		} `json:"egress_error"`
	}
	if json.Unmarshal(out.Bytes(), &report) != nil || report.EgressError == nil || report.EgressError.Code != "BEE-CONFIG-SYNTAX" {
		t.Fatalf("JSON report hides the broken egress.json:\n%s", out.String())
	}
}

// Without a readable egress.json the proxy bee run uses is unknown, so no
// check sends the access token upstream.
func TestAccountStatusSendsNothingUpstreamWithoutEgress(t *testing.T) {
	config := accountStatusFixture(t, beewire.PlatformAccount{Platform: "openai", Status: "ready", AccountFingerprint: syntheticCodexFingerprint()}, true, time.Now().Add(time.Hour))
	if err := writePrivateFixture(filepath.Join(filepath.Dir(config), "egress.json"), []byte(`{"targets": [`)); err != nil {
		t.Fatal(err)
	}
	codexHome := t.TempDir()
	raw, _ := json.Marshal(codexSample(time.Now().Add(time.Hour)))
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", codexHome)
	var out bytes.Buffer
	err := bee.Run(context.Background(), []string{"account-status", "--platform", "openai", "--verify", "--config", config}, &out)
	if err == nil || !strings.Contains(err.Error(), "not sent") {
		t.Fatalf("err = %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), syntheticCodexFingerprint()) || !strings.Contains(out.String(), "Check failed:") {
		t.Fatalf("report:\n%s", out.String())
	}
}
