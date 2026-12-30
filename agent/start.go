package bee

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tokhive/bee/beewire"
)

const usage = `Bee supplies your AI subscriptions to a TokHive market.

Interactive management:
  bee                       open the numbered management menu in a terminal

Get started (run it again any time to start Bee):
  bee start [--hive URL]     pair this machine, choose the accounts to supply, and run

Everyday:
  bee status                 what Bee is connected to and whether each account takes work
  bee pause --platform P     stop taking new work for openai, claude or google
  bee resume --platform P    take new work again
  bee review on|off|status   take PR review tasks with your Claude Code or agy sign-in (separate from supply)
  bee doctor                 check everything and explain what to fix
  bee version                show this build
  bee update [--check]       install the newest release in place of this program
                             (--version vX.Y.Z installs that release instead)

The steps bee start runs for you:
  bee login [--hive URL]     pair this machine with your Hive account
  bee setup                  find the subscriptions signed in here and choose which to supply
  bee run                    stay connected and serve work

Google (Antigravity) has no official sign-in on this machine to read, so Bee keeps its own:
  bee antigravity-login      sign in to the Google account to supply; Bee adds it to the
                             accounts it supplies (bee start offers it on a first run)

Official API keys (Zhipu GLM, Kimi, DeepSeek, OpenAI API):
  bee api-key list           the keys this device supplies and whether each takes work
  bee api-key add --kind K   add a key: zhipu_api, zhipu_coding, kimi_coding, kimi_api, deepseek_api or openai_api
  bee api-key models --kind K [--models ID,...]   show or choose the models to supply
  bee api-key remove --id ID stop supplying a key and have Hive forget it

More:
  bee supply-status --platform P       why Hive is or is not sending work to an account
  bee account-status [--platform P]    the account signed in here beside the one Hive knows,
                                       and any change waiting (--verify, --capabilities: ask upstream)
  bee confirm-account --platform P --account-fingerprint FP
  bee remove-account --platform P      stop supplying an account and release it in Hive,
                                       so another Provider or Bee can register it

Device commands take --config PATH to use another device configuration.
help, version and update do not read device configuration.
Run bee <command> -h for its options.
`

// start takes a provider from nothing to supplying without editing any file:
// it pairs this machine when it is not paired, writes the egress
// configuration when there is none, then runs. Each step is skipped once
// done, so the same command is also how Bee is started afterwards.
func start(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("bee start", flag.ContinueOnError)
	flags.SetOutput(out)
	configPath := flags.String("config", "", "device configuration file")
	origin := flags.String("hive", "", "Hive address, needed only the first time (default "+DefaultHive+")")
	name := flags.String("name", "", "device name shown in Hive (default: this machine's host name)")
	yes := flags.Bool("yes", false, "supply every account found without asking")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	if *configPath == "" {
		*configPath = defaultConfigPath()
		if *configPath == "" {
			return errors.New("failed to locate user configuration directory; use --config")
		}
	}
	state, err := readState(*configPath)
	if err != nil {
		return err
	}
	*origin = hiveInput(*origin)
	if *origin != "" && state.Hive != "" {
		want, err := hiveOrigin(*origin)
		if err != nil {
			return err
		}
		if want != state.Hive {
			return fmt.Errorf("this machine is paired with %s; use a separate --config path for another Hive", state.Hive)
		}
	}

	if state.Identity == nil {
		hive := *origin
		if hive == "" {
			hive = state.Hive
		}
		if hive == "" {
			hive = DefaultHive
		}
		fmt.Fprint(out, "\nStep 1 of 3: pair this machine with Hive\n\n")
		login := []string{"login", "--config", *configPath, "--hive", hive}
		if *name != "" {
			login = append(login, "--name", *name)
		}
		if err := run(ctx, login, out); err != nil {
			return err
		}
	}

	if _, err := os.Lstat(defaultEgressPath(*configPath)); errors.Is(err, os.ErrNotExist) {
		fmt.Fprint(out, "\nStep 2 of 3: choose the subscriptions to supply\n\n")
		setupArgs := []string{"--config", *configPath}
		if *yes {
			setupArgs = append(setupArgs, "--yes")
		}
		if err := setupWith(ctx, setupArgs, out, false); err != nil {
			return err
		}
	}

	fmt.Fprint(out, "\nStep 3 of 3: supplying. Keep this running; Ctrl-C stops Bee, and bee start starts it again.\n\n")
	return run(ctx, []string{"run", "--config", *configPath}, out)
}

// status shows on one screen what this Bee is and whether each account it
// supplies is taking work.
func status(ctx context.Context, client *http.Client, configPath string, state localState, out io.Writer) error {
	var identity beewire.Identity
	if err := callState(ctx, client, state, "/api/bee/identity", "GET", nil, &identity); err != nil {
		return err
	}
	fmt.Fprintf(out, "Bee:     %s\n", versionLine())
	fmt.Fprintf(out, "Hive:    %s\n", state.Hive)
	fmt.Fprintf(out, "Device:  %s, paired to %s\n", identity.Name, identity.OwnerEmail)

	egressPath := defaultEgressPath(configPath)
	if !fileExists(egressPath) {
		fmt.Fprintln(out, "Supply:  nothing chosen yet; run bee start or bee setup")
		return nil
	}
	cfg, err := readEgress(ctx, egressPath)
	if err != nil {
		code, summary, _, _ := Coded(err)
		fmt.Fprintf(out, "Supply:  %s cannot be used: %s [%s]; run bee doctor\n", egressPath, summary, code)
		return nil
	}
	platforms := configuredPlatforms(cfg)
	names := append([]string(nil), platforms...)
	for _, source := range cfg.officialAPIs() {
		if !slices.Contains(names, source.spec().name) {
			names = append(names, source.spec().name)
		}
	}
	if keys := cfg.openaiAPIKeys(); len(keys) > 1 {
		i := slices.Index(names, openaiAPI.name)
		names[i] += fmt.Sprintf(" (%d keys)", len(keys))
	}
	fmt.Fprintf(out, "Supply:  %s (%s)\n", strings.Join(names, ", "), filepath.Base(egressPath))
	for _, platform := range platforms {
		var supply beewire.PlatformSupply
		if err := callState(ctx, client, state, "/api/bee/platforms/"+platform+"?reason_detail=1", "GET", nil, &supply); err != nil {
			fmt.Fprintf(out, "  %-10s state unknown: %v\n", platform, err)
			continue
		}
		if supply.Platform == "" {
			supply.Platform = platform
		}
		printSupplyStatus(out, platform, supply, beewire.SupplyStatusOf(supply, nil, time.Now()))
		if platform == "openai" {
			printCodexAccount(ctx, cfg, out)
		}
	}
	for _, source := range cfg.officialAPIs() {
		officialAPIStatus(ctx, client, state, source, out)
	}
	return nil
}

// printCodexAccount names the ChatGPT account this Bee supplies, as the
// Codex sign-in states it, so the Provider can tell which account Hive holds
// for them. The fingerprint is the one Hive records for the account. An
// expired sign-in still names its account.
func printCodexAccount(ctx context.Context, cfg *egressConfig, out io.Writer) {
	indent := strings.Repeat(" ", 13)
	credential, err := codexAccountSource(cfg, accountSourceFlags{}).readForMaintenance(ctx)
	if err != nil {
		fmt.Fprintf(out, "%sAccount: unknown: %v\n", indent, err)
		return
	}
	email := credential.email
	if email == "" {
		email = "email not in the sign-in"
	}
	fmt.Fprintf(out, "%sAccount: %s, plan %s\n", indent, email, credential.Plan)
	fmt.Fprintf(out, "%sAccount fingerprint: %s\n", indent, credential.metadata().AccountFingerprint)
}

// printSupplyStatus prints a platform's one status, what it means and, when
// there is something to do, the steps and where they are explained in full.
// What the upstream asked of the account's owner is printed too when another
// status comes first.
func printSupplyStatus(out io.Writer, platform string, supply beewire.PlatformSupply, s beewire.SupplyStatus) {
	summary := s.Summary
	if s.Until != nil {
		summary += " Resets " + s.Until.Local().Format("Jan 2 15:04") + "."
	}
	fmt.Fprintf(out, "  %-10s %s: %s\n", platform, s.Label, summary)
	indent := strings.Repeat(" ", 13)
	if notice := beewire.NoticeBehind(supply, s); notice != "" {
		where := beewire.AccountStatusDocsURL + "#unverified"
		if supply.Notice.URL != "" {
			where = supply.Notice.URL
		}
		fmt.Fprintf(out, "%s%s See %s\n", indent, notice, where)
	}
	if s.URL != "" {
		fmt.Fprintf(out, "%sLink: %s\n", indent, s.URL)
	}
	for i, step := range s.Steps {
		fmt.Fprintf(out, "%s%d. %s\n", indent, i+1, step)
	}
	if len(s.Steps) > 0 {
		fmt.Fprintf(out, "%sMore: %s\n", indent, s.DocsURL())
	}
}

// officialReasonLabels says why an official key takes no new work, and what
// the Provider can do about it. Only a Kimi Code key is held to its quota, so
// only it gets ReasonQuotaUnknown.
var officialReasonLabels = map[string]string{
	beewire.ReasonManuallyPaused:      "paused in the console",
	beewire.ReasonBanned:              "banned by administrator",
	beewire.ReasonOffline:             "no running Bee is carrying this key",
	beewire.ReasonRateLimited:         "upstream rate limit cooldown active",
	beewire.ReasonPlanNotConfigured:   "Hive has not set how much this plan may supply; contact its administrator",
	beewire.ReasonQuotaUnknown:        "the plan's quota has not been read lately; Bee reads it every minute",
	beewire.ReasonQuotaExhausted:      "a quota window of the plan is spent",
	beewire.ReasonAPIKeyNotRegistered: "key not registered yet; bee run registers it",
	beewire.ReasonAPIKeyUnverified:    "the key's model listing has not been read; check the key and the connection to the vendor",
	beewire.ReasonAPIKeyNoModels:      "none of the selected models is on the key's listing and sold by Hive",
	beewire.ReasonAPIKeyInvalid:       "key rejected by the vendor; replace it, or fix the account, then re-enable it: bee api-key resume --id ID",
	beewire.ReasonAPIKeyOutOfCredit:   "out of credit; top up, then re-enable it: bee api-key resume --id ID (bee api-key list shows the id)",
}

// officialAPIStatus prints whether Hive sends work to an official key this
// Bee contributes, and which models it serves.
func officialAPIStatus(ctx context.Context, client *http.Client, state localState, source *officialAPISource, out io.Writer) {
	p := source.spec()
	key, keyErr := source.key()
	if source.multi {
		where := source.KeyFile
		if keyErr == nil {
			where += " (fingerprint " + fingerprint(key)[:12] + "…)"
		}
		fmt.Fprintf(out, "  %-10s key %s\n", p.name, where)
	}
	// Hive answers for the key named, among the OpenAI API keys it holds for
	// the Provider; a Hive that holds one answers for that one.
	path := p.statusPath
	if keyErr == nil && p == &openaiAPI {
		path += "?key_fingerprint=" + fingerprint(key)
	}
	var supply beewire.OfficialAPISupply
	if err := callState(ctx, client, state, path, "GET", nil, &supply); err != nil {
		var failure *apiFailure
		if errors.As(err, &failure) && (failure.Status == http.StatusNotFound || failure.Status == http.StatusMethodNotAllowed) {
			fmt.Fprintf(out, "  %-10s state unknown: this Hive does not report official API keys; see the console's Bee Device page\n", p.name)
		} else {
			fmt.Fprintf(out, "  %-10s state unknown: %v\n", p.name, err)
		}
		return
	}
	if supply.Platform != p.name {
		fmt.Fprintf(out, "  %-10s state unknown: Hive answered for %q\n", p.name, supply.Platform)
		return
	}
	var reasons []string
	// The key file was readable when the configuration was read; a key Hive
	// does not hold yet is one bee run has not registered.
	if keyErr == nil && supply.KeyFingerprint != "" && supply.KeyFingerprint != fingerprint(key) {
		if source.multi {
			// Only a Hive that takes one OpenAI API key from a Provider
			// answers for another key than the one asked about.
			reasons = append(reasons, "this Hive holds another of your OpenAI API keys and takes one per Provider; this key is not supplied")
		} else {
			reasons = append(reasons, "Hive holds a different key; bee run registers this one when it next synchronizes")
		}
	}
	for _, reason := range supply.Reasons {
		label, ok := officialReasonLabels[reason]
		if !ok {
			label = reason
		}
		if (reason == beewire.ReasonRateLimited || reason == beewire.ReasonQuotaExhausted) && supply.BlockedUntil != nil {
			label += " until " + clockOrDate(*supply.BlockedUntil)
		}
		reasons = append(reasons, label)
	}
	if len(reasons) == 0 && supply.Ready {
		fmt.Fprintf(out, "  %-10s taking new work: %s\n", p.name, strings.Join(supply.Models, ", "))
	} else {
		fmt.Fprintf(out, "  %-10s not taking work: %s\n", p.name, strings.Join(reasons, "; "))
	}
	if len(supply.UnsoldModels) > 0 {
		fmt.Fprintf(out, "  %-10s not sold by Hive: %s\n", "", strings.Join(supply.UnsoldModels, ", "))
	}
	if len(supply.DeniedModels) > 0 {
		fmt.Fprintf(out, "  %-10s refused by the vendor: %s\n", "", strings.Join(supply.DeniedModels, ", "))
	}
}

// clockOrDate is the time of day at, with its date when that is another day:
// a monthly quota may reset weeks from now.
func clockOrDate(at time.Time) string {
	at = at.Local()
	if at.Format(time.DateOnly) == time.Now().Format(time.DateOnly) {
		return at.Format("15:04")
	}
	return at.Format("2006-01-02 15:04")
}

func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
