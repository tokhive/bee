package bee

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/term"
	"golang.org/x/text/width"
)

// In a terminal the menu reads single keys: a number acts at once, arrows
// move a highlight and Enter takes it. Nothing is cleared: only the block of
// options under the cursor is drawn again in place, so results and messages
// above it stay on screen. Anything else (pipes, TERM=dumb, BEE_MENU=lines)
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
		return a.k, a.e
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

func (m *managementMenu) selectKey(actions []menuAction, cursor *int, afterResult bool, rows *int) (menuSelection, error) {
	max := len(actions)
	if afterResult {
		hints := []string{m.text("Enter shows the menu", "回车显示菜单"), m.text("a number runs it", "数字直接执行")}
		if m.depth > 1 {
			hints = append(hints, m.text("b back", "b 返回"))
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
		switch k {
		case keyCtrlC, "q", "Q":
			return menuSelection{}, errMenuQuit
		case keyCtrlD:
			return menuSelection{}, io.EOF
		case "b", "B", keyEsc, keyLeft:
			// The main menu has nowhere to go back to; 0 and q leave it.
			if m.depth > 1 {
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
			m.redrawOptions(actions, *cursor, rows)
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
				m.redrawOptions(actions, n, rows)
			}
		}
		if done {
			return menuSelection{n: n}, nil
		}
	}
}

// chooseKey is choose for a single key; the options are already printed.
func (m *managementMenu) chooseKey(prompt string, max int) (int, error) {
	fmt.Fprint(m.out, prompt)
	pending := ""
	for {
		k, err := m.readKey()
		if err != nil {
			fmt.Fprintln(m.out)
			return 0, err
		}
		switch k {
		case keyCtrlC, "q", "Q":
			fmt.Fprintln(m.out, "q")
			return 0, errMenuQuit
		case keyCtrlD:
			fmt.Fprintln(m.out)
			return 0, io.EOF
		case "b", "B", keyEsc, keyLeft:
			fmt.Fprintln(m.out, "0")
			return 0, nil
		case keyBackspace:
			if pending != "" {
				fmt.Fprint(m.out, strings.Repeat("\b \b", len(pending)))
			}
			pending = ""
			continue
		case keyEnter:
			if pending != "" {
				n, _ := strconv.Atoi(pending)
				fmt.Fprintln(m.out)
				return n, nil
			}
			continue
		}
		if !isDigitKey(k) {
			continue
		}
		next, n, done := digitChoice(pending, k, max)
		if done {
			fmt.Fprintln(m.out, strconv.Itoa(n)[len(pending):])
			return n, nil
		}
		if pending != "" {
			fmt.Fprint(m.out, strings.Repeat("\b \b", len(pending)))
		}
		fmt.Fprint(m.out, next)
		pending = next
	}
}

// confirmKey is the confirmation's single key: 1 or y confirms; 0, n, b,
// Esc and Enter cancel.
func (m *managementMenu) confirmKey(prompt string) (bool, error) {
	fmt.Fprint(m.out, prompt)
	for {
		k, err := m.readKey()
		if err != nil {
			fmt.Fprintln(m.out)
			return false, err
		}
		switch k {
		case "1", "y", "Y":
			fmt.Fprintln(m.out, "1")
			return true, nil
		case "0", "n", "N", "b", "B", keyEsc, keyEnter:
			fmt.Fprintln(m.out, "0")
			return false, nil
		case "q", "Q", keyCtrlC:
			fmt.Fprintln(m.out, "q")
			return false, errMenuQuit
		case keyCtrlD:
			fmt.Fprintln(m.out)
			return false, io.EOF
		}
	}
}

// optionsBlock is the menu's actions, Back/Exit and the key hint, with the
// highlight on cursor.
func (m *managementMenu) optionsBlock(actions []menuAction, cursor int) string {
	var b strings.Builder
	line := func(n int, label string) {
		marker := "  "
		number := m.styled("36", strconv.Itoa(n))
		if n == cursor {
			marker = m.styled("1;36", "›") + " "
			if m.ui.color {
				label = m.styled("1;7", " "+label+" ")
			}
		}
		fmt.Fprintf(&b, "%s%s  %s\n", marker, number, label)
	}
	for i, a := range actions {
		line(i+1, m.text(a.en, a.zh))
	}
	b.WriteString("\n")
	back := m.text("Back", "返回上级")
	if m.depth == 1 {
		back = m.text("Exit", "退出")
	}
	line(0, back)
	hints := []string{m.text("↑↓ move", "↑↓ 选择"), m.text("Enter select", "回车确认"), m.text("number jumps", "数字直达")}
	if m.depth > 1 {
		hints = append(hints, m.text("b back", "b 返回"))
	}
	hints = append(hints, m.text("q quit", "q 退出"))
	b.WriteString("\n" + m.styled("90", "  "+strings.Join(hints, " · ")) + "\n")
	return b.String()
}

func (m *managementMenu) drawOptions(actions []menuAction, cursor int, rows *int) {
	block := m.optionsBlock(actions, cursor)
	fmt.Fprint(m.out, block)
	*rows = m.screenRows(block)
}

// redrawOptions moves back over the block just printed and prints it again.
func (m *managementMenu) redrawOptions(actions []menuAction, cursor int, rows *int) {
	if *rows > 0 {
		fmt.Fprintf(m.out, "\r\x1b[%dA\x1b[J", *rows)
	}
	m.drawOptions(actions, cursor, rows)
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
		w := 0
		for _, r := range ansiStyle.ReplaceAllString(line, "") {
			switch width.LookupRune(r).Kind() {
			case width.EastAsianWide, width.EastAsianFullwidth:
				w += 2
			default:
				w++
			}
		}
		rows += max(1, (w+columns-1)/columns)
	}
	return rows
}
