package bee

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

func (m *managementMenu) updater() *updater {
	if m.updates == nil {
		m.updates = defaultUpdater()
	}
	return m.updates
}

// updateNotice tells the main menu about a newer release from the check the
// menu remembers; it never waits on the network.
func (m *managementMenu) updateNotice() {
	if latest, ok := m.updateAvailable(); ok {
		m.field("Update", "新版本", m.styled("33", fmt.Sprintf(m.text("%s is available: Help and version → Check for updates", "%s 可用：帮助与版本 → 检查更新"), latest)))
	}
}

// updateAvailable is the newer release the remembered check found.
func (m *managementMenu) updateAvailable() (string, bool) {
	current := currentRelease()
	if m.updateCheckFile == "" || current == "" {
		return "", false
	}
	if check, ok := readUpdateCheck(m.updateCheckFile); ok && newerRelease(check.Latest, current) {
		return check.Latest, true
	}
	return "", false
}

func (m *managementMenu) checkUpdate() error {
	m.page(m.text("Check for updates", "检查更新"))
	m.field("This build", "当前版本", versionLine())
	current := currentRelease()
	if current == "" {
		m.note("This is a source build, which is not compared with releases. Install a release with bee update --version vX.Y.Z.", "当前为源码构建，不与发布版本比较。可用 bee update --version vX.Y.Z 安装指定发布版本。")
		return nil
	}
	m.note("Asking GitHub for the newest release...", "正在向 GitHub 查询最新版本…")
	u := m.updater()
	latest, err := u.latest(m.ctx)
	if err != nil {
		return fmt.Errorf("find the newest release: %w", err)
	}
	writeUpdateCheck(m.updateCheckFile, latest, time.Now())
	m.field("Newest release", "最新版本", latest)
	if !newerRelease(latest, current) {
		m.ui.status(m.out, "✓", "32", "Bee is up to date.", "已是最新版本。")
		return nil
	}
	file, err := u.target(latest)
	if err != nil {
		return err
	}
	ok, err := m.confirm(fmt.Sprintf(m.text("Install %s in place of %s\nFile: %s\nA Bee that is already running keeps the current release until it restarts.", "安装 %s 替换 %s\n文件：%s\n已在运行的 Bee 需重启后才会使用新版本。"), latest, current, file))
	if err != nil || !ok {
		return err
	}
	m.note("Downloading and verifying...", "正在下载并校验…")
	if err = u.install(m.ctx, latest, file); err != nil {
		return err
	}
	m.ui.status(m.out, "✓", "32", "Installed "+latest+".", "已安装 "+latest+"。")
	if state, e := m.serviceState(); e == nil && state.ActiveState == "active" {
		m.note("The background service still runs the previous release.", "后台服务仍在运行旧版本。")
		if err = m.serviceAction("restart"); err != nil {
			// Ctrl+C and Ctrl+D leave the menu, as they do everywhere else in it.
			if errors.Is(err, io.EOF) || errors.Is(err, errMenuQuit) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			m.reportError(err)
		}
	} else {
		m.note("A Bee that is already running keeps the previous release until it is restarted.", "已在运行的 Bee 需重启后才会使用新版本。")
	}
	if _, err = m.line(m.text("\nPress Enter to reopen the menu with the new release...", "\n按回车用新版本重新打开菜单…")); err != nil {
		return err
	}
	reopen := m.reopen
	if reopen == nil {
		reopen = reopenMenu
	}
	if err = reopen(file, m.ui.lang); err != nil {
		return fmt.Errorf("reopen the menu: %w; run bee again to use %s", err, latest)
	}
	return nil
}
