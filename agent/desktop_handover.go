package bee

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
)

// What to do with an account when the device switches to another TokHive
// account. Hive keeps accounts per TokHive account while Bee keeps them per
// computer, so each one is released from the current TokHive account first:
// otherwise the new one finds it registered to another Provider, and an
// account removed there stays registered to the old one.
const (
	// handoverCarry keeps the sign-in here; the account registers with the
	// TokHive account the device belongs to once the pairing ends.
	handoverCarry = "carry"
	// handoverRemove removes the account as the account's own removal does.
	handoverRemove = "remove"
)

// handOver releases every account from the TokHive account the device
// belongs to, as choices say, before the device pairs with another one. It
// returns the accounts kept on this computer, which stay stopped until the
// pairing ends. If one cannot be released, none is kept released: the ones
// to keep are shared again and the error says which platform failed.
//
// Only a paired device can ask Hive; one that was replaced or revoked keeps
// its accounts as they are.
func (r *desktopRunner) handOver(ctx context.Context, choices map[string]string) ([]accountRecord, error) {
	if _, binding := r.status.device(); binding != bindingPaired {
		return nil, nil
	}
	r.accountsMu.Lock()
	defer r.accountsMu.Unlock()
	records, err := readAccounts(r.configPath)
	if err != nil {
		return nil, err
	}
	for _, record := range records {
		if choice := choices[record.ID]; choice != handoverCarry && choice != handoverRemove {
			return nil, refuse(http.StatusConflict, "accounts_unhandled", `say for every account whether to "carry" it to the new TokHive account or "remove" it`)
		}
	}
	var kept []accountRecord
	for _, record := range records {
		if err := r.release(ctx, record); err != nil {
			r.share(append(kept, record))
			problem := problemOf(err)
			return nil, refuse(http.StatusBadGateway, "release_unconfirmed", record.Platform+": "+problem.Message)
		}
		if choices[record.ID] == handoverRemove {
			if err := r.forget(ctx, record); err != nil {
				r.share(kept)
				return nil, err
			}
			continue
		}
		kept = append(kept, record)
		slog.Info("account released for a switch", "module", "accounts", "platform", record.Platform)
	}
	return kept, nil
}

// hiveAccount is an account Hive has registered for the device's TokHive
// account on a platform this computer has no account for: one removed here
// while the device belonged to another TokHive account, or whose files went.
type hiveAccount struct {
	Platform           string `json:"platform"`
	AccountFingerprint string `json:"account_fingerprint"`
	Status             string `json:"status"`
}

// hiveAccounts lists the accounts Hive holds that this computer does not.
func (r *desktopRunner) hiveAccounts(ctx context.Context) ([]hiveAccount, error) {
	found := []hiveAccount{}
	state, binding := r.status.device()
	if binding != bindingPaired {
		return found, nil
	}
	records := r.accounts()
	for _, platform := range supplyPlatforms {
		if slices.ContainsFunc(records, func(a accountRecord) bool { return a.Platform == platform }) {
			continue
		}
		account, err := readPlatformAccount(ctx, state, platform)
		if err != nil {
			return nil, refuse(http.StatusBadGateway, "hive_unavailable", err.Error())
		}
		if account.AccountFingerprint != "" {
			found = append(found, hiveAccount{Platform: platform, AccountFingerprint: account.AccountFingerprint, Status: account.Status})
		}
	}
	return found, nil
}

// releaseHiveAccount has Hive forget an account this computer does not
// have. A platform with an account here is refused: releasing it in Hive
// would leave the account here unable to share.
func (r *desktopRunner) releaseHiveAccount(ctx context.Context, platform string) error {
	if !supplyPlatform(platform) {
		return refuse(http.StatusNotFound, "unknown_platform", "platform must be openai, claude or google")
	}
	r.accountsMu.Lock()
	defer r.accountsMu.Unlock()
	if slices.ContainsFunc(r.accounts(), func(a accountRecord) bool { return a.Platform == platform }) {
		return refuse(http.StatusConflict, "platform_has_account", "this computer shares an account on this platform; remove it instead")
	}
	state, binding := r.status.device()
	if binding != bindingPaired {
		return refuse(http.StatusConflict, "not_paired", "this Bee is not paired with Hive")
	}
	if err := removePlatformAccount(ctx, r.client, state, platform); err != nil {
		return refuse(http.StatusBadGateway, "removal_unconfirmed", err.Error())
	}
	slog.Info("Hive account released", "module", "accounts", "platform", platform)
	r.status.publish(controlEvent{Name: "accounts", Data: map[string]string{"released": platform}})
	return nil
}
