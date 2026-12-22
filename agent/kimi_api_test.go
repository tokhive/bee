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

// A Kimi pay-as-you-go key is sealed as a bearer token, which Kimi takes on
// every endpoint, and registered as the mainland open platform's.
func TestKimiKeySynchronizes(t *testing.T) {
	inbox, err := tee.GenerateInboxKey()
	if err != nil {
		t.Fatal(err)
	}
	hive := &officialHive{inbox: inbox.Public(), reports: map[string][]beewire.OfficialAPIStatus{}}
	server := httptest.NewServer(hive)
	defer server.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer kimi-payg.key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		io.WriteString(w, `{"object":"list","data":[{"id":"kimi-k3.1-pro","object":"model","context_length":1048576},{"id":"kimi-k3","object":"model"}]}`)
	}))
	defer upstream.Close()
	cfg := &egressConfig{KimiAPI: &officialAPISource{KeyFile: writeKey(t, "kimi-payg.key", 0600), Models: []string{"kimi-k3.1-pro", "kimi-k3.1-pro-highspeed"}, LocalURL: upstream.URL, platform: &kimiAPI}}
	state := localState{Hive: server.URL, Credential: "device-secret", Identity: &beewire.Identity{ID: "device-1"}}
	var out strings.Builder
	if err := cfg.synchronizeKimiAPI(context.Background(), state, "lease-1", &out, true); err != nil {
		t.Fatal(err)
	}
	if len(hive.registered) != 1 {
		t.Fatalf("registered %d times", len(hive.registered))
	}
	vendor := hive.registered[0].VendorAPI
	if vendor == nil || !vendor.Valid() || vendor.Platform() != "kimi_api" || vendor.KeyFingerprint != fingerprint("kimi-payg.key") {
		t.Fatalf("registration: %+v", vendor)
	}
	opened, _, err := inbox.Open(hive.registered[0].Envelope)
	if err != nil || opened.Header != "authorization" || opened.Scheme != "Bearer" || opened.Token != "kimi-payg.key" {
		t.Fatalf("envelope does not carry the key as a bearer token: %+v %v", opened.Header, err)
	}
	// The key does not reach highspeed, as a real key of the first tier did
	// not, so only the other model is reported.
	reports := hive.reports["/api/bee/kimi-api/status"]
	if len(reports) != 1 || !reports[0].Ready || strings.Join(reports[0].Models, ",") != "kimi-k3.1-pro" {
		t.Fatalf("report: %+v", reports)
	}
}

func TestKimiConfigNeedsItsTarget(t *testing.T) {
	cfg := &egressConfig{Targets: []string{"open.bigmodel.cn:443"}, KimiAPI: &officialAPISource{KeyFile: writeKey(t, "kimi.key", 0600), Models: []string{"kimi-k3.1-pro"}}}
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "api.moonshot.cn:443") {
		t.Fatalf("missing target accepted: %v", err)
	}
	cfg.Targets = []string{"api.moonshot.cn:443"}
	if err := cfg.validate(); err != nil {
		t.Fatalf("Kimi configuration rejected: %v", err)
	}
	if kept := buildEgress(nil, cfg, nil); kept.KimiAPI == nil || kept.KimiAPI.KeyFile != cfg.KimiAPI.KeyFile {
		t.Fatal("setup drops the Kimi key")
	}
}

func TestKimiBalance(t *testing.T) {
	for _, c := range []struct {
		status  int
		body    string
		want    string
		refused bool
	}{
		{200, `{"code":0,"data":{"available_balance":49.58894,"voucher_balance":46.58893,"cash_balance":3.00001},"scode":"0x0","status":true}`, "49.58", false},
		// Cash may be owed while the account can spend nothing.
		{200, `{"code":0,"data":{"available_balance":0,"voucher_balance":0,"cash_balance":-1.2},"status":true}`, "0.00", false},
		{200, `{"code":0,"data":{},"status":true}`, "", false},
		{401, `{"error":{"message":"Invalid Authentication","type":"invalid_authentication_error"}}`, "", true},
		{502, `bad gateway`, "", false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != kimiBalancePath || r.Header.Get("Authorization") != "Bearer key" {
				t.Errorf("asked %s", r.URL.Path)
			}
			w.WriteHeader(c.status)
			io.WriteString(w, c.body)
		}))
		usage, err := kimiBalance(context.Background(), http.DefaultClient, server.URL, "key")
		server.Close()
		if c.want == "" {
			if err == nil || errors.Is(err, errKeyRefused) != c.refused {
				t.Errorf("%s: %+v %v", c.body, usage, err)
			}
		} else if err != nil || usage.Balance != c.want {
			t.Errorf("%s: %+v %v", c.body, usage, err)
		}
	}
}
