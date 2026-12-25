package bee

import (
	"errors"
	"fmt"

	"github.com/tokhive/bee/beewire"
)

// keyRefused reports whether Hive holds a key back for a refusal of the
// provider's that it does not clear by itself: an empty balance or a
// rejected key.
func keyRefused(reasons []string) bool {
	return containsReason(reasons, beewire.ReasonAPIKeyOutOfCredit) || containsReason(reasons, beewire.ReasonAPIKeyInvalid)
}

// resumeAPIKey re-enables the key with this id after the Provider fixed what
// the provider refused it for, such as an empty balance. It changes no file,
// and Hive takes it only while a running Bee carries the key.
func (m *managementMenu) resumeAPIKey(id string) error {
	m.page(m.text("Re-enable this key", "重新启用此 Key"))
	page := m.readKeyPage(id)
	if page.err != nil || !page.ok {
		return page.err
	}
	view := page.view
	state, err := pairedState(m.configPath)
	if err != nil {
		return err
	}
	if view.Supply == nil {
		return errors.New(m.text("Hive could not be asked about this key; check the network and try again.", "暂时无法向 Hive 查询这个 Key，请检查网络后重试。"))
	}
	if !keyRefused(view.Supply.Reasons) {
		// Re-enabling would have Hive verify a working key all over again.
		m.note("The provider is not refusing this key, so there is nothing to re-enable.", "服务商没有拒绝这个 Key，无需重新启用。")
		return nil
	}
	ok, err := m.confirm(fmt.Sprintf(m.text("Re-enable %s? Top up or fix the key at the provider first, or it will be stopped again.", "重新启用 %s？请先在服务商处充值或处理好这个 Key，否则会再次被停用。"), m.keyName(view)))
	if err != nil || !ok {
		return err
	}
	supply, err := resumeKey(m.ctx, httpClient(), state, view)
	if err != nil {
		if refusal, ok := errors.AsType[*accountError](err); ok {
			switch refusal.problem.Code {
			case "api_key_not_registered":
				return errors.New(m.text("No Bee here is connected to Hive with this key, so it cannot be re-enabled yet. ", "本机的 Bee 没有带着这个 Key 连上 Hive，暂时无法重新启用。") + m.restartStep(m.localRun()))
			case "api_key_resume_unsupported":
				return errors.New(m.text("This Hive cannot re-enable a key from Bee; choose Retry for it in the TokHive console.", "当前 Hive 不支持从 Bee 重新启用 Key，请在 TokHive 控制台对这个 Key 选择「重试」。"))
			}
		}
		return err
	}
	m.ui.status(m.out, "✓", "32", "Key re-enabled.", "已重新启用。")
	switch {
	case len(supply.Reasons) == 0:
	case len(supply.Reasons) == 1 && supply.Reasons[0] == beewire.ReasonAPIKeyUnverified:
		m.note("Hive is checking its models again; it takes work once that is done, usually within a minute or two.", "Hive 正在重新核实它能用的模型，通常一两分钟后恢复接单。")
	default:
		// Something else still holds the key back, such as a pause, which
		// waiting does not clear.
		view.Supply = &supply
		m.fields(m.keyRows(view, true, m.localRun())...)
	}
	return nil
}
