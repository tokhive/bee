package bee

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

func menuFixture(t *testing.T, input string) (*managementMenu, *bytes.Buffer) {
	t.Helper()
	out := &bytes.Buffer{}
	cfg := filepath.Join(t.TempDir(), "bee.json")
	return &managementMenu{ctx: context.Background(), in: bufio.NewReader(strings.NewReader(input)), out: out, ui: installUI{lang: "zh"}, configPath: cfg, egressPath: defaultEgressPath(cfg)}, out
}
func TestMenuNumericConfirmationDefaultsToCancel(t *testing.T) {
	for _, input := range []string{"\n", "0\n", "", "1"} {
		m, _ := menuFixture(t, input)
		ok, e := m.confirm("目标")
		if ok {
			t.Fatalf("%q authorized", input)
		}
		if input == "" || input == "1" {
			if !errors.Is(e, io.EOF) {
				t.Fatal(e)
			}
		}
	}
}
func TestMenuSharedReaderKeepsConsecutiveAnswers(t *testing.T) {
	m, _ := menuFixture(t, "wrong\n8\n2\n1\n")
	n, e := m.choose("选择", 3)
	if e != nil || n != 2 {
		t.Fatal(n, e)
	}
	ok, e := m.confirm("变更")
	if !ok || e != nil {
		t.Fatal(ok, e)
	}
}
func TestMenuLoopReturnsAfterFailureAndSwitchesLanguage(t *testing.T) {
	// After a result the menu waits under it; Enter draws the menu again.
	m, out := menuFixture(t, "1\n\n2\n\n0\n")
	count := 0
	e := m.loop("管理", []menuAction{{en: "Fail", zh: "失败", run: func() error { count++; return errors.New("evidence 7") }}, {en: "English", zh: "英文", run: func() error { m.ui.lang = "en"; return nil }}})
	if e != nil {
		t.Fatal(e)
	}
	if count != 1 || !strings.Contains(out.String(), "evidence 7") || !strings.Contains(out.String(), "English") {
		t.Fatal(out.String())
	}
}
func TestMenuEOFNeverRunsAction(t *testing.T) {
	m, _ := menuFixture(t, "")
	e := m.loop("管理", []menuAction{{en: "Action", zh: "动作", run: func() error { t.Fatal("ran"); return nil }}})
	if e != nil {
		t.Fatal(e)
	}
}

func TestMenuNestedReturnDoesNotConsumeNextAction(t *testing.T) {
	m, out := menuFixture(t, "1\n0\n2\n\n0\n")
	called := 0
	err := m.loop("管理", []menuAction{
		{"Accounts", "账号", m.accounts},
		{"Action", "动作", func() error { called++; return nil }},
	})
	if err != nil || called != 1 {
		t.Fatalf("action calls=%d error=%v\n%s", called, err, out)
	}
	if strings.Contains(out.String(), "按回车返回") || strings.Count(out.String(), "回车显示菜单") != 1 || strings.Contains(out.String(), "返回 / 退出") {
		t.Fatal(out.String())
	}
}

func TestMenuUnknownFailurePreservesEvidenceOutsideSummary(t *testing.T) {
	m, out := menuFixture(t, "1\n\n0\n")
	evidence := "custom failure: expected User=alice; got User=bob\nexit=7"
	if err := m.loop("管理", []menuAction{{"Action", "动作", func() error { return errors.New(evidence) }}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "技术详情") || !strings.Contains(out.String(), "User=bob") || !strings.Contains(out.String(), "exit=7") {
		t.Fatal(out.String())
	}
}
func TestMenuServiceCancellationNeverMutates(t *testing.T) {
	m, _ := menuFixture(t, "4\n0\n0\n")
	s, calls := managedFixture(t)
	m.service = s
	if e := m.services(); e != nil {
		t.Fatal(e)
	}
	for _, c := range *calls {
		if strings.HasPrefix(c, "sudo ") {
			t.Fatal(c)
		}
	}
}

func TestMenuCanceledContextUnblocksTerminalRead(t *testing.T) {
	m, _ := menuFixture(t, "")
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	m.in = bufio.NewReader(r)
	ctx, cancel := context.WithCancel(context.Background())
	m.ctx = ctx
	done := make(chan error, 1)
	go func() { _, e := m.line(""); done <- e }()
	cancel()
	if e := <-done; !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
}
func TestMenuStatusRetainsLocalEvidenceWhenUnpaired(t *testing.T) {
	m, out := menuFixture(t, "")
	s, _ := managedFixture(t)
	m.service = s
	e := m.status()
	if e == nil || !strings.Contains(out.String(), "已停止") || !strings.Contains(out.String(), "已开启") {
		t.Fatalf("%v %s", e, out.String())
	}
}

func TestMenuStartResumesIncompletePairingBeforeServiceMutation(t *testing.T) {
	m, _ := menuFixture(t, "1\n")
	s, calls := managedFixture(t)
	m.service = s
	if e := saveState(m.configPath, localState{Hive: "https://hive.example", Credential: "bee_" + strings.Repeat("a", 43)}); e != nil {
		t.Fatal(e)
	}
	paired := false
	m.pair = func() error { paired = true; return io.EOF }
	if e := m.serviceAction("start"); !errors.Is(e, io.EOF) || !paired {
		t.Fatalf("pair=%t error=%v", paired, e)
	}
	for _, c := range *calls {
		if strings.HasPrefix(c, "sudo ") {
			t.Fatal(c)
		}
	}
}

func TestMenuLogElevationNeedsExplicitConfirmation(t *testing.T) {
	for _, answer := range []string{"0\n", "1\n"} {
		t.Run(strings.TrimSpace(answer), func(t *testing.T) {
			m, _ := menuFixture(t, answer)
			s, calls := managedFixture(t)
			m.service = s
			previous := s.execute
			s.execute = func(c context.Context, n string, a []string, i io.Reader, o io.Writer) (string, error) {
				v, e := previous(c, n, a, i, o)
				if n == "journalctl" {
					return "", fmt.Errorf("%w: not seeing messages from other users and the system", errJournalPermission)
				}
				return v, e
			}
			if e := m.logs(); e != nil {
				t.Fatal(e)
			}
			elevated := 0
			for _, c := range *calls {
				if strings.HasPrefix(c, "sudo ") {
					elevated++
					if c != "sudo journalctl -u tokhive-bee -n 50 --no-pager" {
						t.Fatal(c)
					}
				}
			}
			if (answer == "1\n" && elevated != 1) || (answer == "0\n" && elevated != 0) {
				t.Fatal(*calls)
			}
		})
	}
}

func TestMenuResultStaysUnderPromptUntilEnter(t *testing.T) {
	m, out := menuFixture(t, "1\n1\n\n\n0\n")
	count := 0
	if e := m.loop("管理", []menuAction{{"Show", "查看", func() error { count++; fmt.Fprintln(m.out, "result-line"); return nil }}}); e != nil {
		t.Fatal(e)
	}
	// Two results without a menu between them, then one Enter redraws and a
	// second Enter on a fresh menu does nothing.
	if count != 2 || strings.Count(out.String(), "1  查看") != 2 || strings.Contains(out.String(), "请输入 0 到") {
		t.Fatalf("count=%d\n%s", count, out)
	}
}

func TestMenuShortcutsGoBackAndQuit(t *testing.T) {
	m, out := menuFixture(t, "1\nB\n1\nq\n")
	opened := 0
	e := m.loop("", []menuAction{{"Sub", "子菜单", func() error {
		opened++
		return m.loop("子菜单", []menuAction{{"Never", "不执行", func() error { t.Fatal("ran"); return nil }}})
	}}})
	if !errors.Is(e, errMenuQuit) || opened != 2 {
		t.Fatalf("opened=%d error=%v\n%s", opened, e, out)
	}
	if !strings.Contains(out.String(), "b 返回 · q 退出") {
		t.Fatal(out.String())
	}
}

func TestMenuChooseIgnoresBlankAndTakesShortcuts(t *testing.T) {
	m, out := menuFixture(t, "\n\nb\nq\n")
	if n, e := m.choose("选择", 3); n != 0 || e != nil {
		t.Fatal(n, e)
	}
	if _, e := m.choose("选择", 3); !errors.Is(e, errMenuQuit) {
		t.Fatal(e)
	}
	if strings.Contains(out.String(), "请输入 0 到") {
		t.Fatal(out.String())
	}
}

func TestMenuConfirmSaysCancelled(t *testing.T) {
	m, out := menuFixture(t, "b\n")
	if ok, e := m.confirm("变更"); ok || e != nil || !strings.Contains(out.String(), "已取消") {
		t.Fatal(ok, e, out.String())
	}
}

func TestMenuPageShowsFullPath(t *testing.T) {
	m, out := menuFixture(t, "1\n1\n0\n0\n")
	err := m.loop("", []menuAction{{"Accounts", "供给账号", func() error {
		return m.loop("供给账号", []menuAction{{"Status", "接单状态", func() error { m.page("接单状态"); return m.back() }}})
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Bee › 供给账号 › 接单状态") || strings.Contains(out.String(), "供给账号 › 供给账号") {
		t.Fatal(out.String())
	}
}

func TestMenuLanguageIsRememberedOrTakenFromLocale(t *testing.T) {
	file := filepath.Join(t.TempDir(), "dir", "menu-language")
	env := func(values map[string]string) func(string) string { return func(k string) string { return values[k] } }
	if got := initialMenuLanguage(file, env(map[string]string{"LANG": "zh_CN.UTF-8"})); got != "zh" {
		t.Fatal(got)
	}
	if got := initialMenuLanguage(file, env(map[string]string{"LC_ALL": "en_US.UTF-8", "LANG": "zh_CN.UTF-8"})); got != "" {
		t.Fatal(got)
	}
	m, _ := menuFixture(t, "2\n")
	m.languageFile = file
	if e := m.language(); e != nil || m.ui.lang != "en" {
		t.Fatal(e, m.ui.lang)
	}
	if got := initialMenuLanguage(file, env(map[string]string{"LANG": "zh_CN.UTF-8"})); got != "en" {
		t.Fatal(got)
	}
}

// A connection Hive closes and a request that times out carry io.EOF and
// context.DeadlineExceeded, which must not pass for the end of the menu's
// own input or time: the failure is shown and the menu goes on.
func TestMenuShowsNetworkFailuresInsteadOfLeaving(t *testing.T) {
	for name, cause := range map[string]error{"closed": io.EOF, "timed out": context.DeadlineExceeded} {
		t.Run(name, func(t *testing.T) {
			m, out := menuFixture(t, "1\n2\n0\n")
			next := false
			err := m.loop("", []menuAction{
				{"Ask Hive", "查询 Hive", func() error {
					return &connectionRequestFailure{cause: cause, origin: "https://hive.example", path: "/api/bee"}
				}},
				{"Next", "下一项", func() error { next = true; return nil }},
			})
			if err != nil || !next || !strings.Contains(out.String(), "本次操作未完成") {
				t.Errorf("err = %v, menu went on = %v; %s", err, next, out)
			}
		})
	}
}

// Ctrl+D leaves the menu, also when an action's own question ends that way.
func TestMenuLeavesWhenAnActionsInputEnds(t *testing.T) {
	m, out := menuFixture(t, "1\n2\n0\n")
	ended := make(chan string)
	close(ended)
	err := m.loop("", []menuAction{
		{"Sign in", "登录", func() error { _, err := nextLine(m.ctx, ended); return fmt.Errorf("sign in: %w", err) }},
		{"Next", "下一项", func() error { t.Error("the menu went on"); return nil }},
	})
	if !errors.Is(err, errInputEnded) {
		t.Errorf("err = %v; %s", err, out)
	}
}
