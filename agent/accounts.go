package bee

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/tokhive/bee/beewire"
)

// accountStateLabels names each account state a provider can be in, for
// `bee account-status` and `bee confirm-account`.
var accountStateLabels = map[string]string{
	"not_configured":         "no registered account",
	"ready":                  "authorization synchronized",
	"source_unavailable":     "waiting for official authorization recovery or synchronization",
	"confirmation_required":  "account changed; awaiting explicit confirmation",
	"account_in_use":         "account registered to another Provider; use a different account, or ask that Provider to release it (in its Bee, or on the Devices page of the TokHive console while its Bee is offline)",
	"authorization_rejected": "authorization rejected by upstream; waiting for an official client update",
}

// accountReleasedLabel replaces the account_in_use label when an
// administrator's release of the account from this Provider, not another
// Provider, is what bars it.
const accountReleasedLabel = "an administrator released this account from you, which bars you from registering it again; use a different account, or email hello@tokhive.ai if you think the release was a mistake"

// accountStateLabel names account's state as accountStateLabels does, and for
// an account another Provider holds, says who holds it; ok is false for a
// state this build does not know.
func accountStateLabel(account beewire.PlatformAccount) (string, bool) {
	if account.Status == "account_in_use" {
		if account.Released {
			return accountReleasedLabel, true
		}
		if account.Holder != nil {
			return accountStateLabels["account_in_use"] + ". " + account.Holder.Describe(), true
		}
	}
	label, ok := accountStateLabels[account.Status]
	return label, ok
}

// reportReadiness states, once per connection, whether a platform takes new
// work and if not why, in the words bee doctor uses.
//
// Otherwise the log says nothing about a platform until its account state
// changes, and the states a provider is most likely to be stuck in — no
// registered account, a plan the market has no limit for, a pause they forgot
// — produce no change message at all. A provider then sees a connected Bee,
// no errors, and no dispatch, with nothing in the log accounting for it.
//
// It runs after the platform's first synchronization, so that Hive already
// holds this connection's authorization and the report is not a stale
// "no authorization" from the moment before.
func reportReadiness(ctx context.Context, state localState, platform string, out io.Writer) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var report doctorReport
	checkPlatform(ctx, &report, state, platform, true)
	if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	account := ""
	ready := true
	for _, c := range report.Checks {
		switch {
		case c.Status == "fail":
			ready = false
			attrs := []any{"platform", platform, "code", c.Code, "fix", c.Fix}
			if c.Admin {
				attrs = append(attrs, "owner", "administrator")
			}
			notify(out, slog.LevelWarn, "ready", platform+" not taking new work: "+c.Detail, attrs...)
		case c.Name == "account":
			account = c.Detail
		}
	}
	if ready {
		notify(out, slog.LevelInfo, "ready", platform+" ready: taking new work", "platform", platform, "account", account)
	}
	// What Hive holds for the platform has just settled. The desktop app read
	// it when the account was added, before the synchronization finished, and
	// would otherwise show that earlier answer until its next scheduled read.
	runStatusFrom(ctx).publish(controlEvent{Name: "supply", Data: map[string]string{"platform": platform}})
}

// confirmAccount is bee confirm-account: it accepts the account Hive is
// waiting to have confirmed, named by its full fingerprint so that a provider
// confirms the account they checked and not whatever is pending by then.
func confirmAccount(ctx context.Context, state localState, platform, fingerprint string, out io.Writer) error {
	account, err := readPlatformAccount(ctx, state, platform)
	if err != nil {
		return err
	}
	if account.Status == "account_in_use" {
		label, _ := accountStateLabel(account)
		return errors.New(label)
	}
	fingerprint = strings.ToLower(fingerprint)
	decoded, err := hex.DecodeString(fingerprint)
	if err != nil || len(decoded) != 32 {
		return errors.New("--account-fingerprint must specify the full account fingerprint to confirm; bee account-status --platform " + platform + " shows it")
	}
	if account.PendingFingerprint != fingerprint || account.ConfirmationID == "" || account.Status != "confirmation_required" {
		if account.AccountFingerprint == fingerprint && account.PendingFingerprint == "" {
			fmt.Fprintln(out, "account already confirmed")
		} else {
			return errors.New("pending account changed or expired; run bee account-status again")
		}
	} else {
		account, err = submitAccountConfirmation(ctx, state, platform, fingerprint, account.ConfirmationID)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, "Hive confirmed the account switch; waiting for the running Bee to synchronize authorization; manual pause state is preserved")
	}
	label, ok := accountStateLabel(account)
	if !ok {
		return errors.New("Hive returned an unknown account state")
	}
	fmt.Fprintf(out, "Platform: %s\nAccount state: %s\nConfirmed account fingerprint: %s\nAccount generation: %d\n", platform, label, account.AccountFingerprint, account.Generation)
	if account.PendingFingerprint != "" {
		fmt.Fprintf(out, "Pending account fingerprint: %s\n", account.PendingFingerprint)
	}
	return nil
}

func readPlatformAccount(ctx context.Context, state localState, p string) (beewire.PlatformAccount, error) {
	var account beewire.PlatformAccount
	if e := callState(ctx, httpClient(), state, "/api/bee/platforms/"+p+"/account", "GET", nil, &account); e != nil {
		return account, e
	}
	if account.Platform != p {
		return account, fmt.Errorf("Hive account platform=%q; expected %q", account.Platform, p)
	}
	return account, nil
}

// errAccountRemovalUnsupported is a Hive too old to forget an account: it
// answers the removal with 405, as it knows the path only for reading.
var errAccountRemovalUnsupported = errors.New("Hive does not support removing accounts")

// removePlatformAccount asks Hive to forget the account this Bee shares on
// platform and release its ownership, so anyone may register it again.
// Removing an account Hive no longer holds succeeds.
func removePlatformAccount(ctx context.Context, client *http.Client, state localState, platform string) error {
	err := callState(ctx, client, state, "/api/bee/platforms/"+platform+"/account", "DELETE", nil, nil)
	if failure, ok := errors.AsType[*apiFailure](err); ok && failure.Status == http.StatusMethodNotAllowed {
		return errAccountRemovalUnsupported
	}
	return err
}

func submitAccountConfirmation(ctx context.Context, state localState, platform, fingerprint, confirmationID string) (beewire.PlatformAccount, error) {
	var account beewire.PlatformAccount
	input := map[string]string{"account_fingerprint": fingerprint, "confirmation_id": confirmationID}
	if err := callState(ctx, httpClient(), state, "/api/bee/platforms/"+platform+"/account/confirm", "POST", input, &account); err != nil {
		return account, fmt.Errorf("account confirmation result unconfirmed; query account status again: %w", err)
	}
	if account.Platform != platform || account.AccountFingerprint != fingerprint {
		return account, fmt.Errorf("unexpected Hive account confirmation result: platform=%q fingerprint=%q; expected platform=%q and the displayed fingerprint; query again", account.Platform, account.AccountFingerprint, platform)
	}
	return account, nil
}
