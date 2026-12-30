package bee

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/tokhive/bee/beewire"
)

// accountSourceFlags are the options that point bee account-status at an
// official sign-in somewhere other than where Bee would look by itself.
type accountSourceFlags struct {
	codexHome   string
	codexStore  string
	claudeDir   *string
	claudeStore string
}

// accountReport is one platform's part of bee account-status: the account
// signed in on this machine beside the one Hive holds for this device.
type accountReport struct {
	Platform string `json:"platform"`
	// Where says where the local sign-in was read from.
	Where string         `json:"where,omitempty"`
	Local map[string]any `json:"local,omitempty"`
	// LocalError is why the local sign-in could not be read.
	LocalError *reportError     `json:"local_error,omitempty"`
	Hive       *hiveAccountView `json:"hive,omitempty"`
	HiveError  *reportError     `json:"hive_error,omitempty"`
	// Match compares the two: confirmed, pending, other, unregistered or
	// unknown (no local fingerprint to compare).
	Match string `json:"match,omitempty"`
	// EgressError is why egress.json could not be read, in which case the
	// sign-in was looked for where Bee would look by default and may not be
	// the one bee run uses.
	EgressError *reportError `json:"egress_error,omitempty"`
	// onlineFailed is an online check the provider asked for that did not
	// complete.
	onlineFailed bool
	// configArg is the --config option to repeat in a suggested command.
	configArg string
}

type hiveAccountView struct {
	Hive               string `json:"hive"`
	Status             string `json:"status"`
	State              string `json:"state"`
	AccountFingerprint string `json:"account_fingerprint,omitempty"`
	PendingFingerprint string `json:"pending_fingerprint,omitempty"`
	Generation         int64  `json:"generation"`
	// Holder is who holds the account, when another Provider does.
	Holder *beewire.AccountHolder `json:"holder,omitempty"`
	// Released is whether an administrator's release bars the account.
	Released bool `json:"released,omitempty"`
}

type reportError struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
	Fix     string `json:"fix,omitempty"`
	// Link is the address the upstream gave for acting on the problem,
	// such as Google's page to verify the account.
	Link string `json:"link,omitempty"`
}

func newReportError(err error) *reportError {
	if code, summary, fix, ok := Coded(err); ok {
		return &reportError{Code: code, Message: summary, Fix: fix, Link: CodedLink(err)}
	}
	return &reportError{Message: err.Error()}
}

// accountStatusCommand is bee account-status. It replaces codex-status,
// claude-status and antigravity-status, which each showed one platform's
// local sign-in, and the old account-status, which showed only what Hive
// held: a provider asking "which account is Bee supplying?" needs both side
// by side to see whether they are the same.
func accountStatusCommand(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("bee account-status", flag.ContinueOnError)
	flags.SetOutput(out)
	configPath := flags.String("config", "", "device configuration file")
	platform := flags.String("platform", "", "openai, claude or google (default: every platform in egress.json)")
	verify := flags.Bool("verify", false, "also confirm the signed-in account with the upstream service (needed to compare a Claude account with Hive)")
	capabilities := flags.Bool("capabilities", false, "also read the account's models and quota windows from the upstream service")
	asJSON := flags.Bool("json", false, "print the report as JSON")
	var sources accountSourceFlags
	flags.StringVar(&sources.codexHome, "codex-home", "", "official Codex directory (default: from egress.json, else $CODEX_HOME, else ~/.codex)")
	flags.StringVar(&sources.codexStore, "codex-store", "", "Codex credential store: file, keyring or auto (default: from egress.json, else detected)")
	flags.Func("claude-config-dir", "Claude Code configuration directory (default: from egress.json, else the one Claude Code uses); empty selects Claude Code's default", func(value string) error {
		sources.claudeDir = &value
		return nil
	})
	flags.StringVar(&sources.claudeStore, "claude-store", "", "Claude Code credential store: keychain (macOS) or file (default: from egress.json, else the one Claude Code uses)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("bee account-status takes no arguments, got %q; use --platform", flags.Arg(0))
	}
	if *configPath == "" {
		*configPath = defaultConfigPath()
		if *configPath == "" {
			return errors.New("failed to locate user configuration directory; use --config")
		}
	}
	egress, egressProblem := readEgressIfPresent(ctx, defaultEgressPath(*configPath))
	if egress != nil {
		egress.useStateDirectory(filepath.Dir(*configPath))
	}
	var platforms []string
	switch {
	case *platform != "":
		if !supplyPlatform(*platform) {
			return errors.New("--platform must specify openai, claude or google")
		}
		platforms = []string{*platform}
	case egress != nil && len(configuredPlatforms(egress)) > 0:
		platforms = configuredPlatforms(egress)
	case egressProblem != nil:
		return fmt.Errorf("egress.json could not be read, so Bee does not know which accounts you supply: %v; fix it, or name one with --platform openai, claude or google", egressProblem)
	default:
		return errors.New("no account is configured in egress.json; name one with --platform openai, claude or google")
	}
	// Bee's requests to OpenAI and Anthropic leave through the configured
	// proxy, as they do while bee run supplies the account, so a check shows
	// the upstream the same address.
	var proxy http.RoundTripper
	if egress != nil && egress.ConnectProxy != "" {
		if address, err := localConnectProxy(egress.ConnectProxy); err == nil {
			proxy = officialTransport(address)
		}
	}
	configArg := ""
	if *configPath != defaultConfigPath() {
		configArg = " --config " + shellWord(*configPath)
	}

	state, pairingErr := pairedState(*configPath)
	reports := make([]accountReport, 0, len(platforms))
	for _, p := range platforms {
		report := accountReport{Platform: p, configArg: configArg}
		if egressProblem != nil {
			report.EgressError = newReportError(egressProblem)
		}
		readLocalAccount(ctx, &report, *configPath, egress, egressProblem, sources, *verify, *capabilities, proxy)
		if pairingErr != nil {
			report.HiveError = newReportError(pairingErr)
		} else if account, err := readPlatformAccount(ctx, state, p); err != nil {
			report.HiveError = newReportError(hiveProblem(err))
		} else {
			label, ok := accountStateLabel(account)
			if !ok {
				label = "unknown account state " + account.Status
			}
			report.Hive = &hiveAccountView{Hive: state.Hive, Status: account.Status, State: label, AccountFingerprint: account.AccountFingerprint, PendingFingerprint: account.PendingFingerprint, Generation: account.Generation, Holder: account.Holder, Released: account.Released}
		}
		report.Match = accountMatch(report)
		reports = append(reports, report)
	}

	if *asJSON {
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		var err error
		if *platform != "" {
			err = encoder.Encode(reports[0])
		} else {
			err = encoder.Encode(reports)
		}
		if err != nil {
			return err
		}
	} else {
		if egressProblem != nil {
			fmt.Fprintf(out, "Note: egress.json could not be read (%v); looking for sign-ins where Bee would by default.\n\n", egressProblem)
		}
		for i, report := range reports {
			if i > 0 {
				fmt.Fprintln(out)
			}
			printAccountReport(out, report)
		}
	}
	// The exit status follows what Hive answered, as the command always has,
	// and any online check the provider asked for. A local sign-in that cannot
	// be read is what the report is for, not a failure of the command.
	for _, report := range reports {
		switch {
		case report.HiveError != nil:
			return fmt.Errorf("%s: Hive could not be asked: %s", report.Platform, report.HiveError.Message)
		case report.onlineFailed:
			return fmt.Errorf("%s: the upstream check did not complete: %s", report.Platform, report.LocalError.Message)
		}
	}
	return nil
}

// readEgressIfPresent reads the egress configuration bee setup wrote, nil
// without error when there is none.
func readEgressIfPresent(ctx context.Context, path string) (*egressConfig, error) {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return readEgress(ctx, path)
}

// pairedState reads the device configuration and checks that it holds a
// completed pairing, as every command that talks to Hive needs.
func pairedState(configPath string) (localState, error) {
	state, err := readState(configPath)
	if err != nil {
		return state, err
	}
	if state.Credential == "" || state.Identity == nil {
		return state, fail("BEE-DEVICE-NOT-PAIRED", configPath)
	}
	origin, err := hiveOrigin(state.Hive)
	if err != nil || len(state.Credential) != 47 || !strings.HasPrefix(state.Credential, "bee_") {
		return state, fail("BEE-DEVICE-CONFIG", "invalid Hive address or device credential")
	}
	state.Hive = origin
	return state, nil
}

// readLocalAccount fills in the sign-in on this machine for report.Platform,
// read from where bee run would read it: the egress configuration's source,
// unless a flag names another. What can be read here stays in the report when
// an online check then fails, which is when a provider most needs it.
func readLocalAccount(ctx context.Context, report *accountReport, configPath string, egress *egressConfig, egressProblem error, flags accountSourceFlags, verify, capabilities bool, proxy http.RoundTripper) {
	checkFailed := func(err error) {
		report.LocalError = newReportError(err)
		report.onlineFailed = true
	}
	// goOnline says whether to send the access token upstream for a check.
	// Without a readable egress.json Bee can't tell which proxy bee run
	// would use, and the upstream must not see another address.
	goOnline := func() bool {
		switch {
		case !verify && !capabilities:
			return false
		case egressProblem != nil:
			checkFailed(errors.New("not sent: egress.json could not be read, so Bee can't tell which connect_proxy bee run uses; fix egress.json and run this again"))
			return false
		}
		return true
	}
	switch report.Platform {
	case "openai":
		source := codexAccountSource(egress, flags)
		// Through the configured proxy too, as the client those requests
		// name; with none, the source's requests take that client's direct
		// transport themselves.
		if egress != nil && egress.ConnectProxy != "" {
			if address, err := localConnectProxy(egress.ConnectProxy); err == nil {
				source.transport = codexCLITransport(address)
			}
		}
		report.Where = fmt.Sprintf("Codex sign-in in %s (%s)", source.Home, source.Store)
		local, err := readCodexStatus(ctx, source, false)
		if err != nil {
			report.LocalError = newReportError(err)
			return
		}
		report.Local = local
		if !goOnline() {
			return
		}
		// Codex has no identity query of its own: the account is in the
		// sign-in, and reading its models and limits is how its access
		// token is checked with OpenAI.
		checked, err := readCodexStatus(ctx, source, true)
		if err != nil {
			checkFailed(err)
			return
		}
		if err := codexCheckProblem(checked); err != nil {
			checkFailed(err)
			return
		}
		local["validation"] = "openai_capabilities_read"
		if capabilities {
			local["capabilities"] = checked["capabilities"]
		}
	case "claude":
		store, err := claudeAccountStore(egress, flags)
		if err != nil {
			report.LocalError = newReportError(err)
			return
		}
		report.Where = "Claude Code sign-in in " + store.where
		local, err := readClaudeStatus(ctx, store.kind, store.read, false, proxy)
		if err != nil {
			report.LocalError = newReportError(err)
			return
		}
		report.Local = local
		if !goOnline() {
			return
		}
		verified, err := readClaudeStatus(ctx, store.kind, store.read, true, proxy)
		if err != nil {
			checkFailed(err)
			return
		}
		report.Local = verified
		if capabilities {
			snapshot, err := readClaudeCapabilities(ctx, store.read, proxy)
			if err != nil {
				checkFailed(err)
				return
			}
			verified["capabilities"] = snapshot
		}
	case beewire.GooglePlatform:
		directory := filepath.Dir(configPath)
		if egress != nil && egress.Antigravity != nil && egress.Antigravity.directory != "" {
			directory = egress.Antigravity.directory
		}
		store := antigravityStoreIn(directory)
		report.Where = "Antigravity sign-in kept by Bee in " + store.path
		local, err := readAntigravityStatus(ctx, store, false, nil)
		if err != nil {
			report.LocalError = newReportError(err)
			return
		}
		report.Local = local
		if !goOnline() {
			return
		}
		// Through the egress configuration's proxy, as for the others.
		transport := antigravityTransport(ctx, directory)
		verified, err := readAntigravityStatus(ctx, store, true, transport)
		if err != nil {
			checkFailed(err)
			return
		}
		report.Local = verified
		if capabilities {
			snapshot, err := readAntigravityCapabilities(ctx, store, transport)
			if err != nil {
				checkFailed(err)
				return
			}
			verified["capabilities"] = snapshot
		}
	}
}

// codexCheckProblem is why a Codex models-and-limits query did not check the
// access token, nil when it did. A rate-limited query answers without
// failing, but it has not reached the account either.
func codexCheckProblem(checked map[string]any) error {
	if reason, ok := checked["capabilities_unknown_reason"].(string); ok {
		return fmt.Errorf("OpenAI did not answer the check: %s", reason)
	}
	snapshot, _ := checked["capabilities"].(beewire.Capabilities)
	if snapshot.Status == "ready" {
		return nil
	}
	detail := "OpenAI answered " + snapshot.Status
	if snapshot.Status == "" {
		detail = "OpenAI gave no answer"
	}
	if snapshot.RetryAt != nil {
		detail += ", try again after " + snapshot.RetryAt.Local().Format("2006-01-02 15:04:05")
	}
	return errors.New("the OpenAI check did not complete: " + detail)
}

// codexAccountSource is the Codex sign-in bee run reads: the egress
// configuration's, else the one bee setup would find.
func codexAccountSource(egress *egressConfig, flags accountSourceFlags) codexSource {
	var source codexSource
	if egress != nil && egress.Codex != nil {
		source = codexSource{Home: egress.Codex.Home, Store: egress.Codex.Store, KeyringBackend: egress.Codex.KeyringBackend}
	}
	if flags.codexHome != "" {
		source.Home = flags.codexHome
	}
	if source.Home == "" {
		source.Home = os.Getenv("CODEX_HOME")
	}
	if source.Home == "" {
		if home, err := os.UserHomeDir(); err == nil {
			source.Home = filepath.Join(home, ".codex")
		}
	}
	if flags.codexStore != "" {
		source.Store = flags.codexStore
	}
	if source.Store == "" {
		// As bee setup decides: the official client keeps its sign-in in
		// auth.json unless it uses the system keyring, which Bee reads
		// directly only on macOS.
		source.Store = "file"
		if _, err := os.Stat(filepath.Join(source.Home, "auth.json")); errors.Is(err, os.ErrNotExist) && runtime.GOOS == "darwin" {
			source.Store = "keyring"
		}
	}
	if source.KeyringBackend == "" {
		source.KeyringBackend = "direct"
	}
	return source
}

// claudeAccountStore is the Claude Code store bee run reads: the egress
// configuration's, else the one Claude Code itself uses.
func claudeAccountStore(egress *egressConfig, flags accountSourceFlags) (claudeStore, error) {
	kind := defaultClaudeStore()
	var directory *string
	if egress != nil && egress.Claude != nil {
		if egress.Claude.Store != "" {
			kind = egress.Claude.Store
		}
		directory = egress.Claude.ConfigDir
	}
	if flags.claudeStore != "" {
		kind = flags.claudeStore
	}
	if flags.claudeDir != nil {
		directory = flags.claudeDir
	}
	return resolveClaudeStore(kind, directory)
}

// accountMatch says whether the account signed in here is the one Hive has
// confirmed, the one it is waiting to have confirmed, or neither.
func accountMatch(report accountReport) string {
	if report.Local == nil || report.Hive == nil {
		return ""
	}
	fingerprint, _ := report.Local["account_fingerprint"].(string)
	switch {
	case fingerprint == "":
		return "unknown"
	case report.Hive.PendingFingerprint != "" && fingerprint == report.Hive.PendingFingerprint:
		return "pending"
	case report.Hive.AccountFingerprint != "" && fingerprint == report.Hive.AccountFingerprint:
		return "confirmed"
	case report.Hive.AccountFingerprint == "" && report.Hive.PendingFingerprint == "":
		return "unregistered"
	}
	return "other"
}

var localStatusLabels = map[string]string{
	"available":               "available",
	"expired":                 "access token expired",
	"missing_inference_scope": "missing the inference permission; sign in to Claude Code again",
	"sign_in_rejected":        "no longer accepted by Google; run bee antigravity-login again",
}

var localValidationLabels = map[string]string{
	"local_structure_only":      "read locally only; add --verify to check it with the upstream service, or --capabilities to also check it can take work",
	"openai_capabilities_read":  "checked with OpenAI",
	"official_profile_verified": "confirmed with Anthropic",
	"google_account_verified":   "confirmed with Google",
}

func printAccountReport(out io.Writer, report accountReport) {
	fmt.Fprintf(out, "%s\n", report.Platform)
	row := func(label, value string) {
		if value != "" {
			fmt.Fprintf(out, "  %-13s %s\n", label+":", value)
		}
	}
	fmt.Fprintln(out, " This machine")
	row("Sign-in", report.Where)
	if report.Local != nil {
		value := func(key string) string {
			if v, ok := report.Local[key]; ok && v != nil {
				return fmt.Sprint(v)
			}
			return ""
		}
		status := value("status")
		if label, ok := localStatusLabels[status]; ok {
			status = label
		}
		if status == "access token expired" && report.Platform != "claude" {
			status += " (Hive renews it while bee run is connected)"
		}
		row("State", status)
		row("Account", value("email"))
		row("Plan", value("plan"))
		row("Fingerprint", value("account_fingerprint"))
		row("Expires", value("expires_at"))
		validation := value("validation")
		if label, ok := localValidationLabels[validation]; ok {
			validation = label
		}
		row("Checked", validation)
		if snapshot, ok := report.Local["capabilities"].(beewire.Capabilities); ok {
			printCapabilities(row, out, snapshot)
		}
	}
	switch {
	case report.LocalError != nil && report.onlineFailed:
		row("Check failed", formatReportError(report.LocalError))
	case report.LocalError != nil:
		row("Problem", formatReportError(report.LocalError))
	}
	fmt.Fprintln(out, " Hive")
	switch {
	case report.HiveError != nil:
		row("Problem", formatReportError(report.HiveError))
	case report.Hive != nil:
		row("Hive", report.Hive.Hive)
		row("State", report.Hive.State)
		row("Confirmed", report.Hive.AccountFingerprint)
		row("Pending", report.Hive.PendingFingerprint)
		if report.Hive.Generation > 0 {
			row("Generation", fmt.Sprint(report.Hive.Generation))
		}
	}
	if next := accountNextStep(report); next != "" {
		fmt.Fprintf(out, " %s\n", next)
	}
}

func printCapabilities(row func(string, string), out io.Writer, snapshot beewire.Capabilities) {
	row("Upstream", snapshot.Status)
	row("Models", strings.Join(snapshot.Models, ", "))
	for _, window := range snapshot.Windows {
		used := "unknown"
		if window.UsedPercent != nil {
			used = fmt.Sprintf("%d%%", *window.UsedPercent)
		}
		scope := window.Scope
		if scope == "" {
			scope = "all models"
		}
		row("Quota", fmt.Sprintf("%s, %s window, %s used, resets %s", scope, formatWindow(window.Seconds), used, window.ResetAt.Local().Format("2006-01-02 15:04")))
	}
}

func formatWindow(seconds int) string {
	switch {
	case seconds > 0 && seconds%86400 == 0:
		return fmt.Sprintf("%dd", seconds/86400)
	case seconds > 0 && seconds%3600 == 0:
		return fmt.Sprintf("%dh", seconds/3600)
	}
	return fmt.Sprintf("%ds", seconds)
}

func formatReportError(e *reportError) string {
	// A coded message already starts with its code.
	text := e.Message
	// The address is what the person acts on, so it is shown on its own
	// line, where it can be copied whole.
	if e.Link != "" {
		text += "\n                Link: " + e.Link
	}
	if e.Fix != "" {
		text += "\n                Fix: " + e.Fix
	}
	return text
}

// accountNextStep is the one thing to do about the two accounts disagreeing,
// empty when they agree or there is nothing to compare.
func accountNextStep(report accountReport) string {
	if report.Hive == nil {
		return ""
	}
	if report.Hive.Status == "account_in_use" && report.Hive.Released {
		return "! An administrator released this account from you, so you cannot register it again. Sign in to the official client with another account, or email hello@tokhive.ai if you think the release was a mistake."
	}
	if report.Hive.Status == "account_in_use" {
		holder := ""
		if report.Hive.Holder != nil {
			holder = " " + report.Hive.Holder.Describe()
		}
		return "! Another Provider supplies this account." + holder + " Sign in to the official client with an account no other Provider supplies, or have that Provider release it: in its Bee (`bee remove-account --platform " + report.Platform + "`), or, while its Bee is offline, on the Devices page of the TokHive console."
	}
	// Hive accepts the pending account only while it waits for confirmation.
	waiting := report.Hive.Status == "confirmation_required" && report.Hive.PendingFingerprint != ""
	confirm := "bee confirm-account --platform " + report.Platform + report.configArg + " --account-fingerprint " + report.Hive.PendingFingerprint
	switch report.Match {
	case "confirmed":
		return "✓ The account signed in here is the one Hive has confirmed."
	case "pending":
		if waiting {
			return "! This machine is signed in to the account waiting for confirmation. To supply it, run:\n     " + confirm
		}
	case "other":
		return "! This machine is signed in to an account Hive has not seen. A running Bee reports it on its next synchronization, and Hive then asks you to confirm the switch."
	case "unregistered":
		return "Hive holds no account for " + report.Platform + " yet; a running Bee registers this one (check with bee status)."
	case "unknown":
		// The check that would have named the account failed, so neither
		// another --verify nor a confirmation would go on anything.
		if report.onlineFailed {
			return "! The check did not say which account is signed in here. Fix the problem above and run this again."
		}
		if waiting {
			return "! Hive is waiting for you to confirm another account. Add --verify to check it is the one signed in here, then run:\n     " + confirm
		}
		return "Add --verify to check that the account signed in here is the one Hive has confirmed."
	}
	return ""
}

// shellWord quotes value for a POSIX shell when it needs it, so a printed
// command can be pasted as it is.
func shellWord(value string) string {
	if value != "" && strings.IndexFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+:@%", r))
	}) < 0 {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
