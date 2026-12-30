package bee

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/tokhive/bee/logx"
)

// installUI formats login, setup and installer handoff prompts; it never changes service configuration.
type installUI struct {
	lang                       string
	terminal, color, installer bool
}

func newInstallUI(out io.Writer) (installUI, error) {
	lang := os.Getenv("BEE_LANG")
	if lang != "" && lang != "zh" && lang != "en" {
		return installUI{}, fmt.Errorf("invalid BEE_LANG %q; allowed values: zh, en", lang)
	}
	if lang == "" {
		lang = "en"
	}
	terminal := logx.Readable(out) && os.Getenv("TERM") != "dumb"
	return installUI{lang: lang, terminal: terminal, color: terminal && os.Getenv("NO_COLOR") == "", installer: os.Getenv("BEE_INSTALL_UI") == "1"}, nil
}

func (ui installUI) text(en, zh string) string {
	if ui.lang == "zh" {
		return zh
	}
	return en
}

// status prints a result line. In a terminal a one-column mark and a space
// sit in the two columns that indented text leaves free, so the message
// lines up with the notes and fields around it, as do its further lines.
// Only the mark takes color; a bold color code ("1;…") makes the message
// bold too.
func (ui installUI) status(out io.Writer, icon, color, en, zh string) {
	message := ui.text(en, zh)
	if !ui.terminal {
		fmt.Fprintln(out, message)
		return
	}
	message = strings.ReplaceAll(message, "\n", "\n  ")
	if ui.color {
		if strings.HasPrefix(color, "1;") {
			message = "\x1b[1m" + message + "\x1b[0m"
		}
		icon = "\x1b[" + color + "m" + icon + "\x1b[0m"
	}
	fmt.Fprintln(out, icon+" "+message)
}
