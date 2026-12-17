package bee

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/tokhive/bee/beewire"
)

// accounts lists each platform once; everything about a platform is on its
// own page, so no action asks which platform it is for.
func (m *managementMenu) accounts() error {
	actions := []menuAction{}
	for _, p := range supplyPlatforms {
		actions = append(actions, menuAction{platformName(p), platformName(p), func() error { return m.platformMenu(p) }})
	}
	actions = append(actions,
		menuAction{"Select supplied accounts", "选择供给账号", func() error {
			// A page of its own, like the platform pages beside it.
			m.clearScreen()
			return m.accountSetup(true)
		}},
		menuAction{"API keys (Zhipu / OpenAI)", "API Key（智谱 / OpenAI）", m.apiKeys},
	)
	return m.loopWith(m.text("Supplied accounts", "供给账号"), func() {
		m.field("Supplied now", "当前供给", m.supplySummaryAt(m.egressPath))
	}, actions)
}

func (m *managementMenu) platformMenu(p string) error {
	actions := []menuAction{
		{"Account and supply status · online", "账号与接单状态 · 联网查询", func() error { return m.platformStatus(p) }},
		{"Pause or resume new work · online", "暂停 / 恢复接单 · 联网查询", func() error { return m.toggleSupply(p) }},
		{"Confirm account change · online", "确认账号变更 · 联网查询", func() error { return m.confirmAccount(p) }},
	}
	switch p {
	case "openai":
		actions = append(actions, m.codexCheckActions()...)
	case "claude":
		actions = append(actions, m.claudeCheckActions()...)
	case beewire.GooglePlatform:
		actions = append(actions, m.antigravityActions()...)
	}
	return m.loop(platformName(p), actions)
}
func (m *managementMenu) printAccount(a beewire.PlatformAccount) {
	m.fields(m.accountRows(a)...)
}

func (m *managementMenu) accountRows(a beewire.PlatformAccount) [][3]string {
	labels := map[string]string{"not_configured": m.text("No registered account", "尚未注册账号"), "ready": m.text("Authorization synchronized", "授权已同步"), "source_unavailable": m.text("Waiting for official sign-in recovery", "等待官方账号登录恢复"), "confirmation_required": m.text("Account change needs confirmation", "账号变更等待确认"), "authorization_rejected": m.text("Authorization rejected", "授权被拒绝")}
	label := labels[a.Status]
	if a.Status == "account_in_use" {
		label = m.text("Account registered to another Provider; use a different account or ask the original Provider to release it (bee remove-account) or confirm an account switch", "账号已归属其他 Provider；请换用其他账号，或请原 Provider 解绑（bee remove-account）或确认换走账号")
	}
	if label == "" {
		label = a.Status
	}
	rows := [][3]string{
		{"Platform", "供给平台", platformName(a.Platform)},
		{"Authorization", "账号状态", label},
		{"Confirmed fingerprint", "当前账号指纹", a.AccountFingerprint},
	}
	if a.PendingFingerprint != "" {
		rows = append(rows, [3]string{"Pending fingerprint", "待确认账号指纹", a.PendingFingerprint})
	}
	return rows
}

// platformStatus shows what Hive knows of the account beside whether it
// takes work; the second is shown even when the first cannot be read.
func (m *managementMenu) platformStatus(p string) error {
	m.page(m.text("Account and supply status", "账号与接单状态"))
	state, e := m.readDevice()
	if e != nil {
		return e
	}
	if a, err := readPlatformAccount(m.ctx, state, p); err != nil {
		m.field("Platform", "供给平台", platformName(p))
		m.reportError(err)
	} else {
		m.printAccount(a)
	}
	return m.showPlatform(state, p)
}

// toggleSupply shows whether p is manually paused and offers the opposite.
func (m *managementMenu) toggleSupply(p string) error {
	m.page(m.text("Pause or resume new work", "暂停 / 恢复接单"))
	state, e := m.readDevice()
	if e != nil {
		return e
	}
	supply, e := m.platformSupply(state, p)
	if e != nil {
		return e
	}
	m.printSupply(p, supply)
	paused := !supply.Paused
	summary := fmt.Sprintf(m.text("Resume new work for %s? Other readiness requirements still apply.", "恢复 %s 的新任务接单？仍需满足其他接单条件。"), platformName(p))
	if paused {
		summary = fmt.Sprintf(m.text("Pause new work for %s? This does not stop Bee or other platforms.", "暂停 %s 接收新任务？这不会停止 Bee 或其他平台。"), platformName(p))
	}
	summary += "\nHive: " + state.Hive
	ok, e := m.confirm(summary)
	if e != nil || !ok {
		return e
	}
	result, e := updatePlatformSupply(m.ctx, httpClient(), state, p, paused)
	if e != nil {
		return e
	}
	m.ui.status(m.out, "✅", "32", fmt.Sprintf("Hive confirmed manual pause: %s (%s).", m.yesNo(result.Paused), platformName(p)), fmt.Sprintf("Hive 已确认手动暂停状态：%s（%s）。", m.yesNo(result.Paused), platformName(p)))
	// Query the final state separately; clearing pause alone does not imply ready.
	return m.showPlatform(state, p)
}
func (m *managementMenu) confirmAccount(p string) error {
	m.page(m.text("Confirm account change", "确认账号变更"))
	state, e := m.readDevice()
	if e != nil {
		return e
	}
	observed, e := readPlatformAccount(m.ctx, state, p)
	if e != nil {
		return e
	}
	m.fields(append([][3]string{{"Hive", "市场地址", state.Hive}}, m.accountRows(observed)...)...)
	if observed.Status != "confirmation_required" || observed.PendingFingerprint == "" || observed.ConfirmationID == "" {
		m.note("No pending account change.", "没有待确认的账号变更。")
		return nil
	}
	ok, e := m.confirm(m.text("Confirm the displayed pending account? Manual pause state will be kept.", "确认切换到上面显示的待确认账号？手动暂停状态将保留。"))
	if e != nil || !ok {
		return e
	}
	a, e := confirmAccountSnapshot(m.ctx, state, observed)
	if e != nil {
		return e
	}
	m.printAccount(a)
	m.ui.status(m.out, "✅", "32", "Hive confirmed the switch; waiting for Bee to synchronize authorization.", "Hive 已确认账号切换，等待 Bee 同步授权。")
	return nil
}
func confirmAccountSnapshot(ctx context.Context, state localState, observed beewire.PlatformAccount) (beewire.PlatformAccount, error) {
	p := observed.Platform
	decoded, e := hex.DecodeString(observed.PendingFingerprint)
	if e != nil || len(decoded) != 32 {
		return observed, errors.New("invalid pending account fingerprint; query account status again")
	}
	current, e := readPlatformAccount(ctx, state, p)
	if e != nil {
		return current, e
	}
	if current.Status != "confirmation_required" || current.PendingFingerprint != observed.PendingFingerprint || current.ConfirmationID == "" || current.ConfirmationID != observed.ConfirmationID {
		return current, fmt.Errorf("pending account changed or expired for %s; query and confirm the displayed account again", p)
	}
	return submitAccountConfirmation(ctx, state, p, observed.PendingFingerprint, observed.ConfirmationID)
}
