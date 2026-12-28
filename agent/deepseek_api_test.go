package bee

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tokhive/bee/beewire"
	"github.com/tokhive/tee/tee"
)

// A DeepSeek key is sealed as a bearer token, which DeepSeek takes on every
// endpoint, and registered as its pay-as-you-go one.
func TestDeepSeekKeySynchronizes(t *testing.T) {
	inbox, err := tee.GenerateInboxKey()
	if err != nil {
		t.Fatal(err)
	}
	hive := &officialHive{inbox: inbox.Public(), reports: map[string][]beewire.OfficialAPIStatus{}}
	server := httptest.NewServer(hive)
	defer server.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" || r.Header.Get("Authorization") != "Bearer deepseek.key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		io.WriteString(w, `{"object":"list","data":[{"id":"deepseek-flash","object":"model","owned_by":"deepseek"},{"id":"deepseek-v4-pro","object":"model","owned_by":"deepseek"}]}`)
	}))
	defer upstream.Close()
	cfg := &egressConfig{DeepSeekAPI: &officialAPISource{KeyFile: writeKey(t, "deepseek.key", 0600), Models: []string{"deepseek-flash", "deepseek-v3"}, LocalURL: upstream.URL, platform: &deepseekAPI}}
	state := localState{Hive: server.URL, Credential: "device-secret", Identity: &beewire.Identity{ID: "device-1"}}
	var out strings.Builder
	if err := cfg.synchronizeDeepSeekAPI(context.Background(), state, "lease-1", &out, true); err != nil {
		t.Fatal(err)
	}
	if len(hive.registered) != 1 {
		t.Fatalf("registered %d times", len(hive.registered))
	}
	vendor := hive.registered[0].VendorAPI
	if vendor == nil || !vendor.Valid() || vendor.Platform() != "deepseek_api" || vendor.KeyFingerprint != fingerprint("deepseek.key") {
		t.Fatalf("registration: %+v", vendor)
	}
	opened, _, err := inbox.Open(hive.registered[0].Envelope)
	if err != nil || opened.Header != "authorization" || opened.Scheme != "Bearer" || opened.Token != "deepseek.key" {
		t.Fatalf("envelope does not carry the key as a bearer token: %+v %v", opened.Header, err)
	}
	reports := hive.reports["/api/bee/deepseek-api/status"]
	if len(reports) != 1 || !reports[0].Ready || strings.Join(reports[0].Models, ",") != "deepseek-flash" {
		t.Fatalf("report: %+v", reports)
	}
}

func TestDeepSeekConfigNeedsItsTarget(t *testing.T) {
	cfg := &egressConfig{Targets: []string{"api.moonshot.cn:443"}, DeepSeekAPI: &officialAPISource{KeyFile: writeKey(t, "deepseek.key", 0600), Models: []string{"deepseek-flash"}}}
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "api.deepseek.com:443") {
		t.Fatalf("missing target accepted: %v", err)
	}
	cfg.Targets = []string{"api.deepseek.com:443"}
	if err := cfg.validate(); err != nil {
		t.Fatalf("DeepSeek configuration rejected: %v", err)
	}
	if kept := buildEgress(nil, cfg, nil); kept.DeepSeekAPI == nil || kept.DeepSeekAPI.KeyFile != cfg.DeepSeekAPI.KeyFile {
		t.Fatal("setup drops the DeepSeek key")
	}
}

func TestDeepSeekBalance(t *testing.T) {
	for _, c := range []struct {
		status    int
		body      string
		yuan, usd string
		refused   bool
	}{
		// As a real account answered on 2026-12-28.
		{200, `{"is_available":true,"balance_infos":[{"currency":"CNY","total_balance":"19.83","granted_balance":"0.00","topped_up_balance":"19.83"},{"currency":"USD","total_balance":"0.00","granted_balance":"0.00","topped_up_balance":"0.00"}]}`, "19.83", "", false},
		{200, `{"is_available":true,"balance_infos":[{"currency":"CNY","total_balance":"19.83"},{"currency":"USD","total_balance":"4.50"}]}`, "19.83", "4.50", false},
		{200, `{"is_available":true,"balance_infos":[{"currency":"CNY","total_balance":"0.00"},{"currency":"USD","total_balance":"4.50"}]}`, "", "4.50", false},
		{200, `{"is_available":true,"balance_infos":[{"currency":"USD","total_balance":"0.00"}]}`, "", "0.00", false},
		{200, `{"is_available":false,"balance_infos":[{"currency":"CNY","total_balance":"0.00"},{"currency":"USD","total_balance":"0.00"}]}`, "0.00", "", false},
		{200, `{"is_available":false,"balance_infos":[]}`, "", "", false},
		{401, `{"error":{"message":"Authentication Fails","type":"authentication_error"}}`, "", "", true},
		{502, `bad gateway`, "", "", false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != deepseekBalancePath || r.Header.Get("Authorization") != "Bearer key" {
				t.Errorf("asked %s", r.URL.Path)
			}
			w.WriteHeader(c.status)
			io.WriteString(w, c.body)
		}))
		usage, err := deepseekBalance(context.Background(), http.DefaultClient, server.URL, "key")
		server.Close()
		if c.yuan == "" && c.usd == "" {
			if err == nil || errors.Is(err, errKeyRefused) != c.refused {
				t.Errorf("%s: %+v %v", c.body, usage, err)
			}
		} else if err != nil || usage.Balance != c.yuan || usage.BalanceUSD != c.usd {
			t.Errorf("%s: %+v %v", c.body, usage, err)
		}
	}
}
