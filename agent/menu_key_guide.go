package bee

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/tokhive/bee/beewire"
)

// What the menu says of an API key's supply: a short state, then for each
// thing in the way why it is so and what the person does about it, in their
// words rather than Hive's reason codes.

// keyCause is one thing keeping a key from taking work.
type keyCause struct{ why, next string }

// localRun is how Bee runs on this machine, as far as the menu can tell.
type localRun int

const (
	runNone localRun = iota
	runService
	runTerminal
)

func (m *managementMenu) localRun() localRun {
	if state, err := m.serviceState(); err == nil && state.ActiveState == "active" {
		return runService
	}
	if m.deviceInUse() {
		return runTerminal
	}
	return runNone
}

// restartStep says how to restart the Bee that runs here, or to start one.
func (m *managementMenu) restartStep(run localRun) string {
	switch run {
	case runService:
		return m.text("Choose Background service → Restart Bee.", "选择「后台服务 → 重启 Bee」。")
	case runTerminal:
		return m.text("In the terminal running Bee, press Ctrl+C to stop it, then run bee and choose Start Bee.", "在运行 Bee 的终端按 Ctrl+C 停止它，再运行 bee 并选择「启动 Bee」。")
	}
	return m.text("Choose Start Bee.", "选择「启动 Bee」。")
}

// keyState is a short word for whether the key takes work.
func (m *managementMenu) keyState(view apiKeyView) (icon, color, state string) {
	switch {
	case view.Problem != nil:
		return "✗", "31", m.text("problem", "有问题")
	case view.Supply != nil && view.Supply.Ready && len(view.Supply.Reasons) == 0:
		return "✓", "32", m.text("taking new work", "正在接单")
	case view.Supply != nil:
		return "!", "33", m.text("not taking work", "暂不可接单")
	}
	return "-", "90", m.text("unknown", "未知")
}

// keyCauses are what keeps the key from taking work, each with what to do.
// paired says the device is paired, so Hive was asked.
func (m *managementMenu) keyCauses(view apiKeyView, paired bool, run localRun) []keyCause {
	if view.Problem != nil {
		return []keyCause{{why: view.Problem.Message, next: m.text("Fix the key's configuration, or remove the key and add it again.", "检查这个 Key 的配置；无法修复时，删除此 Key 后重新添加。")}}
	}
	if view.Supply == nil {
		if !paired {
			return []keyCause{{m.text("This device is not paired, so Hive was not asked.", "设备尚未配对，无法向 Hive 查询。"), m.text("Choose Device pairing.", "选择「设备配对」。")}}
		}
		return []keyCause{{m.text("Hive could not be asked about this key.", "暂时无法向 Hive 查询这个 Key。"), m.text("Check the network, then look again; Status shows whether the device is verified.", "检查网络后再查看；「运行状态」会显示设备配对是否有效。")}}
	}
	var causes []keyCause
	for _, r := range view.Supply.Reasons {
		causes = append(causes, m.keyCause(r, view, run))
	}
	return causes
}

func (m *managementMenu) keyCause(r string, view apiKeyView, run localRun) keyCause {
	supply := view.Supply
	switch r {
	case beewire.ReasonAPIKeyNotRegistered, beewire.ReasonOffline:
		return m.keyConnection(r == beewire.ReasonAPIKeyNotRegistered, supply.Device, run)
	case beewire.ReasonManuallyPaused:
		return keyCause{m.text("New work for this key is paused.", "这个 Key 已暂停接单。"), m.text("On this key's page, choose Pause or resume new work.", "在这个 Key 的页面选择「暂停 / 恢复接单」。")}
	case beewire.ReasonBanned:
		return keyCause{m.text("The market's administrator has stopped this key's supply.", "市场管理员已停止这个 Key 的供给。"), m.text("Contact the market's administrator.", "请联系市场管理员。")}
	case beewire.ReasonRateLimited:
		why := m.text("The provider is rate limiting this key.", "服务商正在对这个 Key 限流。")
		if supply.BlockedUntil != nil {
			at := supply.BlockedUntil.Local().Format("15:04")
			why = fmt.Sprintf(m.text("The provider is rate limiting this key until %s.", "服务商正在对这个 Key 限流，预计 %s 恢复。"), at)
		}
		return keyCause{why, m.text("Nothing to do; it takes work again after the cooldown.", "无需操作，冷却结束后自动恢复接单。")}
	case beewire.ReasonQuotaExhausted:
		why := m.text("A quota window of this key's plan is spent.", "这个 Key 的套餐有一个额度窗口已经用完。")
		if supply.BlockedUntil != nil {
			why = fmt.Sprintf(m.text("A quota window of this key's plan is spent until %s.", "这个 Key 的套餐有一个额度窗口已经用完，%s 重置。"), clockOrDate(*supply.BlockedUntil))
		}
		return keyCause{why, m.text("Nothing to do; it takes work again once the quota resets.", "无需操作，额度重置后自动恢复接单。")}
	case beewire.ReasonQuotaUnknown:
		return keyCause{m.text("Hive has no recent reading of this key's plan quota, and sends it no work without one.", "Hive 没有这个 Key 最近的套餐额度读数，没有读数就不派单。"), m.text("Keep Bee running; it reads the quota every minute. If it stays so, check that this machine reaches the provider.", "保持 Bee 运行，它每分钟读一次额度。一直如此时，检查本机能否访问服务商。")}
	case beewire.ReasonPlanNotConfigured:
		return keyCause{m.text("The market has not set how many requests at once this key's plan may take.", "市场还没有为这个 Key 的套餐设置可以同时处理的请求数。"), m.text("Contact the market's administrator.", "请联系市场管理员。")}
	case beewire.ReasonAPIKeyUnverified:
		if run == runNone {
			return keyCause{m.text("Hive does not know yet which models this key reaches; a running Bee reads them.", "Hive 还不知道这个 Key 能用哪些模型，需要 Bee 运行后读取。"), m.restartStep(run)}
		}
		return keyCause{m.text("Hive does not know yet which models this key reaches.", "Hive 还不知道这个 Key 能用哪些模型。"), m.text("Keep Bee running a few minutes. If it stays so, check that the key works and that this machine reaches the provider (set a proxy under Settings → Account detection options if it needs one).", "保持 Bee 运行几分钟。一直如此时，检查 Key 是否有效、本机能否访问服务商（需要代理时在「设置 → 账号检测选项」中设置）。")}
	case beewire.ReasonAPIKeyNoModels:
		why := m.text("None of the models this key supplies is one the market sells.", "这个 Key 共享的模型都不在市场在售范围内。")
		if len(supply.UnsoldModels) > 0 {
			why += " " + fmt.Sprintf(m.text("Not sold: %s.", "不在售：%s。"), strings.Join(supply.UnsoldModels, ", "))
		}
		if len(supply.DeniedModels) > 0 {
			why += " " + fmt.Sprintf(m.text("Refused by the provider: %s.", "服务商拒绝：%s。"), strings.Join(supply.DeniedModels, ", "))
		}
		return keyCause{why, m.text("On this key's page, choose Choose models and pick models the market sells.", "在这个 Key 的页面选择「选择共享模型」，改选市场在售的模型。")}
	case beewire.ReasonAPIKeyInvalid:
		return keyCause{m.text("The provider rejected this key; it may have expired or been deleted.", "服务商拒绝了这个 Key，它可能已失效或被删除。"), m.text("Check the key in the provider's console. If it works again, choose Re-enable this key on its page; to use another key, remove this one and add the new one.", "到服务商后台确认这个 Key：已恢复可用时，在这个 Key 的页面选择「重新启用此 Key」；要换用新 Key，先删除此 Key，再添加新 Key。")}
	case beewire.ReasonAPIKeyOutOfCredit:
		return keyCause{m.text("The key's account at the provider is out of credit.", "这个 Key 在服务商的账户余额不足。"), m.text("Top up at the provider, then choose Re-enable this key on its page.", "到服务商充值，然后在这个 Key 的页面选择「重新启用此 Key」。")}
	}
	return keyCause{m.reason(r), ""}
}

// keyConnection explains a key Hive holds no registration for, or that no
// connected Bee carries, from what Hive sees of this device (absent from an
// older Hive) and how Bee runs here.
func (m *managementMenu) keyConnection(unregistered bool, device *beewire.OfficialAPIDevice, run localRun) keyCause {
	logs := m.text("Look for errors under Logs and diagnostics.", "在「日志与诊断」中查看报错。")
	if run == runTerminal {
		logs = m.text("Look for errors in the terminal running Bee.", "查看运行 Bee 的终端里的报错。")
	}
	switch {
	case device != nil && device.CarriesKey && unregistered:
		return keyCause{m.text("Bee carries this key, but Hive did not register it.", "Bee 已带上这个 Key，但 Hive 没有登记成功。"), logs}
	case device != nil && device.CarriesKey:
		return keyCause{m.text("Bee carries this key but has not reported on it lately.", "Bee 带着这个 Key 在线，但最近没有上报它的状态。"), m.text("Look again in a minute; if it stays so, restart Bee. ", "一分钟后再查看；一直如此时请重启 Bee：") + m.restartStep(run)}
	case device != nil && device.Connected:
		return keyCause{m.text("Bee is connected to Hive but has not loaded this key; it was most likely added after Bee started.", "Bee 已连上 Hive，但没有加载这个 Key，通常是因为 Key 在 Bee 启动之后才添加。"), m.text("Restart Bee to load it. ", "重启 Bee 让它加载：") + m.restartStep(run)}
	case run == runNone:
		return keyCause{m.text("Bee is not running here, so no Bee carries this key.", "本机没有运行 Bee，所以没有 Bee 带着这个 Key 接单。"), m.restartStep(run)}
	case device != nil:
		return keyCause{m.text("Bee is running here but is not connected to Hive.", "本机的 Bee 在运行，但没有连上 Hive。"), logs + " " + m.text("Check the network or proxy.", "检查网络或代理设置。")}
	}
	// A Hive that does not say what it sees of this device.
	return keyCause{m.text("The running Bee has not handed this key to Hive; usually the key was added after Bee started.", "运行中的 Bee 还没有把这个 Key 交给 Hive，通常是因为 Key 在 Bee 启动之后才添加。"), m.text("Restart Bee to load it. ", "重启 Bee 让它加载：") + m.restartStep(run)}
}

// keyRows are the state, causes and next steps of a key, as field rows.
func (m *managementMenu) keyRows(view apiKeyView, paired bool, run localRun) [][3]string {
	_, color, state := m.keyState(view)
	rows := [][3]string{{"State", "状态", m.styled(color, state)}}
	for _, c := range m.keyCauses(view, paired, run) {
		rows = append(rows, [3]string{"Why", "原因", c.why})
		if c.next != "" {
			rows = append(rows, [3]string{"Next", "下一步", m.styled("36", c.next)})
		}
	}
	return rows
}

// toggleKeyPause pauses or resumes new work for the key with this id, the
// switch the Provider's console turns.
func (m *managementMenu) toggleKeyPause(id string) error {
	m.page(m.text("Pause or resume new work", "暂停 / 恢复接单"))
	view, ok, err := m.keyView(id)
	if err != nil || !ok {
		return err
	}
	state, err := pairedState(m.configPath)
	if err != nil {
		return err
	}
	views := []apiKeyView{view}
	keySupplies(m.ctx, httpClient(), state, views)
	supply := views[0].Supply
	if supply == nil {
		return errors.New(m.text("Hive could not be asked about this key; check the network and try again.", "暂时无法向 Hive 查询这个 Key，请检查网络后重试。"))
	}
	paused := !containsReason(supply.Reasons, beewire.ReasonManuallyPaused)
	summary := fmt.Sprintf(m.text("Resume new work for %s?", "恢复 %s 的接单？"), m.keyName(view))
	if paused {
		summary = fmt.Sprintf(m.text("Pause new work for %s? Work it is doing finishes; Bee keeps running.", "暂停 %s 接收新任务？正在进行的任务会继续完成，Bee 保持运行。"), m.keyName(view))
	}
	ok, err = m.confirm(summary)
	if err != nil || !ok {
		return err
	}
	input := map[string]any{"key_fingerprint": view.KeyFingerprint, "paused": paused}
	if err = callState(m.ctx, httpClient(), state, keySupplyPath(apiKeyPlatforms[view.Kind]), http.MethodPut, input, nil); err != nil {
		if failure, ok := errors.AsType[*apiFailure](err); ok && failure.Status == http.StatusNotFound {
			if failure.Code == "official_api_key_not_registered" {
				return errors.New(m.text("Hive does not hold this key yet, so it cannot be paused; see Why and Next on the key's page.", "Hive 还没有登记这个 Key，暂时无法暂停；请按这个 Key 页面上的「下一步」处理。"))
			}
			return errors.New(m.text("This Hive cannot pause a key from Bee; pause it in the TokHive console.", "当前 Hive 不支持从 Bee 暂停 Key，请在 TokHive 控制台操作。"))
		}
		return err
	}
	if paused {
		m.ui.status(m.out, "✓", "32", "New work paused.", "已暂停接单。")
	} else {
		m.ui.status(m.out, "✓", "32", "New work resumed.", "已恢复接单。")
	}
	return nil
}

func containsReason(reasons []string, reason string) bool {
	for _, r := range reasons {
		if r == reason {
			return true
		}
	}
	return false
}
