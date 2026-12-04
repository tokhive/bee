package main

import (
	"fmt"
	"math"
	"net/http"
	"time"
)

// The dashboard's figures, made up but shaped like Hive's: earnings that
// peak on one day, and tokens that follow the working day with cache reads
// two orders of magnitude above the rest. A scenario's stats decides how
// Bee answers: "" with figures, "zero" with an account that has earned
// nothing yet, "stale" with the last figures while Hive cannot be reached,
// "down" with nothing to show, "unsupported" as with a Hive too old to have
// them.

const statsLayout = "2006-01-02T15:04"

var statsRanges = map[string]map[string]bool{
	"earnings": {"today": true, "7d": true, "30d": true},
	"tokens":   {"24h": true, "7d": true, "30d": true},
}

// buckets are the local starts of a range's buckets, oldest first.
func buckets(rangeName string, now time.Time) ([]time.Time, string) {
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	var out []time.Time
	switch rangeName {
	case "today":
		for at := day; !at.After(now); at = at.Add(time.Hour) {
			out = append(out, at)
		}
		return out, "hour"
	case "24h":
		hour := now.Truncate(time.Hour)
		for i := 23; i >= 0; i-- {
			out = append(out, hour.Add(-time.Duration(i)*time.Hour))
		}
		return out, "hour"
	}
	n := 7
	if rangeName == "30d" {
		n = 30
	}
	for i := n - 1; i >= 0; i-- {
		out = append(out, day.AddDate(0, 0, -i))
	}
	return out, "day"
}

// wave is a made-up but steady amount for a moment: the same moment always
// gives the same number.
func wave(at time.Time, salt float64) float64 {
	x := float64(at.Unix()/3600) + salt
	return 0.5 + 0.5*math.Sin(x*12.9898)*math.Cos(x*0.7)
}

// busy is how much of the working day an hour is: little at night.
func busy(at time.Time) float64 {
	h := float64(at.Hour())
	if h < 8 || h > 22 {
		return 0.03
	}
	return 0.4 + 0.6*math.Sin((h-8)/14*math.Pi)
}

func amount(v float64) string { return fmt.Sprintf("%.9f", v) }

func earningsStats(rangeName string, now time.Time, zero bool) map[string]any {
	at, bucket := buckets(rangeName, now)
	series := []map[string]any{}
	sum := 0.0
	for i, b := range at {
		v := 0.0
		if !zero {
			if bucket == "hour" {
				v = busy(b) * 0.4 * wave(b, 1)
			} else {
				v = 1 + 8*wave(b, 2)
				if i == len(at)-5 {
					v = 30.31 // one good day
				}
			}
		}
		v = math.Round(v*100) / 100
		sum += v
		series = append(series, map[string]any{"at": b.Format(statsLayout), "amount": amount(v)})
	}
	sources := []map[string]any{}
	total, month := 412.38, 73.12
	if zero {
		total, month = 0, 0
	} else {
		for _, s := range []struct {
			platform, plan, supply, label string
			share                         float64
		}{
			{"openai", "pro", "subscription", "OpenAI Pro", 0.62},
			{"claude", "max", "subscription", "Claude Max", 0.29},
			{"google", "pro", "subscription", "Google Pro", 0.06},
			{"claude", "", "api", "Claude API", 0.03},
		} {
			sources = append(sources, map[string]any{"platform": s.platform, "plan": s.plan, "supply": s.supply, "label": s.label, "amount": amount(sum * s.share)})
		}
	}
	return map[string]any{
		"generated_at": now.UTC(), "currency": "USDT", "total": amount(total), "month": amount(month),
		"range": rangeName, "bucket": bucket, "series": series, "sources": sources, "devices": nil,
	}
}

func tokenStats(rangeName string, now time.Time, zero bool) map[string]any {
	at, bucket := buckets(rangeName, now)
	scale := 1.0
	if bucket == "day" {
		scale = 14
	}
	series := []map[string]any{}
	totals := map[string]int64{"input": 0, "output": 0, "cache_creation": 0, "cache_read": 0, "requests": 0}
	for _, b := range at {
		k := 0.0
		if !zero {
			k = scale * (0.7 + 0.6*wave(b, 3))
			if bucket == "hour" {
				k *= busy(b)
			}
		}
		point := map[string]any{"at": b.Format(statsLayout)}
		for name, base := range map[string]float64{"input": 4.2e6, "output": 1.6e6, "cache_creation": 0.9e6, "cache_read": 1.25e8} {
			v := int64(k * base)
			point[name] = v
			totals[name] += v
		}
		totals["requests"] += int64(k * 600)
		series = append(series, point)
	}
	return map[string]any{"generated_at": now.UTC(), "range": rangeName, "bucket": bucket, "totals": totals, "series": series, "devices": nil}
}

// stats is GET /v1/stats/{kind} as Bee answers it in this scenario.
func (m *mock) stats(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	ranges, ok := statsRanges[kind]
	if !ok {
		refuse(w, 404, "not_found", "statistics are earnings or tokens")
		return
	}
	rangeName := r.URL.Query().Get("range")
	if !ranges[rangeName] {
		refuse(w, 400, "invalid_request", "unknown range for "+kind)
		return
	}
	zone := r.URL.Query().Get("tz")
	loc, err := time.LoadLocation(zone)
	if err != nil {
		refuse(w, 400, "invalid_request", "tz must be an IANA time zone such as Asia/Shanghai")
		return
	}
	m.mu.Lock()
	binding, mode := m.w.binding, m.w.stats
	m.mu.Unlock()
	if binding != "paired" {
		refuse(w, 409, "not_paired", "this Bee is not paired with Hive")
		return
	}
	now := time.Now().In(loc)
	fetched := now.Truncate(time.Minute)
	answer := map[string]any{"fetched_at": fetched.UTC(), "stale": false}
	switch mode {
	case "unsupported":
		refuse(w, 404, "BEE-STATS-UNSUPPORTED", "[BEE-STATS-UNSUPPORTED] this Hive does not provide earnings and token statistics to Bee")
		return
	case "down":
		refuse(w, 502, "BEE-HIVE-UNREACHABLE", "[BEE-HIVE-UNREACHABLE] Bee cannot reach Hive")
		return
	case "stale":
		// The last figures Bee had, from before Hive went away.
		fetched = now.Add(-27 * time.Minute).Truncate(time.Minute)
		answer["fetched_at"], answer["stale"] = fetched.UTC(), true
		answer["problem"] = problem{"BEE-HIVE-UNREACHABLE", "[BEE-HIVE-UNREACHABLE] Bee cannot reach Hive"}
		now = fetched
	}
	if kind == "earnings" {
		answer["stats"] = earningsStats(rangeName, now, mode == "zero")
	} else {
		answer["stats"] = tokenStats(rangeName, now, mode == "zero")
	}
	writeJSON(w, 200, answer)
}
