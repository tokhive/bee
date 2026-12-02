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

	"github.com/tokhive/bee/beewire"
)

// reviewCommand reads or sets whether this Provider takes Agent mode PR
// review tasks: bee review [on|off|status]. The switch is kept in Hive and is
// separate from every platform's supply switch.
func reviewCommand(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("bee review", flag.ContinueOnError)
	flags.SetOutput(out)
	configPath := flags.String("config", "", "device configuration file")
	if err := flags.Parse(args); err != nil {
		return err
	}
	action := "status"
	if flags.NArg() > 1 {
		return errors.New("usage: bee review [on|off|status]")
	}
	if flags.NArg() == 1 {
		action = flags.Arg(0)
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
		fmt.Fprintln(out, "Bee reviews pull requests with this machine's Claude Code sign-in and sees the code of the repositories it reviews.")
	} else {
		fmt.Fprintln(out, "PR review tasks: off")
	}
	fmt.Fprintln(out, "This is separate from supplying Claude: bee pause and bee resume do not change it.")
	return nil
}
