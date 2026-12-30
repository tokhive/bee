package bee

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

// kimiQuotaBody is a Plus membership's answer as Kimi gave it on 2026-12-23.
const kimiQuotaBody = `{"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":"100","used":"6","remaining":"94","resetTime":"2026-12-23T07:29:31.975234Z"}}],"usages":{"limit_5h":{"used_ratio":0.0608,"reset_time":"2026-12-23T07:29:31Z"},"limit_month_total":{"used_ratio":0.0049,"reset_time":"2027-01-23T00:00:00Z"},"limit_month_code":{"used_ratio":0.0049,"reset_time":"2027-01-23T00:00:00Z"}}}`

func kimiMember(t *testing.T, usages, me string) string {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]string{kimiQuotaPath: usages, kimiMemberPath: me}[r.URL.Path]
		switch {
		case r.Header.Get("Authorization") != "Bearer key":
			w.WriteHeader(http.StatusUnauthorized)
		case body == "":
			w.WriteHeader(http.StatusBadGateway)
		default:
			io.WriteString(w, body)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestKimiCodingQuota(t *testing.T) {
	const me = `{"nickname":"someone","user_level":20,"user_level_name":"Plus"}`
	windows := func(u *keyUsage) string {
		var s []string
		for _, w := range u.Windows {
			reset := "-"
			if !w.ResetAt.IsZero() {
				reset = w.ResetAt.Format("01-02T15:04")
			}
			if w.UsedPercent == nil {
				s = append(s, fmt.Sprintf("%d:?@%s", w.Seconds, reset))
				continue
			}
			s = append(s, fmt.Sprintf("%d:%d%%@%s", w.Seconds, *w.UsedPercent, reset))
		}
		return strings.Join(s, " ")
	}
	for _, c := range []struct{ name, usages, me, plan, want string }{
		{"today's plan", kimiQuotaBody, me, "plus", "18000:6%@12-23T07:29 2592000:0%@01-23T00:00"},
		{"tier unread", kimiQuotaBody, "", "", "18000:6%@12-23T07:29 2592000:0%@01-23T00:00"},
		// Either monthly window stops the membership; only a spent one reads 100.
		{"one month spent", `{"usages":{"limit_5h":{"used_ratio":0.998,"reset_time":"2026-12-23T07:00:00Z"},"limit_month_total":{"used_ratio":1.02,"reset_time":"2027-01-23T00:00:00Z"},"limit_month_code":{"used_ratio":0.4,"reset_time":"2027-01-20T00:00:00Z"}}}`, me, "plus", "18000:99%@12-23T07:00 2592000:100%@01-23T00:00"},
		// Both are over only when the later one resets, however far past.
		{"both months spent", `{"usages":{"limit_5h":{"used_ratio":0,"reset_time":"2026-12-23T07:00:00Z"},"limit_month_total":{"used_ratio":1.02,"reset_time":"2027-01-20T00:00:00Z"},"limit_month_code":{"used_ratio":1,"reset_time":"2027-01-23T00:00:00Z"}}}`, me, "plus", "18000:0%@12-23T07:00 2592000:100%@01-23T00:00"},
		// A window not used yet says 0, and its limit leaves out used, as seen
		// on a real key.
		{"unused", `{"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":"100","remaining":"100","resetTime":"2026-12-23T12:29:31.975234Z"}}],"usages":{"limit_5h":{"used_ratio":0,"reset_time":"2026-12-23T12:29:31Z"},"limit_month_total":{"used_ratio":0.0091,"reset_time":"2027-01-23T00:00:00Z"},"limit_month_code":{"used_ratio":0.0091,"reset_time":"2027-01-23T00:00:00Z"}}}`, me, "plus", "18000:0%@12-23T12:29 2592000:1%@01-23T00:00"},
		{"no reset named", `{"usages":{"limit_5h":{"used_ratio":0,"reset_time":""},"limit_month_total":{"used_ratio":0.1,"reset_time":"2027-01-23T00:00:00Z"},"limit_month_code":{"used_ratio":0.1,"reset_time":"2027-01-23T00:00:00Z"}}}`, me, "plus", "18000:0%@- 2592000:10%@01-23T00:00"},
		// A window not known stops nothing while it is not spent.
		{"a new window", `{"usages":{"limit_5h":{"used_ratio":0.1,"reset_time":"2026-12-23T07:00:00Z"},"limit_month_total":{"used_ratio":0.1,"reset_time":"2027-01-23T00:00:00Z"},"limit_month_code":{"used_ratio":0.1,"reset_time":"2027-01-23T00:00:00Z"},"limit_new":{"used_ratio":0.5},"limit_other":{"used_ratio":null},"limit_none":null}}`, me, "plus", "18000:10%@12-23T07:00 2592000:10%@01-23T00:00"},
		// Plans sold before have a weekly window at the top level.
		{"weekly plan", `{"usage":{"limit":"200","remaining":"50","resetTime":"2026-12-28T00:00:00Z"},"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":"100","used":"100","resetTime":"2026-12-23T07:00:00Z"}}]}`, `{"user_level_name":"Moderato"}`, "moderato", "18000:100%@12-23T07:00 604800:75%@12-28T00:00"},
	} {
		usage, err := kimiCodingQuota(context.Background(), http.DefaultClient, kimiMember(t, c.usages, c.me), "key")
		if err != nil || usage.Plan != c.plan || windows(usage) != c.want {
			t.Errorf("%s: %+v %v", c.name, usage, err)
			continue
		}
		if quota := (beewire.KeyQuota{ObservedAt: usage.ObservedAt, Plan: usage.Plan, Windows: usage.Windows}); !quota.Valid() {
			t.Errorf("%s: Hive would refuse %+v", c.name, quota)
		}
	}
	// What cannot be read in full leaves the plan's use unknown, whatever the
	// rest says.
	for _, usages := range []string{
		`{}`, `<html>`,
		`{"usages":{"limit_5h":{"used_ratio":0.1},"limit_month_total":{"used_ratio":0.1},"limit_month_code":{"used_ratio":0.1},"limit_new":{"used_ratio":1}}}`,
		`{"usages":{"limit_5h":{"used_ratio":0.1},"limit_month_total":{"used_ratio":0.1},"limit_month_code":null}}`,
		`{"usages":{"limit_5h":{"used_ratio":0.1},"limit_month_total":{"used_ratio":0.1},"limit_month_code":{"used_ratio":null}}}`,
		`{"usages":{"limit_5h":{"used_ratio":0.1},"limit_month_total":{"used_ratio":0.1},"limit_month_code":{}}}`,
		`{"usages":{"limit_5h":{"used_ratio":0.1},"limit_month_total":{"used_ratio":0.1},"limit_month_code":{"used_ratio":0.1}},"limits":[{"window":{"duration":1,"timeUnit":"TIME_UNIT_MONTH"},"detail":{"limit":"100","used":"100"}}]}`,
		`{"usages":{"limit_5h":{"used_ratio":0.1},"limit_month_total":{"used_ratio":0.1},"limit_month_code":{"used_ratio":0.1}},"usage":{"limit":"100"}}`,
		`{"usages":{"limit_month_total":{"used_ratio":0.1},"limit_month_code":{"used_ratio":0.1}}}`,
		`{"usages":{"limit_5h":{"used_ratio":0.1},"limit_month_total":{"used_ratio":0.1}}}`,
		`{"usages":{"limit_5h":{"used_ratio":0.1},"limit_month_code":{"used_ratio":0.1}}}`,
		`{"usages":{"limit_5h":{"used_ratio":0.1}}}`,
		`{"usages":{"limit_5h":{"used_ratio":1},"limit_month_total":{"used_ratio":0.1},"limit_month_code":{"used_ratio":0.1}},"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":"100","used":100}}]}`,
	} {
		usage, err := kimiCodingQuota(context.Background(), http.DefaultClient, kimiMember(t, usages, me), "key")
		if err != nil || windows(usage) != "18000:?@-" {
			t.Errorf("%s: %+v %v", usages, usage, err)
			continue
		}
		if quota := (beewire.KeyQuota{ObservedAt: usage.ObservedAt, Windows: usage.Windows}); !quota.Valid() {
			t.Errorf("%s: Hive would refuse %+v", usages, quota)
		}
	}
	// Kimi not answering says nothing of the quota.
	if usage, err := kimiCodingQuota(context.Background(), http.DefaultClient, kimiMember(t, "", me), "key"); err == nil || errors.Is(err, errKeyRefused) {
		t.Errorf("no answer: %+v %v", usage, err)
	}
	if _, err := kimiCodingQuota(context.Background(), http.DefaultClient, kimiMember(t, kimiQuotaBody, me), "other"); !errors.Is(err, errKeyRefused) {
		t.Errorf("refused key: %v", err)
	}
}

func TestKimiExtraUsage(t *testing.T) {
	const month = `"monthlyChargeLimitEnabled":true,"monthlyChargeLimit":{"currency":"CNY","priceInCents":"20000"}`
	for _, c := range []struct {
		name, wallet string
		want         *extraUsage
	}{
		{"no wallet", ``, nil},
		{"off", `"booster_wallet":{"status":"STATUS_DISABLED",` + month + `}`, &extraUsage{}},
		// As Kimi answered an active wallet: neither the switch nor a cap.
		{"on, no cap", `"booster_wallet":{"balance":{"type":"BOOSTER","amount":"20000000000","amountLeft":"10336703900","unit":"UNIT_CURRENCY"},"status":"STATUS_ACTIVE","monthlyUsed":{"currency":"CNY","priceInCents":"9663"}}`, &extraUsage{Enabled: true}},
		{"on, capped", `"booster_wallet":{"status":"STATUS_ACTIVE",` + month + `,"monthlyUsed":{"currency":"CNY","priceInCents":"9605"}}`, &extraUsage{Enabled: true, MonthlyLimit: "200.00", MonthlyUsed: "96.05", Currency: "CNY"}},
		{"capped, spending not told", `"booster_wallet":{"status":"STATUS_ENABLED",` + month + `}`, &extraUsage{Enabled: true, MonthlyLimit: "200.00", Currency: "CNY"}},
		{"older name", `"boosterWallet":{"status":"STATUS_ACTIVE"}`, &extraUsage{Enabled: true}},
		{"cap switched off", `"booster_wallet":{"status":"STATUS_ACTIVE","monthlyChargeLimitEnabled":false,"monthlyChargeLimit":{"currency":"CNY","priceInCents":"20000"}}`, &extraUsage{Enabled: true}},
		// None says whether the balance is safe.
		{"cap without its switch", `"booster_wallet":{"status":"STATUS_ACTIVE","monthlyChargeLimit":{"currency":"CNY","priceInCents":"20000"}}`, nil},
		{"cap with a null switch", `"booster_wallet":{"status":"STATUS_ACTIVE","monthlyChargeLimitEnabled":null,"monthlyChargeLimit":{"currency":"CNY","priceInCents":"20000"}}`, nil},
		{"cap not told", `"booster_wallet":{"status":"STATUS_ACTIVE","monthlyChargeLimitEnabled":true}`, nil},
		{"unknown status", `"booster_wallet":{"status":"STATUS_FROZEN"}`, nil},
		{"another form", `"booster_wallet":{"status":1}`, nil},
		{"not an object", `"booster_wallet":"off"`, nil},
	} {
		body := kimiQuotaBody
		if c.wallet != "" {
			body = "{" + c.wallet + "," + kimiQuotaBody[1:]
		}
		usage, err := kimiCodingQuota(context.Background(), http.DefaultClient, kimiMember(t, body, `{"user_level_name":"Plus"}`), "key")
		if err != nil || !reflect.DeepEqual(usage.ExtraUsage, c.want) {
			t.Errorf("%s: %+v %v", c.name, usage, err)
			continue
		}
		// Whatever the wallet says, the quota is read: unknown use would stop
		// the key.
		if len(usage.Windows) != 2 || usage.Windows[0].UsedPercent == nil || usage.Plan != "plus" {
			t.Errorf("%s: quota %+v", c.name, usage)
		}
	}
	// A quota not understood does not hide the setting.
	usage, err := kimiCodingQuota(context.Background(), http.DefaultClient, kimiMember(t, `{"booster_wallet":{"status":"STATUS_ACTIVE"}}`, ""), "key")
	if err != nil || usage.ExtraUsage == nil || !usage.ExtraUsage.Enabled {
		t.Errorf("quota unread: %+v %v", usage, err)
	}
}

// A quota read without its tier keeps the one known; a tier Hive would refuse
// is another tier, so the one known no longer holds.
func TestKeyQuotaKeepsATierOnlyWhenUnread(t *testing.T) {
	var r keyQuotaReading
	read := func(plan string) string {
		t.Helper()
		observed := time.Now()
		r.mu.Lock()
		r.due = time.Time{}
		r.mu.Unlock()
		used := 6
		r.last(&kimiCoding, "print", func(context.Context) (*keyUsage, error) {
			return &keyUsage{ObservedAt: observed, Plan: plan, Windows: []beewire.QuotaWindow{{Seconds: 18000, UsedPercent: &used}}}, nil
		})
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			r.mu.Lock()
			quota, reading := r.quota, r.reading
			r.mu.Unlock()
			if !reading && quota != nil && quota.ObservedAt.Equal(observed) {
				return quota.Plan
			}
		}
		t.Fatal("quota not read")
		return ""
	}
	for _, c := range []struct{ plan, want string }{{"plus", "plus"}, {"", "plus"}, {"max plus", ""}, {"", ""}} {
		if got := read(c.plan); got != c.want {
			t.Errorf("tier read as %q: reported %q, want %q", c.plan, got, c.want)
		}
	}
}

// A membership's key is registered as a coding key and reports the member IDs
// its listing shows, with its quota once that is read, which is every minute.
func TestKimiCodingSynchronizes(t *testing.T) {
	inbox, err := tee.GenerateInboxKey()
	if err != nil {
		t.Fatal(err)
	}
	hive := &officialHive{inbox: inbox.Public(), reports: map[string][]beewire.OfficialAPIStatus{}, keyQuota: true}
	server := httptest.NewServer(hive)
	defer server.Close()
	var tierFails atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Authorization") != "Bearer kimi-code.key":
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/coding/v1/models":
			io.WriteString(w, `{"object":"list","data":[{"id":"kimi-for-coding"},{"id":"k3.1-pro"},{"id":"k3"}]}`)
		case r.URL.Path == kimiQuotaPath:
			io.WriteString(w, kimiQuotaBody)
		case r.URL.Path == kimiMemberPath && !tierFails.Load():
			io.WriteString(w, `{"user_level_name":"Plus"}`)
		default:
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer upstream.Close()
	source := &officialAPISource{KeyFile: writeKey(t, "kimi-code.key", 0600), Models: []string{"k3.1-pro", "k3.1-pro-highspeed", "k3"}, LocalURL: upstream.URL, platform: &kimiCoding}
	cfg := &egressConfig{KimiCoding: source}
	state := localState{Hive: server.URL, Credential: "device-secret", Identity: &beewire.Identity{ID: "device-1"}}
	var out strings.Builder
	read := func(after time.Time) {
		t.Helper()
		if err := cfg.synchronizeKimiCoding(context.Background(), state, "lease-1", &out, true); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			source.quota.mu.Lock()
			quota, due := source.quota.quota, source.quota.due
			source.quota.mu.Unlock()
			if quota != nil && quota.ObservedAt.After(after) {
				if wait := time.Until(due); wait > time.Minute || wait < 50*time.Second {
					t.Fatalf("next read in %v", wait)
				}
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("quota not read")
			}
		}
	}
	read(time.Time{})
	// A later read that misses the tier keeps the one known.
	tierFails.Store(true)
	source.quota.mu.Lock()
	source.quota.due = time.Time{}
	source.quota.mu.Unlock()
	read(time.Now())
	if err := cfg.synchronizeKimiCoding(context.Background(), state, "lease-1", &out, true); err != nil {
		t.Fatal(err)
	}
	vendor := hive.registered[0].VendorAPI
	if vendor == nil || !vendor.Valid() || vendor.Platform() != "kimi_coding" || vendor.Mode != beewire.VendorModeCoding || vendor.KeyFingerprint != fingerprint("kimi-code.key") {
		t.Fatalf("registration: %+v", vendor)
	}
	reports := hive.reports["/api/bee/kimi-coding/status"]
	if len(reports) != 3 || !reports[0].Ready || strings.Join(reports[0].Models, ",") != "k3.1-pro,k3" || reports[0].Quota != nil {
		t.Fatalf("reports: %+v", reports)
	}
	if quota := reports[2].Quota; quota == nil || quota.Plan != "plus" || len(quota.Windows) != 2 || *quota.Windows[0].UsedPercent != 6 {
		t.Fatalf("quota: %+v", quota)
	}
}

func TestKimiCodingConfig(t *testing.T) {
	cfg := &egressConfig{Targets: []string{"api.moonshot.cn:443"}, KimiCoding: &officialAPISource{KeyFile: writeKey(t, "kimi.key", 0600), Models: []string{"k3.1-pro"}}}
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "api.kimi.com:443") {
		t.Fatalf("missing target accepted: %v", err)
	}
	cfg.Targets = []string{"api.kimi.com:443"}
	if err := cfg.validate(); err != nil {
		t.Fatalf("Kimi Code configuration rejected: %v", err)
	}
	if kept := buildEgress(nil, cfg, nil); kept.KimiCoding == nil || kept.KimiCoding.KeyFile != cfg.KimiCoding.KeyFile {
		t.Fatal("setup drops the Kimi Code key")
	}
	if !cfg.keepOnlyKeySource("kimi_coding") || cfg.keepOnlyKeySource("kimi_api") {
		t.Fatal("the key's own source is not told from the pay-as-you-go one")
	}
}
