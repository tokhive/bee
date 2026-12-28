package bee

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tokhive/bee/beewire"
)

// What a Zhipu key has left, read the way Zhipu's own usage tools read it
// and CC Switch does: a Coding Plan key's quota windows, a pay-as-you-go
// key's balance. Neither endpoint is in Zhipu's API documentation, both take
// the key itself in Authorization with no Bearer, and both answer for the
// account rather than the key (Hive ADR 0059), so a pay-as-you-go key of an
// account with a plan would read the plan's quota: each kind reads only what
// it draws on. Bee asks Zhipu directly, as it reads the key's model listing;
// the TEE does not admit either path. The desktop app shows both answers, and
// a Coding Plan key's quota also goes to a Hive that takes it, with the key's
// status (keyQuotaReading).

const (
	zhipuQuotaPath   = "/api/monitor/usage/quota/limit"
	zhipuBalancePath = "/api/biz/account/query-customer-account-report"

	// keyUsageInterval is how long an answer is kept: the quota as long as
	// an account's (beewire.CapabilityUsageInterval). The app asks for the
	// keys every 15 seconds.
	keyUsageInterval = beewire.CapabilityUsageInterval
	// keyUsageRetry is how soon a failed read is tried again; the last
	// answer is kept meanwhile.
	keyUsageRetry = time.Minute
)

// keyUsage is what a Zhipu, Kimi or DeepSeek key has left, as the control interface shows it.
type keyUsage struct {
	ObservedAt time.Time `json:"observed_at"`
	// Plan is a plan's tier: a Coding Plan's as Zhipu names it (lite, pro,
	// max), a Kimi membership's in lower case (plus, pro, max).
	Plan string `json:"plan,omitempty"`
	// Windows are a plan's quota windows: five hours, and a week or a month.
	Windows []beewire.QuotaWindow `json:"windows,omitempty"`
	// Balance is a pay-as-you-go account's available balance, in yuan.
	Balance string `json:"balance,omitempty"`
	// BalanceUSD is the same account's balance in dollars, for a DeepSeek
	// account that holds one; Balance is then empty unless it holds yuan too.
	BalanceUSD string `json:"balance_usd,omitempty"`
	// ExtraUsage is a Kimi membership's Extra Usage setting, nil when Kimi
	// does not say. Only the app is shown it: Hive is not sent it.
	ExtraUsage *extraUsage `json:"extra_usage,omitempty"`
}

// keyUsages keeps each key's last answer, so the app's frequent listing asks
// its vendor once per keyUsageInterval.
type keyUsages struct {
	mu      sync.Mutex
	entries map[string]*keyUsageEntry
}

type keyUsageEntry struct {
	usage *keyUsage
	due   time.Time
}

// fill gives each Zhipu, Kimi and DeepSeek key in views what it has left: the
// kept answer, or a new one when it is due. Keys are asked at once, each for at most 8
// seconds; one that cannot be asked keeps its last answer. origin, set by
// tests, stands in for the vendor.
func (u *keyUsages) fill(ctx context.Context, transport http.RoundTripper, origin string, views []apiKeyView) {
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var wait sync.WaitGroup
	for i := range views {
		view := &views[i]
		read := keyUsageReader(view.Kind)
		if read == nil || view.Problem != nil || view.file == "" {
			continue
		}
		name := view.Kind + "\x00" + view.KeyFingerprint
		u.mu.Lock()
		if u.entries == nil {
			u.entries = map[string]*keyUsageEntry{}
		}
		entry := u.entries[name]
		if entry == nil {
			entry = &keyUsageEntry{}
			u.entries[name] = entry
		}
		due := !time.Now().Before(entry.due)
		if due {
			// Asked once, whoever lists the keys meanwhile.
			entry.due = time.Now().Add(keyUsageRetry)
		}
		view.Usage = entry.usage
		u.mu.Unlock()
		if !due {
			continue
		}
		wait.Go(func() {
			key, err := readStaticKeyFile(view.file, apiKeyPlatforms[view.Kind].code+"-KEY")
			if err != nil {
				return
			}
			ask, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			base := origin
			if base == "" {
				base = apiKeyPlatforms[view.Kind].origin
			}
			usage, err := read(ask, client, base, key)
			u.mu.Lock()
			defer u.mu.Unlock()
			switch {
			case err == nil:
				entry.usage, entry.due = usage, time.Now().Add(keyUsageInterval)
			case errors.Is(err, errKeyRefused):
				// The key's status says why; an old answer would mislead.
				entry.usage = nil
			default:
				slog.Warn("API key's usage could not be read", "module", "desktop", "platform", view.Kind, "cause", err)
			}
			view.Usage = entry.usage
		})
	}
	wait.Wait()
}

// keyUsageReader is how a key of kind reads what it has left, nil for a
// kind that has nothing to read.
func keyUsageReader(kind string) func(context.Context, *http.Client, string, string) (*keyUsage, error) {
	switch kind {
	case "zhipu_coding":
		return zhipuQuota
	case "zhipu_api":
		return zhipuBalance
	case "kimi_coding":
		return kimiCodingQuota
	case "kimi_api":
		return kimiBalance
	case "deepseek_api":
		return deepseekBalance
	}
	return nil
}

var errKeyRefused = errors.New("the vendor refused the key")

// zhipuGet asks Zhipu for path with key and decodes its answer: Zhipu
// answers HTTP 200 with success false for what it cannot do (an account
// without a Coding Plan), and 401 for a key it does not know.
func zhipuGet(ctx context.Context, client *http.Client, origin, path, key string, data any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(origin, "/")+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Language", "en-US,en")
	res, err := client.Do(req)
	if err != nil {
		return errors.New(unanswered(path, err))
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return errKeyRefused
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered HTTP %d", path, res.StatusCode)
	}
	var answer struct {
		Success *bool           `json:"success"`
		Code    json.RawMessage `json:"code"`
		Msg     string          `json:"msg"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&answer); err != nil {
		return fmt.Errorf("%s not understood", path)
	}
	if answer.Success != nil && !*answer.Success {
		// 1000 is how Zhipu answers a key it does not know with HTTP 200.
		if string(answer.Code) == "1000" {
			return errKeyRefused
		}
		return fmt.Errorf("%s refused: %s %s", path, answer.Code, answer.Msg)
	}
	if err := json.Unmarshal(answer.Data, data); err != nil {
		return fmt.Errorf("%s not understood", path)
	}
	return nil
}

// zhipuQuota reads a Coding Plan's windows. Each limit names its window by
// unit: 3 is five hours, 6 a week (Zhipu has answered number 1 and 7 with
// it). Plans bought before 2026-02-12 have only the five-hour window; a plan
// counts tokens (TOKENS_LIMIT) or credits (CREDIT_LIMIT). Other limits, such
// as the monthly allowance of web searches, are not the model quota.
func zhipuQuota(ctx context.Context, client *http.Client, origin, key string) (*keyUsage, error) {
	var data struct {
		Level  string `json:"level"`
		Limits []struct {
			Type          string   `json:"type"`
			Unit          int      `json:"unit"`
			Percentage    *float64 `json:"percentage"`
			NextResetTime int64    `json:"nextResetTime"`
		} `json:"limits"`
	}
	if err := zhipuGet(ctx, client, origin, zhipuQuotaPath, key, &data); err != nil {
		return nil, err
	}
	usage := &keyUsage{ObservedAt: time.Now().UTC(), Plan: data.Level, Windows: []beewire.QuotaWindow{}}
	for _, limit := range data.Limits {
		seconds := map[int]int{3: 18000, 6: 604800}[limit.Unit]
		kind := strings.ToUpper(limit.Type)
		if seconds == 0 || kind != "TOKENS_LIMIT" && kind != "CREDIT_LIMIT" || hasWindow(usage.Windows, seconds) {
			continue
		}
		window := beewire.QuotaWindow{Seconds: seconds}
		if limit.Percentage != nil {
			used := min(100, max(0, int(math.Round(*limit.Percentage))))
			window.UsedPercent = &used
		}
		if limit.NextResetTime > 0 {
			window.ResetAt = time.UnixMilli(limit.NextResetTime).UTC()
		}
		usage.Windows = append(usage.Windows, window)
	}
	if len(usage.Windows) == 0 {
		return nil, errors.New("the Coding Plan reported no quota window")
	}
	if len(usage.Windows) == 2 && usage.Windows[0].Seconds > usage.Windows[1].Seconds {
		usage.Windows[0], usage.Windows[1] = usage.Windows[1], usage.Windows[0]
	}
	return usage, nil
}

func hasWindow(windows []beewire.QuotaWindow, seconds int) bool {
	for _, w := range windows {
		if w.Seconds == seconds {
			return true
		}
	}
	return false
}

// zhipuBalance reads a pay-as-you-go account's balance: what it can spend
// now (availableBalance, less what is frozen), or its balance when Zhipu
// leaves that out.
func zhipuBalance(ctx context.Context, client *http.Client, origin, key string) (*keyUsage, error) {
	var data struct {
		Available *float64 `json:"availableBalance"`
		Balance   *float64 `json:"balance"`
	}
	if err := zhipuGet(ctx, client, origin, zhipuBalancePath, key, &data); err != nil {
		return nil, err
	}
	amount := data.Available
	if amount == nil {
		amount = data.Balance
	}
	if amount == nil || math.IsNaN(*amount) || math.IsInf(*amount, 0) {
		return nil, errors.New("the account reported no balance")
	}
	return balanceLeft(*amount), nil
}

// balanceLeft shows an account's balance in yuan to two places, rounded down,
// so it never shows more than can be spent.
func balanceLeft(amount float64) *keyUsage {
	cents := math.Floor(amount*100 + 1e-6)
	return &keyUsage{ObservedAt: time.Now().UTC(), Balance: strconv.FormatFloat(cents/100, 'f', 2, 64)}
}

// keyQuotaReading keeps a plan key's last quota for its status reports to
// Hive. The quota is read beside the synchronization, never in its way: a
// report carries what the read before it found, asked for at most every
// quotaEvery of its platform, and a failed read is tried again after
// keyUsageRetry while the last answer stands.
type keyQuotaReading struct {
	mu      sync.Mutex
	key     string
	quota   *beewire.KeyQuota
	due     time.Time
	reading bool
}

// last is the quota of the key print last read, nil before the first answer
// or after the vendor refused the key; when a read is due it starts one with
// read.
func (r *keyQuotaReading) last(p *officialAPIPlatform, print string, read func(context.Context) (*keyUsage, error)) *beewire.KeyQuota {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.key != print {
		// Another key's quota would describe another account.
		r.key, r.quota, r.due = print, nil, time.Time{}
	}
	if r.reading || time.Now().Before(r.due) {
		return r.quota
	}
	r.reading, r.due = true, time.Now().Add(keyUsageRetry)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		usage, err := read(ctx)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.reading = false
		if r.key != print {
			return
		}
		switch {
		case err == nil:
			quota := &beewire.KeyQuota{ObservedAt: usage.ObservedAt, Plan: usage.Plan, Windows: usage.Windows}
			if !quota.Valid() {
				// A tier Hive would refuse is left out, not the windows.
				quota.Plan = ""
			}
			if usage.Plan == "" && r.quota != nil {
				// The windows were read without the tier, which changes
				// far less often. A tier left out just now is another one.
				quota.Plan = r.quota.Plan
			}
			if quota.Valid() {
				r.quota, r.due = quota, time.Now().Add(p.quotaEvery)
			}
		case errors.Is(err, errKeyRefused):
			// The key's status says why; an old answer would mislead.
			r.quota = nil
		default:
			slog.Warn("plan quota could not be read", "module", "sync", "platform", p.name, "cause", err)
		}
	}()
	return r.quota
}
