package bee

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/tokhive/bee/beewire"
)

func (m *managementMenu) status() error {
	m.page(m.text("Status", "运行状态"))
	rows := [][3]string{{"Version", "程序版本", versionLine()}, {"Configuration", "设备配置", shownPath(m.configPath)}}
	state, e := m.serviceState()
	if e == nil {
		rows = append(rows, m.serviceRows(state)...)
	}
	m.fields(rows...)
	if e != nil {
		m.serviceNotice(e)
	}
	device, e := m.readDevice()
	if e != nil {
		return e
	}
	hive := [3]string{"Hive", "市场地址", device.Hive}
	fmt.Fprintln(m.out)
	var identity beewire.Identity
	if e = callState(m.ctx, httpClient(), device, "/api/bee/identity", "GET", nil, &identity); e != nil {
		m.fields(hive)
		m.note("Account readiness could not be queried because device verification failed.", "设备验证失败，账号接单状态暂时无法查询。")
		return e
	}
	m.ui.status(m.out, "✓", "32", "Device pairing verified", "设备配对有效")
	m.fields(hive, [3]string{"Device", "设备名称", identity.Name}, [3]string{"Owner", "所属账号", identity.OwnerEmail})
	// Status reads the supply file Start Bee uses, whatever this session chose.
	egressPath := defaultEgressPath(m.configPath)
	fmt.Fprintln(m.out)
	m.field("Supply configuration", "供给配置", shownPath(egressPath))
	if !fileExists(egressPath) {
		m.note("Nothing is supplied yet; choose Supplied accounts.", "尚未选择供给账号，请进入「供给账号」。")
		return nil
	}
	cfg, e := readEgress(m.ctx, egressPath)
	if e != nil {
		return e
	}
	for _, p := range configuredPlatforms(cfg) {
		fmt.Fprintln(m.out)
		a, err := readPlatformAccount(m.ctx, device, p)
		if err != nil {
			m.field("Platform", "供给平台", platformName(p))
			m.reportError(err)
		} else {
			m.printAccount(a)
		}
		if e = m.showPlatform(device, p); e != nil {
			m.reportError(e)
		}
	}
	// The API keys in the same file, each with what Hive says of it.
	views, e := cliKeyFiles(m.configPath).views()
	if e != nil {
		fmt.Fprintln(m.out)
		m.reportError(e)
		return nil
	}
	keySupplies(m.ctx, httpClient(), device, views)
	run := m.localRun()
	for _, view := range views {
		fmt.Fprintln(m.out)
		m.printKeyStatus(view, run)
	}
	return nil
}

// keyName names an API key: its kind, the name given to it and its end.
func (m *managementMenu) keyName(view apiKeyView) string {
	label := apiKeyKindLabels[view.Kind]
	name := m.text(label.en, label.zh)
	if view.Name != "" {
		name += " · " + view.Name
	}
	if view.Last4 != "" {
		name += " · …" + view.Last4
	}
	return name
}

// printKeyStatus shows an API key the way Status shows a platform: whether
// it takes work, why not and what to do, then the models it supplies.
func (m *managementMenu) printKeyStatus(view apiKeyView, run localRun) {
	icon, color, state := m.keyState(view)
	name := m.keyName(view)
	m.ui.status(m.out, icon, color, name+": "+state, name+"："+state)
	var rows [][3]string
	if view.Supply == nil || !view.Supply.Ready || view.Problem != nil {
		rows = m.keyRows(view, true, run)[1:]
	}
	m.fields(append(rows, [3]string{"Models supplied", "共享模型", strings.Join(view.Models, ", ")})...)
}
func (m *managementMenu) showPlatform(device localState, p string) error {
	supply, e := m.platformSupply(device, p)
	if e != nil {
		return e
	}
	m.printSupply(p, supply)
	return nil
}
func (m *managementMenu) platformSupply(device localState, p string) (beewire.PlatformSupply, error) {
	var supply beewire.PlatformSupply
	if e := callState(m.ctx, httpClient(), device, "/api/bee/platforms/"+p, "GET", nil, &supply); e != nil {
		return supply, e
	}
	if supply.Platform != p {
		return supply, fmt.Errorf("Hive platform=%q; expected %q", supply.Platform, p)
	}
	return supply, nil
}
func (m *managementMenu) printSupply(p string, supply beewire.PlatformSupply) {
	ready := m.text("not taking work", "暂不可接单")
	if supply.Ready {
		ready = m.text("taking new work", "可以接收新任务")
	}
	icon, color := "!", "33"
	if supply.Ready {
		icon, color = "✓", "32"
	}
	m.ui.status(m.out, icon, color, platformName(p)+": "+ready, platformName(p)+"："+ready)
	m.field("Manually paused", "手动暂停", m.yesNo(supply.Paused))
	for _, r := range supply.Reasons {
		fmt.Fprintf(m.out, "  %s %s\n", m.reason(r), m.styled("90", "["+r+"]"))
	}
}
func (m *managementMenu) reason(r string) string {
	if m.ui.lang == "zh" {
		if zh, ok := map[string]string{
			"codex_account_in_use": "OpenAI 账号已归属其他 Provider", "claude_account_in_use": "Claude 账号已归属其他 Provider",
			"codex_authorization_rejected": "Codex 授权被上游拒绝", "claude_authorization_rejected": "Claude 授权被上游拒绝",
			"codex_source_unavailable": "等待官方 Codex 登录恢复", "claude_source_unavailable": "等待官方 Claude Code 登录恢复",
			"codex_confirmation_required": "OpenAI 账号已变更，等待确认", "claude_confirmation_required": "Claude 账号已变更，等待确认",
			"antigravity_account_in_use": "Google 账号已归属其他 Provider", "antigravity_authorization_rejected": "Google 拒绝了 Antigravity 授权",
			"antigravity_source_unavailable": "等待 Antigravity 登录恢复", "antigravity_confirmation_required": "Google 账号已变更，等待确认",
			"codex_account_released": "管理员已将 OpenAI 账号从你名下释放", "claude_account_released": "管理员已将 Claude 账号从你名下释放",
			"antigravity_account_released": "管理员已将 Google 账号从你名下释放",
		}[r]; ok {
			return zh
		}
		if zh, ok := map[string]string{"manually_paused": "已手动暂停接单", "offline": "Bee 离线", "not_configured": "尚未注册账号，或市场未开放该平台", "concurrency_full": "已达到并发上限", "quota_exhausted": "账号额度已用尽", "rate_limited": "上游限流冷却中", "plan_not_configured": "管理员尚未配置套餐限制", "authorization_unavailable": "暂无有效的在线授权", "capabilities_unknown": "账号能力未知或已过期", "quota_unknown": "正在等待新的额度查询", "model_unavailable": "模型当前不可交易", "banned": "已被管理员禁用", "device_draining": "设备替换中，等待当前任务完成"}[r]; ok {
			return zh
		}
	}
	if label, ok := supplyReasonLabels[r]; ok {
		return label
	}
	return r
}
func (m *managementMenu) diagnostics() error {
	m.page(m.text("Diagnostics", "运行诊断"))
	egressPath := m.egressPath
	if _, err := os.Lstat(egressPath); !m.egressExplicit && os.IsNotExist(err) {
		egressPath = ""
	}
	report := diagnose(m.ctx, m.configPath, egressPath)
	labels := map[string]string{"pass": m.text("OK", "通过"), "warn": m.text("Warning", "提醒"), "fail": m.text("Failed", "失败"), "skip": m.text("Skipped", "跳过")}
	names := map[string]string{"device": m.text("Device", "设备配对"), "egress": m.text("Supply configuration", "供给配置"), "authorization": m.text("Authorization", "账号授权"), "hive": "Hive", "account": m.text("Account", "账号"), "supply": m.text("Supply", "接单")}
	for _, c := range report.Checks {
		name := names[c.Name]
		if name == "" {
			name = c.Name
		}
		if c.Platform != "" {
			name += " · " + platformName(c.Platform)
		}
		icon, color := "✓", "32"
		switch c.Status {
		case "warn":
			icon, color = "!", "33"
		case "fail":
			icon, color = "✗", "31"
		case "skip":
			icon, color = "-", "90"
		}
		heading := name + " · " + labels[c.Status]
		m.ui.status(m.out, icon, color, heading, heading)
		if c.Status == "pass" {
			continue
		}
		if c.skipReason != "" {
			why := doctorSkipReasons[c.skipReason]
			m.note(why.en, why.zh)
		} else if c.err != nil {
			m.diagnosticError(c.err)
		} else if c.reason != "" {
			m.note(m.reason(c.reason), m.reason(c.reason))
			m.field("Reason code", "原因标识", c.Code)
			if m.ui.lang == "en" {
				m.next(c.Fix)
			} else {
				m.next(m.reasonFix(c.reason, c.Admin))
			}
			if m.reason(c.reason) == c.reason {
				m.details(c.Detail + "\n" + c.Fix)
			}
		} else {
			m.details(c.Detail + "\n" + c.Fix)
		}
	}
	if report.OK {
		m.note("No blocking problems found.", "检查完成，未发现阻断问题。")
	} else {
		m.note("Follow the steps above to resolve the failed checks.", "请根据上方原因和下一步处理未通过的检查。")
	}
	return nil
}

func (m *managementMenu) diagnosticError(err error) {
	// The row above already carries severity, including non-blocking warnings.
	if e, ok := err.(*codedError); ok {
		if p, known := m.catalogProblem(e.code); known {
			m.note(p.cause, p.cause)
			m.field("Error code", "错误标识", e.code)
			if e.cause != nil {
				m.reportCause(e.cause)
			} else {
				m.details(e.detail)
			}
			m.next(p.fix)
			return
		}
	}
	m.details(err.Error())
}

func (m *managementMenu) reasonFix(reason string, admin bool) string {
	if admin {
		return "请联系 Hive 管理员处理套餐、模型或禁用状态。"
	}
	switch reason {
	case "codex_account_in_use", "claude_account_in_use", "antigravity_account_in_use":
		return "请换用其他账号，或请对方在自己的 Bee 中删除账号（bee remove-account），或在其 Bee 离线时到 TokHive 控制台“设备”页释放账号；断开或暂停 Bee 不会释放归属。"
	case "codex_account_released", "claude_account_released", "antigravity_account_released":
		return "管理员释放后你不能再登记这个账号，请换用其他账号；如有疑问请发邮件到 hello@tokhive.ai。"
	case "manually_paused":
		return "选择「供给账号 → 对应平台 → 暂停 / 恢复接单」。"
	case "offline":
		return "启动 Bee，并检查与 Hive 的连接。"
	case "not_configured":
		return "在「供给账号」中开始供给该平台并重启 Bee；已供给时，请向管理员确认市场是否开放该平台。"
	case "codex_confirmation_required", "claude_confirmation_required", "antigravity_confirmation_required":
		return "选择「供给账号 → 对应平台 → 确认账号变更」，检查待确认的账号。"
	case "antigravity_authorization_rejected", "antigravity_source_unavailable":
		return "运行 bee antigravity-login 重新登录 Google 账号，等待 Bee 同步。"
	case "codex_authorization_rejected", "codex_source_unavailable":
		return "运行 codex login 恢复官方登录，等待 Bee 同步。"
	case "claude_authorization_rejected", "claude_source_unavailable":
		return "运行 claude 恢复官方登录，等待 Bee 同步。"
	case "device_draining":
		return "等待当前任务和结算完成。"
	case "concurrency_full":
		return "等待当前任务完成以释放并发名额。"
	case "quota_exhausted":
		return "等待账号额度恢复。"
	case "rate_limited":
		return "等待上游限流冷却结束。"
	case "model_unavailable":
		return "检查官方账号的套餐；套餐符合要求时，向管理员确认市场开放的模型。"
	case "authorization_unavailable":
		return "检查官方账号登录状态和 Bee 连接，等待授权同步。"
	case "capabilities_unknown", "quota_unknown":
		return "保持 Bee 在线并启用能力上报，等待能力或额度查询更新。"
	}
	return ""
}

func (m *managementMenu) diagnosticsJSON() error {
	egress := m.egressPath
	if _, err := os.Lstat(egress); !m.egressExplicit && os.IsNotExist(err) {
		egress = ""
	}
	encoder := json.NewEncoder(m.out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(diagnose(m.ctx, m.configPath, egress))
}
