package bee

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type menuAction struct {
	en, zh string
	run    func() error
}
type managementMenu struct {
	ctx context.Context
	in  *bufio.Reader
	// terminalIn is the terminal behind in, for reading a key without echo;
	// nil when the menu reads from anything else.
	terminalIn             *os.File
	out                    io.Writer
	ui                     installUI
	configPath, egressPath string
	egressExplicit         bool
	setupTargetFixed       bool
	setup                  menuSetupOptions
	checks                 menuCheckOptions
	service                *managedService
	serviceErr             error
	configure              func() error
	pair                   func() error
	depth, navigation      int
	// trail holds the titles of the menus above the current page.
	trail        []string
	labels       map[string][2]string
	labelsMu     sync.Mutex
	languageFile string
	// keys reads single keys (see menu_keys.go); rawMode puts the terminal in
	// raw mode for one key, and columns is its width.
	keys bool
	// repaints counts pages that cleared the screen, or that must be drawn
	// anew (a language change): the menu under them is drawn again.
	repaints int
	// inUse replaces deviceInUse in tests that hold the lock themselves.
	inUse           func() bool
	rawMode         func() (func(), error)
	columns         func() int
	updates         *updater
	updateCheckFile string
	reopen          func(file, lang string) error
}

func (m *managementMenu) text(en, zh string) string {
	// Remembered so a heading kept from before a language change can be
	// shown in the new language (see translated). Sign-in helpers call this
	// from their own goroutines.
	m.labelsMu.Lock()
	defer m.labelsMu.Unlock()
	if m.labels == nil {
		m.labels = map[string][2]string{}
	}
	m.labels[en], m.labels[zh] = [2]string{en, zh}, [2]string{en, zh}
	return m.ui.text(en, zh)
}

// translated is s, a string m.text returned, in the current language.
func (m *managementMenu) translated(s string) string {
	m.labelsMu.Lock()
	pair, ok := m.labels[s]
	m.labelsMu.Unlock()
	if ok {
		return m.ui.text(pair[0], pair[1])
	}
	return s
}
func (m *managementMenu) line(prompt string) (string, error) {
	value, err := m.rawLine(prompt)
	return strings.TrimSpace(value), err
}

func (m *managementMenu) rawLine(prompt string) (string, error) {
	if err := m.ctx.Err(); err != nil {
		return "", err
	}
	fmt.Fprint(m.out, prompt)
	type answer struct {
		s string
		e error
	}
	ch := make(chan answer, 1)
	// Only one read is outstanding. A signal may cancel a terminal read; the
	// menu then exits, without starting another reader or touching a service.
	go func() { s, e := m.in.ReadString('\n'); ch <- answer{s, e} }()
	select {
	case <-m.ctx.Done():
		return "", m.ctx.Err()
	case a := <-ch:
		if a.e != nil {
			return "", inputError(a.e)
		}
		return strings.TrimSuffix(strings.TrimSuffix(a.s, "\n"), "\r"), nil
	}
}

// errMenuQuit leaves the whole menu from any depth: q at any numbered prompt.
var errMenuQuit = errors.New("menu closed")

// errInputEnded is the end of what the user types, such as Ctrl+D. It is an
// io.EOF, but an io.EOF need not be it: a connection Hive closes is one too.
var errInputEnded = fmt.Errorf("input ended: %w", io.EOF)

// inputError marks the end of the menu's input among the errors of reading it.
func inputError(err error) error {
	if errors.Is(err, io.EOF) {
		return errInputEnded
	}
	return err
}

// leaves reports whether err, from an action, ends the menu: its input ended,
// q was pressed or it was interrupted. Any other failure is shown in it, such
// as a request that timed out, which is a context.DeadlineExceeded as well.
func (m *managementMenu) leaves(err error) bool {
	return err != nil && (m.ctx.Err() != nil || errors.Is(err, errInputEnded) || errors.Is(err, errMenuQuit) || errors.Is(err, context.Canceled))
}

// parseChoice reads one answer to a numbered prompt. b is the same as 0
// (back or cancel); q leaves the menu. ok is false for anything else.
func parseChoice(answer string, max int) (n int, ok bool, err error) {
	switch strings.ToLower(answer) {
	case "b":
		return 0, true, nil
	case "q":
		return 0, false, errMenuQuit
	}
	n, e := strconv.Atoi(answer)
	return n, e == nil && n >= 0 && n <= max, nil
}

func (m *managementMenu) invalidChoice(max int) {
	fmt.Fprintf(m.out, m.text("Enter a number from 0 to %d (b back, q quit).\n", "请输入 0 到 %d 之间的数字（b 返回，q 退出）。\n"), max)
}

func (m *managementMenu) choose(prompt string, max int) (int, error) {
	for {
		a, e := m.line(prompt)
		if e != nil {
			return 0, e
		}
		if a == "" {
			// A stray Enter is not a mistake worth a message.
			continue
		}
		n, ok, e := parseChoice(a, max)
		if e != nil {
			return 0, e
		}
		if ok {
			return n, nil
		}
		m.invalidChoice(max)
	}
}

// pick asks one numbered question: labels are answers 1… and zero is answer
// 0, Back or Cancel. In key mode the arrows move through the answers.
func (m *managementMenu) pick(prompt string, labels []string, zero string) (int, error) {
	if m.keys {
		back := m.text("b back", "b 返回")
		if zero != m.text("Back", "返回上级") {
			back = "b " + zero
		}
		n, err := m.pickKey(optionList{labels: labels, zero: zero, back: back}, 1)
		if n == 0 && err == nil {
			// A cancelled question leaves nothing worth keeping on screen.
			m.repaints++
		}
		return n, err
	}
	for i, label := range labels {
		m.option(i+1, label)
	}
	m.option(0, zero)
	return m.choose(prompt, len(labels))
}

func (m *managementMenu) confirm(summary string) (bool, error) {
	for _, line := range strings.Split(summary, "\n") {
		fmt.Fprintln(m.out, "  "+line)
	}
	if m.keys {
		// The highlight starts on Cancel: Enter alone never confirms.
		cancel := m.text("Cancel", "取消")
		n, e := m.pickKey(optionList{labels: []string{m.text("Confirm", "确认")}, zero: cancel, back: "b " + cancel, yesNo: true}, 0)
		if e != nil || n == 1 {
			return n == 1, e
		}
		m.note("Cancelled.", "已取消。")
		return false, m.back()
	}
	for {
		a, e := m.line(m.text("  1) Confirm  0) Cancel [0]: ", "  1) 确认  0) 取消 [0]："))
		if e != nil {
			return false, e
		}
		switch strings.ToLower(a) {
		case "1":
			return true, nil
		case "", "0", "b":
			m.note("Cancelled.", "已取消。")
			return false, m.back()
		case "q":
			return false, errMenuQuit
		default:
			fmt.Fprintln(m.out, m.text("Enter 1 or 0.", "请输入 1 或 0。"))
		}
	}
}

// menuPrompt is the line under a menu. afterResult says the menu itself has
// scrolled away behind a result, so Enter brings it back.
func (m *managementMenu) menuPrompt(max int, afterResult bool) string {
	var hints []string
	if afterResult {
		hints = append(hints, m.text("Enter shows the menu", "回车显示菜单"))
	}
	if m.depth > 1 {
		hints = append(hints, m.text("b back", "b 返回"))
	}
	hints = append(hints, m.text("q quit", "q 退出"))
	return fmt.Sprintf(m.text("\nSelect [0–%d] (%s): ", "\n请选择 [0–%d]（%s）："), max, strings.Join(hints, m.text(", ", " · ")))
}

func (m *managementMenu) drawMenu(title string, header func(), actions []menuAction) {
	if m.depth == 1 {
		m.page("")
	} else {
		m.page(title)
	}
	switch {
	case header != nil:
		header()
	case m.depth == 1:
		m.field("Device configuration", "设备配置", shownPath(m.configPath))
		m.updateNotice()
	}
}

func (m *managementMenu) drawLineOptions(actions []menuAction) {
	fmt.Fprintln(m.out)
	for i, a := range actions {
		m.option(i+1, m.text(a.en, a.zh))
	}
	fmt.Fprintln(m.out)
	back := m.text("Back", "返回上级")
	if m.depth == 1 {
		back = m.text("Exit", "退出")
	}
	m.option(0, back)
}

func (m *managementMenu) loop(title string, actions []menuAction) error {
	return m.loopWith(title, nil, actions)
}

// loopWith is loop with a header drawn above the actions each time the menu
// is drawn, so what it shows is never older than the menu itself.
func (m *managementMenu) loopWith(title string, header func(), actions []menuAction) error {
	return m.loopBuilt(title, header, func() []menuAction { return actions })
}

// loopBuilt is loopWith with the actions built each time the menu is drawn,
// for a menu whose items say how things stand or change with them.
func (m *managementMenu) loopBuilt(title string, header func(), build func() []menuAction) error {
	var actions []menuAction
	m.navigation++
	m.depth++
	defer func() { m.depth-- }()
	if m.depth > 1 && title != "" {
		m.trail = append(m.trail, title)
		defer func() { m.trail = m.trail[:len(m.trail)-1] }()
	}
	// A result stays on screen under the prompt instead of waiting for Enter;
	// the next number runs from there, and Enter draws the menu again.
	draw, afterResult := true, false
	// In key mode: the highlighted item, kept across visits to a submenu, and
	// the rows its options take on screen.
	cursor, rows := 1, 0
	for {
		if e := m.ctx.Err(); e != nil {
			return e
		}
		if draw {
			actions = build()
			// A menu that lost items keeps the highlight on one it has.
			cursor = min(cursor, len(actions))
			m.clearScreen()
			m.drawMenu(title, header, actions)
			if m.keys {
				m.drawOptions(m.actionList(actions), cursor, &rows)
			} else {
				m.drawLineOptions(actions)
			}
			draw, afterResult = false, false
		}
		var n int
		if m.keys {
			choice, e := m.selectKey(m.actionList(actions), &cursor, afterResult, &rows)
			if errors.Is(e, io.EOF) {
				return nil
			}
			if e != nil {
				return e
			}
			if choice.redraw {
				draw = true
				continue
			}
			n = choice.n
		} else {
			a, e := m.line(m.menuPrompt(len(actions), afterResult))
			if errors.Is(e, io.EOF) {
				return nil
			}
			if e != nil {
				return e
			}
			if a == "" {
				draw = afterResult
				continue
			}
			var ok bool
			n, ok, e = parseChoice(a, len(actions))
			if e != nil {
				return e
			}
			// The main menu has nowhere to go back to; 0 and q leave it.
			if !ok || (m.depth == 1 && strings.EqualFold(a, "b")) {
				m.invalidChoice(len(actions))
				continue
			}
		}
		if n == 0 {
			return nil
		}
		navigation, repaints := m.navigation, m.repaints
		e := actions[n-1].run()
		if m.leaves(e) {
			return e
		}
		if e != nil {
			m.reportError(e)
		}
		if e == nil && navigation != m.navigation {
			// Back from another page, or a change the menu should show. In
			// key mode only a page that cleared the screen is drawn anew;
			// otherwise what the action printed stays on screen, and Enter
			// brings the menu back with its header up to date.
			if !m.keys || repaints != m.repaints {
				draw = true
				continue
			}
		}
		afterResult = true
	}
}
func (m *managementMenu) language() error {
	m.page(m.text("Language", "语言"))
	n, e := m.pick("请选择语言 / Choose language: ", []string{"简体中文", "English"}, m.text("Back", "返回上级"))
	if e != nil {
		return e
	}
	if n == 0 {
		return m.back()
	}
	m.ui.lang = map[int]string{1: "zh", 2: "en"}[n]
	m.repaints++
	if m.languageFile != "" {
		if e = saveMenuLanguage(m.languageFile, m.ui.lang); e != nil {
			m.notef("Language changed for this session; it could not be saved: %v", "已切换语言，但未能保存，下次打开仍需重新选择：%v", e)
			return nil
		}
	}
	return m.back()
}

// menuLanguageFile keeps the language chosen in the menu, beside the default
// device configuration. BEE_LANG, when set, still wins.
func menuLanguageFile() string {
	config := defaultConfigPath()
	if config == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(config), "menu-language")
}

func saveMenuLanguage(file, lang string) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	return os.WriteFile(file, []byte(lang+"\n"), 0o600)
}

// initialMenuLanguage is the language the menu opens in when BEE_LANG is not
// set: the one last chosen in it, else Chinese for a Chinese locale. An empty
// result keeps the default.
func initialMenuLanguage(file string, getenv func(string) string) string {
	if file != "" {
		if saved, err := os.ReadFile(file); err == nil {
			if lang := strings.TrimSpace(string(saved)); lang == "zh" || lang == "en" {
				return lang
			}
		}
	}
	for _, name := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if value := getenv(name); value != "" {
			if strings.HasPrefix(strings.ToLower(value), "zh") {
				return "zh"
			}
			return ""
		}
	}
	return ""
}
func (m *managementMenu) readDevice() (localState, error) {
	state, err := readState(m.configPath)
	if err != nil {
		return state, err
	}
	if state.Credential == "" {
		return state, fail("BEE-DEVICE-NOT-PAIRED", m.configPath)
	}
	origin, err := hiveOrigin(state.Hive)
	if err != nil {
		return state, fmt.Errorf("Hive address in %s: %w", m.configPath, err)
	}
	state.Hive = origin
	if len(state.Credential) != 47 || !strings.HasPrefix(state.Credential, "bee_") {
		return state, fmt.Errorf("device credential in %s has invalid format", m.configPath)
	}
	return state, nil
}
func (m *managementMenu) serviceState() (serviceState, error) {
	if m.serviceErr != nil {
		return serviceState{}, m.serviceErr
	}
	if m.service == nil {
		return serviceState{}, errServiceUnavailable
	}
	return m.service.inspect(m.ctx)
}

func runManagement(ctx context.Context, out io.Writer) error {
	ui, e := newInstallUI(out)
	if e != nil {
		return e
	}
	config := defaultConfigPath()
	if config == "" {
		return errors.New("cannot locate device configuration directory")
	}
	m := &managementMenu{ctx: ctx, in: bufio.NewReader(os.Stdin), terminalIn: os.Stdin, out: out, ui: ui, configPath: config, egressPath: defaultEgressPath(config), languageFile: menuLanguageFile()}
	if os.Getenv("BEE_LANG") == "" {
		if lang := initialMenuLanguage(m.languageFile, os.Getenv); lang != "" {
			m.ui.lang = lang
		}
	}
	m.enableKeys()
	m.service, m.serviceErr = newManagedService(m.configPath, m.egressPath, os.Stdin, out)
	m.checks.codex.Store, m.checks.codex.KeyringBackend = "file", "direct"
	m.checks.claudeStore = defaultClaudeStore()
	m.pair = func() error { return m.pairingWithNext(false) }
	if currentRelease() != "" {
		m.updateCheckFile = updateCheckPath()
		// Made here, before the check runs, so the menu and the check never both set m.updates.
		updates := m.updater()
		go refreshUpdateCheck(ctx, updates, m.updateCheckFile, time.Now())
	}
	m.configure = func() error { return m.accountSetup(false) }
	e = m.loopWith("", m.homeSummary, []menuAction{
		{"Start Bee", "启动 Bee", m.starts},
		{"Status", "运行状态", m.status},
		{"Device pairing", "设备配对", m.pairing},
		{"Supplied accounts", "供给账号", m.accounts},
		{"Background service", "后台服务", m.services},
		{"Logs and diagnostics", "日志与诊断", m.logsAndDoctor},
		{"Settings", "设置", m.options},
		{"Help and version", "帮助与版本", m.help},
	})
	if errors.Is(e, errInputEnded) || errors.Is(e, errMenuQuit) {
		return nil
	}
	return e
}
