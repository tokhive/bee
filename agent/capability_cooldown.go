package bee

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

var (
	cooldownStoreLocksMu sync.Mutex
	cooldownStoreLocks   = map[string]*sync.Mutex{}
)

func (s cooldownStore) lockFile() func() {
	if s.path == "" {
		return func() {}
	}
	cooldownStoreLocksMu.Lock()
	mu := cooldownStoreLocks[s.path]
	if mu == nil {
		mu = &sync.Mutex{}
		cooldownStoreLocks[s.path] = mu
	}
	cooldownStoreLocksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// A capability cooldown is the one piece of Bee's runtime state that must
// outlive the process. retryAt keeps Bee off a quota endpoint that has just
// refused it, and that endpoint rate-limits hard enough that spending a query
// on it needlessly can keep the refusal alive. Held only in memory, the
// backoff was defeated by exactly the action a person takes when they see an
// account reported as rate limited: restarting the agent. Every restart spent
// a fresh query on an endpoint that had asked to be left alone.
//
// This is a cache, not configuration: it lives beside the device file rather
// than inside it, so losing it costs one early query and nothing else, and so
// an older agent reading a directory a newer one wrote is unaffected. Both
// operations are best effort for the same reason — a cooldown that cannot be
// stored is a missed optimisation, never a failure to report.
type cooldownStore struct{ path string }

// cooldownStoreIn is the cooldown file of a Bee configuration directory. The
// running Bee and a command checking the same account share it, so neither
// queries an endpoint that asked the other to wait. No directory keeps no
// cooldown.
func cooldownStoreIn(directory string) cooldownStore {
	if directory == "" {
		return cooldownStore{}
	}
	return cooldownStore{path: filepath.Join(directory, "capability-cooldown.json")}
}

// entry records which account a cooldown belongs to. An account change already
// clears the in-memory backoff, and a stored one must not outlive its account
// either.
type entry struct {
	Fingerprint string    `json:"fingerprint"`
	RetryAt     time.Time `json:"retry_at"`
}

func (s cooldownStore) read() map[string]entry {
	stored := map[string]entry{}
	if s.path == "" {
		return stored
	}
	raw, err := os.ReadFile(s.path)
	if err != nil || len(raw) > 65536 || json.Unmarshal(raw, &stored) != nil {
		return map[string]entry{}
	}
	return stored
}

func cooldownEntryKey(platform, fingerprint string) string {
	if fingerprint == "" {
		return platform
	}
	return platform + "\x00" + fingerprint
}

// load returns a stored cooldown for this account, or the zero time.
//
// The ceiling is beewire's: it rejects a rate_limited report reaching further
// than an hour ahead, so a file carrying a further time — a clock that moved,
// or a hand-edited value — would otherwise park the account behind reports
// Hive discards. Clamping keeps a bad file merely unhelpful.
func (s cooldownStore) load(platform, fingerprint string, now time.Time) time.Time {
	all := s.read()
	stored, ok := all[cooldownEntryKey(platform, fingerprint)]
	if !ok {
		if legacy, lok := all[platform]; lok && legacy.Fingerprint == fingerprint {
			stored, ok = legacy, true
		}
	}
	if !ok || stored.Fingerprint != fingerprint || !stored.RetryAt.After(now) {
		return time.Time{}
	}
	if ceiling := now.Add(time.Hour); stored.RetryAt.After(ceiling) {
		return ceiling
	}
	return stored.RetryAt
}

// save records a cooldown, or forgets one when at is zero. Entries are keyed
// by (platform, fingerprint) so distinct accounts on the same platform (for
// example, supply and headless review on separate stores) never overwrite each
// other's active Retry-After.
func (s cooldownStore) save(platform, fingerprint string, at time.Time) {
	if s.path == "" {
		return
	}
	unlock := s.lockFile()
	defer unlock()
	stored := s.read()
	key := cooldownEntryKey(platform, fingerprint)
	if at.IsZero() {
		changed := false
		if _, ok := stored[key]; ok {
			delete(stored, key)
			changed = true
		}
		if legacy, ok := stored[platform]; ok && legacy.Fingerprint == fingerprint {
			delete(stored, platform)
			changed = true
		}
		if !changed {
			return
		}
	} else {
		stored[key] = entry{Fingerprint: fingerprint, RetryAt: at}
		if legacy, ok := stored[platform]; ok && legacy.Fingerprint == fingerprint {
			delete(stored, platform)
		}
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return
	}
	file, err := os.CreateTemp(filepath.Dir(s.path), ".cooldown-*")
	if err != nil {
		return
	}
	defer os.Remove(file.Name())
	if err = file.Chmod(0600); err == nil {
		_, err = file.Write(raw)
	}
	if closeErr := file.Close(); err != nil || closeErr != nil {
		return
	}
	_ = os.Rename(file.Name(), s.path)
}
