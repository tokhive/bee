package bee

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"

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
	// Checked before Hive forgets anything, so a typo changes nothing.
	haveEgress := true
	if _, err := os.Lstat(*egressPath); errors.Is(err, os.ErrNotExist) && !egressExplicit {
		haveEgress = false
	} else if err != nil {
		return err
	}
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
	account, err := readPlatformAccount(ctx, state, *platform)
	if err != nil {
		return err
	}
	// What goes on this machine, so all of it is described before asking.
	inEgress := false
	if haveEgress {
		if inEgress, err = egressSupplies(ctx, *egressPath, *platform); err != nil {
			return err
		}
	}
	var records []accountRecord
	desktop := *egressPath == defaultEgressPath(*configPath)
	if desktop {
		if records, err = platformRecords(*configPath, *platform); err != nil {
			return err
		}
	}
	held := account.AccountFingerprint != "" || account.PendingFingerprint != ""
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
		if !inEgress && len(records) == 0 {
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
	}
	if held {
		if err := removePlatformAccount(ctx, httpClient(), state, *platform); err != nil {
			if errors.Is(err, errAccountRemovalUnsupported) {
				return errors.New("this Hive cannot release accounts yet; nothing was changed")
			}
			return fmt.Errorf("Hive did not confirm the removal, so nothing was changed: %w", err)
		}
		fmt.Fprintln(out, released)
	}
	if inEgress {
		if err := removeEgressSource(ctx, *egressPath, *platform); err != nil {
			return fmt.Errorf("could not remove %s from %s; remove it by hand before the next bee run, or Bee registers the account again: %w", *platform, *egressPath, err)
		}
		if _, err := os.Lstat(*egressPath); errors.Is(err, os.ErrNotExist) {
			// It was the last thing the file supplied, so the file went.
			fmt.Fprintf(out, "Removed %s; it was the last thing %s supplied, so the file was removed and Bee has nothing left to supply. Run bee setup to choose accounts again.\n", *platform, *egressPath)
		} else {
			fmt.Fprintf(out, "Removed %s from %s. Start Bee again to keep supplying the other accounts.\n", *platform, *egressPath)
		}
	}
	// The desktop app keeps its accounts beside the default egress.json.
	if len(records) > 0 {
		if err := forgetDesktopRecords(*configPath, *platform); err != nil {
			return fmt.Errorf("could not remove the %s account from the desktop app's list in %s: %w", *platform, accountsPath(*configPath), err)
		}
		fmt.Fprintf(out, "Removed the %s account from the desktop app's list.\n", *platform)
	}
	return nil
}

// egressSupplies reports whether the egress file supplies platform's
// subscription account. It reads the file as bee run does, so a file Bee
// would refuse fails here, before Hive is asked to forget anything.
func egressSupplies(ctx context.Context, path, platform string) (bool, error) {
	cfg, err := readEgress(ctx, path)
	if err != nil {
		return false, err
	}
	return cfg.configures(map[string]string{"openai": "codex", "claude": "claude", beewire.GooglePlatform: "antigravity"}[platform]), nil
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
