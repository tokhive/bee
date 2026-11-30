package bee

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
)

// statsControl serves a paired Bee's control interface with a clock the test
// moves, in front of hive.
func statsControl(t *testing.T, hive http.Handler) (*http.Client, *controlServer, *time.Time) {
	t.Helper()
	server := httptest.NewServer(hive)
	t.Cleanup(server.Close)
	status := newRunStatus()
	status.setDevice(localState{Hive: server.URL, Credential: "bee_" + strings.Repeat("c", 43), Identity: &beewire.Identity{ID: "dev_1", OwnerID: "u1"}}, bindingPaired)
	c := &controlServer{status: status, client: server.Client(), statsCache: newStatsCache()}
	now := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	c.statsCache.now = func() time.Time { return now }
	control := httptest.NewServer(c.handler())
	t.Cleanup(control.Close)
	client := &http.Client{Transport: rewriteHost{control.URL}}
	return client, c, &now
}

// rewriteHost sends getJSON's http://bee requests to a test server.
type rewriteHost struct{ base string }

func (r rewriteHost) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	target, _ := http.NewRequest(req.Method, r.base+req.URL.RequestURI(), req.Body)
	clone.URL, clone.Host = target.URL, ""
	return http.DefaultTransport.RoundTrip(clone)
}

func TestControlStatsCachesAndKeepsTheLastAnswer(t *testing.T) {
	var calls atomic.Int32
	var failing atomic.Bool
	var mu sync.Mutex
	var queries []string
	hive := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		mu.Lock()
		queries = append(queries, r.URL.Path+"?"+r.URL.RawQuery+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		if failing.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"error":{"code":"unavailable","message":"statistics temporarily unavailable"}}`)
			return
		}
		io.WriteString(w, `{"range":"`+r.URL.Query().Get("range")+`","total":"78.250000000","calls":`+fmt.Sprint(calls.Load())+`}`)
	})
	client, _, now := statsControl(t, hive)

	var answer struct {
		Stats     map[string]any `json:"stats"`
		FetchedAt time.Time      `json:"fetched_at"`
		Stale     bool           `json:"stale"`
		Problem   *controlProblem
	}
	if status := getJSON(t, client, "GET", "/v1/stats/earnings?range=7d&tz=Asia/Shanghai", "", &answer); status != 200 || answer.Stale || answer.Stats["total"] != "78.250000000" || answer.Stats["range"] != "7d" || !answer.FetchedAt.Equal(*now) {
		t.Fatalf("first answer: %d %+v", status, answer)
	}
	mu.Lock()
	if len(queries) != 1 || queries[0] != "/api/bee/stats/earnings?range=7d&tz=Asia%2FShanghai Bearer bee_"+strings.Repeat("c", 43) {
		t.Fatalf("Hive was asked %v", queries)
	}
	mu.Unlock()

	// Within 30 seconds the same range is served from memory.
	*now = now.Add(29 * time.Second)
	getJSON(t, client, "GET", "/v1/stats/earnings?range=7d&tz=Asia/Shanghai", "", &answer)
	if calls.Load() != 1 || answer.Stats["calls"] != float64(1) {
		t.Fatalf("asked Hive again within 30 seconds: %d calls", calls.Load())
	}
	// Another range is its own answer.
	getJSON(t, client, "GET", "/v1/stats/earnings?range=30d&tz=Asia/Shanghai", "", &answer)
	if calls.Load() != 2 || answer.Stats["range"] != "30d" {
		t.Fatalf("30d: %d calls, %+v", calls.Load(), answer)
	}

	// Hive fails: the last figures come back, stale, with why.
	failing.Store(true)
	fetched := now.Add(-29 * time.Second)
	*now = now.Add(time.Minute)
	if status := getJSON(t, client, "GET", "/v1/stats/earnings?range=7d&tz=Asia/Shanghai", "", &answer); status != 200 || !answer.Stale || answer.Stats["total"] != "78.250000000" || !answer.FetchedAt.Equal(fetched) || answer.Problem == nil || answer.Problem.Code != "BEE-HIVE-ERROR" {
		t.Fatalf("stale answer: %d %+v", status, answer)
	}
	// Nothing to fall back on: the failure itself.
	var failure struct{ Error controlProblem }
	if status := getJSON(t, client, "GET", "/v1/stats/tokens?range=24h&tz=Asia/Shanghai", "", &failure); status != http.StatusBadGateway || failure.Error.Code != "BEE-HIVE-ERROR" {
		t.Fatalf("no figures yet: %d %+v", status, failure)
	}
	// Hive answers again: fresh figures.
	failing.Store(false)
	answer.Problem = nil
	if getJSON(t, client, "GET", "/v1/stats/earnings?range=7d&tz=Asia/Shanghai", "", &answer); answer.Stale || answer.Problem != nil || !answer.FetchedAt.Equal(*now) {
		t.Fatalf("recovered answer: %+v", answer)
	}
}

func TestControlStatsUnreachableHiveIsStale(t *testing.T) {
	var down atomic.Bool
	hive := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			// Drop the connection: Bee cannot reach Hive.
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		io.WriteString(w, `{"range":"24h"}`)
	})
	client, _, now := statsControl(t, hive)
	var answer statsAnswer
	getJSON(t, client, "GET", "/v1/stats/tokens?range=24h&tz=UTC", "", &answer)
	down.Store(true)
	*now = now.Add(time.Minute)
	if status := getJSON(t, client, "GET", "/v1/stats/tokens?range=24h&tz=UTC", "", &answer); status != 200 || !answer.Stale || answer.Problem == nil || answer.Problem.Code != "BEE-HIVE-UNREACHABLE" {
		t.Fatalf("unreachable Hive: %d %+v", status, answer)
	}
}

func TestControlStatsOlderHiveAndBadRequests(t *testing.T) {
	client, c, _ := statsControl(t, http.NotFoundHandler())
	var failure struct{ Error controlProblem }
	if status := getJSON(t, client, "GET", "/v1/stats/earnings?range=today&tz=UTC", "", &failure); status != http.StatusNotFound || failure.Error.Code != "BEE-STATS-UNSUPPORTED" {
		t.Fatalf("older Hive: %d %+v", status, failure)
	}
	for _, path := range []string{"/v1/stats/earnings?range=24h", "/v1/stats/tokens?range=today", "/v1/stats/tokens?range=7d&tz=Not/AZone", "/v1/stats/tokens?range=7d&tz=../../etc/passwd"} {
		if status := getJSON(t, client, "GET", path, "", &failure); status != http.StatusBadRequest || failure.Error.Code != "invalid_request" {
			t.Fatalf("%s: %d %+v", path, status, failure)
		}
	}
	if status := getJSON(t, client, "GET", "/v1/stats/balance?range=7d", "", &failure); status != http.StatusNotFound {
		t.Fatalf("unknown statistic: %d", status)
	}
	c.status.setDevice(localState{}, bindingUnpaired)
	if status := getJSON(t, client, "GET", "/v1/stats/earnings?range=7d", "", &failure); status != http.StatusConflict || failure.Error.Code != "not_paired" {
		t.Fatalf("unpaired: %d %+v", status, failure)
	}
}

func TestLocalZoneNameIsAnIANAName(t *testing.T) {
	t.Setenv("TZ", "America/New_York")
	if got := localZoneName(); got != "America/New_York" {
		t.Fatalf("TZ: %q", got)
	}
	t.Setenv("TZ", "")
	zone := localZoneName()
	if _, err := time.LoadLocation(zone); err != nil || zone == "Local" || zone == "" {
		t.Fatalf("local zone %q: %v", zone, err)
	}
}
