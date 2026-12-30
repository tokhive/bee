package bee

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tokhive/bee/beewire"
)

// reviewCommand reads or sets whether this Provider takes Agent mode PR
// review tasks: bee review [on|off|status]. The switch is kept in Hive and is
// separate from every platform's supply switch.
func reviewCommand(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("bee review", flag.ContinueOnError)
	flags.SetOutput(out)
	configPath := flags.String("config", "", "device configuration file")
	// The action may come before the options or after them: flag stops at
	// the first argument that is not an option.
	action := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action, args = args[0], args[1:]
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 1 || flags.NArg() == 1 && action != "" {
		return errors.New("usage: bee review [on|off|status]")
	}
	if flags.NArg() == 1 {
		action = flags.Arg(0)
	}
	if action == "" {
		action = "status"
	}
	if action != "on" && action != "off" && action != "status" {
		return errors.New("usage: bee review [on|off|status]")
	}
	if *configPath == "" {
		directory, err := os.UserConfigDir()
		if err != nil {
			return errors.New("failed to locate user configuration directory; use --config")
		}
		*configPath = filepath.Join(directory, "tokhive", "bee.json")
	}
	state, err := readState(*configPath)
	if err != nil {
		return err
	}
	if state.Credential == "" {
		return errors.New("not paired; run bee login first")
	}
	if state.Hive, err = hiveOrigin(state.Hive); err != nil {
		return err
	}
	if len(state.Credential) != 47 || !strings.HasPrefix(state.Credential, "bee_") {
		return errors.New("invalid device credential in Bee configuration")
	}
	var result beewire.AgentReviewSwitch
	if action == "status" {
		err = callState(ctx, httpClient(), state, "/api/bee/agent-review", http.MethodGet, nil, &result)
	} else {
		err = callState(ctx, httpClient(), state, "/api/bee/agent-review", http.MethodPut, beewire.AgentReviewSwitch{Enabled: action == "on"}, &result)
	}
	if err != nil {
		return err
	}
	if result.Enabled {
		fmt.Fprintln(out, "PR review tasks: on")
		fmt.Fprintln(out, "Bee reviews pull requests, and scans them for security problems, with this machine's Claude Code or Antigravity CLI sign-in and sees the code of the repositories it works on.")
	} else {
		fmt.Fprintln(out, "PR review tasks: off")
	}
	fmt.Fprintln(out, "This is separate from supplying Claude: bee pause and bee resume do not change it.")
	for _, r := range reviewReadinessOf(ctx, "", *configPath) {
		label := reviewExecutorLabel(r.Executor)
		switch {
		case !r.Installed:
			fmt.Fprintf(out, "%s: not installed\n", label)
		case r.Blocked != "":
			fmt.Fprintf(out, "%s: refused, %s. Remove it to take these tasks: a third-party API cannot vouch for the model.\n", label, r.Blocked)
		case r.NotReady.Why != "":
			fmt.Fprintf(out, "%s: not taking tasks, %s. To fix: %s.\n", label, r.NotReady.Why, r.NotReady.Fix)
		case time.Now().Before(r.PausedUntil):
			fmt.Fprintf(out, "%s: paused, near or at its usage limit until %s.\n", label, r.PausedUntil.UTC().Format(time.RFC3339))
		case r.PendingRecheck:
			fmt.Fprintf(out, "%s: paused, waiting for a usage recheck before resuming.\n", label)
		case time.Now().Before(r.QuotaExhaustedUntil):
			fmt.Fprintf(out, "%s: ready (worker has not paused yet), but local usage reports quota exhausted until %s.\n", label, r.QuotaExhaustedUntil.UTC().Format(time.RFC3339))
		default:
			fmt.Fprintf(out, "%s: ready\n", label)
		}
		for _, warning := range r.Warnings {
			fmt.Fprintf(out, "  note: %s is set; reviews ignore it and check that claude answers from Anthropic\n", warning)
		}
	}
	return nil
}
