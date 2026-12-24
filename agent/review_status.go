package bee

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/tokhive/bee/beewire"
)

// claudeQuotaRefreshInterval is how often Bee reads Claude Code's OAuth usage
// endpoint for review status reporting. Tests shorten it.
var claudeQuotaRefreshInterval = 5 * time.Minute

// claudeIdentityCheckInterval bounds how often background telemetry reads the
// local Claude credential store (which invokes macOS Keychain via `security`)
// when no quota refresh is due and no launch-time identity change occurred.
// Tests shorten it.
var claudeIdentityCheckInterval = time.Minute

// claudeProfileRetryInterval bounds how often Bee retries a failed
// /api/oauth/profile lookup for the same Claude OAuth token. Tests shorten it.
var claudeProfileRetryInterval = 5 * time.Minute

// reviewStatusInterval is how often Bee re-sends its review executor status
// and quota snapshot to Hive even when nothing changed. Tests shorten it.
var reviewStatusInterval = 2 * time.Minute

// reviewStatusUnsupportedCooldown is how long Bee waits before re-probing a
// Hive that answered 404/405 to PUT /api/bee/agent-review/status, so Hive
// upgrades are picked up without restarting Bee. Tests shorten it.
var reviewStatusUnsupportedCooldown = 30 * time.Minute

// reviewStatusRetryBase and reviewStatusRetryMax bound exponential backoff
// after transient PUT /api/bee/agent-review/status errors (429/5xx/network).
// Tests shorten them.
var (
	reviewStatusRetryBase = 10 * time.Second
	reviewStatusRetryMax  = 5 * time.Minute
)

const (
	reviewStatusMaxDiagnosticBytes = 1000
	reviewStatusMaxVersionBytes    = 64
)

// observedQuotaWindow tracks per-window freshness and live-event revision so
// live rate_limit_event updates neither extend stale windows' timestamps nor
// get overwritten by an older in-flight OAuth response.
type observedQuotaWindow struct {
	window     beewire.QuotaWindow
	observedAt time.Time
	rev        uint64
}

type quotaWindowKey struct {
	seconds int
	scope   string
}

func quotaWindowKeyOf(w beewire.QuotaWindow) quotaWindowKey {
	return quotaWindowKey{seconds: w.Seconds, scope: w.Scope}
}

func compareObservedWindows(a, b observedQuotaWindow) int {
	if a.window.Seconds != b.window.Seconds {
		return a.window.Seconds - b.window.Seconds
	}
	if a.window.Scope < b.window.Scope {
		return -1
	}
	if a.window.Scope > b.window.Scope {
		return 1
	}
	return 0
}

func windowExpired(w beewire.QuotaWindow, now time.Time) bool {
	return !w.ResetAt.IsZero() && !w.ResetAt.After(now)
}

// agyQuotaSnapshotLocked prunes expired Gemini quota windows and returns
// the retained windows alongside the oldest observation timestamp among them.
func (w *reviewWorker) agyQuotaSnapshotLocked(now time.Time) ([]beewire.QuotaWindow, *time.Time) {
	w.agyWindows = pruneObservedWindows(w.agyWindows, now)
	if w.agyWindowsHidden {
		return nil, nil
	}
	return snapshotObservedWindows(w.agyWindows)
}

// hideAgyWindowsLocked drops agy's cached windows from reports while keeping
// admission pauses intact, for when a third-party API setting blocks agy.
// It reports whether anything changed. The caller holds w.mu.
func (w *reviewWorker) hideAgyWindowsLocked() bool {
	changed := !w.agyWindowsHidden
	w.agyWindowsHidden = true
	return changed
}

// mergeAgyWindowsLocked merges freshly observed Gemini windows by (Seconds,
// Scope), retaining unexpired windows for omitted buckets with their original
// observation timestamps while invalidating cached windows for buckets that
// were observed in this response without a usable future reset_time.
func (w *reviewWorker) mergeAgyWindowsLocked(incoming []beewire.QuotaWindow, observedBuckets []agyBucketObservation, observedAt time.Time) {
	// A successful usage probe confirms sign-in, not that the account is the
	// same one whose windows were hidden while probes were blocked. Drop the
	// hidden windows first so an omitted bucket from the previous account
	// cannot reappear; admission pauses are kept separately.
	if w.agyWindowsHidden {
		w.agyWindows = nil
		w.agyWindowsHidden = false
	}
	merged := make(map[quotaWindowKey]observedQuotaWindow, len(w.agyWindows)+len(incoming))
	for _, existing := range w.agyWindows {
		if windowExpired(existing.window, observedAt) {
			continue
		}
		merged[quotaWindowKeyOf(existing.window)] = existing
	}
	incomingKeys := make(map[quotaWindowKey]bool, len(incoming))
	for _, win := range incoming {
		if windowExpired(win, observedAt) {
			continue
		}
		k := quotaWindowKeyOf(win)
		incomingKeys[k] = true
		merged[k] = observedQuotaWindow{window: win, observedAt: observedAt}
	}
	for _, obs := range observedBuckets {
		if obs.hasWindowKey && !incomingKeys[obs.windowKey] {
			delete(merged, obs.windowKey)
		}
	}
	next := make([]observedQuotaWindow, 0, len(merged))
	for _, entry := range merged {
		next = append(next, entry)
	}
	slices.SortFunc(next, compareObservedWindows)
	w.agyWindows = next
}

// claudeQuotaSnapshotLocked prunes expired Claude quota windows and returns
// the retained windows alongside the oldest observation timestamp among them.
func (w *reviewWorker) claudeQuotaSnapshotLocked(now time.Time) ([]beewire.QuotaWindow, *time.Time) {
	w.claudeWindows = pruneObservedWindows(w.claudeWindows, now)
	return snapshotObservedWindows(w.claudeWindows)
}

func pruneObservedWindows(entries []observedQuotaWindow, now time.Time) []observedQuotaWindow {
	if len(entries) == 0 {
		return nil
	}
	kept := entries[:0]
	for _, entry := range entries {
		if windowExpired(entry.window, now) {
			continue
		}
		kept = append(kept, entry)
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}

func snapshotObservedWindows(entries []observedQuotaWindow) ([]beewire.QuotaWindow, *time.Time) {
	if len(entries) == 0 {
		return nil, nil
	}
	windows := make([]beewire.QuotaWindow, len(entries))
	oldest := entries[0].observedAt
	for i, entry := range entries {
		windows[i] = entry.window
		if entry.observedAt.Before(oldest) {
			oldest = entry.observedAt
		}
	}
	at := oldest.UTC()
	return windows, &at
}

// claudeUsageCoordinator serializes /api/oauth/usage requests per account and
// shares fresh observations and 429 cooldowns between supply
// (claudeCapabilitySource) and headless review status reporting
// (reviewWorker), scoped by (cooldownStore.path, account fingerprint) so
// neither poller duplicates requests or clears the other's active Retry-After
// while tests with separate temp dirs remain isolated.
type claudeUsageCoordinator struct {
	mu           sync.Mutex
	byToken      map[claudeUsageScopeKey]string
	profileRetry map[claudeUsageScopeKey]time.Time
	byAccount    map[claudeUsageScopeKey]claudeSharedUsage
	accountLocks map[claudeUsageScopeKey]chan struct{}
	// tokenOrder is the insertion order of byToken keys, oldest first, so
	// the cache can be bounded when token refreshes add new digests.
	tokenOrder []claudeUsageScopeKey
}

// claudeTokenCacheLimit bounds resolved token digests kept in memory. A token
// refresh adds a digest per account; this is far more than active credentials
// need while keeping the map from growing with every past rotation.
const claudeTokenCacheLimit = 64

// pruneLocked drops the oldest token digests beyond claudeTokenCacheLimit and
// profile retry entries that have already expired. The caller holds c.mu.
func (c *claudeUsageCoordinator) pruneLocked(now time.Time) {
	for len(c.tokenOrder) > claudeTokenCacheLimit {
		oldest := c.tokenOrder[0]
		c.tokenOrder = c.tokenOrder[1:]
		delete(c.byToken, oldest)
		delete(c.profileRetry, oldest)
	}
	for k, until := range c.profileRetry {
		if !until.After(now) {
			delete(c.profileRetry, k)
		}
	}
}

type claudeUsageScopeKey struct {
	storePath string
	key       string
}

type claudeSharedUsage struct {
	plan         string
	windows      []beewire.QuotaWindow
	unrecognised []string
	startedAt    time.Time
	observedAt   time.Time
	retryAt      time.Time
}

var claudeUsageShared = &claudeUsageCoordinator{
	byToken:      map[claudeUsageScopeKey]string{},
	profileRetry: map[claudeUsageScopeKey]time.Time{},
	byAccount:    map[claudeUsageScopeKey]claudeSharedUsage{},
	accountLocks: map[claudeUsageScopeKey]chan struct{}{},
}

func (c *claudeUsageCoordinator) lockAccount(ctx context.Context, storePath, fingerprint string) (func(), error) {
	if storePath == "" || fingerprint == "" {
		return func() {}, nil
	}
	k := claudeUsageScopeKey{storePath: storePath, key: fingerprint}
	c.mu.Lock()
	sem := c.accountLocks[k]
	if sem == nil {
		sem = make(chan struct{}, 1)
		c.accountLocks[k] = sem
	}
	c.mu.Unlock()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *claudeUsageCoordinator) recordTokenFingerprint(storePath, tokenDigest, fingerprint string) {
	if storePath == "" || tokenDigest == "" || fingerprint == "" {
		return
	}
	k := claudeUsageScopeKey{storePath: storePath, key: tokenDigest}
	c.mu.Lock()
	if _, exists := c.byToken[k]; !exists {
		c.tokenOrder = append(c.tokenOrder, k)
	}
	c.byToken[k] = fingerprint
	delete(c.profileRetry, k)
	c.pruneLocked(time.Now())
	c.mu.Unlock()
}

func (c *claudeUsageCoordinator) fingerprintForToken(storePath, tokenDigest string) string {
	if storePath == "" || tokenDigest == "" {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byToken[claudeUsageScopeKey{storePath: storePath, key: tokenDigest}]
}

func (c *claudeUsageCoordinator) profileRetryBlocked(storePath, tokenDigest string, now time.Time) bool {
	if storePath == "" || tokenDigest == "" {
		return false
	}
	c.mu.Lock()
	until := c.profileRetry[claudeUsageScopeKey{storePath: storePath, key: tokenDigest}]
	c.mu.Unlock()
	return now.Before(until)
}

func (c *claudeUsageCoordinator) recordProfileRetry(storePath, tokenDigest string, until time.Time) {
	if storePath == "" || tokenDigest == "" || until.IsZero() {
		return
	}
	k := claudeUsageScopeKey{storePath: storePath, key: tokenDigest}
	c.mu.Lock()
	c.pruneLocked(time.Now())
	if until.After(c.profileRetry[k]) {
		c.profileRetry[k] = until
	}
	c.mu.Unlock()
}

func (c *claudeUsageCoordinator) recordCooldown(store cooldownStore, fingerprint string, retryAt time.Time) {
	if store.path == "" || fingerprint == "" || retryAt.IsZero() {
		return
	}
	k := claudeUsageScopeKey{storePath: store.path, key: fingerprint}
	c.mu.Lock()
	entry := c.byAccount[k]
	if retryAt.After(entry.retryAt) {
		entry.retryAt = retryAt
		c.byAccount[k] = entry
	}
	effective := entry.retryAt
	c.mu.Unlock()
	store.save("claude", fingerprint, effective)
}

func (c *claudeUsageCoordinator) clearExpiredCooldown(store cooldownStore, fingerprint string, now time.Time) {
	if store.path == "" || fingerprint == "" {
		return
	}
	k := claudeUsageScopeKey{storePath: store.path, key: fingerprint}
	c.mu.Lock()
	entry := c.byAccount[k]
	if entry.retryAt.After(now) {
		c.mu.Unlock()
		return
	}
	entry.retryAt = time.Time{}
	c.byAccount[k] = entry
	c.mu.Unlock()
	all := store.read()
	key := cooldownEntryKey("claude", fingerprint)
	if stored, ok := all[key]; ok && stored.Fingerprint == fingerprint && !stored.RetryAt.After(now) {
		store.save("claude", fingerprint, time.Time{})
		return
	}
	if legacy, ok := all["claude"]; ok && legacy.Fingerprint == fingerprint && !legacy.RetryAt.After(now) {
		store.save("claude", fingerprint, time.Time{})
	}
}

func (c *claudeUsageCoordinator) cooldownUntil(store cooldownStore, fingerprint string, now time.Time) time.Time {
	if store.path == "" || fingerprint == "" {
		return time.Time{}
	}
	c.mu.Lock()
	until := c.byAccount[claudeUsageScopeKey{storePath: store.path, key: fingerprint}].retryAt
	c.mu.Unlock()
	if disk := store.load("claude", fingerprint, now); disk.After(until) {
		until = disk
	}
	if !until.After(now) {
		return time.Time{}
	}
	return until
}

func (c *claudeUsageCoordinator) recordObservation(storePath, fingerprint, plan string, windows []beewire.QuotaWindow, unrecognised []string, startedAt, observedAt time.Time) {
	if storePath == "" || fingerprint == "" {
		return
	}
	if startedAt.IsZero() || startedAt.After(observedAt) {
		startedAt = observedAt
	}
	k := claudeUsageScopeKey{storePath: storePath, key: fingerprint}
	c.mu.Lock()
	entry := c.byAccount[k]
	if observedAt.After(entry.observedAt) || (observedAt.Equal(entry.observedAt) && entry.plan != plan) {
		entry.plan = plan
		entry.windows = slices.Clone(windows)
		entry.unrecognised = slices.Clone(unrecognised)
		entry.startedAt = startedAt
		entry.observedAt = observedAt
		c.byAccount[k] = entry
	}
	c.mu.Unlock()
}

func (c *claudeUsageCoordinator) freshObservation(storePath, fingerprint, plan string, maxAge time.Duration, now time.Time, requireAllUnexpired bool) ([]beewire.QuotaWindow, []string, time.Time, time.Time, bool) {
	if storePath == "" || fingerprint == "" {
		return nil, nil, time.Time{}, time.Time{}, false
	}
	c.mu.Lock()
	entry := c.byAccount[claudeUsageScopeKey{storePath: storePath, key: fingerprint}]
	c.mu.Unlock()
	if entry.observedAt.IsZero() || now.Sub(entry.observedAt) >= maxAge || len(entry.windows) == 0 || entry.plan != plan {
		return nil, nil, time.Time{}, time.Time{}, false
	}
	kept := make([]beewire.QuotaWindow, 0, len(entry.windows))
	for _, win := range entry.windows {
		if windowExpired(win, now) {
			if requireAllUnexpired || win.Scope == "" {
				return nil, nil, time.Time{}, time.Time{}, false
			}
			continue
		}
		kept = append(kept, win)
	}
	if len(kept) == 0 {
		return nil, nil, time.Time{}, time.Time{}, false
	}
	startedAt := entry.startedAt
	if startedAt.IsZero() {
		startedAt = entry.observedAt
	}
	return kept, slices.Clone(entry.unrecognised), entry.observedAt, startedAt, true
}

type claudePriorState struct {
	accountKey  string
	gens        map[uint64]bool
	pausedUntil time.Time
	// pausedExhausted records whether pausedUntil came from a rejected
	// request rather than an allowed_warning.
	pausedExhausted bool
	windows         []observedQuotaWindow
}

func (p *claudePriorState) matchesGen(gen uint64) bool {
	return p != nil && p.gens[gen]
}

func (w *reviewWorker) claudeGenActiveLocked(gen uint64) bool {
	return !w.claudeUnverifiedGens[gen] && (gen == w.claudeAccountGen || w.claudeValidGens[gen])
}

// markClaudeLaunchUnverifiedLocked records a launch whose credential could not
// be read, so its events are not attributed to the last known account.
func (w *reviewWorker) markClaudeLaunchUnverifiedLocked(gen uint64) {
	if w.claudeUnverifiedGens == nil {
		w.claudeUnverifiedGens = map[uint64]bool{}
	}
	w.claudeUnverifiedGens[gen] = true
}

func isClaudeCredentialMissing(err error) bool {
	if errors.Is(err, errClaudeFileMissing) || errors.Is(err, errClaudeKeychainMissing) {
		return true
	}
	var credErr *credentialError
	return errors.As(err, &credErr) && (credErr.kind == "oauth" || credErr.kind == "token_missing")
}

func upsertObservedWindow(entries []observedQuotaWindow, entry observedQuotaWindow, now time.Time) []observedQuotaWindow {
	kept := make([]observedQuotaWindow, 0, len(entries)+1)
	replaced := false
	for _, existing := range entries {
		if existing.window.Seconds == entry.window.Seconds && existing.window.Scope == entry.window.Scope {
			kept = append(kept, entry)
			replaced = true
			continue
		}
		if windowExpired(existing.window, now) {
			continue
		}
		kept = append(kept, existing)
	}
	if !replaced {
		kept = append(kept, entry)
		slices.SortFunc(kept, compareObservedWindows)
	}
	return kept
}

func mergeObservedWindowSlices(active, prior []observedQuotaWindow, now time.Time) []observedQuotaWindow {
	merged := make(map[quotaWindowKey]observedQuotaWindow, len(active)+len(prior))
	for _, entry := range prior {
		if windowExpired(entry.window, now) {
			continue
		}
		merged[quotaWindowKeyOf(entry.window)] = entry
	}
	for _, entry := range active {
		if windowExpired(entry.window, now) {
			continue
		}
		k := quotaWindowKeyOf(entry.window)
		if existing, ok := merged[k]; !ok || entry.rev > existing.rev || entry.observedAt.After(existing.observedAt) {
			merged[k] = entry
		}
	}
	next := make([]observedQuotaWindow, 0, len(merged))
	for _, entry := range merged {
		next = append(next, entry)
	}
	slices.SortFunc(next, compareObservedWindows)
	return next
}

func claudeReviewEnvToken() string {
	return strings.TrimSpace(os.Getenv("CLAUDE_CODE_OAUTH_TOKEN"))
}

func (w *reviewWorker) resetClaudeStateLocked() bool {
	now := time.Now()
	until, _ := w.claudeEffectivePauseLocked(now)
	wasPaused := now.Before(until)
	w.claudeWindows = nil
	w.claudeWindowRev++
	w.claudeAccountGen++
	w.claudeIdentityRev++
	w.claudeIdentityChecked = time.Time{}
	w.claudeCredRetryAt = time.Time{}
	w.claudeWindowsHidden = false
	w.claudeValidGens = nil
	w.claudeUnverifiedGens = nil
	w.claudePrior = nil
	w.claudePendingHoldUntil = time.Time{}
	w.claudePendingHoldGens = nil
	w.claudeQuotaChecked = time.Time{}
	w.claudeQuotaRetryAt = time.Time{}
	w.claudePausedUntil = time.Time{}
	w.claudePausedExhausted = false
	w.lastSharedObsAt = time.Time{}
	return wasPaused
}

func cloneGenSet(gens map[uint64]bool) map[uint64]bool {
	if len(gens) == 0 {
		return nil
	}
	out := make(map[uint64]bool, len(gens))
	for g := range gens {
		out[g] = true
	}
	return out
}

func (w *reviewWorker) switchClaudeAccountLocked(accountKey, tokenDigest string) (pauseChanged bool) {
	if accountKey == "" {
		return false
	}
	if w.claudeAccountKey == accountKey {
		w.claudePrior = nil
		if tokenDigest != "" && w.claudeTokenDigest != tokenDigest {
			w.claudeTokenDigest = tokenDigest
			w.claudeIdentityRev++
		}
		return false
	}
	if w.claudeAccountKey != "" {
		pauseChanged = w.resetClaudeStateLocked()
		w.claudeAccountKey = accountKey
		if tokenDigest != "" {
			w.claudeTokenDigest = tokenDigest
		}
		return pauseChanged
	}
	now := time.Now()
	prior := w.claudePrior
	pendingHold := w.claudePendingHoldUntil
	pendingGens := cloneGenSet(w.claudePendingHoldGens)
	if w.claudeTokenDigest != "" && tokenDigest != "" && w.claudeTokenDigest != tokenDigest {
		// Preserve confirmed prior state, any active pause/hold, and
		// unresolved in-flight generations across discarding the intermediate
		// unconfirmed token so returning to the original account or confirming
		// a new account preserves applicable holds without leaking old windows.
		if w.claudePausedUntil.After(pendingHold) {
			pendingHold = w.claudePausedUntil
		}
		if pendingGens == nil {
			pendingGens = map[uint64]bool{}
		}
		pendingGens[w.claudeAccountGen] = true
		pauseChanged = w.resetClaudeStateLocked()
	}
	if prior != nil && prior.accountKey == accountKey {
		if w.claudeValidGens == nil {
			w.claudeValidGens = make(map[uint64]bool, len(prior.gens))
		}
		for g := range prior.gens {
			w.claudeValidGens[g] = true
		}
		if w.recordClaudePauseLocked(&w.claudePausedUntil, &w.claudePausedExhausted, prior.pausedUntil, prior.pausedExhausted) && now.Before(w.claudePausedUntil) {
			pauseChanged = true
		}
		w.claudeWindows = mergeObservedWindowSlices(w.claudeWindows, prior.windows, now)
	} else if prior != nil && now.Before(prior.pausedUntil) {
		// Confirmed a different account than prior: drop prior's pause, but
		// keep any separate hold/generations from unresolved intermediate
		// tokens (which may belong to the newly confirmed account).
		pauseChanged = true
	}
	if now.Before(pendingHold) {
		w.claudePendingHoldUntil = pendingHold
	}
	if len(pendingGens) > 0 {
		w.claudePendingHoldGens = pendingGens
	}
	w.claudePrior = nil
	w.claudeAccountKey = accountKey
	if tokenDigest != "" {
		w.claudeTokenDigest = tokenDigest
	}
	w.claudeIdentityRev++
	return pauseChanged
}

// isolateUnconfirmedClaudeTokenLocked drops the prior account's windows and
// active pause when the local Claude token changed and the new token's account
// identity cannot be confirmed yet. If a confirmed account was active, its
// generation and buffered events are preserved in claudePrior so an ordinary
// OAuth token refresh for the same account reconciles cleanly once resolved.
// If an active pause or in-flight generation existed on an unresolved token,
// both are preserved as temporary admission holds (without carrying old
// windows) until expiry or confirmation of a different account. An unchanged
// token hitting a transient error keeps its state intact.
func (w *reviewWorker) isolateUnconfirmedClaudeTokenLocked(tokenDigest string) (changed, wasPaused bool) {
	if tokenDigest == "" || w.claudeTokenDigest == tokenDigest {
		return false, false
	}
	hasPrior := w.claudeTokenDigest != "" || w.claudeAccountKey != "" || len(w.claudeWindows) > 0 || !w.claudePausedUntil.IsZero() || !w.claudePendingHoldUntil.IsZero() || len(w.claudePendingHoldGens) > 0 || !w.claudeQuotaRetryAt.IsZero() || !w.claudeQuotaChecked.IsZero()
	if !hasPrior {
		w.claudeTokenDigest = tokenDigest
		w.claudeIdentityRev++
		return false, false
	}
	now := time.Now()
	prior := w.claudePrior
	pendingHold := w.claudePendingHoldUntil
	pendingGens := cloneGenSet(w.claudePendingHoldGens)
	if w.claudeAccountKey != "" {
		gens := make(map[uint64]bool, len(w.claudeValidGens)+1)
		gens[w.claudeAccountGen] = true
		for g := range w.claudeValidGens {
			gens[g] = true
		}
		prior = &claudePriorState{
			accountKey:      w.claudeAccountKey,
			gens:            gens,
			pausedUntil:     w.claudePausedUntil,
			pausedExhausted: w.claudePausedExhausted,
			windows:         slices.Clone(w.claudeWindows),
		}
	} else {
		if w.claudePausedUntil.After(pendingHold) {
			pendingHold = w.claudePausedUntil
		}
		if w.claudeTokenDigest != "" {
			if pendingGens == nil {
				pendingGens = map[uint64]bool{}
			}
			pendingGens[w.claudeAccountGen] = true
		}
	}
	wasPaused = w.resetClaudeStateLocked()
	w.claudePrior = prior
	if now.Before(pendingHold) {
		w.claudePendingHoldUntil = pendingHold
	}
	if len(pendingGens) > 0 {
		w.claudePendingHoldGens = pendingGens
	}
	w.claudeAccountKey = ""
	w.claudeTokenDigest = tokenDigest
	return true, wasPaused
}

func (w *reviewWorker) isolateUnconfirmedClaudeToken(tokenDigest string) {
	w.mu.Lock()
	changed, wasPaused := w.isolateUnconfirmedClaudeTokenLocked(tokenDigest)
	w.mu.Unlock()
	if !changed {
		return
	}
	if wasPaused {
		w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "paused"}})
	}
	w.wakeTelemetry()
}

func (w *reviewWorker) isolateUnconfirmedClaudeTokenIfRev(tokenDigest string, expectedRev uint64, retryAfter time.Time) {
	w.mu.Lock()
	if w.claudeIdentityRev != expectedRev {
		w.mu.Unlock()
		return
	}
	changed, wasPaused := w.isolateUnconfirmedClaudeTokenLocked(tokenDigest)
	if retryAfter.After(w.claudeCredRetryAt) {
		w.claudeCredRetryAt = retryAfter
	}
	w.mu.Unlock()
	if !changed {
		return
	}
	if wasPaused {
		w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "paused"}})
	}
	w.wakeTelemetry()
}

// captureClaudeLaunchGen binds a launching `claude -p` process to the current
// effective Claude credential identity (honoring CLAUDE_CODE_OAUTH_TOKEN when
// set, otherwise using only local store reads and the in-memory
// token->fingerprint cache, with no network calls). It guards mutations with
// claudeIdentityRev and retries a superseded read so an older launch cannot
// roll back a newer account switch or clear.
func (w *reviewWorker) captureClaudeLaunchGen(ctx context.Context) uint64 {
	for range 4 {
		w.mu.Lock()
		fetcher := w.fetchClaudeQuota
		cooldown := w.claudeCooldown
		idRev := w.claudeIdentityRev
		gen := w.claudeAccountGen
		w.mu.Unlock()
		if fetcher != nil || ctx.Err() != nil {
			return gen
		}
		if envToken := claudeReviewEnvToken(); envToken != "" {
			tokenDigest := claudeDigest(envToken)
			accountKey := "env:" + tokenDigest
			w.mu.Lock()
			if w.claudeIdentityRev != idRev {
				w.mu.Unlock()
				continue
			}
			prevRev := w.claudeIdentityRev
			pauseChanged := w.switchClaudeAccountLocked(accountKey, tokenDigest)
			changed := w.claudeIdentityRev != prevRev
			gen = w.claudeAccountGen
			w.mu.Unlock()
			if pauseChanged {
				w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "paused"}})
			}
			if changed {
				w.wakeTelemetry()
			}
			return gen
		}
		store, err := resolveClaudeStore(defaultClaudeStore(), nil)
		if err != nil || ctx.Err() != nil {
			w.mu.Lock()
			w.markClaudeLaunchUnverifiedLocked(gen)
			w.mu.Unlock()
			return gen
		}
		cred, err := store.read(ctx)
		if ctx.Err() != nil {
			w.mu.Lock()
			w.markClaudeLaunchUnverifiedLocked(gen)
			gen = w.claudeAccountGen
			w.mu.Unlock()
			return gen
		}
		if err != nil {
			if !isClaudeCredentialMissing(err) {
				// A transient read failure must not bind this launch to the
				// last known account.
				w.mu.Lock()
				w.markClaudeLaunchUnverifiedLocked(gen)
				w.mu.Unlock()
			}
			if isClaudeCredentialMissing(err) {
				w.mu.Lock()
				if w.claudeIdentityRev != idRev {
					w.mu.Unlock()
					continue
				}
				changed := w.claudeAccountKey != "" || w.claudeTokenDigest != "" || w.claudePrior != nil || !w.claudePendingHoldUntil.IsZero() || len(w.claudePendingHoldGens) > 0 || len(w.claudeWindows) > 0 || !w.claudePausedUntil.IsZero() || !w.claudeQuotaRetryAt.IsZero() || !w.claudeQuotaChecked.IsZero()
				wasPaused := false
				if changed {
					wasPaused = w.resetClaudeStateLocked()
					w.claudeAccountKey = ""
					w.claudeTokenDigest = ""
				}
				gen = w.claudeAccountGen
				w.mu.Unlock()
				if changed {
					if wasPaused {
						w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "paused"}})
					}
					w.wakeTelemetry()
				}
				return gen
			}
			w.mu.Lock()
			gen = w.claudeAccountGen
			w.mu.Unlock()
			return gen
		}
		tokenDigest := claudeDigest(cred.secret.Token)
		if tokenDigest == "" {
			w.mu.Lock()
			if w.claudeIdentityRev != idRev {
				w.mu.Unlock()
				continue
			}
			changed := w.claudeAccountKey != "" || w.claudeTokenDigest != "" || w.claudePrior != nil || !w.claudePendingHoldUntil.IsZero() || len(w.claudePendingHoldGens) > 0 || len(w.claudeWindows) > 0 || !w.claudePausedUntil.IsZero() || !w.claudeQuotaRetryAt.IsZero() || !w.claudeQuotaChecked.IsZero()
			wasPaused := false
			if changed {
				wasPaused = w.resetClaudeStateLocked()
				w.claudeAccountKey = ""
				w.claudeTokenDigest = ""
			}
			gen = w.claudeAccountGen
			w.mu.Unlock()
			if changed {
				if wasPaused {
					w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "paused"}})
				}
				w.wakeTelemetry()
			}
			return gen
		}
		fingerprint := claudeUsageShared.fingerprintForToken(cooldown.path, tokenDigest)
		w.mu.Lock()
		if w.claudeIdentityRev != idRev {
			w.mu.Unlock()
			continue
		}
		var changed, pauseChanged bool
		if fingerprint != "" {
			prevRev := w.claudeIdentityRev
			pauseChanged = w.switchClaudeAccountLocked(fingerprint, tokenDigest)
			changed = w.claudeIdentityRev != prevRev
		} else {
			changed, pauseChanged = w.isolateUnconfirmedClaudeTokenLocked(tokenDigest)
		}
		if changed {
			w.claudeIdentityChecked = time.Time{}
			w.claudeCredRetryAt = time.Time{}
		}
		gen = w.claudeAccountGen
		w.mu.Unlock()
		if pauseChanged {
			w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "paused"}})
		}
		if changed {
			w.wakeTelemetry()
		}
		return gen
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.claudeAccountGen
}

// clearClaudeAccount resets local Claude review state after a confirmed
// credential removal / sign-out while leaving persisted cooldownStore entries
// intact.
func (w *reviewWorker) clearClaudeAccount() {
	w.clearClaudeAccountWithRev(0, false, time.Time{})
}

func (w *reviewWorker) clearClaudeAccountIfRev(expectedRev uint64, retryAfter time.Time) {
	w.clearClaudeAccountWithRev(expectedRev, true, retryAfter)
}

func (w *reviewWorker) clearClaudeAccountWithRev(expectedRev uint64, checkRev bool, retryAfter time.Time) {
	w.mu.Lock()
	if checkRev && w.claudeIdentityRev != expectedRev {
		w.mu.Unlock()
		return
	}
	changed := w.claudeAccountKey != "" || w.claudeTokenDigest != "" || w.claudePrior != nil || !w.claudePendingHoldUntil.IsZero() || len(w.claudePendingHoldGens) > 0 || len(w.claudeWindows) > 0 || !w.claudePausedUntil.IsZero() || !w.claudeQuotaRetryAt.IsZero() || !w.claudeQuotaChecked.IsZero()
	wasPaused := false
	if changed {
		wasPaused = w.resetClaudeStateLocked()
		w.claudeAccountKey = ""
		w.claudeTokenDigest = ""
	}
	if retryAfter.After(w.claudeCredRetryAt) {
		w.claudeCredRetryAt = retryAfter
	}
	w.mu.Unlock()
	if !changed {
		return
	}
	if wasPaused {
		w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "paused"}})
	}
	w.wakeTelemetry()
}

func (w *reviewWorker) deferClaudeCredCheckIfRev(expectedRev uint64, retryAfter time.Time) {
	w.mu.Lock()
	if w.claudeIdentityRev == expectedRev && retryAfter.After(w.claudeCredRetryAt) {
		w.claudeCredRetryAt = retryAfter
	}
	w.mu.Unlock()
}

// refreshClaudeQuota reads Claude Code's local sign-in and queries Anthropic's
// usage endpoint so administrators see Claude review quota alongside agy's.
// Failures are silent: review tasks still run whenever `claude -p` itself can.
func (w *reviewWorker) refreshClaudeQuota(ctx context.Context) {
	if w.cli(beewire.AgentReviewClaude) == "" || w.reviewBlocked(beewire.AgentReviewClaude) != "" {
		w.mu.Lock()
		if !w.claudeNeedsRevalidate || !w.claudeWindowsHidden {
			w.claudeNeedsRevalidate = true
			w.claudeWindowsHidden = true
			w.claudeIdentityChecked = time.Time{}
			w.claudeCredRetryAt = time.Time{}
		}
		w.mu.Unlock()
		return
	}
	now := time.Now()
	w.mu.Lock()
	fetcher := w.fetchClaudeQuota
	cooldown := w.claudeCooldown
	idRev := w.claudeIdentityRev
	needsRevalidate := w.claudeNeedsRevalidate
	credBlocked := now.Before(w.claudeCredRetryAt)
	quotaDue := now.Sub(w.claudeQuotaChecked) >= claudeQuotaRefreshInterval && !now.Before(w.claudeQuotaRetryAt)
	identityDue := needsRevalidate || w.claudeIdentityChecked.IsZero() ||
		now.Sub(w.claudeIdentityChecked) >= claudeIdentityCheckInterval ||
		(w.claudeAccountKey == "" && w.claudeTokenDigest != "")
	w.mu.Unlock()

	var (
		cred        claudeCredential
		accountKey  string
		tokenDigest string
		fingerprint string
		haveCred    bool
	)
	// readAt is when the identity underlying this refresh was read. The
	// fetcher path has no credential to read and uses the refresh time.
	readAt := now
	if fetcher == nil {
		if envToken := claudeReviewEnvToken(); envToken != "" {
			// CLAUDE_CODE_OAUTH_TOKEN overrides the local credential store for
			// `claude -p`; track its digest for account isolation and skip
			// unrelated local store/OAuth probes.
			tokenDigest = claudeDigest(envToken)
			accountKey = "env:" + tokenDigest
			w.mu.Lock()
			if w.claudeIdentityRev == idRev || w.claudeTokenDigest == tokenDigest {
				pauseChanged := w.switchClaudeAccountLocked(accountKey, tokenDigest)
				w.claudeIdentityChecked = now
				w.claudeCredRetryAt = time.Time{}
				w.claudeNeedsRevalidate = false
				w.claudeWindowsHidden = false
				w.mu.Unlock()
				if pauseChanged {
					w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "paused"}})
				}
				return
			}
			w.mu.Unlock()
			return
		}
		if credBlocked || (!quotaDue && !identityDue) {
			return
		}
		store, err := resolveClaudeStore(defaultClaudeStore(), nil)
		if err != nil {
			w.deferClaudeCredCheckIfRev(idRev, time.Now().Add(claudeIdentityCheckInterval))
			return
		}
		cred, err = store.read(ctx)
		if ctx.Err() != nil {
			// A cancelled read proves nothing about the credential; leave
			// revalidation pending.
			return
		}
		if err != nil && !isClaudeCredentialMissing(err) {
			// A transient read failure (for example a Keychain helper
			// timeout) must not count as a completed identity check.
			w.deferClaudeCredCheckIfRev(idRev, time.Now().Add(claudeIdentityCheckInterval))
			return
		}
		readAt = time.Now()
		nextCredCheck := readAt.Add(claudeIdentityCheckInterval)
		// claudeIdentityChecked is committed only after the token has been
		// reconciled below, so a cancellation during profile resolution
		// leaves revalidation pending instead of marking the stale identity
		// as checked.
		if err != nil {
			if isClaudeCredentialMissing(err) {
				w.clearClaudeAccountIfRev(idRev, nextCredCheck)
				w.mu.Lock()
				if w.claudeIdentityRev == idRev {
					w.claudeIdentityChecked = readAt
				}
				if w.claudeAccountKey == "" && w.claudeTokenDigest == "" {
					w.claudeNeedsRevalidate = false
					w.claudeWindowsHidden = false
				}
				w.mu.Unlock()
			} else {
				w.deferClaudeCredCheckIfRev(idRev, nextCredCheck)
			}
			return
		}
		if cred.secret.Token == "" {
			w.clearClaudeAccountIfRev(idRev, nextCredCheck)
			w.mu.Lock()
			if w.claudeIdentityRev == idRev {
				w.claudeIdentityChecked = readAt
			}
			if w.claudeAccountKey == "" && w.claudeTokenDigest == "" {
				w.claudeNeedsRevalidate = false
				w.claudeWindowsHidden = false
			}
			w.mu.Unlock()
			return
		}
		tokenDigest = claudeDigest(cred.secret.Token)
		now = readAt
		if !cred.hasProfileScope || (!cred.expiresAt.IsZero() && !now.Before(cred.expiresAt)) {
			w.isolateUnconfirmedClaudeTokenIfRev(tokenDigest, idRev, nextCredCheck)
			return
		}
		fingerprint = claudeUsageShared.fingerprintForToken(cooldown.path, tokenDigest)
		if fingerprint == "" && cooldown.path != "" {
			if claudeUsageShared.profileRetryBlocked(cooldown.path, tokenDigest, now) {
				w.isolateUnconfirmedClaudeTokenIfRev(tokenDigest, idRev, nextCredCheck)
				return
			}
			queryCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			transport := &http.Transport{Proxy: reviewDownloadProxy(w.proxy)}
			identity, err := queryClaudeProfile(queryCtx, cred, transport)
			transport.CloseIdleConnections()
			cancel()
			if err != nil {
				// Leave any persisted cooldown intact when identity cannot be
				// resolved for a configured cooldown store, back off per token
				// so 30s polls do not hammer /api/oauth/profile, and isolate
				// the previous account if the token actually changed without
				// clobbering a concurrent launch/switch.
				if ctx.Err() == nil {
					failAt := time.Now()
					claudeUsageShared.recordProfileRetry(cooldown.path, tokenDigest, failAt.Add(claudeProfileRetryInterval))
					w.isolateUnconfirmedClaudeTokenIfRev(tokenDigest, idRev, failAt.Add(claudeIdentityCheckInterval))
				}
				return
			}
			fingerprint = identity.fingerprint()
			claudeUsageShared.recordTokenFingerprint(cooldown.path, tokenDigest, fingerprint)
		}
		accountKey = fingerprint
		if accountKey == "" {
			accountKey = tokenDigest
		}
		haveCred = true
	}

	now = time.Now()
	w.mu.Lock()
	if haveCred && w.claudeIdentityRev != idRev && w.claudeTokenDigest != tokenDigest {
		w.mu.Unlock()
		return
	}
	pauseChanged := false
	if haveCred {
		pauseChanged = w.switchClaudeAccountLocked(accountKey, tokenDigest)
		w.claudeCredRetryAt = time.Time{}
		w.claudeNeedsRevalidate = false
		w.claudeWindowsHidden = false
		w.claudeIdentityChecked = readAt
	} else if fetcher != nil {
		w.claudeNeedsRevalidate = false
		w.claudeWindowsHidden = false
		w.claudeIdentityChecked = readAt
	}
	// networkDue gates a new usage request. A cached observation from the
	// supply poller is still accepted while the review worker itself is
	// between refreshes or waiting out a backoff, so Hive does not keep
	// showing stale windows when a fresh shared snapshot exists.
	networkDue := now.Sub(w.claudeQuotaChecked) >= claudeQuotaRefreshInterval
	backingOff := now.Before(w.claudeQuotaRetryAt)
	startRev := w.claudeWindowRev
	expectedAccount := w.claudeAccountKey
	expectedGen := w.claudeAccountGen
	w.mu.Unlock()
	if pauseChanged {
		w.status.publish(controlEvent{Name: "review", Data: map[string]string{"changed": "paused"}})
	}
	if !networkDue || backingOff {
		// Accept a newer observation the supply poller recorded for the same
		// account, then wait for the normal refresh interval or backoff.
		w.sharedClaudeObservation(cred, cooldown, fingerprint, startRev, expectedAccount, expectedGen)
		return
	}

	var (
		windows    []beewire.QuotaWindow
		observedAt time.Time
		startedAt  time.Time
		retryAt    time.Time
		ok         bool
	)
	if fetcher != nil {
		startedAt = time.Now()
		windows, retryAt, ok = fetcher(ctx)
		observedAt = time.Now()
	} else {
		windows, observedAt, startedAt, retryAt, ok = fetchCoordinatedClaudeReviewQuota(ctx, w.proxy, cred, cooldown, fingerprint)
	}
	if ctx.Err() != nil {
		return
	}
	now = time.Now()
	if observedAt.IsZero() {
		observedAt = now
	}
	if startedAt.IsZero() || startedAt.After(observedAt) {
		startedAt = observedAt
	}
	w.mu.Lock()
	if w.claudeAccountGen != expectedGen || (expectedAccount != "" && w.claudeAccountKey != expectedAccount) {
		w.mu.Unlock()
		return
	}
	if ok {
		w.claudeQuotaChecked = observedAt
	} else if !retryAt.After(now) {
		w.claudeQuotaChecked = now
	}
	if retryAt.After(now) {
		w.claudeQuotaRetryAt = retryAt
	}
	if ok {
		w.applyClaudeWindowsLocked(windows, observedAt, startedAt, startRev)
	}
	w.mu.Unlock()
}

// applyClaudeWindowsLocked merges a freshly observed Claude quota snapshot
// into the cache. It preserves any window updated by a live rate_limit_event
// either while the fetch was in flight or after the shared usage request
// started, replaces older or untouched windows, and drops expired entries.
// The caller holds w.mu.
func (w *reviewWorker) applyClaudeWindowsLocked(windows []beewire.QuotaWindow, observedAt, startedAt time.Time, startRev uint64) {
	now := wallNow()
	merged := make(map[quotaWindowKey]observedQuotaWindow, len(windows)+len(w.claudeWindows))
	for _, fetched := range windows {
		if windowExpired(fetched, now) {
			continue
		}
		merged[quotaWindowKeyOf(fetched)] = observedQuotaWindow{window: fetched, observedAt: observedAt}
	}
	for _, existing := range w.claudeWindows {
		if windowExpired(existing.window, now) {
			continue
		}
		if existing.rev > startRev || existing.observedAt.After(startedAt) {
			merged[quotaWindowKeyOf(existing.window)] = existing
		}
	}
	next := make([]observedQuotaWindow, 0, len(merged))
	for _, entry := range merged {
		next = append(next, entry)
	}
	slices.SortFunc(next, compareObservedWindows)
	w.claudeWindows = next
}

// sharedClaudeObservation adopts a fresh observation that another process
// (the supply poller) already recorded for this account, without sending a
// usage request. It returns true when the caller should not attempt the
// network fetch either.
func (w *reviewWorker) sharedClaudeObservation(cred claudeCredential, cooldown cooldownStore, fingerprint string, startRev uint64, expectedAccount string, expectedGen uint64) {
	if fingerprint == "" {
		return
	}
	cached, _, obsAt, startedAt, ok := claudeUsageShared.freshObservation(cooldown.path, fingerprint, cred.plan, claudeQuotaRefreshInterval, wallNow(), false)
	if !ok {
		return
	}
	w.mu.Lock()
	if !obsAt.After(w.lastSharedObsAt) || w.claudeAccountGen != expectedGen || (expectedAccount != "" && w.claudeAccountKey != expectedAccount) {
		w.mu.Unlock()
		return
	}
	w.lastSharedObsAt = obsAt
	w.applyClaudeWindowsLocked(cached, obsAt, startedAt, startRev)
	w.claudeQuotaRetryAt = time.Time{}
	w.mu.Unlock()
	w.wakeTelemetry()
}

func fetchCoordinatedClaudeReviewQuota(ctx context.Context, proxy string, cred claudeCredential, cooldown cooldownStore, fingerprint string) ([]beewire.QuotaWindow, time.Time, time.Time, time.Time, bool) {
	unlock, err := claudeUsageShared.lockAccount(ctx, cooldown.path, fingerprint)
	if err != nil {
		return nil, time.Time{}, time.Time{}, time.Time{}, false
	}
	defer unlock()

	now := wallNow()
	if until := claudeUsageShared.cooldownUntil(cooldown, fingerprint, now); until.After(now) {
		return nil, time.Time{}, time.Time{}, until, false
	}
	if cached, _, obsAt, startedAt, ok := claudeUsageShared.freshObservation(cooldown.path, fingerprint, cred.plan, claudeQuotaRefreshInterval, now, false); ok {
		return cached, obsAt, startedAt, time.Time{}, true
	}

	reqStart := wallNow()
	queryCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	transport := &http.Transport{Proxy: reviewDownloadProxy(proxy)}
	defer transport.CloseIdleConnections()

	var usage map[string]json.RawMessage
	retryAt, err := queryClaudeCapability(queryCtx, cred, "/api/oauth/usage", &usage, transport)
	if err != nil {
		if retryAt.After(time.Now()) {
			claudeUsageShared.recordCooldown(cooldown, fingerprint, retryAt)
		}
		return nil, time.Time{}, time.Time{}, retryAt, false
	}
	obsAt := wallNow()
	claudeUsageShared.clearExpiredCooldown(cooldown, fingerprint, obsAt)
	windows, unrecognised, reason := parseClaudeQuota(usage, cred.plan, obsAt)
	if reason != "" {
		return nil, time.Time{}, time.Time{}, time.Time{}, false
	}
	claudeUsageShared.recordObservation(cooldown.path, fingerprint, cred.plan, windows, unrecognised, reqStart, obsAt)
	return windows, obsAt, reqStart, time.Time{}, true
}

// observeClaudeRateLimit folds a live rate_limit_event from `claude -p` into
// the worker's cached Claude quota windows so Hive sees it right away.
func (w *reviewWorker) observeClaudeRateLimit(info *reviewRateLimit) {
	w.observeClaudeRateLimitWithGen(info, 0, false)
}

func (w *reviewWorker) observeClaudeRateLimitFor(info *reviewRateLimit, accountGen uint64) {
	w.observeClaudeRateLimitWithGen(info, accountGen, true)
}

func (w *reviewWorker) observeClaudeRateLimitWithGen(info *reviewRateLimit, accountGen uint64, checkGen bool) {
	if info == nil || info.ResetsAt <= 0 {
		return
	}
	var seconds int
	var scope string
	switch info.RateLimitType {
	case "five_hour":
		seconds = 5 * 3600
	case "seven_day":
		seconds = 7 * 24 * 3600
	case "seven_day_opus":
		seconds, scope = 7*24*3600, "opus"
	case "seven_day_sonnet":
		seconds, scope = 7*24*3600, "sonnet"
	default:
		return
	}
	var usedPtr *int
	switch {
	case info.Status == "rejected":
		used := 100
		usedPtr = &used
	case info.Utilization != nil:
		raw := *info.Utilization
		if raw <= 1 {
			raw *= 100
			// 0.29*100 is 28.999999999999996 in float64; nudge by one ULP
			// so flooring reports 29 while 0.996 still floors to 99.
			raw = math.Nextafter(raw, math.Inf(1))
		}
		// Floor like parseClaudeQuota, so a 0.996 utilization from a live
		// event does not read as exhausted while the OAuth parser reports 99%.
		used := max(0, min(100, int(math.Floor(raw))))
		usedPtr = &used
	default:
		return
	}
	now := time.Now()
	resetAt := time.Unix(info.ResetsAt, 0).UTC()
	if !resetAt.After(now) {
		return
	}
	updated := beewire.QuotaWindow{Scope: scope, Seconds: seconds, UsedPercent: usedPtr, ResetAt: resetAt}
	w.mu.Lock()
	if checkGen && !w.claudeGenActiveLocked(accountGen) {
		if w.claudePrior != nil && w.claudePrior.matchesGen(accountGen) {
			w.claudeWindowRev++
			entry := observedQuotaWindow{window: updated, observedAt: now, rev: w.claudeWindowRev}
			w.claudePrior.windows = upsertObservedWindow(w.claudePrior.windows, entry, now)
		}
		w.mu.Unlock()
		return
	}
	if w.claudeWindowsHidden {
		// Drop stale pre-unavailability windows and surface the fresh live
		// observation from an active run directly.
		w.claudeWindows = nil
		w.claudeWindowsHidden = false
	}
	w.claudeWindowRev++
	entry := observedQuotaWindow{window: updated, observedAt: now, rev: w.claudeWindowRev}
	w.claudeWindows = upsertObservedWindow(w.claudeWindows, entry, now)
	w.mu.Unlock()
	w.wakeTelemetry()
}

// truncateUTF8Bytes bounds s to at most maxBytes bytes without splitting a
// multi-byte UTF-8 rune.
func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		return s[:cut]
	}
	cut := maxBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}

// safeReviewTelemetryDiagnostic maps local CLI/sandbox/settings failures to
// fixed, non-sensitive descriptions for Hive telemetry, keeping raw stderr,
// local paths, and sandbox logs strictly in the local control interface.
func safeReviewTelemetryDiagnostic(executor, state string, refused bool, agyUnready agyProblem, pausedUntil *time.Time, exhausted bool) (reason, fix string) {
	switch state {
	case beewire.AgentReviewStateReady, beewire.AgentReviewStateUnchecked:
		return "", ""
	case beewire.AgentReviewStateMissing:
		return "", reviewInstallFix(executor)
	case beewire.AgentReviewStateBlocked:
		if refused {
			return executor + " answered from a third-party API instead of its first-party sign-in", "remove third-party API settings for this CLI and restart Bee"
		}
		return "third-party API setting blocks review tasks", "remove third-party API settings for this CLI"
	case beewire.AgentReviewStatePaused:
		if pausedUntil != nil {
			if exhausted {
				return executor + " is at its usage limit until " + pausedUntil.UTC().Format(time.RFC3339), ""
			}
			// Claude also pauses on an allowed_warning near the limit and
			// during account verification, while quota may remain.
			return executor + " review claims are paused until " + pausedUntil.UTC().Format(time.RFC3339), ""
		}
		return executor + " is waiting for a usage recheck before resuming", ""
	case beewire.AgentReviewStateNotReady:
		switch {
		case strings.HasPrefix(agyUnready.Why, "agy is not signed in"):
			return "agy is not signed in", agySignInFix
		case strings.HasPrefix(agyUnready.Why, "agy's terminal sandbox is unavailable"):
			return "agy terminal sandbox is unavailable", "enable unprivileged user namespaces or terminal sandbox for agy"
		default:
			return "agy readiness check failed", agySignInFix
		}
	default:
		return "", ""
	}
}

const reviewStatusMaxWindows = 16

// boundObservedWindows prunes expired entries, caps the wire window list per
// executor to the protocol limit (16) prioritizing general and currently most
// limiting windows, and computes ObservedAt over only the retained entries.
func boundObservedWindows(entries []observedQuotaWindow, limit int, now time.Time) ([]beewire.QuotaWindow, *time.Time) {
	active := pruneObservedWindows(slices.Clone(entries), now)
	if len(active) == 0 {
		return nil, nil
	}
	if len(active) <= limit {
		return snapshotObservedWindows(active)
	}
	ranked := slices.Clone(active)
	slices.SortFunc(ranked, func(ea, eb observedQuotaWindow) int {
		a, b := ea.window, eb.window
		aGeneral, bGeneral := a.Scope == "", b.Scope == ""
		if aGeneral != bGeneral {
			if aGeneral {
				return -1
			}
			return 1
		}
		aHasUsed, bHasUsed := a.UsedPercent != nil, b.UsedPercent != nil
		if aHasUsed != bHasUsed {
			if aHasUsed {
				return -1
			}
			return 1
		}
		if aHasUsed && *a.UsedPercent != *b.UsedPercent {
			return *b.UsedPercent - *a.UsedPercent
		}
		if !a.ResetAt.Equal(b.ResetAt) {
			if a.ResetAt.After(b.ResetAt) {
				return -1
			}
			return 1
		}
		if a.Seconds != b.Seconds {
			return a.Seconds - b.Seconds
		}
		return strings.Compare(a.Scope, b.Scope)
	})
	selected := ranked[:limit]
	slices.SortFunc(selected, compareObservedWindows)
	return snapshotObservedWindows(selected)
}

// statusReport builds the wire snapshot of every review executor on this Bee.
func (w *reviewWorker) statusReport() beewire.AgentReviewStatusReport {
	snap := w.reviewSnapshot()
	now := time.Now()
	executors := make([]beewire.AgentReviewExecutorStatus, 0, len(snap.review.Executors))
	for _, e := range snap.review.Executors {
		state := e.State
		isPaused := (e.PausedUntil != nil && now.Before(*e.PausedUntil) &&
			(state == reviewExecutorReady || (e.Executor == beewire.AgentReviewAgy && state == reviewExecutorNotReady && snap.agyUnready.Why == ""))) ||
			(e.Executor == beewire.AgentReviewAgy && e.PendingRecheck && state == reviewExecutorNotReady && snap.agyUnready.Why == "")
		if isPaused {
			state = beewire.AgentReviewStatePaused
		}
		var (
			windows []beewire.QuotaWindow
			obsAt   *time.Time
		)
		if len(e.Windows) > 0 {
			windows, obsAt = boundObservedWindows(snap.entries[e.Executor], reviewStatusMaxWindows, now)
		}
		reason, fix := safeReviewTelemetryDiagnostic(e.Executor, state, snap.refused[e.Executor], snap.agyUnready, e.PausedUntil, e.Exhausted)
		executors = append(executors, beewire.AgentReviewExecutorStatus{
			Executor:    e.Executor,
			State:       state,
			Version:     truncateUTF8Bytes(e.Version, reviewStatusMaxVersionBytes),
			Reason:      truncateUTF8Bytes(reason, reviewStatusMaxDiagnosticBytes),
			Fix:         truncateUTF8Bytes(fix, reviewStatusMaxDiagnosticBytes),
			PausedUntil: e.PausedUntil,
			Windows:     windows,
			ObservedAt:  obsAt,
		})
	}
	kinds := slices.Clone(reviewTaskKinds)
	if snap.plainClaims {
		kinds = []string{beewire.AgentTaskReview}
	}
	return beewire.AgentReviewStatusReport{
		Executors:   executors,
		Kinds:       kinds,
		Concurrency: snap.review.Concurrency,
		ObservedAt:  now.UTC(),
	}
}

func (w *reviewWorker) resetStatusCacheLocked() {
	w.statusTarget = ""
	w.statusReportedAt = time.Time{}
	w.statusDigest = ""
	w.statusNextAttempt = time.Time{}
	w.statusFailures = 0
}

func reviewStatusBackoff(failures int) time.Duration {
	if failures <= 1 {
		return reviewStatusRetryBase
	}
	shift := min(failures-1, 6)
	d := reviewStatusRetryBase << shift
	if d <= 0 || d > reviewStatusRetryMax {
		return reviewStatusRetryMax
	}
	return d
}

// reportStatus sends the Bee's executor readiness and quota windows to Hive
// when they change or every reviewStatusInterval, including when every
// executor is currently unavailable so administrators can see why.
func (w *reviewWorker) reportStatus(ctx context.Context) {
	if ctx.Err() != nil || !w.isEnabled() {
		return
	}
	device := w.device()
	if device.Hive == "" || device.Credential == "" {
		return
	}
	target := device.Hive + "\x00" + device.Credential
	now := time.Now()
	w.mu.Lock()
	if w.statusTarget != target {
		w.resetStatusCacheLocked()
		w.statusTarget = target
	}
	nextAttempt := w.statusNextAttempt
	lastAt := w.statusReportedAt
	lastDigest := w.statusDigest
	w.mu.Unlock()
	if now.Before(nextAttempt) {
		return
	}
	report := w.statusReport()
	digestCopy := report
	digestCopy.ObservedAt = time.Time{}
	digestCopy.Executors = slices.Clone(report.Executors)
	for i := range digestCopy.Executors {
		digestCopy.Executors[i].ObservedAt = nil
	}
	rawDigest, err := json.Marshal(digestCopy)
	if err != nil {
		return
	}
	digest := string(rawDigest)
	if digest == lastDigest && !lastAt.IsZero() && now.Sub(lastAt) < reviewStatusInterval {
		return
	}
	err = callState(ctx, w.client, device, "/api/bee/agent-review/status", http.MethodPut, report, nil)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return
		}
		attemptAt := time.Now()
		var failure *apiFailure
		if errors.As(err, &failure) && (failure.Status == http.StatusNotFound || failure.Status == http.StatusMethodNotAllowed) {
			w.mu.Lock()
			if w.statusTarget == target {
				w.statusNextAttempt = attemptAt.Add(reviewStatusUnsupportedCooldown)
				w.statusFailures = 0
			}
			w.mu.Unlock()
			return
		}
		w.mu.Lock()
		if w.statusTarget == target {
			w.statusFailures++
			w.statusNextAttempt = attemptAt.Add(reviewStatusBackoff(w.statusFailures))
		}
		w.mu.Unlock()
		slog.Debug("review status not reported", "module", "review", "error", err.Error())
		return
	}
	w.mu.Lock()
	if w.statusTarget == target {
		w.statusReportedAt = time.Now()
		w.statusDigest = digest
		w.statusNextAttempt = time.Time{}
		w.statusFailures = 0
	}
	w.mu.Unlock()
}
