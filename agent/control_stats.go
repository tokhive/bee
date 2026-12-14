package bee

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The desktop app's dashboard shows what the device's owner earned and how
// many tokens their accounts served. Bee asks Hive and keeps the last answer
// for each range, so the dashboard still has figures, marked stale, while
// Hive cannot be reached.

// statsRanges are the ranges each statistic accepts, as Hive names them.
var statsRanges = map[string]map[string]bool{
	"earnings": {"today": true, "7d": true, "30d": true},
	"tokens":   {"24h": true, "7d": true, "30d": true},
}

// statsFresh is how long an answer is served without asking Hive again.
const statsFresh = 30 * time.Second

// statsAnswer is what /v1/stats/* returns: Hive's figures, when Bee fetched
// them, and, when they are stale, why Bee could not update them.
type statsAnswer struct {
	Stats     json.RawMessage `json:"stats"`
	FetchedAt time.Time       `json:"fetched_at"`
	Stale     bool            `json:"stale"`
	Problem   *controlProblem `json:"problem,omitempty"`
}

type statsEntry struct {
	mu        sync.Mutex
	stats     json.RawMessage
	fetchedAt time.Time
}

// statsCache keeps the last answer per Hive, device, statistic, range and
// time zone; a Bee paired again never shows the previous owner's figures.
type statsCache struct {
	mu      sync.Mutex
	entries map[string]*statsEntry
	now     func() time.Time
}

func newStatsCache() *statsCache {
	return &statsCache{entries: map[string]*statsEntry{}, now: time.Now}
}

func (c *statsCache) entry(key string) *statsEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[key]
	if e == nil {
		e = &statsEntry{}
		c.entries[key] = e
	}
	return e
}

func (c *controlServer) stats(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	ranges, ok := statsRanges[kind]
	if !ok {
		writeControlError(w, http.StatusNotFound, "not_found", "statistics are earnings or tokens")
		return
	}
	query := r.URL.Query()
	rangeName := query.Get("range")
	if !ranges[rangeName] {
		writeControlError(w, http.StatusBadRequest, "invalid_request", "unknown range for "+kind)
		return
	}
	zone := query.Get("tz")
	if zone == "" {
		zone = localZoneName()
	}
	if _, err := time.LoadLocation(zone); err != nil || strings.HasPrefix(zone, "/") || strings.Contains(zone, "..") {
		writeControlError(w, http.StatusBadRequest, "invalid_request", "tz must be an IANA time zone such as Asia/Shanghai")
		return
	}
	state, ok := c.paired(w)
	if !ok {
		return
	}
	entry := c.statsCache.entry(strings.Join([]string{state.Hive, state.Identity.ID, kind, rangeName, zone}, "\x00"))
	// One request at a time asks Hive; the others wait and share its answer.
	entry.mu.Lock()
	defer entry.mu.Unlock()
	now := c.statsCache.now()
	if entry.stats != nil && now.Sub(entry.fetchedAt) < statsFresh {
		writeControlJSON(w, http.StatusOK, statsAnswer{Stats: entry.stats, FetchedAt: entry.fetchedAt})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	var stats json.RawMessage
	path := "/api/bee/stats/" + kind + "?" + url.Values{"range": {rangeName}, "tz": {zone}}.Encode()
	err := callStateLimit(ctx, c.client, state, path, "GET", 1<<20, nil, &stats)
	if err == nil {
		entry.stats, entry.fetchedAt = stats, c.statsCache.now()
		writeControlJSON(w, http.StatusOK, statsAnswer{Stats: entry.stats, FetchedAt: entry.fetchedAt})
		return
	}
	var failure *apiFailure
	if errors.As(err, &failure) && (failure.Status == http.StatusNotFound || failure.Status == http.StatusMethodNotAllowed) {
		// A Hive older than these endpoints; nothing to wait for.
		problem := problemOf(failCause("BEE-STATS-UNSUPPORTED", failure))
		writeControlError(w, http.StatusNotFound, problem.Code, problem.Message)
		return
	}
	problem := problemOf(hiveProblem(err))
	if entry.stats == nil {
		writeControlError(w, http.StatusBadGateway, problem.Code, problem.Message)
		return
	}
	writeControlJSON(w, http.StatusOK, statsAnswer{Stats: entry.stats, FetchedAt: entry.fetchedAt, Stale: true, Problem: problem})
}

// localZoneName is this computer's IANA time zone: $TZ when it names one,
// otherwise where /etc/localtime points, otherwise UTC.
func localZoneName() string {
	if zone := strings.TrimPrefix(os.Getenv("TZ"), ":"); zone != "" {
		if _, err := time.LoadLocation(zone); err == nil && !strings.HasPrefix(zone, "/") {
			return zone
		}
	}
	if target, err := os.Readlink("/etc/localtime"); err == nil {
		if _, zone, ok := strings.Cut(filepath.ToSlash(target), "zoneinfo/"); ok {
			if _, err := time.LoadLocation(zone); err == nil {
				return zone
			}
		}
	}
	return "UTC"
}
