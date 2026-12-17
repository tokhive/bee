package bee

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/tokhive/bee/beewire"
)

type menuCheckOptions struct {
	codex       codexSource
	claudeDir   *string
	claudeStore string
}

// codexCheckActions are the Codex items on the OpenAI (Codex) page.
func (m *managementMenu) codexCheckActions() []menuAction {
	if m.checks.codex.Store == "" {
		m.checks.codex.Store = "file"
	}
	return []menuAction{
		{"Local sign-in · no network", "本地登录检查 · 不联网", func() error { return m.checkCodex(false) }},
		{"Official models and subscription limits · online", "官方模型与订阅额度 · 联网查询", func() error { return m.checkCodex(true) }},
		{"Codex directory and credential store", "Codex 目录与凭证存储", m.codexCheckOptions},
	}
}

func (m *managementMenu) codexCheckOptions() error {
	return m.loop(m.text("Codex check options", "Codex 检查选项"), []menuAction{
		{"Official client directory", "官方客户端目录", func() error {
			value, ok, err := m.pathInput(m.codexCheckSource().Home)
			if err != nil || !ok {
				return err
			}
			m.checks.codex.Home = value
			return m.back()
		}},
		{"Credential store", "凭证存储", func() error {
			m.fields([3]string{"Current store", "当前存储", m.checks.codex.Store}, [3]string{"Keyring backend", "钥匙串后端", "direct"})
			m.note("Direct keyring reading is supported on macOS. On Linux, keyring and auto report an unsupported-source error.", "直接读取钥匙串仅支持 macOS；Linux 的 keyring 和 auto 会报告来源不受支持。")
			n, err := m.pick(m.text("Select [0–3]: ", "请选择 [0–3]："), []string{"file", "keyring", "auto"}, m.text("Cancel", "取消"))
			if err != nil {
				return err
			}
			if n != 0 {
				m.checks.codex.Store = []string{"file", "keyring", "auto"}[n-1]
			}
			return m.back()
		}},
	})
}

func (m *managementMenu) codexCheckSource() codexSource {
	source := m.checks.codex
	if source.Home == "" {
		source.Home = os.Getenv("CODEX_HOME")
	}
	if source.Home == "" {
		if home, err := os.UserHomeDir(); err == nil {
			source.Home = filepath.Join(home, ".codex")
		}
	}
	if source.Store == "" {
		source.Store = "file"
	}
	source.KeyringBackend = "direct"
	return source
}

func (m *managementMenu) checkCodex(capabilities bool) error {
	m.page(m.text("Codex check", "Codex 检查"))
	source := m.codexCheckSource()
	rows := [][3]string{{"Directory", "客户端目录", shownPath(source.Home)}, {"Store", "凭证存储", source.Store}, {"Keyring backend", "钥匙串后端", source.KeyringBackend}}
	report, err := readCodexStatus(m.ctx, source, capabilities)
	if err != nil {
		m.fields(rows...)
		return err
	}
	m.fields(append(rows, m.signInRows(report)...)...)
	if snapshot, ok := report["capabilities"].(beewire.Capabilities); ok {
		m.showCapabilities(snapshot)
	}
	if reason, ok := report["capabilities_unknown_reason"].(string); ok {
		m.details(reason)
	}
	return nil
}

// claudeCheckActions are the sign-in items on the Claude Code page.
func (m *managementMenu) claudeCheckActions() []menuAction {
	if m.checks.claudeStore == "" {
		m.checks.claudeStore = defaultClaudeStore()
	}
	return []menuAction{
		{"Local sign-in · no network", "本地登录检查 · 不联网", func() error { return m.checkClaude("local") }},
		{"Official account identity · online", "官方账号身份 · 联网验证", func() error { return m.checkClaude("verify") }},
		{"Official models and subscription limits · online", "官方模型与订阅额度 · 联网查询", func() error { return m.checkClaude("capabilities") }},
		{"Claude Code directory and credential store", "Claude Code 目录与凭证存储", m.claudeCheckOptions},
	}
}

func (m *managementMenu) claudeCheckOptions() error {
	return m.loop(m.text("Claude Code check options", "Claude Code 检查选项"), []menuAction{
		{"Official client directory", "官方客户端目录", func() error {
			m.note("Omitted follows the environment; explicit empty selects the official default. Use the literal directory string.", "未指定时遵循环境；明确空值时使用官方默认目录。请输入目录原文。")
			value, ok, err := m.optionalInput(m.checks.claudeDir, "Directory", "目录")
			if err != nil || !ok {
				return err
			}
			m.checks.claudeDir = value
			return m.back()
		}},
		{"Credential store", "凭证存储", func() error {
			m.fields([3]string{"Current store", "当前存储", m.checks.claudeStore}, [3]string{"Operating system", "操作系统", runtime.GOOS})
			n, err := m.pick(m.text("Select [0–2]: ", "请选择 [0–2]："), []string{
				"file (.credentials.json)",
				m.text("keychain · macOS only", "keychain · 仅 macOS"),
			}, m.text("Cancel", "取消"))
			if err != nil {
				return err
			}
			if n != 0 {
				m.checks.claudeStore = []string{"file", "keychain"}[n-1]
			}
			return m.back()
		}},
	})
}

func (m *managementMenu) checkClaude(mode string) error {
	m.page(m.text("Claude Code check", "Claude Code 检查"))
	store := m.checks.claudeStore
	if store == "" {
		store = defaultClaudeStore()
	}
	source, err := resolveClaudeStore(store, m.checks.claudeDir)
	if err != nil {
		return err
	}
	rows := [][3]string{{"Directory", "客户端目录", shownPath(source.directory)}, {"Store", "凭证存储", source.kind}}
	if mode == "capabilities" {
		m.fields(rows...)
		snapshot, err := readClaudeCapabilities(m.ctx, source.read, nil)
		if err != nil {
			return err
		}
		m.note("Official account identity verified.", "官方身份已验证。")
		m.showCapabilities(snapshot)
		return nil
	}
	report, err := readClaudeStatus(m.ctx, source.kind, source.read, mode == "verify", nil)
	if err != nil {
		m.fields(rows...)
		return err
	}
	m.fields(append(rows, m.signInRows(report)...)...)
	return nil
}

// antigravityActions are where a Google account is signed in and inspected:
// Bee keeps this sign-in itself, so there is no official client to send the
// Provider to.
func (m *managementMenu) antigravityActions() []menuAction {
	return []menuAction{
		{"Sign in to Google · opens a browser here", "登录 Google 账号 · 在本机打开浏览器", func() error { return m.antigravityLogin(false) }},
		{"Sign in to Google · browser elsewhere, paste the address", "登录 Google 账号 · 使用其他设备的浏览器并粘贴地址", func() error { return m.antigravityLogin(true) }},
		{"Stored sign-in · no network", "已保存的登录 · 不联网", func() error { return m.checkAntigravity("local") }},
		{"Google account and tier · online", "Google 账号与方案 · 联网验证", func() error { return m.checkAntigravity("verify") }},
		{"Gemini and Claude models and quota · online", "Gemini 与 Claude 模型及额度 · 联网查询", func() error { return m.checkAntigravity("capabilities") }},
	}
}

// antigravityLogin is bee antigravity-login from the menu; manual is its
// --no-browser.
func (m *managementMenu) antigravityLogin(manual bool) error {
	m.page(m.text("Sign in to Google", "登录 Google 账号"))
	directory, err := antigravityDirectory(m.configPath)
	if err != nil {
		return err
	}
	m.note("Bee keeps the sign-in in a private file beside the device configuration.", "Bee 会将登录结果保存在设备配置旁的私有文件中。")
	// The menu reads its next answer from the same terminal, so it takes a
	// paste only in place of the browser's return, never beside it.
	if !manual && browserUnavailable() {
		m.note("This is an SSH session or a machine without a desktop: open the address in a browser on any machine, then paste the address it ends on.", "当前是 SSH 会话或没有桌面的机器：请在任意设备的浏览器中打开地址，登录后把浏览器最后停留的地址粘贴回来。")
		manual = true
	}
	login := antigravityLogin{store: antigravityStoreIn(directory), transport: antigravityTransport(m.ctx, directory), listen: antigravityListen, open: openBrowser, out: m.out, manual: manual,
		paste: func() (string, error) { return m.rawLine("") }, egress: m.egressPath, text: m.text}
	login.replace = func(previous, next antigravityCredential) (bool, error) {
		ok, err := m.confirm(login.replacing(previous, next) + "\n" + m.text("Replace it?", "要替换吗？"))
		if err != nil && m.ctx.Err() != nil {
			return false, err
		}
		return ok, nil
	}
	if manual {
		login.open = nil
	}
	supply, err := login.report(m.ctx)
	if err != nil || supply != antigravityAdded {
		return err
	}
	if state, serviceErr := m.serviceState(); serviceErr == nil && state.ActiveState == "active" {
		if err := m.serviceAction("restart"); err != nil {
			return fmt.Errorf("Google added to supply, application to the running process unconfirmed: %w", err)
		}
	}
	return nil
}

func (m *managementMenu) checkAntigravity(mode string) error {
	m.page(m.text("Google (Antigravity) check", "Google (Antigravity) 检查"))
	directory, err := antigravityDirectory(m.configPath)
	if err != nil {
		return err
	}
	store := antigravityStoreIn(directory)
	if mode == "capabilities" {
		snapshot, err := readAntigravityCapabilities(m.ctx, store, antigravityTransport(m.ctx, directory))
		if err != nil {
			return err
		}
		m.showCapabilities(snapshot)
		return nil
	}
	var transport http.RoundTripper
	if mode == "verify" {
		transport = antigravityTransport(m.ctx, directory)
	}
	report, err := readAntigravityStatus(m.ctx, store, mode == "verify", transport)
	if err != nil {
		return err
	}
	m.fields(m.signInRows(report)...)
	return nil
}

// signInRows are the sign-in fields a check reported, in a fixed order.
func (m *managementMenu) signInRows(report map[string]any) (rows [][3]string) {
	fields := []struct{ key, en, zh string }{
		{"source", "Source", "凭证来源"}, {"status", "Local status", "本地状态"}, {"email", "Account", "登录账号"},
		{"account_fingerprint", "Account fingerprint", "账号指纹"}, {"plan", "Plan", "订阅方案"},
		{"expires_at", "Expires at", "有效期至"}, {"validation", "Validation", "验证方式"},
		{"refresh_token_present", "Refresh token present", "持有刷新凭证"}, {"inference_scope", "Inference permission", "推理权限"}, {"profile_scope", "Profile permission", "身份查询权限"},
	}
	labels := map[string]string{
		"local_structure_only":      m.text("Local structure check only; no online identity verification", "仅本地结构检查；尚未在线验证身份"),
		"official_profile_verified": m.text("Official identity verified", "官方身份已验证"),
		"google_account_verified":   m.text("Account and tier verified with Google", "已向 Google 验证账号与方案"),
		"sign_in_rejected":          m.text("Sign-in no longer accepted by Google", "Google 已不再接受此登录"),
		"available":                 m.text("Available locally", "本地可用"), "expired": m.text("Expired", "已过期"),
		"missing_inference_scope": m.text("Missing inference permission", "缺少推理权限"), "unknown": m.text("Unknown", "未知"),
	}
	for _, f := range fields {
		value, ok := report[f.key]
		if !ok {
			continue
		}
		display := fmt.Sprint(value)
		if boolean, ok := value.(bool); ok {
			display = m.yesNo(boolean)
		} else if label, ok := labels[display]; ok {
			display = label
		}
		rows = append(rows, [3]string{f.en, f.zh, display})
	}
	return rows
}

func (m *managementMenu) showCapabilities(snapshot beewire.Capabilities) {
	status := snapshot.Status
	if label, ok := map[string]string{"ready": m.text("Available", "可用"), "unknown": m.text("Unknown", "未知"), "rate_limited": m.text("Rate limited", "查询被限流")}[status]; ok {
		status = label
	}
	rows := [][3]string{
		{"Capabilities", "账号能力", status},
		{"Plan", "订阅方案", snapshot.Plan},
		{"Official client version", "官方客户端版本", snapshot.ClientVersion},
		{"Models", "可用模型", strings.Join(snapshot.Models, ", ")},
	}
	if !snapshot.ObservedAt.IsZero() {
		rows = append(rows, [3]string{"Observed at", "查询时间", snapshot.ObservedAt.Local().Format(time.RFC3339)})
	}
	if snapshot.RetryAt != nil {
		rows = append(rows, [3]string{"Retry after", "可重试时间", snapshot.RetryAt.Local().Format(time.RFC3339)})
	}
	m.fields(rows...)
	for _, window := range snapshot.Windows {
		used := m.text("unknown", "未知")
		if window.UsedPercent != nil {
			used = fmt.Sprintf("%d%%", *window.UsedPercent)
		}
		scope := window.Scope
		if scope == "" {
			scope = m.text("all models", "全部模型")
		}
		m.note(fmt.Sprintf("Quota · %s · %ds · used %s · resets %s", scope, window.Seconds, used, window.ResetAt.Local().Format(time.RFC3339)), fmt.Sprintf("额度 · %s · %d 秒 · 已用 %s · 重置于 %s", scope, window.Seconds, used, window.ResetAt.Local().Format(time.RFC3339)))
	}
}
