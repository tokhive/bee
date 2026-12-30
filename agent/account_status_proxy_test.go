package bee

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
)

// refusingProxy is a local HTTP proxy that records each CONNECT it is asked
// for and refuses it, so no request reaches the real upstream.
func refusingProxy(t *testing.T) (address string, seen func() []string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	var mu sync.Mutex
	var requests []string
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(conn).ReadString('\n')
			mu.Lock()
			requests = append(requests, strings.TrimSpace(line))
			mu.Unlock()
			conn.Write([]byte("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n"))
			conn.Close()
		}
	}()
	return listener.Addr().String(), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), requests...)
	}
}

// The online checks send the account's access token upstream, so they leave
// through egress.json's connect_proxy, as bee run's requests do.
func TestAccountStatusChecksLeaveThroughTheConfiguredProxy(t *testing.T) {
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(name, "")
	}
	for _, tc := range []struct{ platform, upstream string }{{"openai", "chatgpt.com:443"}, {"claude", "api.anthropic.com:443"}} {
		t.Run(tc.platform, func(t *testing.T) {
			proxy, seen := refusingProxy(t)
			directory := t.TempDir()
			egress := map[string]any{"connect_proxy": "http://" + proxy, "targets": []string{tc.upstream}}
			if tc.platform == "openai" {
				egress["codex"] = map[string]string{"home": codexHome(t, time.Now().Add(time.Hour)), "store": "file"}
				egress["capabilities"] = map[string]any{}
			} else {
				claudeDir := filepath.Join(directory, "claude")
				if err := os.Mkdir(claudeDir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := writePrivateFile(filepath.Join(claudeDir, ".credentials.json"), claudeSample(time.Now().Add(time.Hour)), ".fixture-*"); err != nil {
					t.Fatal(err)
				}
				egress["claude"] = map[string]any{"store": "file", "config_dir": claudeDir, "capabilities": true}
			}
			raw, _ := json.Marshal(egress)
			if err := writePrivateFile(filepath.Join(directory, "egress.json"), raw, ".fixture-*"); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			err := Run(ctx, []string{"account-status", "--platform", tc.platform, "--verify", "--config", filepath.Join(directory, "bee.json")}, &out)
			if err == nil {
				t.Fatalf("a check the proxy refused succeeded:\n%s", out.String())
			}
			requests := seen()
			if len(requests) == 0 || !strings.HasPrefix(requests[0], "CONNECT "+tc.upstream) {
				t.Fatalf("proxy saw %q", requests)
			}
			// The sign-in read here stays in the report beside the failed check.
			if !strings.Contains(out.String(), "Check failed:") || !strings.Contains(out.String(), "State:") {
				t.Fatalf("report:\n%s", out.String())
			}
		})
	}
}

// Only a ready answer checks the Codex access token; a rate-limited one has
// not reached the account.
func TestCodexCheckNeedsAReadyAnswer(t *testing.T) {
	retry := time.Now().Add(time.Minute)
	if err := codexCheckProblem(map[string]any{"capabilities": beewire.Capabilities{Status: "ready"}}); err != nil {
		t.Fatal(err)
	}
	for name, checked := range map[string]map[string]any{
		"rate limited": {"capabilities": beewire.Capabilities{Status: "rate_limited", RetryAt: &retry}},
		"unknown":      {"capabilities": beewire.Capabilities{Status: "unknown"}, "capabilities_unknown_reason": "HTTP 500"},
		"no answer":    {},
	} {
		if err := codexCheckProblem(checked); err == nil {
			t.Errorf("%s counted as a check", name)
		} else if name == "rate limited" && !strings.Contains(err.Error(), "try again after") {
			t.Errorf("rate limited: %v", err)
		}
	}
}

// A check that failed established nothing: the next step is to fix it, not to
// add --verify again or confirm an account nobody has identified.
func TestAFailedCheckDoesNotSuggestVerifyingOrConfirming(t *testing.T) {
	for _, status := range []string{"ready", "confirmation_required"} {
		report := accountReport{
			Platform:     "claude",
			Local:        map[string]any{"status": "available"},
			Hive:         &hiveAccountView{Status: status, AccountFingerprint: "confirmed-fingerprint", PendingFingerprint: "pending-fingerprint"},
			onlineFailed: true,
		}
		report.Match = accountMatch(report)
		next := accountNextStep(report)
		if report.Match != "unknown" || strings.Contains(next, "--verify") || strings.Contains(next, "confirm-account") || !strings.Contains(next, "run this again") {
			t.Fatalf("%s: match %q, next step %q", status, report.Match, next)
		}
	}
}
