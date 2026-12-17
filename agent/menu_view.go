package bee

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Rendering stays local to the menu; CLI commands and redirected output keep
// their existing formats. Color never carries meaning without a text label.
func (m *managementMenu) styled(code, text string) string {
	if !m.ui.color {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}
func (m *managementMenu) page(title string) {
	heading := m.text("Bee management", "Bee 管理")
	// The full path from the main menu, so a page always says where it is.
	var parts []string
	for _, part := range m.trail {
		parts = append(parts, m.translated(part))
	}
	if title = m.translated(title); title != "" && (len(parts) == 0 || parts[len(parts)-1] != title) {
		parts = append(parts, title)
	}
	if len(parts) > 0 {
		heading = "Bee › " + strings.Join(parts, " › ")
	}
	if m.ui.terminal {
		heading = "🐝 " + heading
	}
	rule := "----------------------------------------"
	if m.ui.terminal {
		rule = "────────────────────────────────────────"
	}
	fmt.Fprintln(m.out, "\n"+m.styled("1;36", heading))
	fmt.Fprintln(m.out, m.styled("90", rule))
}
func (m *managementMenu) option(n int, label string) {
	fmt.Fprintf(m.out, "  %s  %s\n", m.styled("36", fmt.Sprint(n)), label)
}
func (m *managementMenu) field(en, zh, value string) {
	if value == "" {
		value = "—"
	}
	fmt.Fprintf(m.out, "  %s  %s\n", m.styled("90", m.text(en, zh)), value)
}

// fields prints label/value rows with the values lined up in one column.
func (m *managementMenu) fields(rows ...[3]string) {
	labels := make([]string, len(rows))
	widest := 0
	for i, row := range rows {
		labels[i] = m.text(row[0], row[1])
		widest = max(widest, displayWidth(labels[i]))
	}
	for i, row := range rows {
		value := row[2]
		if value == "" {
			value = "—"
		}
		pad := strings.Repeat(" ", widest-displayWidth(labels[i]))
		fmt.Fprintf(m.out, "  %s%s  %s\n", m.styled("90", labels[i]), pad, value)
	}
}

// shownPath shortens the home directory to ~ for reading on screen; Windows
// shells do not expand ~, so its paths stay whole.
func shownPath(path string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" || runtime.GOOS == "windows" {
		return path
	}
	if rest, ok := strings.CutPrefix(path, home+string(filepath.Separator)); ok {
		return "~" + string(filepath.Separator) + rest
	}
	return path
}

func (m *managementMenu) note(en, zh string) {
	fmt.Fprintln(m.out, "  "+m.text(en, zh))
}

// notef is note with the same arguments formatted into either language.
func (m *managementMenu) notef(en, zh string, args ...any) {
	fmt.Fprintln(m.out, "  "+fmt.Sprintf(m.text(en, zh), args...))
}

// ask is the prompt of a typed answer, indented like the page around it.
func (m *managementMenu) ask(en, zh string) (string, error) {
	return m.line("  " + m.text(en, zh))
}
func (m *managementMenu) next(step string) {
	if step == "" {
		return
	}
	fmt.Fprintln(m.out, "  "+m.styled("36", m.text("Next: ", "下一步："))+step)
}
func (m *managementMenu) details(detail string) {
	if detail == "" {
		return
	}
	fmt.Fprintln(m.out, "  "+m.styled("90", m.text("Technical details (original):", "技术详情（原文）：")))
	for _, line := range strings.Split(detail, "\n") {
		fmt.Fprintln(m.out, "    "+line)
	}
}
func (m *managementMenu) back() error { m.navigation++; return nil }
func (m *managementMenu) yesNo(value bool) string {
	if value {
		return m.text("Yes", "是")
	}
	return m.text("No", "否")
}
func platformName(p string) string {
	switch p {
	case "openai":
		return "OpenAI (Codex)"
	case "claude":
		return "Claude Code"
	case "google":
		return "Google (Antigravity)"
	}
	return p
}
