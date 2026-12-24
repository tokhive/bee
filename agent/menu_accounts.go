package bee

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/tokhive/bee/beewire"
)

// accounts lists each platform once, with whether this machine supplies it;
// everything about a platform, starting and stopping its supply included, is
// on its own page, so no action asks which platform it is for.
func (m *managementMenu) accounts() error {
	return m.loopBuilt(m.text("Supplied accounts", "供给账号"), nil, func() []menuAction {
		cfg, err := readEgressIfPresent(m.ctx, m.egressPath)
		var names, states []string
		for _, p := range supplyPlatforms {
			names = append(names, platformName(p))
			states = append(states, m.supplyState(cfg, err, p))
		}
		names = append(names, m.text("API keys (Zhipu / OpenAI)", "API Key（智谱 / OpenAI）"))
		states = append(states, m.keyCount())
		widest := 0
		for _, name := range names {
			widest = max(widest, displayWidth(name))
		}
		var actions []menuAction
		for i, name := range names {
			label := name + strings.Repeat(" ", widest-displayWidth(name)) + "  " + states[i]
			run := m.apiKeys
			if i < len(supplyPlatforms) {
				p := supplyPlatforms[i]
				run = func() error { return m.platformMenu(p) }
			}
			actions = append(actions, menuAction{label, label, run})
		}
		return actions
	})
}

// supplyState is a word for whether the supply file supplies platform p.
func (m *managementMenu) supplyState(cfg *egressConfig, err error, p string) string {
	switch {
	case err != nil:
		return m.styled("31", m.text("supply file invalid", "供给配置有误"))
	case cfg != nil && cfg.configures(platformField(p)):
		return m.styled("32", m.text("supplied", "供给中"))
	}
	return m.styled("90", m.text("not supplied", "未供给"))
}

// keyCount says how many API keys there are.
func (m *managementMenu) keyCount() string {
	views, err := m.keyFiles().views()
	switch {
	case err != nil:
		return m.styled("31", m.text("unreadable", "无法读取"))
	case len(views) == 0:
		return m.styled("90", m.text("none added", "未添加"))
	case len(views) == 1:
		return m.styled("32", m.text("1 key", "1 个 Key"))
	}
	return m.styled("32", fmt.Sprintf(m.text("%d keys", "%d 个 Key"), len(views)))
}

// platformField is the egress file's field for platform p's account.
func platformField(p string) string {
	return map[string]string{"openai": "codex", "claude": "claude", beewire.GooglePlatform: "antigravity"}[p]
}

// supplies reports whether the supply file supplies platform p.
func (m *managementMenu) supplies(p string) (bool, error) {
	cfg, err := readEgressIfPresent(m.ctx, m.egressPath)
	if err != nil || cfg == nil {
		return false, err
	}
	return cfg.configures(platformField(p)), nil
}

// platformMenu is one platform's page. Until this machine supplies it, the
// page offers to start, beside the sign-in checks that help with that; once
// it does, what Hive says of it, pausing it and stopping its supply.
func (m *managementMenu) platformMenu(p string) error {
	var checks []menuAction
	switch p {
	case "openai":
		checks = m.codexCheckActions()
	case "claude":
		checks = m.claudeCheckActions()
	case beewire.GooglePlatform:
		checks = m.antigravityActions()
	}
	supplied, problem := false, error(nil)
	return m.loopBuilt(platformName(p), func() {
		if problem != nil {
			// The checks below still work; the error says what to fix.
			m.reportError(problem)
			return
		}
		state := m.styled("90", m.text("Not supplied", "未供给"))
		if supplied {
			state = m.styled("32", m.text("Supplied", "供给中"))
		}
		m.field("Supply", "供给状态", state)
	}, func() []menuAction {
		supplied, problem = m.supplies(p)
		// Hive may hold the account of a platform no longer supplied here, so
		// it can be released from either page.
		remove := menuAction{"Remove and release account · online", "删除并释放账号 · 联网查询", func() error { return m.removeAccount(p) }}
		if !supplied {
			actions := append([]menuAction{{"Start supplying (detects the sign-in here)", "开始供给（检测本机登录）", func() error { return m.startSupplying(p) }}}, checks...)
			return append(actions, remove)
		}
		actions := []menuAction{
			{"Account and supply status · online", "账号与接单状态 · 联网查询", func() error { return m.platformStatus(p) }},
			{"Pause or resume new work · online", "暂停 / 恢复接单 · 联网查询", func() error { return m.toggleSupply(p) }},
			{"Confirm account change · online", "确认账号变更 · 联网查询", func() error { return m.confirmAccount(p) }},
		}
		actions = append(actions, checks...)
		return append(actions, menuAction{"Stop supplying from this machine", "停止供给（从本机移除）", func() error { return m.stopSupplying(p) }}, remove)
	})
}

// startSupplying adds platform p's sign-in on this machine to the supply
// file, leaving the other platforms and the API keys as they are.
func (m *managementMenu) startSupplying(p string) error {
	m.page(m.text("Start supplying", "开始供给"))
	existing, err := existingEgress(m.ctx, m.egressPath)
	if err != nil {
		return err
	}
	if m.setup.proxy != nil && *m.setup.proxy != "" {
		if _, err = localConnectProxy(*m.setup.proxy); err != nil {
			return failCause("BEE-CONFIG-PROXY", err)
		}
	}
	found := m.detectAccount(p, existing)
	if found.problem != nil {
		return found.problem
	}
	m.ui.status(m.out, "✓", "32", "Official sign-in detected", "已检测到官方登录")
	m.note(found.summary, found.summary)
	rows := [][3]string{{"Supply file", "供给配置", shownPath(m.egressPath)}}
	if m.setup.proxy != nil {
		proxy := *m.setup.proxy
		if proxy == "" {
			proxy = m.text("None", "不使用")
		}
		rows = append(rows, [3]string{"HTTP CONNECT proxy after saving", "保存后的 HTTP CONNECT 代理", proxy})
	}
	m.fields(rows...)
	ok, err := m.confirm(fmt.Sprintf(m.text("Supply this %s account from this machine?", "从本机供给这个 %s 账号？"), platformName(p)))
	if err != nil || !ok {
		return err
	}
	if err = addEgressSource(m.ctx, m.egressPath, p, accountSetting(found)); err != nil {
		return fmt.Errorf("save supply configuration %s: %w", m.egressPath, err)
	}
	if m.setup.proxy != nil {
		if err = m.saveProxy(*m.setup.proxy); err != nil {
			return err
		}
	}
	if _, err = readEgress(m.ctx, m.egressPath); err != nil {
		return err
	}
	m.ui.status(m.out, "✓", "32", "Supplying "+platformName(p)+" · "+shownPath(m.egressPath), "已开始供给 "+platformName(p)+" · "+shownPath(m.egressPath))
	if err = m.applySupplyChange(); err != nil {
		return err
	}
	return m.back()
}

// accountSetting is what the supply file keeps for a detected account, as
// the full account selection writes it.
func accountSetting(found detectedAccount) any {
	switch {
	case found.codex != nil:
		return &codexSource{Home: found.codex.Home, Store: found.codex.Store}
	case found.claude != nil:
		return &claudeSetting{Store: found.claude.Store, ConfigDir: found.claude.ConfigDir, Refresh: found.claude.Refresh, Capabilities: true}
	}
	return &antigravitySetting{Capabilities: true}
}

// saveProxy writes the HTTP CONNECT proxy chosen in the account detection
// options into the supply file; empty removes it.
func (m *managementMenu) saveProxy(proxy string) error {
	encoded, err := json.Marshal(proxy)
	if err != nil {
		return err
	}
	return editEgress(m.ctx, m.egressPath, func(fields map[string]json.RawMessage, targets []string) []string {
		if proxy == "" {
			delete(fields, "connect_proxy")
		} else {
			fields["connect_proxy"] = encoded
		}
		return targets
	})
}

// stopSupplying removes platform p from the supply file. Hive keeps the
// account registered to this Provider; removeAccount releases it.
func (m *managementMenu) stopSupplying(p string) error {
	m.page(m.text("Stop supplying", "停止供给"))
	summary := fmt.Sprintf(m.text("Stop supplying %s from this machine? Its sign-in stays where it is, and Start supplying adds it again.", "停止从本机供给 %s？官方登录保持不变，之后可用「开始供给」重新加入。"), platformName(p))
	summary += "\n" + m.text("Hive keeps the account registered to you; to release it for another Provider, choose Remove and release account instead.", "Hive 仍会把这个账号记在你名下；要释放给其他 Provider 使用，请改用「删除并释放账号」。")
	ok, err := m.confirm(summary)
	if err != nil || !ok {
		return err
	}
	if err = removeEgressSource(m.ctx, m.egressPath, p); err != nil {
		return err
	}
	m.ui.status(m.out, "✓", "32", "Stopped supplying "+platformName(p)+".", "已停止供给 "+platformName(p)+"。")
	if !fileExists(m.egressPath) {
		m.note("It was the last thing the supply file held, so the file was removed.", "这是供给配置里的最后一项，供给配置文件已删除。")
	}
	if err = m.applySupplyChange(); err != nil {
		return err
	}
	return m.back()
}

// removeAccount is bee remove-account for platform p: Hive forgets the
// account, which lets another Provider register it, and this machine stops
// supplying it.
func (m *managementMenu) removeAccount(p string) error {
	m.page(m.text("Remove and release account", "删除并释放账号"))
	state, err := m.readDevice()
	if err != nil {
		return err
	}
	unlock, service, err := m.holdForRemoval()
	if err != nil {
		return err
	}
	defer unlock()
	read := func() (accountRemoval, error) {
		// A chosen path that is not there may be a typo, and the real file
		// would have Bee register the account again.
		removal, err := readAccountRemoval(m.ctx, state, m.configPath, m.egressPath, p, !m.egressExplicit)
		if err != nil && m.egressExplicit && !fileExists(m.egressPath) && errors.Is(err, os.ErrNotExist) {
			err = fmt.Errorf("%s: %w", m.text("the supply file chosen under Settings does not exist, so nothing was removed; correct the path there, or choose Restore default paths", "「设置」中选择的供给配置文件不存在，没有删除任何内容；请在那里改正路径，或选择「恢复默认路径」"), err)
		}
		return removal, err
	}
	removal, err := read()
	if err != nil {
		return err
	}
	if removal.nothing() {
		m.note("Hive holds no "+platformName(p)+" account for this device, and nothing here supplies one; there is nothing to remove.", "Hive 没有登记这台设备的 "+platformName(p)+" 账号，本机也没有供给它，无需删除。")
		return nil
	}
	m.printAccount(removal.account)
	summary := m.removalSummary(removal)
	if service {
		summary += "\n" + m.serviceRestartNote()
	}
	ok, err := m.confirm(summary)
	if err != nil || !ok {
		return err
	}
	return m.removeStopped(service, func() error {
		// What was confirmed may be out of date: a running service may have
		// registered another account, and another menu can change the supply
		// file whether or not Bee runs, as that needs no device lock.
		now, err := read()
		if err != nil {
			return err
		}
		if !now.sameAs(removal) {
			return errors.New(m.text("the account or what supplies it here changed while this page was open, so nothing was removed; open it again to see how it stands now", "确认期间账号或本机供给发生了变化，没有删除任何内容；请重新进入此页查看当前情况"))
		}
		return m.carryOutRemoval(now)
	})
}

// removalSummary says what removing the account does, in Hive and here.
func (m *managementMenu) removalSummary(r accountRemoval) string {
	name := platformName(r.platform)
	lines := []string{fmt.Sprintf(m.text("Remove the %s account?", "删除 %s 账号？"), name)}
	confirmed, inUse := r.account.AccountFingerprint != "", r.account.Status == "account_in_use"
	switch {
	case inUse && confirmed:
		// Hive still holds the account confirmed before another was signed in.
		lines = append(lines, fmt.Sprintf(m.text("Hive releases the confirmed account %s, and any Provider may then register it. The account signed in now, %s, is not yours to release and stays as it is.", "Hive 会释放当前账号 %s，之后任何 Provider 都可以登记它。现在登录的账号 %s 不在你名下，归属不变。"), shortFingerprint(r.account.AccountFingerprint), shortFingerprint(r.account.PendingFingerprint)))
	case inUse && r.account.Released:
		lines = append(lines, m.text("An administrator already released this account from you; removing it stops this Bee from trying to supply it.", "管理员已将这个账号从你名下释放；删除后，这个 Bee 不再尝试供给它。"))
	case inUse:
		lines = append(lines, m.text("It is registered to another Provider: removing it stops this Bee from trying to supply it, but does not release it.", "它归属其他 Provider：删除后，这个 Bee 不再尝试供给它，但不会释放它的归属。"))
	case r.held():
		lines = append(lines, m.text("Hive releases it, and any Provider may then register it.", "Hive 会释放它，之后任何 Provider 都可以登记它。"))
	default:
		lines = append(lines, m.text("Hive holds no account for this device; only what is on this machine is removed.", "Hive 没有登记这台设备的账号，只会移除本机的配置。"))
	}
	if r.inEgress {
		lines = append(lines, fmt.Sprintf(m.text("This machine stops supplying it (%s).", "本机停止供给它（%s）。"), shownPath(r.egressPath)))
	} else if r.held() {
		lines = append(lines, fmt.Sprintf(m.text("%s does not supply it. If Bee runs with another supply file, remove it there too, or Bee registers it again when it starts.", "%s 没有供给它。如果 Bee 使用其他供给配置运行，也需要在那里移除，否则 Bee 启动时会重新登记它。"), shownPath(r.egressPath)))
	}
	if len(r.records) > 0 {
		lines = append(lines, m.text("It is removed from the desktop app's list.", "它会从桌面 App 的账号列表中移除。"))
	}
	if slices.ContainsFunc(r.records, ownsDirectory) {
		lines = append(lines, m.text("The sign-in the desktop app kept for it is deleted and cannot be restored.", "桌面 App 为它保存的登录信息会被删除，无法恢复。"))
	}
	return strings.Join(append(lines, m.text("The official client's sign-in stays where it is.", "官方客户端的登录保持不变。")), "\n")
}

// carryOutRemoval removes the account while no Bee runs. Hive goes first: if
// it refuses, nothing here has changed.
func (m *managementMenu) carryOutRemoval(r accountRemoval) error {
	if r.held() {
		if err := r.release(m.ctx); err != nil {
			if errors.Is(err, errAccountRemovalUnsupported) {
				return errors.New(m.text("this Hive cannot release accounts yet; nothing was changed", "当前 Hive 还不支持释放账号，没有做任何更改"))
			}
			if errors.Is(err, errReleaseUnknown) {
				if added, checked := r.suppliedSince(m.ctx); r.inEgress || added || checked != nil {
					err = errors.Join(errStayStopped, err)
				}
				return fmt.Errorf("%s: %w", m.text("Hive did not answer, so it is unknown whether it released the account; nothing was changed on this machine. Open this page again to finish before starting Bee, or Bee may register the account again", "Hive 没有答复，无法确定账号是否已释放；本机没有做任何更改。请重新进入此页完成删除后再启动 Bee，否则 Bee 可能重新登记它"), err)
			}
			return fmt.Errorf("%s: %w", m.text("Hive did not confirm the removal; nothing was changed on this machine", "Hive 未确认删除，本机没有做任何更改"), err)
		}
		if added, err := r.suppliedSince(m.ctx); err != nil {
			return fmt.Errorf("%s: %w", fmt.Sprintf(m.text("Hive released the account, but %s could not be checked again; make sure it does not supply the account before starting Bee, or Bee registers it again", "Hive 已释放账号，但未能再次检查 %s；启动 Bee 前请确认其中没有供给这个账号，否则 Bee 会重新登记它"), r.egressPath), errors.Join(errStayStopped, err))
		} else if added {
			return fmt.Errorf("%s: %w", fmt.Sprintf(m.text("Hive released the account, but %s started supplying it meanwhile; choose Stop supplying before starting Bee, or Bee registers it again", "Hive 已释放账号，但 %s 在此期间开始供给它；启动 Bee 前请先用「停止供给」移除，否则 Bee 会重新登记它"), r.egressPath), errStayStopped)
		}
	}
	if r.inEgress {
		if err := r.stopSupply(); err != nil {
			if !r.held() {
				// Hive had nothing to release, so nothing is half done.
				return fmt.Errorf("%s: %w", fmt.Sprintf(m.text("the account could not be removed from %s; nothing was changed", "未能从 %s 移除账号，没有做任何更改"), r.egressPath), err)
			}
			// Bee would register the account again from the entry left behind.
			where := fmt.Sprintf(m.text("Hive forgot the account, but it could not be removed from %s; remove it with Stop supplying before starting Bee, or Bee registers it again", "Hive 已注销账号，但未能从 %s 移除；启动 Bee 前请先用「停止供给」移除，否则 Bee 会重新登记它"), r.egressPath)
			return fmt.Errorf("%s: %w", where, errors.Join(errStayStopped, err))
		}
	}
	if len(r.records) > 0 {
		if err := r.forgetRecords(); err != nil {
			return fmt.Errorf("%s: %w", m.text("the account was removed, but not from the desktop app's list", "账号已删除，但未能从桌面 App 的账号列表中移除"), err)
		}
	}
	m.ui.status(m.out, "✓", "32", platformName(r.platform)+" account removed.", platformName(r.platform)+" 账号已删除。")
	return nil
}

func (m *managementMenu) printAccount(a beewire.PlatformAccount) {
	m.fields(m.accountRows(a)...)
}

func (m *managementMenu) accountRows(a beewire.PlatformAccount) [][3]string {
	labels := map[string]string{"not_configured": m.text("No registered account", "尚未注册账号"), "ready": m.text("Authorization synchronized", "授权已同步"), "source_unavailable": m.text("Waiting for official sign-in recovery", "等待官方账号登录恢复"), "confirmation_required": m.text("Account change needs confirmation", "账号变更等待确认"), "authorization_rejected": m.text("Authorization rejected", "授权被拒绝")}
	label := labels[a.Status]
	if a.Status == "account_in_use" {
		label = m.text("Account registered to another Provider; use a different account, or ask that Provider to release it in its Bee, or on the Devices page of the TokHive console while its Bee is offline", "账号已归属其他 Provider；请换用其他账号，或请对方在自己的 Bee 中删除账号，或在其 Bee 离线时到 TokHive 控制台“设备”页释放账号")
		if a.Released {
			label = m.text("An administrator released this account from you, which bars you from registering it again; use a different account, or email hello@tokhive.ai", "管理员已将这个账号从你名下释放，你不能再登记它；请换用其他账号，如有疑问请发邮件到 hello@tokhive.ai")
		}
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
	if h := a.Holder; h != nil && a.Status == "account_in_use" {
		rows = append(rows, [3]string{"Held by", "占用方", h.Email})
		if !h.Since.IsZero() {
			rows = append(rows, [3]string{"Held since", "占用时间", h.Since.Local().Format("2006-01-02 15:04")})
		}
		bee := m.text("no Bee online", "没有在线的 Bee")
		switch {
		case h.BeeOnline:
			bee = m.text("online", "在线")
		case !h.BeeLastSeenAt.IsZero():
			bee = m.text("last online ", "最后在线 ") + h.BeeLastSeenAt.Local().Format("2006-01-02 15:04")
		}
		rows = append(rows, [3]string{"Holder's Bee", "占用方 Bee", bee})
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
	m.ui.status(m.out, "✓", "32", fmt.Sprintf("Hive confirmed manual pause: %s (%s).", m.yesNo(result.Paused), platformName(p)), fmt.Sprintf("Hive 已确认手动暂停状态：%s（%s）。", m.yesNo(result.Paused), platformName(p)))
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
	m.ui.status(m.out, "✓", "32", "Hive confirmed the switch; waiting for Bee to synchronize authorization.", "Hive 已确认账号切换，等待 Bee 同步授权。")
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
