package bee

import (
	"errors"
	"fmt"
	"strings"
)

// homeRow is one line of the main menu's status: a mark that says whether it
// is well, a short state and what it is about.
type homeRow struct {
	mark, color string
	state       string
	detail      string
}

var (
	homeOK      = [2]string{"✓", "32"}
	homeWarn    = [2]string{"!", "33"}
	homeProblem = [2]string{"✗", "31"}
)

func homeLine(mark [2]string, state, detail string) homeRow {
	return homeRow{mark: mark[0], color: mark[1], state: state, detail: detail}
}

// homeSummary is the main menu's status: whether this machine is paired,
// whether Bee runs and what it supplies. It reads local files and the
// service manager only, never Hive, so the menu opens offline and at once;
// Status verifies with Hive. The files' paths are under Settings and Status.
func (m *managementMenu) homeSummary() {
	rows := []homeRow{m.pairingRow(), m.runningRow(), m.supplyRow(defaultEgressPath(m.configPath))}
	if latest, ok := m.updateAvailable(); ok {
		rows = append(rows, homeLine(homeWarn, m.text("Update", "新版本"), fmt.Sprintf(m.text("%s is available: Help and version → Check for updates", "%s 可用：帮助与版本 → 检查更新"), latest)))
	}
	m.homeRows(rows)
}

// homeRows prints rows with their details lined up in one column.
func (m *managementMenu) homeRows(rows []homeRow) {
	widest := 0
	for _, r := range rows {
		widest = max(widest, displayWidth(r.state))
	}
	for _, r := range rows {
		line := r.state
		if r.detail != "" {
			line += strings.Repeat(" ", widest-displayWidth(r.state)) + "  " + r.detail
		}
		if !m.ui.terminal {
			// Plain text carries no marks; the state says it in words.
			fmt.Fprintln(m.out, "  "+line)
			continue
		}
		fmt.Fprintf(m.out, "  %s %s\n", m.styled(r.color, r.mark), line)
	}
}

func (m *managementMenu) pairingRow() homeRow {
	state, err := readState(m.configPath)
	switch {
	case err != nil:
		return homeLine(homeProblem, m.text("Unreadable", "配置有误"), m.text("Device configuration unreadable (see Status)", "设备配置无法读取（查看「运行状态」）"))
	case state.Credential == "":
		return homeLine(homeWarn, m.text("Not paired", "未配对"), m.text("Choose Device pairing", "请选择「设备配对」"))
	}
	origin, err := hiveOrigin(state.Hive)
	if err != nil {
		return homeLine(homeProblem, m.text("Unreadable", "配置有误"), m.text("Invalid Hive address (see Status)", "Hive 地址无效（查看「运行状态」）"))
	}
	return homeLine(homeOK, m.text("Paired", "已配对"), strings.TrimPrefix(origin, "https://"))
}

// runningRow says whether Bee runs here: as the background service, or in
// another terminal holding the device configuration.
func (m *managementMenu) runningRow() homeRow {
	state, err := m.serviceState()
	if errors.Is(err, errServiceUnavailable) {
		if m.deviceInUse() {
			return homeLine(homeOK, m.text("Running", "运行中"), m.text("in another terminal", "在另一个终端"))
		}
		return homeLine(homeWarn, m.text("Not running", "未运行"), m.text("Start Bee runs it in this terminal", "「启动 Bee」将在本终端运行"))
	}
	if err != nil {
		return homeLine(homeProblem, m.text("Unknown", "无法读取"), m.text("see Background service", "查看「后台服务」"))
	}
	switch state.ActiveState {
	case "active":
		return homeLine(homeOK, m.text("Running", "运行中"), m.text("background service", "后台服务"))
	case "failed":
		return homeLine(homeProblem, m.text("Failed", "运行失败"), m.text("background service; see Logs and diagnostics", "后台服务，查看「日志与诊断」"))
	case "inactive":
		if m.deviceInUse() {
			return homeLine(homeOK, m.text("Running", "运行中"), m.text("in another terminal", "在另一个终端"))
		}
		return homeLine(homeWarn, m.text("Not running", "未运行"), m.text("background service stopped", "后台服务已停止"))
	}
	return homeLine(homeWarn, state.ActiveState, m.text("background service", "后台服务"))
}

// supplyRow names what the supply file at path supplies.
func (m *managementMenu) supplyRow(path string) homeRow {
	label := m.text("Supplied accounts", "供给账号")
	names, err := m.suppliedNames(path)
	switch {
	case err != nil:
		return homeLine(homeProblem, label, m.text("Supply configuration invalid (see Logs and diagnostics)", "供给配置有误（查看「日志与诊断」）"))
	case len(names) == 0:
		return homeLine(homeWarn, label, m.text("None selected; choose Supplied accounts", "尚未选择，请进入「供给账号」"))
	}
	return homeLine(homeOK, label, strings.Join(names, m.text(", ", "、")))
}

// suppliedNames are the platforms, and API keys, the supply file at path
// supplies; none when there is no file.
func (m *managementMenu) suppliedNames(path string) ([]string, error) {
	cfg, err := readEgressIfPresent(m.ctx, path)
	if err != nil || cfg == nil {
		return nil, err
	}
	var names []string
	for _, p := range configuredPlatforms(cfg) {
		names = append(names, platformName(p))
	}
	if cfg.OpenAIAPI != nil || cfg.ZhipuAPI != nil || cfg.ZhipuCoding != nil || cfg.KimiCoding != nil || cfg.KimiAPI != nil || cfg.DeepSeekAPI != nil || cfg.ClaudeAPI != nil || cfg.GeminiAPI != nil || cfg.VertexAPI != nil {
		names = append(names, m.text("API keys", "API Key"))
	}
	return names, nil
}

func (m *managementMenu) deviceInUse() bool {
	if m.inUse != nil {
		return m.inUse()
	}
	return deviceInUse(m.configPath)
}
