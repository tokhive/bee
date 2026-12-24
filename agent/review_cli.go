package bee

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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
		enabled := action == "on"
		if applied, reached, ctrlErr := setLiveReviewSwitch(ctx, *configPath, state, enabled); reached {
			result.Enabled, err = applied, ctrlErr
		} else {
			err = callState(ctx, httpClient(), state, "/api/bee/agent-review", http.MethodPut, beewire.AgentReviewSwitch{Enabled: enabled}, &result)
			if err == nil && errors.Is(ctrlErr, legacyBee) {
				// The Hive switch changed; make sure the older local worker
				// follows it instead of probing and claiming until its next
				// switch refresh.
				if syncErr := syncLiveReviewSwitch(ctx, *configPath); syncErr != nil {
					err = fmt.Errorf("Hive switched PR review tasks, but the running Bee has not confirmed the change: %w", syncErr)
				}
			}
		}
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
		case r.QuotaExhausted:
			fmt.Fprintf(out, "%s: ready (worker has not paused yet), but local usage reports quota exhausted (reset time unknown).\n", label)
		default:
			fmt.Fprintf(out, "%s: ready\n", label)
		}
		for _, warning := range r.Warnings {
			fmt.Fprintf(out, "  note: %s is set; reviews ignore it and check that claude answers from Anthropic\n", warning)
		}
	}
	return nil
}

func reviewDeviceDigest(state localState) string {
	origin := strings.TrimSpace(state.Hive)
	if normalized, err := hiveOrigin(origin); err == nil {
		origin = normalized
	}
	sum := sha256.Sum256([]byte(origin + "\x00" + state.Credential))
	return hex.EncodeToString(sum[:])
}

// setLiveReviewSwitch routes `bee review on/off` through a running Bee's local
// control PUT so the worker applies the switch and cancels telemetry
// immediately. reached is false only when no Bee is listening on the socket or
// the running Bee is paired with a different device, so post-connect failures
// are propagated instead of silently bypassing the running worker.
// legacyBee reports that the running Bee predates expected_device_digest and
// must be told about a Hive switch change through GET /v1/review.
var legacyBee = errors.New("running Bee predates the guarded review switch")

// syncLiveReviewSwitch asks an older running Bee to refresh its review switch
// from Hive. Its GET handler applies the switch to the local worker.
func syncLiveReviewSwitch(ctx context.Context, configPath string) error {
	socket := controlSocketPath(configPath)
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	transport := &http.Transport{DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) { return dialControl(dctx, socket) }}
	defer transport.CloseIdleConnections()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://bee/v1/review", nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("local Bee returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func setLiveReviewSwitch(ctx context.Context, configPath string, state localState, enabled bool) (applied, reached bool, err error) {
	if configPath == "" {
		return false, false, nil
	}
	socket := controlSocketPath(configPath)
	if !controlSocketSupported(socket) {
		return false, false, nil
	}
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var dialed atomic.Bool
	transport := &http.Transport{
		DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			conn, err := dialControl(dctx, socket)
			if err == nil {
				dialed.Store(true)
			}
			return conn, err
		},
	}
	defer transport.CloseIdleConnections()
	body, err := json.Marshal(struct {
		Enabled              bool   `json:"enabled"`
		ExpectedDeviceDigest string `json:"expected_device_digest"`
	}{
		Enabled:              enabled,
		ExpectedDeviceDigest: reviewDeviceDigest(state),
	})
	if err != nil {
		return false, false, err
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPut, "http://bee/v1/review", bytes.NewReader(body))
	if err != nil {
		return false, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Transport: transport}
	resp, err := client.Do(req)
	if err != nil {
		if !dialed.Load() && isControlListenerAbsent(err) {
			return false, false, nil
		}
		return false, true, fmt.Errorf("local Bee did not confirm the switch change: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var failure struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&failure) == nil {
			if resp.StatusCode == http.StatusConflict && (failure.Error.Code == "device_mismatch" || failure.Error.Code == "not_paired") {
				return false, false, nil
			}
			if resp.StatusCode == http.StatusBadRequest && failure.Error.Code == "invalid_request" {
				// An older Bee rejects expected_device_digest as an unknown
				// field. Fall back to Hive, then let its handler pull the
				// switch from Hive so the running worker applies it at once.
				return false, false, legacyBee
			}
			if failure.Error.Message != "" {
				return false, true, errors.New(failure.Error.Message)
			}
		}
		return false, true, fmt.Errorf("local Bee returned HTTP %d", resp.StatusCode)
	}
	var review controlReview
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&review); err != nil {
		return false, true, err
	}
	if review.Enabled == nil {
		return enabled, true, nil
	}
	return *review.Enabled, true, nil
}
