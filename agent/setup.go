package bee

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/tokhive/bee/beewire"
)

// setupInput is where bee setup reads the provider's answers; tests replace it.
var setupInput io.Reader = os.Stdin

// claudeReader opens a Claude Code credential store; tests replace it
// so they never read the developer's own sign-in.
var claudeReader = func(store string, directory *string) func(context.Context) (claudeCredential, error) {
	return func(ctx context.Context) (claudeCredential, error) {
		source, err := resolveClaudeStore(store, directory)
		if err != nil {
			return claudeCredential{}, err
		}
		return source.read(ctx)
	}
}

// detectedAccount is an official sign-in bee setup found on this machine.
type detectedAccount struct {
	platform string
	summary  string
	problem  error
	codex    *codexSource
	claude   *claudeSource
	// antigravity is the sign-in Bee keeps itself for a Google account.
	antigravity *antigravitySource
}

func defaultEgressPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "egress.json")
}

func setup(ctx context.Context, args []string, out io.Writer) error {
	return setupWith(ctx, args, out, true)
}

// setupWith is bee setup; standalone says whether to tell the provider what
// to run next, which bee start does itself.
func setupWith(ctx context.Context, args []string, out io.Writer, standalone bool) error {
	ui, err := newInstallUI(out)
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet("bee setup", flag.ContinueOnError)
	flags.SetOutput(out)
	configPath := flags.String("config", "", "device configuration file")
	egressPath := flags.String("egress-config", "", "egress configuration to write (default: egress.json beside the device configuration)")
	platformList := flags.String("platform", "", "platforms to supply, comma separated: openai, claude, google (default: every account found)")
	codexHome := flags.String("codex-home", "", "official Codex directory (default: $CODEX_HOME, else ~/.codex)")
	var claudeDir *string
	flags.Func("claude-config-dir", "Claude Code configuration directory namespace (default: the one Claude Code uses); empty selects Claude Code's default", func(value string) error {
		claudeDir = &value
		return nil
	})
	var proxy *string
	flags.Func("connect-proxy", "local HTTP CONNECT proxy for upstream connections, http://127.0.0.1:PORT; empty removes it", func(value string) error {
		proxy = &value
		return nil
	})
	yes := flags.Bool("yes", false, "supply every selected account without asking")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	if *configPath == "" {
		directory, err := os.UserConfigDir()
		if err != nil {
			return errors.New("failed to locate user configuration directory; use --config")
		}
		*configPath = filepath.Join(directory, "tokhive", "bee.json")
	}
	if *egressPath == "" {
		*egressPath = defaultEgressPath(*configPath)
	}
	var wanted []string
	if *platformList != "" {
		for _, platform := range strings.Split(*platformList, ",") {
			platform = strings.TrimSpace(platform)
			if !supplyPlatform(platform) {
				return failf("BEE-SETUP-PLATFORM", "%q", platform)
			}
			if !slices.Contains(wanted, platform) {
				wanted = append(wanted, platform)
			}
		}
	}

	// Start from the existing configuration so a second run keeps the
	// provider's other settings, such as connect_proxy and claude.refresh.
	before, err := egressSnapshot(*egressPath)
	if err != nil {
		return err
	}
	existing, err := existingEgress(ctx, *egressPath)
	if err != nil {
		return err
	}
	if proxy != nil && *proxy != "" {
		if _, err := localConnectProxy(*proxy); err != nil {
			return fail("BEE-CONFIG-PROXY", "")
		}
	}

	fmt.Fprintln(out, ui.text("Looking for official sign-ins on this machine:", "正在查找本机的官方登录账号："))
	var detected []detectedAccount
	for _, platform := range supplyPlatforms {
		if wanted != nil && !slices.Contains(wanted, platform) {
			continue
		}
		var found detectedAccount
		switch platform {
		case "openai":
			found = detectCodex(ctx, *codexHome)
		case "claude":
			found = detectClaude(ctx, claudeDir, existing)
		default:
			found = detectAntigravity(filepath.Dir(*configPath), ui)
		}
		detected = append(detected, found)
		if found.problem != nil {
			_, summary, fix, _ := Coded(found.problem)
			fmt.Fprintf(out, ui.text("  %-7s not found: %s\n          fix: %s\n", "  %-7s 未找到：%s\n          修复建议：%s\n"), platform, summary, fix)
		} else {
			fmt.Fprintf(out, "  %-7s %s\n", platform, found.summary)
		}
	}

	reader := bufio.NewReader(setupInput)
	var chosen []detectedAccount
	var skipped []string
	for _, found := range detected {
		if found.problem != nil {
			if wanted != nil {
				// The provider asked for this platform by name; a silent
				// configuration without it would not be what they asked for.
				return found.problem
			}
			continue
		}
		if !*yes {
			consent := false
			for {
				fmt.Fprintf(out, ui.text("Supply this %s account to the market? [Y/n] ", "允许 Bee 使用此 %s 账号接单？[Y/n]: "), found.platform)
				answer, err := reader.ReadString('\n')
				if err != nil {
					return fail("BEE-SETUP-NO-ANSWER", err.Error())
				}
				switch strings.ToLower(strings.TrimSpace(answer)) {
				case "", "y", "yes":
					consent = true
				case "n", "no":
				default:
					fmt.Fprintln(out, ui.text("Please answer yes or no [Y/n].", "请输入 yes 或 no [Y/n]。"))
					continue
				}
				break
			}
			if !consent {
				skipped = append(skipped, found.platform)
				continue
			}
		}
		chosen = append(chosen, found)
	}
	if len(chosen) == 0 {
		return fail("BEE-SETUP-NOTHING", "")
	}

	cfg := buildEgress(chosen, existing, proxy)
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := replaceEgress(*egressPath, before, append(raw, '\n')); err != nil {
		if _, _, _, coded := Coded(err); coded {
			return err
		}
		return fail("BEE-SETUP-WRITE", err.Error())
	}
	// What setup writes must be what bee run accepts.
	if _, err := readEgress(ctx, *egressPath); err != nil {
		return err
	}
	var names []string
	for _, found := range chosen {
		names = append(names, found.platform)
	}
	ui.status(out, "✓", "32", fmt.Sprintf("Wrote %s supplying %s.", *egressPath, strings.Join(names, " and ")), fmt.Sprintf("供给配置已保存：%s", *egressPath))
	// A line of its own, indented like Skipped and Kept below, in plain and
	// terminal output alike.
	fmt.Fprint(out, ui.text("", fmt.Sprintf("  供给：%s\n", strings.Join(names, "、"))))
	if len(skipped) > 0 {
		fmt.Fprintf(out, ui.text("  Skipped: %s\n", "  跳过：%s\n"), strings.Join(skipped, ", "))
	}
	if kept := keptSources(existing); len(kept) > 0 {
		fmt.Fprintf(out, ui.text("  Kept as configured: %s\n", "  保持原样：%s\n"), strings.Join(kept, ", "))
	}
	if !standalone || ui.installer {
		return nil
	}
	run := "bee run"
	if *configPath != defaultConfigPath() {
		run += " --config " + *configPath
	}
	if *egressPath != defaultEgressPath(*configPath) {
		run += " --egress-config " + *egressPath
	}
	fmt.Fprintf(out, ui.text("Next: start %q; it reports whether each platform takes work. bee doctor checks the whole setup.\n", "接下来运行 %q，查看各平台是否开始接单。使用 bee doctor 检查完整配置。\n"), run)
	return nil
}

func defaultConfigPath() string {
	directory, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(directory, "tokhive", "bee.json")
}

// existingEgress reads the configuration setup is about to replace. A missing
// file is a first run; a file setup cannot represent is left for the provider.
func existingEgress(ctx context.Context, path string) (*egressConfig, error) {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	cfg, err := readEgress(ctx, path)
	if err != nil {
		return nil, err
	}
	if cfg.Credential.Token != "" || cfg.Capabilities != nil && cfg.Capabilities.LocalURL != "" {
		return nil, fail("BEE-SETUP-MANUAL", path)
	}
	return cfg, nil
}

func detectCodex(ctx context.Context, home string) detectedAccount {
	ui, _ := newInstallUI(io.Discard)
	return detectCodexWithUI(ctx, home, ui)
}
func detectCodexWithUI(ctx context.Context, home string, ui installUI) detectedAccount {
	found := detectedAccount{platform: "openai"}
	if home == "" {
		home = os.Getenv("CODEX_HOME")
	}
	if home == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			found.problem = fail("BEE-SETUP-CODEX-NOT-FOUND", "cannot locate the home directory; use --codex-home")
			return found
		}
		home = filepath.Join(user, ".codex")
	}
	if info, err := os.Stat(home); err != nil || !info.IsDir() {
		found.problem = fail("BEE-SETUP-CODEX-NOT-FOUND", home)
		return found
	}
	// The official client keeps its sign-in in auth.json unless configured
	// for the system keyring, which Bee reads directly only on macOS.
	stores := []string{"file"}
	if _, err := os.Stat(filepath.Join(home, "auth.json")); errors.Is(err, os.ErrNotExist) && runtime.GOOS == "darwin" {
		// Only a missing auth.json points to the keyring; a present but
		// unusable one is the problem to report.
		stores = []string{"file", "keyring"}
	}
	var first error
	for _, store := range stores {
		source := &codexSource{Home: home, Store: store}
		credential, err := source.readForMaintenance(ctx)
		if err != nil {
			// When neither store has a sign-in, the missing auth.json is
			// what a provider who has not signed in needs to hear.
			if first == nil {
				first = err
			}
			continue
		}
		found.codex = source
		hash := sha256.Sum256([]byte(credential.AccountID + "\x00" + credential.UserID))
		state := ui.text("expires ", "有效期至 ") + credential.ExpiresAt.Local().Format(time.RFC3339)
		if !time.Now().Add(30 * time.Second).Before(credential.ExpiresAt) {
			state = ui.text("access token expired; Hive refreshes it once bee run is connected", "访问令牌已过期；bee run 连接后由 Hive 刷新")
		}
		found.summary = fmt.Sprintf(ui.text("Codex sign-in in %s (%s), account %s, plan %s, %s", "Codex 登录位置 %s（%s），账号 %s，方案 %s，%s"), home, store, hex.EncodeToString(hash[:6]), credential.Plan, state)
		return found
	}
	found.problem = failCause("BEE-CODEX-SOURCE", first)
	return found
}

func detectClaude(ctx context.Context, directory *string, existing *egressConfig) detectedAccount {
	ui, _ := newInstallUI(io.Discard)
	return detectClaudeWithUI(ctx, directory, existing, ui)
}
func detectClaudeWithUI(ctx context.Context, directory *string, existing *egressConfig, ui installUI) detectedAccount {
	found := detectedAccount{platform: "claude"}
	source := &claudeSource{Store: defaultClaudeStore(), Capabilities: true, ConfigDir: directory}
	if existing != nil && existing.Claude != nil {
		// Keep what the provider chose before; a flag given now wins.
		source.Refresh = existing.Claude.Refresh
		if existing.Claude.Store != "" {
			source.Store = existing.Claude.Store
		}
		if directory == nil {
			source.ConfigDir = existing.Claude.ConfigDir
		}
	}
	where := ui.text("the macOS Keychain", "macOS 钥匙串")
	if source.Store == claudeStoreFile {
		where = filepath.Join(resolveClaudeKeychain(source.ConfigDir).directory, ".credentials.json")
	}
	credential, err := claudeReader(source.Store, source.ConfigDir)(ctx)
	switch {
	case err != nil:
		if _, _, _, coded := Coded(err); coded {
			found.problem = err
		} else {
			found.problem = failCause("BEE-CLAUDE-SOURCE", err)
		}
	case !credential.hasInferenceScope:
		found.problem = fail("BEE-CLAUDE-SCOPE", "")
	default:
		found.claude = source
		state := ui.text("expires ", "有效期至 ") + credential.expiresAt.Local().Format(time.RFC3339)
		if !credential.available(time.Now()) {
			state = ui.text("access token expired; open Claude Code to renew it", "访问令牌已过期；请打开 Claude Code 续期")
		}
		found.summary = fmt.Sprintf(ui.text("Claude Code sign-in in %s, plan %s, %s", "Claude Code 登录位置 %s，方案 %s，%s"), where, credential.plan, state)
	}
	return found
}

// detectAntigravity looks for the sign-in bee antigravity-login stores beside
// the device configuration. It reads the file only and contacts no one.
func detectAntigravity(directory string, ui installUI) detectedAccount {
	found := detectedAccount{platform: beewire.GooglePlatform}
	source := &antigravitySource{Capabilities: true, directory: directory}
	credential, err := source.store().read()
	if err != nil {
		found.problem = failCause("BEE-ANTIGRAVITY-SOURCE", err)
		return found
	}
	if problem := antigravityStoredProblem(credential); problem != nil && !credential.renewable(time.Now()) {
		found.problem = problem
		return found
	}
	found.antigravity = source
	state := ui.text("expires ", "有效期至 ") + credential.ExpiresAt.Local().Format(time.RFC3339)
	if !credential.available(time.Now()) {
		state = ui.text("access token expired; Hive refreshes it once bee run is connected", "访问令牌已过期；bee run 连接后由 Hive 刷新")
	}
	found.summary = fmt.Sprintf(ui.text("Antigravity sign-in of %s, account %s, plan %s, %s", "Antigravity 登录账号 %s，账号 %s，方案 %s，%s"), maskEmail(credential.Email), shortFingerprint(credential.fingerprint()), credential.Plan, state)
	return found
}

// egressFile is the egress configuration as setup writes it: the account
// sources setup chooses, and the official API keys and reseller supply it
// keeps as it found them.
type egressFile struct {
	ConnectProxy string              `json:"connect_proxy,omitempty"`
	Targets      []string            `json:"targets"`
	Codex        *codexSource        `json:"codex,omitempty"`
	Capabilities *struct{}           `json:"capabilities,omitempty"`
	Claude       *claudeSetting      `json:"claude,omitempty"`
	Antigravity  *antigravitySetting `json:"antigravity,omitempty"`
	OpenAIAPI    *apiKeySetting      `json:"openai_api,omitempty"`
	ClaudeAPI    *apiKeySetting      `json:"claude_api,omitempty"`
	GeminiAPI    *apiKeySetting      `json:"gemini_api,omitempty"`
	VertexAPI    *apiKeySetting      `json:"vertex_api,omitempty"`
	ZhipuAPI     *apiKeySetting      `json:"zhipu_api,omitempty"`
	ZhipuCoding  *apiKeySetting      `json:"zhipu_coding,omitempty"`
	KimiCoding   *apiKeySetting      `json:"kimi_coding,omitempty"`
	KimiAPI      *apiKeySetting      `json:"kimi_api,omitempty"`
	DeepSeekAPI  *apiKeySetting      `json:"deepseek_api,omitempty"`
	Reseller     *resellerSetting    `json:"reseller,omitempty"`
}

// apiKeySetting is an official API key source as the egress file holds it.
type apiKeySetting struct {
	LocalURL string   `json:"local_url,omitempty"`
	KeyFile  string   `json:"key_file,omitempty"`
	KeyFiles []string `json:"key_files,omitempty"`
	Models   []string `json:"models"`
	Project  string   `json:"project,omitempty"`
}

func keptAPIKey(source *officialAPISource) *apiKeySetting {
	if source == nil {
		return nil
	}
	return &apiKeySetting{LocalURL: source.LocalURL, KeyFile: source.KeyFile, KeyFiles: source.KeyFiles, Models: source.Models, Project: source.Project}
}

type resellerSetting struct {
	Reseller string `json:"reseller"`
	KeyFile  string `json:"key_file"`
}

// keptSources names the sources setup keeps but does not choose, for the
// provider to see that they are still there.
func keptSources(existing *egressConfig) []string {
	if existing == nil {
		return nil
	}
	var kept []string
	for _, source := range []struct {
		name string
		set  bool
	}{{"openai_api", existing.OpenAIAPI != nil}, {"claude_api", existing.ClaudeAPI != nil}, {"gemini_api", existing.GeminiAPI != nil}, {"vertex_api", existing.VertexAPI != nil}, {"zhipu_api", existing.ZhipuAPI != nil}, {"zhipu_coding", existing.ZhipuCoding != nil}, {"kimi_coding", existing.KimiCoding != nil}, {"kimi_api", existing.KimiAPI != nil}, {"deepseek_api", existing.DeepSeekAPI != nil}, {"reseller", existing.Reseller != nil}} {
		if source.set {
			kept = append(kept, source.name)
		}
	}
	return kept
}

type antigravitySetting struct {
	Capabilities bool `json:"capabilities"`
}

type claudeSetting struct {
	Store        string  `json:"store"`
	ConfigDir    *string `json:"config_dir,omitempty"`
	Refresh      bool    `json:"refresh,omitempty"`
	Capabilities bool    `json:"capabilities"`
}

func buildEgress(chosen []detectedAccount, existing *egressConfig, proxy *string) egressFile {
	var cfg egressFile
	if existing != nil {
		cfg.ConnectProxy = existing.ConnectProxy
	}
	if proxy != nil {
		cfg.ConnectProxy = *proxy
	}
	addTarget := func(target string) {
		if !slices.Contains(cfg.Targets, target) {
			cfg.Targets = append(cfg.Targets, target)
		}
	}
	for _, found := range chosen {
		for _, platform := range platformTargets {
			if platform.field == "codex" && found.codex != nil || platform.field == "claude" && found.claude != nil || platform.field == "antigravity" && found.antigravity != nil {
				addTarget(platform.target)
			}
		}
		if found.codex != nil {
			cfg.Codex = &codexSource{Home: found.codex.Home, Store: found.codex.Store}
			cfg.Capabilities = &struct{}{}
		}
		if found.claude != nil {
			cfg.Claude = &claudeSetting{Store: found.claude.Store, ConfigDir: found.claude.ConfigDir, Refresh: found.claude.Refresh, Capabilities: true}
		}
		if found.antigravity != nil {
			cfg.Antigravity = &antigravitySetting{Capabilities: true}
		}
	}
	if existing != nil {
		// Setup chooses only the subscription accounts. Official API keys
		// and reseller supply are written by hand and stay as they are,
		// with every target setup does not manage: theirs, and any other
		// the provider added. A subscription's target stays only while it
		// is chosen or a kept source needs it.
		cfg.OpenAIAPI, cfg.ClaudeAPI = keptAPIKey(existing.OpenAIAPI), keptAPIKey(existing.ClaudeAPI)
		cfg.GeminiAPI, cfg.VertexAPI = keptAPIKey(existing.GeminiAPI), keptAPIKey(existing.VertexAPI)
		cfg.ZhipuAPI, cfg.ZhipuCoding = keptAPIKey(existing.ZhipuAPI), keptAPIKey(existing.ZhipuCoding)
		cfg.KimiCoding, cfg.KimiAPI = keptAPIKey(existing.KimiCoding), keptAPIKey(existing.KimiAPI)
		cfg.DeepSeekAPI = keptAPIKey(existing.DeepSeekAPI)
		if existing.Reseller != nil {
			cfg.Reseller = &resellerSetting{Reseller: existing.Reseller.Reseller, KeyFile: existing.Reseller.KeyFile}
		}
		needed := existing.keyUpstreams()
		for _, target := range existing.Targets {
			if !slices.ContainsFunc(platformTargets, func(p struct{ field, target string }) bool { return p.target == target }) || slices.Contains(needed, target) {
				addTarget(target)
			}
		}
	}
	return cfg
}
