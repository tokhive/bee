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
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tokhive/bee/beewire"
)

const (
	// kimiBalancePath is the open platform's documented balance endpoint.
	kimiBalancePath = "/v1/users/me/balance"
	// kimiQuotaPath and kimiMemberPath are what Kimi Code's own tools read a
	// membership's quota and tier from; neither is in Kimi's API
	// documentation.
	kimiQuotaPath  = "/coding/v1/usages"
	kimiMemberPath = "/coding/v1/me"

	// kimiQuotaInterval is how often a membership's quota is read for Hive,
	// which stops the key when a window is spent: with Extra Usage on, Kimi
	// charges the Provider's balance past the quota and refuses nothing (Hive
	// ADR 0063), so what is sent before the next reading may cost them.
	kimiQuotaInterval = time.Minute
)

// kimiGet asks Kimi for path with key and decodes its answer.
func kimiGet(ctx context.Context, client *http.Client, origin, path, key string, answer any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(origin, "/")+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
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
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return errors.New(unanswered(path, err))
	}
	if json.Unmarshal(body, answer) != nil {
		return fmt.Errorf("%s %w", path, errKimiNotUnderstood)
	}
	return nil
}

// errKimiNotUnderstood is an answer Kimi gave that Bee cannot read.
var errKimiNotUnderstood = errors.New("not understood")

// kimiBalance reads a pay-as-you-go account's available balance: its cash and
// vouchers together, which is what Kimi lets a call spend.
func kimiBalance(ctx context.Context, client *http.Client, origin, key string) (*keyUsage, error) {
	var answer struct {
		Data struct {
			Available *float64 `json:"available_balance"`
		} `json:"data"`
	}
	if err := kimiGet(ctx, client, origin, kimiBalancePath, key, &answer); err != nil {
		return nil, err
	}
	amount := answer.Data.Available
	if amount == nil || math.IsNaN(*amount) || math.IsInf(*amount, 0) {
		return nil, errors.New("the account reported no balance")
	}
	return balanceLeft(*amount), nil
}

// kimiWindows are the windows /usages names, by length. A membership has two
// monthly ones, all of Kimi's and Kimi Code's alone, and either stops it.
var kimiWindows = map[string]int{"limit_5h": 18000, "limit_month_total": 2592000, "limit_month_code": 2592000}

// kimiUnits are the units /usages counts a generic limit's length in.
var kimiUnits = map[string]int{"TIME_UNIT_MINUTE": 60, "TIME_UNIT_HOUR": 3600, "TIME_UNIT_DAY": 86400}

// kimiLimit is one generic limit of /usages. Its counts are decimal strings,
// and one that is zero is left out.
type kimiLimit struct {
	Limit     string `json:"limit"`
	Used      string `json:"used"`
	Remaining string `json:"remaining"`
	ResetTime string `json:"resetTime"`
}

// ratio is the share of the limit used, false when it does not say.
func (l kimiLimit) ratio() (float64, bool) {
	limit, err := strconv.ParseFloat(l.Limit, 64)
	if err != nil || limit <= 0 {
		return 0, false
	}
	if used, err := strconv.ParseFloat(l.Used, 64); err == nil {
		return used / limit, true
	}
	if remaining, err := strconv.ParseFloat(l.Remaining, 64); err == nil {
		return (limit - remaining) / limit, true
	}
	return 0, false
}

// kimiCodingQuota reads a membership's quota windows and tier. /usages names
// the windows of today's plans under usages, and gives the five-hour one again
// under limits; plans sold before have a weekly window, at the top level. The
// tier is the one field read of /me, which describes the person too; when it
// cannot be read, the windows are returned without it.
//
// When the answer cannot be read in full, or names a spent window Bee does not
// know, the plan's use is reported as unknown, which stops the key at once:
// Hive would take the other windows, or the last reading, as leave to go on at
// the Provider's expense.
func kimiCodingQuota(ctx context.Context, client *http.Client, origin, key string) (*keyUsage, error) {
	var answer struct {
		Usage  *kimiLimit `json:"usage"`
		Limits []struct {
			Window struct {
				Duration int    `json:"duration"`
				TimeUnit string `json:"timeUnit"`
			} `json:"window"`
			Detail kimiLimit `json:"detail"`
		} `json:"limits"`
		Usages map[string]*struct {
			UsedRatio json.RawMessage `json:"used_ratio"`
			ResetTime string          `json:"reset_time"`
		} `json:"usages"`
	}
	// unread is why the plan's use cannot be told.
	unread := ""
	if err := kimiGet(ctx, client, origin, kimiQuotaPath, key, &answer); errors.Is(err, errKimiNotUnderstood) {
		unread = "the answer is not in the form known"
	} else if err != nil {
		return nil, err
	}
	windows := map[int]kimiWindow{}
	// add keeps the fuller of two windows of one length, or the one that
	// resets later: two spent ones stop the key alike, until both are over.
	add := func(seconds int, ratio float64, resets string) {
		if seconds <= 0 {
			if ratio >= 1 {
				unread = "a spent window of unknown length"
			}
			return
		}
		// A window that has not begun may have no reset.
		reset, _ := time.Parse(time.RFC3339, resets)
		ratio = min(ratio, 1)
		if have, ok := windows[seconds]; !ok || ratio > have.ratio || ratio == have.ratio && reset.After(have.reset) {
			windows[seconds] = kimiWindow{ratio, reset}
		}
	}
	for name, window := range answer.Usages {
		seconds, ratio := kimiWindows[name], 0.0
		if window == nil {
			if seconds > 0 {
				unread = name + " is empty"
			}
			continue
		}
		// A window not used yet says 0, so one that says nothing is unknown.
		var err error
		if ratio, err = strconv.ParseFloat(string(window.UsedRatio), 64); err != nil && seconds > 0 {
			unread = name + " names no share used"
		}
		add(seconds, ratio, window.ResetTime)
	}
	// addLimit adds a generic limit. One that does not say how much is used
	// may only repeat a window usages names.
	addLimit := func(seconds int, limit kimiLimit) {
		if ratio, ok := limit.ratio(); ok {
			add(seconds, ratio, limit.ResetTime)
		} else if _, named := windows[seconds]; !named {
			unread = "a limit does not say how much is used"
		}
	}
	for _, limit := range answer.Limits {
		addLimit(limit.Window.Duration*kimiUnits[limit.Window.TimeUnit], limit.Detail)
	}
	if answer.Usage != nil {
		addLimit(604800, *answer.Usage)
	}
	// Every plan has a five-hour window and a longer limit: both months, or on
	// a plan sold before, a week. They are named before they are used.
	_, hours := windows[18000]
	_, week := windows[604800]
	months := answer.Usages["limit_month_total"] != nil && answer.Usages["limit_month_code"] != nil
	if unread == "" && !(hours && (months || week)) {
		unread = "a window of the plan is missing"
	}
	if unread != "" {
		slog.Warn("Kimi membership's quota could not be understood", "module", "sync", "platform", "kimi_coding", "cause", unread)
		// The five-hour window stands for them all.
		return &keyUsage{ObservedAt: time.Now().UTC(), Windows: []beewire.QuotaWindow{{Seconds: 18000}}}, nil
	}
	usage := &keyUsage{ObservedAt: time.Now().UTC()}
	for seconds, window := range windows {
		used := window.percent()
		usage.Windows = append(usage.Windows, beewire.QuotaWindow{Seconds: seconds, UsedPercent: &used, ResetAt: window.reset.UTC()})
	}
	slices.SortFunc(usage.Windows, func(a, b beewire.QuotaWindow) int { return a.Seconds - b.Seconds })
	var member struct {
		Tier string `json:"user_level_name"`
	}
	if err := kimiGet(ctx, client, origin, kimiMemberPath, key, &member); err != nil {
		slog.Warn("Kimi membership's tier could not be read", "module", "sync", "platform", "kimi_coding", "cause", err)
	}
	usage.Plan = strings.ToLower(strings.TrimSpace(member.Tier))
	return usage, nil
}

type kimiWindow struct {
	ratio float64
	reset time.Time
}

// percent is the share used as Hive takes it: 100 only for a window that is
// spent, since that stops the key.
func (w kimiWindow) percent() int {
	if w.ratio >= 1 {
		return 100
	}
	return min(99, max(0, int(math.Round(w.ratio*100))))
}
