package bee

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/tokhive/bee/beewire"
)

// removeAccountCommand is bee remove-account: it stops supplying a
// platform's account and has Hive forget it, which releases the account's
// ownership so that another Provider, or another Bee of the same Provider,
// may register it. Pausing or disconnecting a Bee does not release an
// account; before this command only the desktop app could.
//
// A running Bee keeps the account source it started with and would register
// the account again as soon as Hive forgot it, so the command refuses while
// the device configuration is in use, like bee login. It removes the
// platform from the egress configuration as well, so the next bee run does
// not register it again either, and drops it from the desktop app's
// accounts.json beside that file. Sign-ins stay where they are, except a
// copy the desktop app kept for the account: the official Codex and Claude
// Code logins are not Bee's, and the Antigravity sign-in can be supplied
// again with bee setup.
func removeAccountCommand(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("bee remove-account", flag.ContinueOnError)
	flags.SetOutput(out)
	configPath := flags.String("config", "", "device configuration file")
	egressPath := flags.String("egress-config", "", "egress configuration file to remove the platform from (default: egress.json beside the device configuration)")
	platform := flags.String("platform", "", "supply platform: openai, claude or google")
	yes := flags.Bool("yes", false, "remove without asking")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("bee remove-account takes no arguments, got %q; use --platform", flags.Arg(0))
	}
	if !supplyPlatform(*platform) {
		return errors.New("--platform must specify openai, claude or google")
	}
	if *configPath == "" {
		*configPath = defaultConfigPath()
		if *configPath == "" {
			return errors.New("failed to locate user configuration directory; use --config")
		}
	}
	// Only the default egress.json may be absent: a missing explicit path is
	// a typo, and the real file would make the next bee run register the
	// account again.
	egressExplicit := *egressPath != ""
	if !egressExplicit {
		*egressPath = defaultEgressPath(*configPath)
	}
	unlock, err := lockDevice(*configPath)
	if err != nil {
		return err
	}
	defer unlock()
	state, err := readState(*configPath)
	if err != nil {
		return err
	}
	if state.Credential == "" {
		return errors.New("not paired; run bee login first")
	}
	if state.Hive, err = hiveOrigin(state.Hive); err != nil {
		return err
	}
	read := func() (accountRemoval, error) {
		return readAccountRemoval(ctx, state, *configPath, *egressPath, *platform, !egressExplicit)
	}
	removal, err := read()
	if err != nil {
		return err
	}
	account, inEgress, records, held := removal.account, removal.inEgress, removal.records, removal.held()
	var released string
	switch {
	case account.Status == "account_in_use" && account.AccountFingerprint != "":
		// Hive still holds the account this device confirmed before it
		// signed in to one another Provider registered: forgetting the
		// device's account releases the confirmed one.
		confirmed, other := shortFingerprint(account.AccountFingerprint), shortFingerprint(account.PendingFingerprint)
		if account.Released {
			// The account signed in now is one an administrator released
			// from this Provider, so no other Provider need hold it.
			fmt.Fprintf(out, "Hive holds this device's %s account %s for you; an administrator released the account signed in now, %s, from you.\n", *platform, confirmed, other)
			fmt.Fprintf(out, "Removing it stops supplying from this machine and releases %s: any Provider may then register it.\n", confirmed)
			released = fmt.Sprintf("Hive released the %s account %s.", *platform, confirmed)
			break
		}
		fmt.Fprintf(out, "Hive holds this device's %s account %s for you; the account signed in now, %s, is registered to another Provider.\n", *platform, confirmed, other)
		fmt.Fprintf(out, "Removing it stops supplying from this machine and releases %s: any Provider may then register it. %s stays with the other Provider.\n", confirmed, other)
		released = fmt.Sprintf("Hive released the %s account %s; %s stays registered to the other Provider.", *platform, confirmed, other)
	case account.Status == "account_in_use" && account.Released:
		// An administrator released the account from this Provider; the
		// release bars it from registering the account again.
		fmt.Fprintf(out, "An administrator released this device's %s account %s from you. Removing it here stops this Bee from trying to supply it.\n", *platform, shortFingerprint(account.PendingFingerprint))
		released = fmt.Sprintf("Hive forgot this device's %s account.", *platform)
	case account.Status == "account_in_use":
		// The account this device tried to register belongs to another
		// Provider: forgetting it here leaves that ownership as it is.
		fmt.Fprintf(out, "This device's %s account %s is registered to another Provider. Removing it here stops this Bee from trying to supply it, but does not release it: only that Provider can, in its own Bee or on the Devices page of the TokHive console.\n", *platform, shortFingerprint(account.PendingFingerprint))
		released = fmt.Sprintf("Hive forgot this device's %s account; it stays registered to the other Provider.", *platform)
	case held:
		fmt.Fprintf(out, "Hive holds this device's %s account %s for you.\n", *platform, heldFingerprint(account.AccountFingerprint, account.PendingFingerprint))
		if inEgress {
			fmt.Fprintln(out, "Removing it stops supplying it from this machine and releases it: any Provider may then register it, and this Bee supplies it again only after bee setup.")
		} else {
			fmt.Fprintln(out, "Removing it releases it: any Provider may then register it.")
		}
		released = fmt.Sprintf("Hive released the %s account.", *platform)
	default:
		fmt.Fprintf(out, "Hive holds no %s account for this device.\n", *platform)
		if removal.nothing() {
			fmt.Fprintf(out, "Nothing supplies %s on this machine either; nothing was changed.\n", *platform)
			return nil
		}
		fmt.Fprintf(out, "Removing it stops supplying %s from this machine.\n", *platform)
	}
	if inEgress {
		fmt.Fprintf(out, "%s is removed from %s.\n", *platform, *egressPath)
	} else if held {
		// The Bee that registered it may run with another egress file; left
		// there, the account is registered again at its next start.
		fmt.Fprintf(out, "%s has no %s entry. If Bee runs with another egress file, pass it with --egress-config, or Bee registers the account again when it starts.\n", *egressPath, *platform)
	}
	if len(records) > 0 {
		fmt.Fprintln(out, "The account is removed from the desktop app's list.")
		if slices.ContainsFunc(records, ownsDirectory) {
			fmt.Fprintln(out, "The sign-in the desktop app imported or signed in for it is deleted, and cannot be restored.")
		}
	}
	if !*yes {
		ok, err := confirmRemoval(out)
		if err != nil {
			return err
		}
		if !ok {
			fmt.Fprintln(out, "Nothing was changed.")
			return nil
		}
		// The menu can change the egress file while this waits for the
		// answer, as that needs no device lock.
		now, err := read()
		if err != nil {
			return err
		}
		if !now.sameAs(removal) {
			return errors.New("the account or what supplies it here changed while waiting for the answer, so nothing was changed; run the command again to see how it stands now")
		}
	}
	if held {
		if err := removal.release(ctx); err != nil {
			if errors.Is(err, errAccountRemovalUnsupported) {
				return errors.New("this Hive cannot release accounts yet; nothing was changed")
			}
			if errors.Is(err, errReleaseUnknown) {
				return fmt.Errorf("nothing was changed on this machine; run this command again before starting Bee, or Bee may register the account again: %w", err)
			}
			return fmt.Errorf("Hive did not confirm the removal, so nothing was changed: %w", err)
		}
		fmt.Fprintln(out, released)
		if added, err := removal.suppliedSince(ctx); err != nil {
			return fmt.Errorf("could not check that %s still does not supply %s; make sure of it before starting Bee, or Bee registers the account again: %w", *egressPath, *platform, err)
		} else if added {
			return fmt.Errorf("%s started supplying %s meanwhile; run this command again before starting Bee, or Bee registers the account again", *egressPath, *platform)
		}
	}
	if inEgress {
		if err := removal.stopSupply(); err != nil {
			return fmt.Errorf("could not remove %s from %s; remove it by hand before the next bee run, or Bee registers the account again: %w", *platform, *egressPath, err)
		}
		if _, err := os.Lstat(*egressPath); errors.Is(err, os.ErrNotExist) {
			// It was the last thing the file supplied, so the file went.
			fmt.Fprintf(out, "Removed %s; it was the last thing %s supplied, so the file was removed and Bee has nothing left to supply. Run bee setup to choose accounts again.\n", *platform, *egressPath)
		} else {
			fmt.Fprintf(out, "Removed %s from %s. Start Bee again to keep supplying the other accounts.\n", *platform, *egressPath)
		}
	}
	if len(records) > 0 {
		if err := removal.forgetRecords(); err != nil {
			return fmt.Errorf("could not remove the %s account from the desktop app's list in %s: %w", *platform, accountsPath(*configPath), err)
		}
		fmt.Fprintf(out, "Removed the %s account from the desktop app's list.\n", *platform)
	}
	return nil
}

// accountRemoval is what removing a platform's account takes away: the
// account Hive holds for this device, the platform's entry in the egress
// file, and its records in the desktop app's list. bee remove-account and
// the management menu both describe it, ask, then carry it out in that
// order: release, stopSupply, forgetRecords.
type accountRemoval struct {
	state                            localState
	configPath, egressPath, platform string
	account                          beewire.PlatformAccount
	inEgress                         bool
	// source is the platform's entry in the egress file, as compact JSON.
	source  string
	records []accountRecord
}

// readAccountRemoval reads all of it, so that it can be described before
// asking and a file Bee cannot read fails before Hive forgets anything. A
// missing egress file supplies nothing if mayBeMissing, else it is an error;
// one that cannot be looked at always is, as it may still name the account.
func readAccountRemoval(ctx context.Context, state localState, configPath, egressPath, platform string, mayBeMissing bool) (accountRemoval, error) {
	r := accountRemoval{state: state, configPath: configPath, egressPath: egressPath, platform: platform}
	_, err := os.Lstat(egressPath)
	haveEgress := err == nil
	if err != nil && !(mayBeMissing && errors.Is(err, os.ErrNotExist)) {
		return r, err
	}
	if r.account, err = readPlatformAccount(ctx, state, platform); err != nil {
		return r, err
	}
	if haveEgress {
		if r.source, err = egressSource(ctx, egressPath, platform); err != nil {
			return r, err
		}
		r.inEgress = r.source != ""
	}
	// The desktop app keeps its accounts beside the default egress.json.
	if egressPath == defaultEgressPath(configPath) {
		if r.records, err = platformRecords(configPath, platform); err != nil {
			return r, err
		}
	}
	return r, nil
}

// held reports whether Hive holds an account for this device.
func (r accountRemoval) held() bool {
	return r.account.AccountFingerprint != "" || r.account.PendingFingerprint != ""
}

// nothing reports whether there is nothing to remove, in Hive or here.
func (r accountRemoval) nothing() bool {
	return !r.held() && !r.inEgress && len(r.records) == 0
}

// sameAs reports whether r removes what other does, with the same effect, so
// that a confirmation of other holds for r. The rest of the account's status
// is left out: it changes by itself as Bee stops.
func (r accountRemoval) sameAs(other accountRemoval) bool {
	inUse := func(a beewire.PlatformAccount) bool { return a.Status == "account_in_use" }
	return r.account.AccountFingerprint == other.account.AccountFingerprint &&
		r.account.PendingFingerprint == other.account.PendingFingerprint &&
		inUse(r.account) == inUse(other.account) &&
		r.account.Released == other.account.Released &&
		r.source == other.source &&
		slices.EqualFunc(r.records, other.records, func(a, b accountRecord) bool {
			return a.ID == b.ID && ownsDirectory(a) == ownsDirectory(b)
		})
}

// errReleaseUnknown is a release Hive did not clearly answer, and that
// asking for it again did not settle.
var errReleaseUnknown = errors.New("whether Hive released the account is unknown")

// release has Hive forget the account. Without a clear answer, such as a
// connection lost after Hive acted, it asks again: Hive takes one removal of
// an account at a time, and removing one it no longer holds succeeds. Any
// other answer to that, a refusal included, says nothing of the first one:
// an account Hive no longer holds was released, but one it still holds may
// yet be, and a Bee supplying it then would register it again.
func (r accountRemoval) release(ctx context.Context) error {
	unclear := func(err error) bool {
		if err == nil || errors.Is(err, errAccountRemovalUnsupported) {
			return false
		}
		failure, ok := errors.AsType[*apiFailure](err)
		return !ok || failure.Status >= http.StatusInternalServerError
	}
	err := removePlatformAccount(ctx, httpClient(), r.state, r.platform)
	if !unclear(err) {
		return err
	}
	if removePlatformAccount(ctx, httpClient(), r.state, r.platform) == nil {
		return nil
	}
	var now accountRemoval
	var asked error
	if now.account, asked = readPlatformAccount(ctx, r.state, r.platform); asked == nil && !now.held() {
		return nil
	}
	return fmt.Errorf("%w: %w", errReleaseUnknown, err)
}

// suppliedSince reports whether the egress file supplies the platform now
// though it did not when r was read. Another menu can add it at any time, as
// that needs no device lock, and Bee would register a released account from it.
func (r accountRemoval) suppliedSince(ctx context.Context) (bool, error) {
	if r.inEgress {
		return false, nil
	}
	if _, err := os.Lstat(r.egressPath); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	source, err := egressSource(ctx, r.egressPath, r.platform)
	return source != "", err
}

// errSourceReplaced is a platform's entry in the egress file that is no
// longer the one whose removal was confirmed.
var errSourceReplaced = errors.New("the supply file's entry was replaced meanwhile, so it was kept")

// stopSupply removes the platform from the egress file, unless its entry is
// no longer the one r describes: another menu can replace it at any time.
func (r accountRemoval) stopSupply() error {
	return removeEgressSourceVerified(r.egressPath, r.platform, func(fields map[string]json.RawMessage) error {
		source, err := sourceIn(fields, r.platform)
		if err == nil && source != "" && source != r.source {
			err = errSourceReplaced
		}
		return err
	})
}

// forgetRecords drops the platform from the desktop app's list.
func (r accountRemoval) forgetRecords() error {
	return forgetDesktopRecords(r.configPath, r.platform)
}

// egressSource is the egress file's entry for platform's subscription
// account as compact JSON, empty when the file does not supply it. It reads
// the file as bee run does, so a file Bee would refuse fails here, before
// Hive is asked to forget anything.
func egressSource(ctx context.Context, path, platform string) (string, error) {
	cfg, err := readEgress(ctx, path)
	if err != nil || !cfg.configures(platformField(platform)) {
		return "", err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return "", err
	}
	source, err := sourceIn(fields, platform)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return source, nil
}

// sourceIn is platform's entry in an egress file's fields as compact JSON,
// empty when there is none. Bee reads field names in any case, but edits only
// its own spelling, so another one is an error: it would stay behind.
func sourceIn(fields map[string]json.RawMessage, platform string) (string, error) {
	name := platformField(platform)
	for field := range fields {
		if field != name && strings.EqualFold(field, name) {
			return "", fmt.Errorf("%q is another spelling of %q, which Bee cannot remove; correct it first", field, name)
		}
	}
	raw, ok := fields[name]
	if !ok || string(raw) == "null" {
		return "", nil
	}
	var source bytes.Buffer
	if err := json.Compact(&source, raw); err != nil {
		return "", err
	}
	return source.String(), nil
}

// platformRecords are platform's records in the desktop app's accounts.json.
func platformRecords(configPath, platform string) ([]accountRecord, error) {
	records, err := readAccounts(configPath)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(records, func(a accountRecord) bool { return a.Platform != platform }), nil
}

// forgetDesktopRecords drops platform's records from accounts.json, as the
// desktop app does when it removes an account; otherwise the app would go on
// listing the account and refuse a new one for the platform. A sign-in copy
// Bee kept for such a record goes too, since nothing reaches it once the
// record is gone; official client sign-ins stay.
func forgetDesktopRecords(configPath, platform string) error {
	records, err := readAccounts(configPath)
	if err != nil {
		return err
	}
	var kept, removed []accountRecord
	for _, record := range records {
		if record.Platform == platform {
			removed = append(removed, record)
		} else {
			kept = append(kept, record)
		}
	}
	if len(removed) == 0 {
		return nil
	}
	if kept == nil {
		kept = []accountRecord{}
	}
	if err := writeAccounts(configPath, kept); err != nil {
		return err
	}
	for _, record := range removed {
		if ownsDirectory(record) {
			if err := os.RemoveAll(importDirectory(configPath, record.ID)); err != nil {
				slog.Warn("imported credential copy not removed", "module", "accounts", "error", err.Error())
			}
		}
	}
	return nil
}

// heldFingerprint names an account by the start of its fingerprint: the
// confirmed one, else the one waiting for confirmation.
func heldFingerprint(confirmed, pending string) string {
	if confirmed != "" {
		return shortFingerprint(confirmed)
	}
	return shortFingerprint(pending) + " (waiting for confirmation)"
}

// confirmRemoval asks before an account is released. Without a terminal to
// ask in, the caller must pass --yes.
func confirmRemoval(out io.Writer) (bool, error) {
	return confirmAnswer(out, "Remove it? [y/N]: ", "pass --yes to remove the account")
}
