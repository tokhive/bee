package bee

import (
	"errors"
	"flag"
	"fmt"
)

func (m *managementMenu) help() error {
	return m.loop(m.text("Help and version", "帮助与版本"), []menuAction{
		{"How to use Bee", "使用说明", func() error {
			m.page(m.text("How to use Bee", "使用说明"))
			m.note("Start Bee automatically completes missing pairing and supply configuration, then uses an available managed background service or runs in the foreground.", "启动 Bee：自动引导补齐配对和供给配置；配置齐备直接启动，有可用后台服务就后台运行，否则前台运行。")
			m.note("Configuration errors stop startup and keep the files. Re-pairing needs confirmation and a backup; unavailable official sign-in can recover while Bee stays connected. Change existing configuration from Device pairing or Supplied accounts.", "配置读取或格式错误会停止启动并保留文件；配对失效需确认并备份后重配，官方登录暂不可用可保持 Bee 在线等待恢复。修改已有配置请用「设备配对」或「供给账号」。")
			m.note("Background service → Run in this terminal uses existing configuration; without a default supply file, Bee connects without supplying accounts.", "后台服务 → 在本终端运行：使用已有配置；没有默认供给配置时，仅保持在线，不供给账号。")
			m.note("Ctrl+C stops this foreground Bee and exits. Run bee again to reopen the menu.", "Ctrl+C 停止本次前台 Bee 并退出程序；再次输入 bee 可重新打开菜单。")
			m.note("A background service keeps running after you exit this menu. Boot startup requires the Linux installer service.", "后台服务在退出菜单后继续运行。开机自启需要 Linux 安装脚本配置的服务。")
			m.note("Settings change the language, which is remembered, this session's paths and how accounts are detected. Supplied accounts starts or stops supplying each platform, removes and releases its account, and holds the API keys. Pairing and account changes ask for confirmation; 0 or b goes back or cancels, q leaves the menu.", "「设置」可切换语言（会被记住）、选择本次会话的路径和账号检测选项。「供给账号」里可逐个平台开始或停止供给、删除并释放账号，并管理 API Key。配对与账号变更会先确认；0 或 b 返回或取消，q 退出菜单。")
			m.note("In a terminal a number acts at once; ↑↓ (or j/k) move the highlight and Enter selects it, in menus and in the questions inside them. After a result, a number runs that item and Enter shows the menu again. BEE_MENU=lines types numbers and Enter instead.", "在终端中按数字立即执行；↑↓（或 j/k）移动高亮，回车确认，菜单和页面里的选择题都一样。查看结果后可直接按数字执行，回车重新显示菜单。设置 BEE_MENU=lines 可改为输入数字后回车。")
			m.note("CLI aliases: help / -h / --help; version / --version. Check for updates needs GitHub access; the other items here work offline. All subcommands keep their existing options.", "命令别名：help / -h / --help；version / --version。「检查更新」需要访问 GitHub，其余项目可离线使用。各子命令保留原有参数。")
			return nil
		}},
		{"Commands and options", "命令与参数参考", m.commandReference},
		{"Program version", "程序版本", func() error { m.field("Version", "程序版本", versionLine()); return nil }},
		{"Check for updates", "检查更新", m.checkUpdate},
	})
}

func (m *managementMenu) commandReference() error {
	commands := []struct{ name, en, zh string }{
		{"start", "Guided foreground start", "引导前台启动"}, {"run", "Run existing configuration", "按现有配置运行"},
		{"login", "Pair device", "设备配对"}, {"setup", "Select supplied accounts", "选择供给账号"},
		{"status", "Status", "运行状态"}, {"supply-status", "Supply status", "接单状态"},
		{"account-status", "Account here and in Hive", "本机与 Hive 账号"}, {"pause", "Pause supply", "暂停接单"},
		{"resume", "Resume supply", "恢复接单"}, {"confirm-account", "Confirm account change", "确认账号变更"},
		{"remove-account", "Remove and release an account", "解绑并释放账号"},
		{"api-key", "Official API keys (Zhipu / OpenAI)", "官方 API Key（智谱 / OpenAI）"},
		{"antigravity-login", "Sign in to Google (Antigravity)", "登录 Google (Antigravity)"},
		{"doctor", "Diagnostics", "诊断"}, {"update", "Update Bee", "更新 Bee"},
	}
	actions := make([]menuAction, 0, len(commands)+1)
	for _, c := range commands {
		actions = append(actions, menuAction{c.name + " · " + c.en, c.name + " · " + c.zh, func() error { return m.commandHelp(c.name) }})
	}
	actions = append(actions, menuAction{"Full CLI help", "完整命令帮助", func() error { fmt.Fprint(m.out, usage); return nil }})
	return m.loop(m.text("Commands and options", "命令与参数参考"), actions)
}

func (m *managementMenu) commandHelp(command string) error {
	m.page("bee " + command)
	m.note("Original CLI option reference follows. It does not execute this command.", "以下为命令原始参数参考，不会执行此命令。")
	err := run(m.ctx, []string{command, "-h"}, m.out)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	return err
}
