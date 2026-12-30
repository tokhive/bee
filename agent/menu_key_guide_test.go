package bee

import (
	"strings"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
)

// Each way a key can be out of Hive's reach has its own reason and step, in
// words rather than Hive's reason codes.
func TestMenuKeyCausesSayWhatToDo(t *testing.T) {
	m, _ := menuFixture(t, "")
	connected := &beewire.OfficialAPIDevice{Connected: true}
	carrying := &beewire.OfficialAPIDevice{Connected: true, CarriesKey: true}
	until := time.Date(2026, 12, 18, 15, 4, 0, 0, time.Local)
	for _, c := range []struct {
		name   string
		reason string
		device *beewire.OfficialAPIDevice
		run    localRun
		supply beewire.OfficialAPISupply
		why    string
		next   string
	}{
		{"connected without the key", beewire.ReasonAPIKeyNotRegistered, connected, runTerminal, beewire.OfficialAPISupply{}, "没有加载这个 Key", "在运行 Bee 的终端按 Ctrl+C"},
		{"service without the key", beewire.ReasonAPIKeyNotRegistered, connected, runService, beewire.OfficialAPISupply{}, "没有加载这个 Key", "「后台服务 → 重启 Bee」"},
		{"not running", beewire.ReasonAPIKeyNotRegistered, &beewire.OfficialAPIDevice{}, runNone, beewire.OfficialAPISupply{}, "本机没有运行 Bee", "选择「启动 Bee」"},
		{"running, not connected", beewire.ReasonOffline, &beewire.OfficialAPIDevice{}, runTerminal, beewire.OfficialAPISupply{}, "没有连上 Hive", "检查网络或代理设置"},
		{"carried, not registered", beewire.ReasonAPIKeyNotRegistered, carrying, runService, beewire.OfficialAPISupply{}, "没有登记成功", "「日志与诊断」"},
		{"older Hive", beewire.ReasonAPIKeyNotRegistered, nil, runTerminal, beewire.OfficialAPISupply{}, "还没有把这个 Key 交给 Hive", "按 Ctrl+C"},
		{"paused", beewire.ReasonManuallyPaused, nil, runService, beewire.OfficialAPISupply{}, "已暂停接单", "「暂停 / 恢复接单」"},
		{"rate limited", beewire.ReasonRateLimited, nil, runService, beewire.OfficialAPISupply{BlockedUntil: &until}, "预计 15:04 恢复", "无需操作"},
		{"out of credit", beewire.ReasonAPIKeyOutOfCredit, nil, runService, beewire.OfficialAPISupply{}, "账户余额不足", "「重新启用此 Key」"},
		{"rejected", beewire.ReasonAPIKeyInvalid, nil, runService, beewire.OfficialAPISupply{}, "服务商拒绝了这个 Key", "「重新启用此 Key」"},
		{"no models", beewire.ReasonAPIKeyNoModels, nil, runService, beewire.OfficialAPISupply{UnsoldModels: []string{"glm-x"}}, "不在售：glm-x", "「选择共享模型」"},
	} {
		t.Run(c.name, func(t *testing.T) {
			supply := c.supply
			supply.Reasons, supply.Device = []string{c.reason}, c.device
			causes := m.keyCauses(apiKeyView{Supply: &supply}, true, c.run)
			if len(causes) != 1 || !strings.Contains(causes[0].why, c.why) || !strings.Contains(causes[0].next, c.next) {
				t.Fatalf("causes = %+v", causes)
			}
			if strings.Contains(causes[0].why+causes[0].next, c.reason) {
				t.Fatalf("reason code shown: %+v", causes)
			}
		})
	}
	if causes := m.keyCauses(apiKeyView{}, false, runNone); len(causes) != 1 || !strings.Contains(causes[0].next, "设备配对") {
		t.Fatalf("unpaired: %+v", causes)
	}
}
