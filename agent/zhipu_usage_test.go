package bee

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// zhipuQuotaBody is a Lite Coding Plan's answer as Zhipu gave it on
// 2026-12-16, with a web search allowance added beside the two windows.
const zhipuQuotaBody = `{"code":200,"msg":"Operation successful","data":{"limits":[
{"type":"CREDIT_LIMIT","unit":6,"number":1,"usage":10000,"currentValue":3054,"remaining":6945,"percentage":30,"nextResetTime":1797406607978},
{"type":"TIME_LIMIT","unit":5,"number":1,"usage":100,"currentValue":100,"remaining":0,"percentage":100,"nextResetTime":1797406607978},
{"type":"CREDIT_LIMIT","unit":3,"number":5,"usage":2000,"currentValue":34,"remaining":1965,"percentage":1,"nextResetTime":1797410823337}],"level":"lite"},"success":true}`

// zhipuBalanceBody is a pay-as-you-go account's answer, in the shape Zhipu
// gave it on 2026-12-16.
const zhipuBalanceBody = `{"code":200,"msg":"操作成功","data":{"balance":14.68002004,"rechargeAmount":15.0,"giveAmount":0.0,"totalSpendAmount":0.31997996,"todaySpendAmount":null,"availableBalance":14.68002004,"frozenBalance":0.0,"creditBalance":null,"availableCreditBalance":null,"creditStatus":"NOT_OPEN","modelSpendAmountList":null,"isKA":false},"success":true}`

func zhipuAnswering(t *testing.T, status int, body string) string {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestZhipuQuotaReadsTheTwoWindows(t *testing.T) {
	usage, err := zhipuQuota(context.Background(), http.DefaultClient, zhipuAnswering(t, 200, zhipuQuotaBody), "key")
	if err != nil {
		t.Fatal(err)
	}
	if usage.Plan != "lite" || len(usage.Windows) != 2 || usage.Balance != "" {
		t.Fatalf("usage = %+v", usage)
	}
	five, week := usage.Windows[0], usage.Windows[1]
	if five.Seconds != 18000 || *five.UsedPercent != 1 || !five.ResetAt.Equal(time.UnixMilli(1797410823337)) {
		t.Fatalf("five hours = %+v", five)
	}
	if week.Seconds != 604800 || *week.UsedPercent != 30 || !week.ResetAt.Equal(time.UnixMilli(1797406607978)) {
		t.Fatalf("week = %+v", week)
	}

	// A plan bought before the weekly window counts tokens, in one window.
	old := `{"code":200,"data":{"limits":[{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":100,"nextResetTime":1797410823337}],"level":"pro"},"success":true}`
	usage, err = zhipuQuota(context.Background(), http.DefaultClient, zhipuAnswering(t, 200, old), "key")
	if err != nil || len(usage.Windows) != 1 || usage.Windows[0].Seconds != 18000 || *usage.Windows[0].UsedPercent != 100 {
		t.Fatalf("old plan = %+v %v", usage, err)
	}
}

func TestZhipuQuotaRefusals(t *testing.T) {
	for _, c := range []struct {
		name    string
		status  int
		body    string
		refused bool
	}{
		{"no plan", 200, `{"code":500,"msg":"当前用户不存在coding plan","success":false}`, false},
		{"unknown key, HTTP 200", 200, `{"code":1000,"msg":"身份验证失败。","success":false}`, true},
		{"unknown key, HTTP 401", 401, `{"code":401,"msg":"令牌已过期或验证不正确","success":false}`, true},
		{"no window", 200, `{"code":200,"data":{"limits":[],"level":"lite"},"success":true}`, false},
		{"server", 502, `bad gateway`, false},
		{"not JSON", 200, `<html>`, false},
	} {
		usage, err := zhipuQuota(context.Background(), http.DefaultClient, zhipuAnswering(t, c.status, c.body), "key")
		if err == nil || usage != nil || errors.Is(err, errZhipuKeyRefused) != c.refused {
			t.Errorf("%s: %+v %v", c.name, usage, err)
		}
	}
}

func TestZhipuBalance(t *testing.T) {
	usage, err := zhipuBalance(context.Background(), http.DefaultClient, zhipuAnswering(t, 200, zhipuBalanceBody), "key")
	if err != nil || usage.Balance != "14.68" || usage.Windows != nil {
		t.Fatalf("usage = %+v %v", usage, err)
	}
	for body, want := range map[string]string{
		`{"success":true,"data":{"balance":3.999}}`:                        "3.99",
		`{"success":true,"data":{"balance":9,"availableBalance":0.1}}`:     "0.10",
		`{"success":true,"data":{"availableBalance":0,"frozenBalance":2}}`: "0.00",
	} {
		usage, err := zhipuBalance(context.Background(), http.DefaultClient, zhipuAnswering(t, 200, body), "key")
		if err != nil || usage.Balance != want {
			t.Errorf("%s: %+v %v, want %s", body, usage, err, want)
		}
	}
	if _, err := zhipuBalance(context.Background(), http.DefaultClient, zhipuAnswering(t, 200, `{"success":true,"data":{}}`), "key"); err == nil {
		t.Fatal("an answer without a balance was read")
	}
}

// zhipuUsageServer answers the two usage paths for keys starting "good" and
// counts the requests; fail makes it answer 502, refuse 401.
type zhipuUsageServer struct {
	*httptest.Server
	mu            sync.Mutex
	asked         map[string]int
	fail, refuse  bool
	authorization []string
}

func newZhipuUsageServer(t *testing.T) *zhipuUsageServer {
	s := &zhipuUsageServer{asked: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.asked[r.URL.Path]++
		s.authorization = append(s.authorization, r.Header.Get("Authorization"))
		switch {
		case s.refuse:
			w.WriteHeader(http.StatusUnauthorized)
		case s.fail:
			w.WriteHeader(http.StatusBadGateway)
		case r.URL.Path == zhipuQuotaPath:
			w.Write([]byte(zhipuQuotaBody))
		case r.URL.Path == zhipuBalancePath:
			w.Write([]byte(zhipuBalanceBody))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *zhipuUsageServer) count(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked[path]
}

func usageOf(t *testing.T, r *desktopRunner, kind string) *keyUsage {
	t.Helper()
	views, err := r.apiKeys(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range views {
		if v.Kind == kind {
			return v.Usage
		}
	}
	t.Fatalf("no %s key", kind)
	return nil
}

// The app lists the keys every 15 seconds; Zhipu is asked once per
// interval, each kind for what it draws on, and an answer outlives a failed
// read but not a refused key.
func TestKeyListingShowsWhatZhipuKeysHaveLeft(t *testing.T) {
	r, _ := newKeysRunner(t)
	ctx := context.Background()
	for _, request := range []apiKeyRequest{{Kind: "zhipu_coding", Key: "good-coding-DDDD"}, {Kind: "zhipu_api", Key: "good-payg-FFFF"}, {Kind: "openai_api", Key: "good-openai-AAAA"}} {
		if _, err := r.addAPIKey(ctx, request); err != nil {
			t.Fatal(err)
		}
	}
	zhipu := newZhipuUsageServer(t)
	r.keyListing = zhipu.URL

	views, err := r.apiKeys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range views {
		switch v.Kind {
		case "zhipu_coding":
			if v.Usage == nil || v.Usage.Plan != "lite" || len(v.Usage.Windows) != 2 || v.Usage.Balance != "" {
				t.Fatalf("coding usage = %+v", v.Usage)
			}
		case "zhipu_api":
			if v.Usage == nil || v.Usage.Balance != "14.68" || v.Usage.Windows != nil {
				t.Fatalf("pay-as-you-go usage = %+v", v.Usage)
			}
		default:
			if v.Usage != nil || v.Supply == nil {
				t.Fatalf("%s: usage %+v, supply %+v", v.Kind, v.Usage, v.Supply)
			}
		}
	}
	for _, auth := range zhipu.authorization {
		if !strings.HasPrefix(auth, "good-") {
			t.Fatalf("Authorization %q: Zhipu takes the key alone", auth)
		}
	}

	// Listed again within the interval, the answers are kept.
	usageOf(t, r, "zhipu_coding")
	if zhipu.count(zhipuQuotaPath) != 1 || zhipu.count(zhipuBalancePath) != 1 {
		t.Fatalf("asked %v", zhipu.asked)
	}

	// Due again, a failed read keeps the last answer and is retried sooner.
	expire := func() {
		r.keyUsage.mu.Lock()
		for _, e := range r.keyUsage.entries {
			e.due = time.Time{}
		}
		r.keyUsage.mu.Unlock()
	}
	zhipu.fail = true
	expire()
	if usage := usageOf(t, r, "zhipu_coding"); usage == nil || usage.Plan != "lite" {
		t.Fatalf("after a failed read: %+v", usage)
	}
	r.keyUsage.mu.Lock()
	for _, e := range r.keyUsage.entries {
		if wait := time.Until(e.due); wait > keyUsageRetry || wait < keyUsageRetry-time.Minute/2 {
			t.Errorf("retried in %v", wait)
		}
	}
	r.keyUsage.mu.Unlock()

	// A refused key drops it: its status says why.
	zhipu.fail, zhipu.refuse = false, true
	expire()
	if usage := usageOf(t, r, "zhipu_coding"); usage != nil {
		t.Fatalf("a refused key kept %+v", usage)
	}
}
