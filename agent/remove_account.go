package bee

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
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
	switch {
	case account.Status == "account_in_use" && account.AccountFingerprint != "":
		// Hive still holds the account this device confirmed before it
		// signed in to one another Provider registered: forgetting the
		// device's account releases the confirmed one.
		confirmed, other := shortFingerprint(account.AccountFingerprint), shortFingerprint(account.PendingFingerprint)
		fmt.Fprintf(out, "Hive holds this device's %s account %s for you; the account signed in now, %s, is registered to another Provider.\n", *platform, confirmed, other)
		fmt.Fprintf(out, "Removing it stops supplying from this machine and releases %s: any Provider may then register it. %s stays with the other Provider.\n", confirmed, other)
		if done, err := forgetAccount(ctx, out, *yes, state, *platform); err != nil || !done {
			return err
		}
		fmt.Fprintf(out, "Hive released the %s account %s; %s stays registered to the other Provider.\n", *platform, confirmed, other)
	case account.Status == "account_in_use":
		// The account this device tried to register belongs to another
		// Provider: forgetting it here leaves that ownership as it is.
		fmt.Fprintf(out, "This device's %s account %s is registered to another Provider. Removing it here stops this Bee from trying to supply it, but does not release it: only that Provider can, with bee remove-account on its own Bee.\n", *platform, shortFingerprint(account.PendingFingerprint))
		if done, err := forgetAccount(ctx, out, *yes, state, *platform); err != nil || !done {
			return err
		}
		fmt.Fprintf(out, "Hive forgot this device's %s account; it stays registered to the other Provider.\n", *platform)
	case account.AccountFingerprint != "" || account.PendingFingerprint != "":
		fmt.Fprintf(out, "Hive holds this device's %s account %s for you.\n", *platform, heldFingerprint(account.AccountFingerprint, account.PendingFingerprint))
		fmt.Fprintln(out, "Removing it stops supplying it from this machine and releases it: any Provider may then register it, and this Bee supplies it again only after bee setup.")
		if done, err := forgetAccount(ctx, out, *yes, state, *platform); err != nil || !done {
			return err
		}
		fmt.Fprintf(out, "Hive released the %s account.\n", *platform)
	default:
		fmt.Fprintf(out, "Hive holds no %s account for this device.\n", *platform)
	}
	if haveEgress {
		if err := removeEgressSource(ctx, *egressPath, *platform); err != nil {
			return fmt.Errorf("could not remove %s from %s; remove it by hand before the next bee run, or Bee registers the account again: %w", *platform, *egressPath, err)
		}
		fmt.Fprintf(out, "Removed %s from %s. Start Bee again to keep supplying the other accounts.\n", *platform, *egressPath)
	}
	// The desktop app keeps its accounts beside the default egress.json.
	if *egressPath == defaultEgressPath(*configPath) {
		removed, err := forgetDesktopRecords(*configPath, *platform)
		if err != nil {
			return fmt.Errorf("could not remove the %s account from the desktop app's list in %s: %w", *platform, accountsPath(*configPath), err)
		}
		if removed > 0 {
			fmt.Fprintf(out, "Removed the %s account from the desktop app's list.\n", *platform)
		}
	}
	return nil
}

// forgetDesktopRecords drops platform's records from accounts.json, as the
// desktop app does when it removes an account; otherwise the app would go on
// listing the account and refuse a new one for the platform. A sign-in copy
// Bee kept for such a record goes too, since nothing reaches it once the
// record is gone; official client sign-ins stay. accounts.json is not
// created when it is absent.
func forgetDesktopRecords(configPath, platform string) (int, error) {
	records, err := readAccounts(configPath)
	if err != nil {
		return 0, err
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
		return 0, nil
	}
	if kept == nil {
		kept = []accountRecord{}
	}
	if err := writeAccounts(configPath, kept); err != nil {
		return 0, err
	}
	for _, record := range removed {
		if ownsDirectory(record) {
			if err := os.RemoveAll(importDirectory(configPath, record.ID)); err != nil {
				slog.Warn("imported credential copy not removed", "module", "accounts", "error", err.Error())
			}
		}
	}
	return len(removed), nil
}

// forgetAccount asks, unless yes, and has Hive forget the device's account
// for platform. It reports false when the Provider declined.
func forgetAccount(ctx context.Context, out io.Writer, yes bool, state localState, platform string) (bool, error) {
	if !yes {
		ok, err := confirmRemoval(out)
		if err != nil {
			return false, err
		}
		if !ok {
			fmt.Fprintln(out, "Nothing was changed.")
			return false, nil
		}
	}
	if err := removePlatformAccount(ctx, httpClient(), state, platform); err != nil {
		if errors.Is(err, errAccountRemovalUnsupported) {
			return false, errors.New("this Hive cannot release accounts yet; nothing was changed")
		}
		return false, fmt.Errorf("Hive did not confirm the removal, so nothing was changed: %w", err)
	}
	return true, nil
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
	if file, ok := setupInput.(*os.File); ok {
		if info, err := file.Stat(); err != nil || info.Mode()&os.ModeCharDevice == 0 {
			return false, errors.New("no terminal to confirm in; pass --yes to remove the account")
		}
	}
	fmt.Fprint(out, "Remove it? [y/N]: ")
	answer, err := bufio.NewReader(io.LimitReader(setupInput, 256)).ReadString('\n')
	if errors.Is(err, io.EOF) && strings.TrimSpace(answer) == "" {
		// /dev/null and closed pipes pass as terminals but never answer.
		return false, errors.New("no answer to confirm with; pass --yes to remove the account")
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes", nil
}
