package bee

import (
	"bufio"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/term"
	"golang.org/x/text/width"
)

// In a terminal the menu reads single keys: a number acts at once, arrows
// move a highlight and Enter takes it, in menus and in the questions inside
// them alike. Each page starts on a cleared screen; within a page only the
// block of options under the cursor is drawn again in place, so results and
// messages above it stay. Anything else (pipes, TERM=dumb, BEE_MENU=lines)
// keeps the numbered line prompts.
const (
	keyUp        = "\x00up"
	keyDown      = "\x00down"
	keyLeft      = "\x00left"
	keyEnter     = "\x00enter"
	keyEsc       = "\x00esc"
	keyBackspace = "\x00backspace"
	keyCtrlC     = "\x00ctrl-c"
	keyCtrlD     = "\x00ctrl-d"
	keyOther     = "\x00other"
)

// enableKeys turns on single-key input when both ends are a terminal.
func (m *managementMenu) enableKeys() {
	if !m.ui.terminal || os.Getenv("BEE_MENU") == "lines" || m.terminalIn == nil {
		return
	}
	in, out := int(m.terminalIn.Fd()), int(os.Stdout.Fd())
	if !term.IsTerminal(in) || !term.IsTerminal(out) {
		return
	}
	m.keys = true
	m.rawMode = func() (func(), error) {
		state, err := term.MakeRaw(in)
		if err != nil {
			return nil, err
		}
		return func() { _ = term.Restore(in, state) }, nil
	}
	m.columns = func() int {
		if w, _, err := term.GetSize(out); err == nil && w > 0 {
			return w
		}
		return 80
	}
}

// readKey reads one key with the terminal in raw mode for that key only, so
// everything printed between keys keeps the terminal's own line handling.
func (m *managementMenu) readKey() (string, error) {
	if err := m.ctx.Err(); err != nil {
		return "", err
	}
	if m.rawMode != nil {
		restore, err := m.rawMode()
		if err != nil {
			return "", err
		}
		defer restore()
	}
	type answer struct {
		k string
		e error
	}
	ch := make(chan answer, 1)
	// As in rawLine, a signal ends the menu without a second reader.
	go func() { k, e := decodeKey(m.in); ch <- answer{k, e} }()
	select {
	case <-m.ctx.Done():
		return "", m.ctx.Err()
	case a := <-ch:
		return a.k, inputError(a.e)
	}
}

func decodeKey(r *bufio.Reader) (string, error) {
	b, err := r.ReadByte()
	if err != nil {
		return "", err
	}
	switch b {
	case 3:
		return keyCtrlC, nil
	case 4:
		return keyCtrlD, nil
	case '\r', '\n':
		return keyEnter, nil
	case 8, 0x7f:
		return keyBackspace, nil
	case 0x1b:
		// A terminal sends an escape sequence in one write, so its rest is
		// already buffered; Esc alone has nothing after it.
		if r.Buffered() == 0 {
			return keyEsc, nil
		}
		if next, _ := r.Peek(1); len(next) == 0 || (next[0] != '[' && next[0] != 'O') {
			return keyEsc, nil
		}
		r.ReadByte()
		for {
			c, err := r.ReadByte()
			if err != nil {
				return keyOther, nil
			}
			if c >= 0x40 && c <= 0x7e {
				switch c {
				case 'A':
					return keyUp, nil
				case 'B':
					return keyDown, nil
				case 'D':
					return keyLeft, nil
				}
				return keyOther, nil
			}
		}
	}
	if b >= 0x80 {
		r.UnreadByte()
		c, _, err := r.ReadRune()
		return string(c), err
	}
	return string(rune(b)), nil
}

func isDigitKey(key string) bool { return len(key) == 1 && key[0] >= '0' && key[0] <= '9' }

// digitChoice adds a digit key to the number typed so far. done is set once
// no longer number could follow, so 1–9 act at once in a short menu and 1
// waits for a second digit (or Enter) only where 10 or more exists. A number
// past the end starts over.
func digitChoice(pending, key string, max int) (next string, n int, done bool) {
	n, _ = strconv.Atoi(pending + key)
	switch {
	case n > max:
		return "", 0, false
	case n == 0 || n*10 > max:
		return "", n, true
	}
	return pending + key, n, false
}

// menuSelection is what one menu prompt ended in: an item (0 for back), or a
// request to draw the menu again.
type menuSelection struct {
	n      int
	redraw bool
}

// optionList is a numbered list on screen: a menu's actions or the answers
// to one question. Item 0 (Back, Exit or Cancel) sits below the others.
type optionList struct {
	labels []string
	zero   string
	// back is the hint for b, Esc and ←, which choose item 0; empty where
	// they do nothing (the main menu, whose 0 leaves Bee).
	back string
	// yesNo lets y and n answer a confirmation.
	yesNo bool
}

func (m *managementMenu) actionList(actions []menuAction) optionList {
	list := optionList{zero: m.text("Exit", "退出")}
	if m.depth > 1 {
		list.zero, list.back = m.text("Back", "返回上级"), m.text("b back", "b 返回")
	}
	for _, a := range actions {
		list.labels = append(list.labels, m.text(a.en, a.zh))
	}
	return list
}

// order is the highlight's path: the actions, then Back/Exit below them.
func moveCursor(cursor, max, step int) int {
	i := cursor - 1
	if cursor == 0 {
		i = max
	}
	i = (i + step + max + 1) % (max + 1)
	if i == max {
		return 0
	}
	return i + 1
}

func (m *managementMenu) selectKey(list optionList, cursor *int, afterResult bool, rows *int) (menuSelection, error) {
	max := len(list.labels)
	if afterResult {
		hints := []string{m.text("Enter shows the menu", "回车显示菜单"), m.text("a number runs it", "数字直接执行")}
		if list.back != "" {
			hints = append(hints, list.back)
		}
		hints = append(hints, m.text("q quit", "q 退出"))
		fmt.Fprintln(m.out, "\n"+m.styled("90", "  "+strings.Join(hints, " · ")))
	}
	pending := ""
	for {
		k, err := m.readKey()
		if err != nil {
			return menuSelection{}, err
		}
		if list.yesNo {
			switch k {
			case "y", "Y":
				k = "1"
			case "n", "N":
				k = "0"
			}
		}
		switch k {
		case keyCtrlC, "q", "Q":
			return menuSelection{}, errMenuQuit
		case keyCtrlD:
			return menuSelection{}, errInputEnded
		case "b", "B", keyEsc, keyLeft:
			// The main menu has nowhere to go back to; 0 and q leave it.
			if list.back != "" {
				return menuSelection{n: 0}, nil
			}
			continue
		case keyBackspace:
			pending = ""
			continue
		case keyEnter:
			if pending != "" {
				n, _ := strconv.Atoi(pending)
				return menuSelection{n: n}, nil
			}
			if afterResult {
				return menuSelection{redraw: true}, nil
			}
			return menuSelection{n: *cursor}, nil
		case keyUp, keyDown, "k", "j":
			if afterResult {
				return menuSelection{redraw: true}, nil
			}
			step := 1
			if k == keyUp || k == "k" {
				step = -1
			}
			pending = ""
			*cursor = moveCursor(*cursor, max, step)
			m.redrawOptions(list, *cursor, rows)
			continue
		}
		if !isDigitKey(k) {
			if afterResult && strings.HasPrefix(k, "\x00") {
				return menuSelection{redraw: true}, nil
			}
			continue
		}
		next, n, done := digitChoice(pending, k, max)
		pending = next
		if done || next != "" {
			*cursor = n
			if !afterResult {
				m.redrawOptions(list, n, rows)
			}
		}
		if done {
			return menuSelection{n: n}, nil
		}
	}
}

// pickKey asks one question as a list the arrows move through; the answer
// stays highlighted on screen.
func (m *managementMenu) pickKey(list optionList, cursor int) (int, error) {
	rows := 0
	m.drawOptions(list, cursor, &rows)
	choice, err := m.selectKey(list, &cursor, false, &rows)
	return choice.n, err
}

// optionsBlock is the list, item 0 and the key hint, with the highlight on
// cursor. It opens with a blank line, so it stands apart from what is above.
func (m *managementMenu) optionsBlock(list optionList, cursor int) string {
	var b strings.Builder
	b.WriteString("\n")
	line := func(n int, label string) {
		// The highlight changes colour and weight only, never width, so the
		// item stays in line with the others; › marks it without colour too.
		marker, number := "  ", m.styled("36", strconv.Itoa(n))
		// What follows " · " qualifies the item; it stays quieter.
		head, tail, qualified := strings.Cut(label, " · ")
		if n == cursor {
			marker = m.styled("1;36", "›") + " "
			number = m.styled("1;36", strconv.Itoa(n))
			head = m.styled("1;36", head)
		}
		if qualified {
			head += m.styled("90", " · "+tail)
		}
		fmt.Fprintf(&b, "%s%s  %s\n", marker, number, head)
	}
	for i, label := range list.labels {
		line(i+1, label)
	}
	b.WriteString("\n")
	line(0, list.zero)
	hints := []string{m.text("↑↓ move", "↑↓ 选择"), m.text("Enter select", "回车确认"), m.text("number jumps", "数字直达")}
	if list.back != "" {
		hints = append(hints, list.back)
	}
	hints = append(hints, m.text("q quit", "q 退出"))
	b.WriteString("\n" + m.styled("90", "  "+strings.Join(hints, " · ")) + "\n")
	return b.String()
}

func (m *managementMenu) drawOptions(list optionList, cursor int, rows *int) {
	block := m.optionsBlock(list, cursor)
	fmt.Fprint(m.out, block)
	*rows = m.screenRows(block)
}

// redrawOptions moves back over the block just printed and prints it again.
func (m *managementMenu) redrawOptions(list optionList, cursor int, rows *int) {
	if *rows > 0 {
		fmt.Fprintf(m.out, "\r\x1b[%dA\x1b[J", *rows)
	}
	m.drawOptions(list, cursor, rows)
}

// clearScreen starts a page at the top of an empty screen in key mode, so
// moving between pages does not stack one menu under another.
func (m *managementMenu) clearScreen() {
	if m.keys {
		fmt.Fprint(m.out, "\x1b[H\x1b[2J")
		m.repaints++
	}
}

var ansiStyle = regexp.MustCompile("\x1b\\[[0-9;]*m")

// screenRows is how many terminal rows text takes, counting wide characters
// as two columns and long lines as wrapping.
func (m *managementMenu) screenRows(text string) int {
	columns := 80
	if m.columns != nil {
		columns = m.columns()
	}
	rows := 0
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		rows += max(1, (displayWidth(line)+columns-1)/columns)
	}
	return rows
}

// displayWidth is how many terminal columns text takes, without its colours.
func displayWidth(text string) int {
	w := 0
	for _, r := range ansiStyle.ReplaceAllString(text, "") {
		switch width.LookupRune(r).Kind() {
		case width.EastAsianWide, width.EastAsianFullwidth:
			w += 2
		default:
			w++
		}
	}
	return w
}
