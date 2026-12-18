package bee

import "fmt"

// resumeAPIKey re-enables one of this device's keys that Hive stopped for an
// upstream refusal, such as the vendor's balance running out, once the
// Provider has fixed it. A key's page in the menu offers it; it changes no
// file, and Hive takes it only while a running Bee carries the key.
func (m *managementMenu) resumeAPIKey(view apiKeyView) error {
	m.page(m.text("Re-enable the key", "重新启用 Key"))
	state, err := m.readDevice()
	if err != nil {
		return err
	}
	label := apiKeyKindLabels[view.Kind]
	summary := fmt.Sprintf(m.text("Re-enable the %s key …%s? Do this after topping up the balance or fixing the account.", "重新启用%s Key …%s？请先充值或处理好账号再启用。"), m.text(label.en, label.zh), view.Last4)
	ok, err := m.confirm(summary + "\nHive: " + state.Hive)
	if err != nil || !ok {
		return err
	}
	supply, err := resumeKey(m.ctx, httpClient(), state, view)
	if err != nil {
		return err
	}
	m.ui.status(m.out, "✓", "32", "Hive re-enabled the key.", "Hive 已重新启用这把 Key。")
	if !supply.Ready && len(supply.Reasons) > 0 {
		fmt.Fprintf(m.out, "  %s%v\n", m.text("Not taking new work yet: ", "暂未接单："), supply.Reasons)
	}
	return nil
}
