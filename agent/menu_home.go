package bee

import (
	"errors"
	"strings"
)

// homeSummary is the main menu's status: what this machine says about
// pairing, the background service and the supply file. It reads local files
// and the service manager only, never Hive, so the menu opens offline and at
// once; Status verifies with Hive.
func (m *managementMenu) homeSummary() {
	m.fields(
		[3]string{"Pairing", "设备配对", m.pairingSummary()},
		[3]string{"Background service", "后台服务", m.serviceSummary()},
		[3]string{"Supplied accounts", "供给账号", m.supplySummary()},
		[3]string{"Device configuration", "设备配置", shownPath(m.configPath)},
	)
	m.updateNotice()
}

func (m *managementMenu) pairingSummary() string {
	state, err := readState(m.configPath)
	switch {
	case err != nil:
		return m.styled("31", m.text("Device configuration unreadable (see Status)", "设备配置无法读取（查看「运行状态」）"))
	case state.Credential == "":
		return m.styled("33", m.text("Not paired", "未配对"))
	}
	origin, err := hiveOrigin(state.Hive)
	if err != nil {
		return m.styled("31", m.text("Invalid Hive address (see Status)", "Hive 地址无效（查看「运行状态」）"))
	}
	return m.styled("32", m.text("Paired", "已配对")) + " · " + origin
}

func (m *managementMenu) serviceSummary() string {
	state, err := m.serviceState()
	if errors.Is(err, errServiceUnavailable) {
		if m.deviceInUse() {
			return m.styled("32", m.text("None here; Bee is running in another terminal", "本机无后台服务；Bee 正在另一个终端运行"))
		}
		return m.text("None here; Start Bee runs in the foreground", "本机无后台服务，「启动 Bee」将前台运行")
	}
	if err != nil {
		return m.styled("31", m.text("Unknown (see Background service)", "无法读取（查看「后台服务」）"))
	}
	switch state.ActiveState {
	case "active":
		return m.styled("32", m.text("Running", "运行中"))
	case "failed":
		return m.styled("31", m.text("Failed", "运行失败"))
	case "inactive":
		return m.styled("33", m.text("Stopped", "已停止"))
	}
	return state.ActiveState
}

func (m *managementMenu) supplySummary() string {
	return m.supplySummaryAt(defaultEgressPath(m.configPath))
}

func (m *managementMenu) supplySummaryAt(path string) string {
	cfg, err := readEgressIfPresent(m.ctx, path)
	if err != nil {
		return m.styled("31", m.text("Supply configuration invalid (see Logs and diagnostics)", "供给配置有误（查看「日志与诊断」）"))
	}
	if cfg == nil {
		return m.styled("33", m.text("None selected", "尚未选择"))
	}
	var names []string
	for _, p := range configuredPlatforms(cfg) {
		names = append(names, platformName(p))
	}
	if cfg.OpenAIAPI != nil || cfg.ZhipuAPI != nil || cfg.ZhipuCoding != nil || cfg.ClaudeAPI != nil || cfg.GeminiAPI != nil || cfg.VertexAPI != nil {
		names = append(names, m.text("API keys", "API Key"))
	}
	if len(names) == 0 {
		return m.styled("33", m.text("None selected", "尚未选择"))
	}
	return strings.Join(names, m.text(", ", "、"))
}

func (m *managementMenu) deviceInUse() bool {
	if m.inUse != nil {
		return m.inUse()
	}
	return deviceInUse(m.configPath)
}
