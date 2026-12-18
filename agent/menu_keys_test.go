package bee

import (
	"bufio"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func keyFixture(t *testing.T, input string) (*managementMenu, *strings.Builder) {
	t.Helper()
	m, _ := menuFixture(t, input)
	out := &strings.Builder{}
	m.out, m.keys = out, true
	return m, out
}

func TestMenuDecodeKey(t *testing.T) {
	r := bufio.NewReader(strings.NewReader("\x1b[A\x1b[B\x1bOD\x1b[5~\r\x7f\x03\x04中b\x1b"))
	want := []string{keyUp, keyDown, keyLeft, keyOther, keyEnter, keyBackspace, keyCtrlC, keyCtrlD, "中", "b", keyEsc}
	for i, w := range want {
		if k, err := decodeKey(r); k != w || err != nil {
			t.Fatalf("key %d = %q, %v; want %q", i, k, err, w)
		}
	}
}

func TestMenuDigitChoice(t *testing.T) {
	for _, c := range []struct {
		pending, key string
		max          int
		next         string
		n            int
		done         bool
	}{
		{"", "3", 8, "", 3, true},
		{"", "9", 8, "", 0, false},
		{"", "0", 16, "", 0, true},
		{"", "1", 16, "1", 1, false},
		{"1", "6", 16, "", 16, true},
		{"1", "7", 16, "", 0, false},
		{"", "2", 16, "", 2, true},
	} {
		next, n, done := digitChoice(c.pending, c.key, c.max)
		if next != c.next || n != c.n || done != c.done {
			t.Fatalf("%+v: got %q %d %t", c, next, n, done)
		}
	}
	if moveCursor(1, 3, -1) != 0 || moveCursor(0, 3, 1) != 1 || moveCursor(3, 3, 1) != 0 || moveCursor(0, 3, -1) != 3 {
		t.Fatal("cursor does not wrap through Back")
	}
}

func TestMenuKeysMoveHighlightAndSelect(t *testing.T) {
	m, out := keyFixture(t, "\x1b[B\rq")
	ran := ""
	e := m.loop("", []menuAction{
		{"One", "一", func() error { ran += "1"; return nil }},
		{"Two", "二", func() error { ran += "2"; return nil }},
	})
	if !errors.Is(e, errMenuQuit) || ran != "2" {
		t.Fatalf("ran=%q error=%v\n%s", ran, e, out)
	}
	// The arrow drew the block again in place, not a second menu.
	if !strings.Contains(out.String(), "\x1b[J") || strings.Count(out.String(), "Bee 管理") != 1 || !strings.Contains(out.String(), "回车显示菜单") {
		t.Fatal(out.String())
	}
}

func TestMenuKeysAfterResultRunNumberOrRedraw(t *testing.T) {
	m, out := keyFixture(t, "1x2\r0")
	count := 0
	e := m.loop("", []menuAction{
		{"One", "一", func() error { count++; fmt.Fprintln(m.out, "result-line"); return nil }},
		{"Two", "二", func() error { count += 10; return nil }},
	})
	if e != nil || count != 11 {
		t.Fatalf("count=%d error=%v", count, e)
	}
	if strings.Count(out.String(), "Bee 管理") != 2 {
		t.Fatal(out.String())
	}
}

func TestMenuKeysTwoDigitsAndPrompts(t *testing.T) {
	sixteen := make([]string, 16)
	for i := range sixteen {
		sixteen[i] = fmt.Sprint("选项", i+1)
	}
	three := []string{"甲", "乙", "丙"}
	m, out := keyFixture(t, "12"+"1\r"+"\x1b[B\x1b[B\r"+"y"+"\r"+"\x1b[A\r"+"\x1b")
	if n, e := m.pick("选择：", sixteen, "返回上级"); n != 12 || e != nil {
		t.Fatal(n, e)
	}
	if n, e := m.pick("选择：", sixteen, "返回上级"); n != 1 || e != nil {
		t.Fatal(n, e)
	}
	// Arrows move through a question's answers as through a menu.
	if n, e := m.pick("选择：", three, "取消"); n != 3 || e != nil {
		t.Fatal(n, e)
	}
	if ok, e := m.confirm("变更"); !ok || e != nil {
		t.Fatal(ok, e)
	}
	// The highlight starts on Cancel, so Enter alone cancels.
	if ok, e := m.confirm("变更"); ok || e != nil {
		t.Fatal(ok, e)
	}
	if ok, e := m.confirm("变更"); !ok || e != nil {
		t.Fatal(ok, e)
	}
	if n, e := m.pick("选择：", three, "取消"); n != 0 || e != nil {
		t.Fatal(n, e)
	}
	text := out.String()
	for _, want := range []string{"已取消", "› 3  丙", "› 1  确认", "b 取消", "↑↓ 选择"} {
		if !strings.Contains(text, want) {
			t.Fatal(want, text)
		}
	}
	if strings.Contains(text, "选择：") {
		t.Fatal("key mode prints the list, not a typed prompt:", text)
	}
}

func TestMenuScreenRowsCountsWideAndWrapped(t *testing.T) {
	m, _ := menuFixture(t, "")
	m.columns = func() int { return 10 }
	if rows := m.screenRows("\x1b[36m1\x1b[0m 中文\n" + strings.Repeat("x", 25) + "\n\n"); rows != 1+3+1 {
		t.Fatal(rows)
	}
}

func TestMenuAccountsArePlatformFirst(t *testing.T) {
	m, out := menuFixture(t, "2\n0\n0\n")
	m.depth = 1 // opened from the main menu
	if e := m.accounts(); e != nil {
		t.Fatal(e)
	}
	for _, want := range []string{"1  OpenAI (Codex)            未供给", "3  Google (Antigravity)", "API Key（智谱 / OpenAI）  未添加", "Bee › 供给账号 › Claude Code", "供给状态  未供给", "开始供给（检测本机登录）", "官方账号身份"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q\n%s", want, out)
		}
	}
	if strings.Contains(out.String(), "请选择平台") {
		t.Fatal(out.String())
	}
}

// In a terminal each line starts with its mark.
func TestMenuHomeSummaryMarksEachLine(t *testing.T) {
	m, out := menuFixture(t, "")
	m.ui.terminal = true
	m.homeSummary()
	for _, want := range []string{"  ! 未配对    请选择「设备配对」", "  ! 供给账号  尚未选择"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q\n%s", want, out)
		}
	}
}

func TestMenuHomeSummaryIsLocal(t *testing.T) {
	m, out := menuFixture(t, "")
	m.homeSummary()
	for _, want := range []string{"  未配对    请选择「设备配对」", "  未运行    「启动 Bee」将在本终端运行", "  供给账号  尚未选择"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q\n%s", want, out)
		}
	}
}

func TestMenuHeadingFollowsLanguageChange(t *testing.T) {
	m, out := menuFixture(t, "1\n1\n2\n0\n0\n")
	e := m.loop("", []menuAction{{"Advanced options", "高级选项", func() error {
		return m.loop(m.text("Advanced options", "高级选项"), []menuAction{{"Language", "语言", m.language}})
	}}})
	if e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(out.String(), "Bee › Advanced options\n") {
		t.Fatal(out.String())
	}
}

func TestMenuBackKeysDoNotLeaveMainMenu(t *testing.T) {
	m, _ := keyFixture(t, "b\x1b1q")
	ran := 0
	if e := m.loop("", []menuAction{{"One", "一", func() error { ran++; return nil }}}); !errors.Is(e, errMenuQuit) || ran != 1 {
		t.Fatal(ran, e)
	}
	m, _ = menuFixture(t, "b\n1\n0\n")
	if e := m.loop("", []menuAction{{"One", "一", func() error { ran++; return nil }}}); e != nil || ran != 2 {
		t.Fatal(ran, e)
	}
}

func TestMenuHighlightKeepsItemsInLine(t *testing.T) {
	m, _ := keyFixture(t, "")
	m.ui.color = true
	m.depth = 2
	list := optionList{labels: []string{"甲", "乙 · 联网查询"}, zero: "返回上级", back: "b 返回"}
	block := m.optionsBlock(list, 2)
	lines := strings.Split(ansiStyle.ReplaceAllString(block, ""), "\n")
	// Highlighted or not, every label starts in the same column.
	if lines[1] != "  1  甲" || lines[2] != "› 2  乙 · 联网查询" || lines[4] != "  0  返回上级" {
		t.Fatalf("%q", lines)
	}
	if strings.Contains(block, "\x1b[1;7m") || !strings.Contains(block, "\x1b[1;36m乙\x1b[0m\x1b[90m · 联网查询") {
		t.Fatalf("%q", block)
	}
}
