package bee

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/tokhive/bee/beewire"
)

// menuRemovalFixture is removeAccountFixture opened in the menu.
func menuRemovalFixture(t *testing.T, held beewire.PlatformAccount, status int, input string) (*managementMenu, *bytes.Buffer, func() int32) {
	t.Helper()
	configPath, deletes := removeAccountFixture(t, held, status)
	m, out := menuFixture(t, input)
	m.configPath, m.egressPath = configPath, defaultEgressPath(configPath)
	return m, out, deletes.Load
}

func suppliesGoogle(t *testing.T, m *managementMenu) bool {
	t.Helper()
	supplied, err := m.supplies(beewire.GooglePlatform)
	if err != nil {
		t.Fatal(err)
	}
	return supplied
}

// runAsService has an active background service hold the configuration until
// it is stopped; onStop runs as it stops.
func runAsService(t *testing.T, m *managementMenu, onStop func()) *[]string {
	t.Helper()
	s, _ := managedFixture(t)
	unlock, err := lockDevice(m.configPath)
	if err != nil {
		t.Fatal(err)
	}
	stopped := false
	release := func() {
		if !stopped {
			stopped = true
			unlock()
		}
	}
	t.Cleanup(release)
	active, calls := "active", []string{}
	s.execute = func(_ context.Context, _ string, args []string, _ io.Reader, _ io.Writer) (string, error) {
		if args[0] == "show" {
			return "LoadState=loaded\nActiveState=" + active + "\nUnitFileState=enabled\nUser=dayong\nFragmentPath=" + s.unitPath + "\nDropInPaths=\nNeedDaemonReload=no\n", nil
		}
		action := args[len(args)-2]
		calls = append(calls, action)
		switch action {
		case "stop":
			active = "inactive"
			release()
			if onStop != nil {
				onStop()
			}
		case "start":
			active = "active"
		}
		return "", nil
	}
	m.service = s
	return &calls
}

func TestMenuRemovesAndReleasesAnAccount(t *testing.T) {
	m, out, deletes := menuRemovalFixture(t, confirmedAccount, 200, "1\n")
	if err := m.removeAccount("google"); err != nil {
		t.Fatal(err, out)
	}
	if deletes() != 1 || suppliesGoogle(t, m) {
		t.Fatalf("removals = %d; %s", deletes(), out)
	}
	// The rest of the supply file stays.
	if cfg := writtenEgress(t, m.egressPath); cfg["codex"] == nil || cfg["vertex_api"] == nil {
		t.Fatal(cfg)
	}
	for _, want := range []string{"Hive 会释放它", "本机停止供给它", "Google (Antigravity) 账号已删除"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q\n%s", want, out)
		}
	}
}

func TestMenuRemoveAccountCancelChangesNothing(t *testing.T) {
	m, out, deletes := menuRemovalFixture(t, confirmedAccount, 200, "0\n")
	calls := runAsService(t, m, nil)
	if err := m.removeAccount("google"); err != nil {
		t.Fatal(err, out)
	}
	if deletes() != 0 || !suppliesGoogle(t, m) || len(*calls) != 0 {
		t.Fatalf("removals = %d, calls = %v; %s", deletes(), *calls, out)
	}
}

// Stop supplying leaves the account registered; the page still offers to
// release it, and says so when nothing is left to remove.
func TestMenuReleasesAnAccountNoLongerSupplied(t *testing.T) {
	m, out, deletes := menuRemovalFixture(t, confirmedAccount, 200, "1\n")
	if err := removeEgressSource(m.ctx, m.egressPath, "google"); err != nil {
		t.Fatal(err)
	}
	if err := m.removeAccount("google"); err != nil || deletes() != 1 {
		t.Fatalf("err = %v, removals = %d; %s", err, deletes(), out)
	}
	if !strings.Contains(out.String(), "没有供给它") {
		t.Fatal(out)
	}

	m, out, deletes = menuRemovalFixture(t, beewire.PlatformAccount{Status: "not_configured"}, 200, "")
	if err := os.Remove(m.egressPath); err != nil {
		t.Fatal(err)
	}
	if err := m.removeAccount("google"); err != nil || deletes() != 0 || !strings.Contains(out.String(), "无需删除") {
		t.Fatalf("err = %v, removals = %d; %s", err, deletes(), out)
	}
}

func TestMenuRemoveAccountIsOnBothPages(t *testing.T) {
	m, out, _ := menuRemovalFixture(t, confirmedAccount, 200, "0\n")
	for _, supplied := range []bool{true, false} {
		m.in.Reset(strings.NewReader("0\n"))
		out.Reset()
		if err := m.platformMenu("google"); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "删除并释放账号") || strings.Contains(out.String(), "停止供给（从本机移除）") != supplied {
			t.Fatalf("supplied = %v; %s", supplied, out)
		}
		if supplied {
			if err := removeEgressSource(m.ctx, m.egressPath, "google"); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// Hive refusing leaves this machine as it is, and the service runs again.
func TestMenuRemoveAccountHiveRefuses(t *testing.T) {
	for status, want := range map[int]string{500: "本机没有做任何更改", 405: "还不支持释放账号"} {
		m, out, _ := menuRemovalFixture(t, confirmedAccount, status, "1\n")
		calls := runAsService(t, m, nil)
		err := m.removeAccount("google")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%d: err = %v; %s", status, err, out)
		}
		if !suppliesGoogle(t, m) || !slices.Equal(*calls, []string{"stop", "start"}) {
			t.Fatalf("%d: calls = %v; %s", status, *calls, out)
		}
	}
}

func TestMenuRemovesAnAccountAroundTheBackgroundService(t *testing.T) {
	m, out, deletes := menuRemovalFixture(t, confirmedAccount, 200, "1\n")
	calls := runAsService(t, m, nil)
	if err := m.removeAccount("google"); err != nil {
		t.Fatal(err, out)
	}
	if deletes() != 1 || suppliesGoogle(t, m) || !slices.Equal(*calls, []string{"stop", "start"}) || !strings.Contains(out.String(), "后台服务会先停止再重新启动") {
		t.Fatalf("removals = %d, calls = %v; %s", deletes(), *calls, out)
	}
}

// Once Hive forgot the account, a Bee that still supplies it would register
// it again, so the service is not started.
func TestMenuKeepsTheServiceStoppedWhenTheAccountStaysInTheSupplyFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to read-only directories")
	}
	m, out, deletes := menuRemovalFixture(t, confirmedAccount, 200, "1\n")
	directory := strings.TrimSuffix(m.egressPath, "/egress.json")
	t.Cleanup(func() { os.Chmod(directory, 0o700) })
	calls := runAsService(t, m, func() { os.Chmod(directory, 0o500) })
	err := m.removeAccount("google")
	if !errors.Is(err, errStayStopped) || deletes() != 1 {
		t.Fatalf("err = %v, removals = %d; %s", err, deletes(), out)
	}
	if !slices.Equal(*calls, []string{"stop"}) {
		t.Fatalf("calls = %v", *calls)
	}
}

// Another Bee, such as one in another terminal, has to be stopped by hand.
func TestMenuRemoveAccountRefusesWhileAnotherBeeRuns(t *testing.T) {
	m, out, deletes := menuRemovalFixture(t, confirmedAccount, 200, "1\n")
	unlock, err := lockDevice(m.configPath)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := m.removeAccount("google"); !errors.Is(err, ErrAlreadyRunning) || deletes() != 0 || !suppliesGoogle(t, m) {
		t.Fatalf("err = %v, removals = %d; %s", err, deletes(), out)
	}
}

// The service ran until it was stopped, so the account may no longer be the
// one the page asked about; then nothing is removed.
func TestMenuRemoveAccountStopsWhenTheAccountChanged(t *testing.T) {
	m, out, deletes := menuRemovalFixture(t, confirmedAccount, 200, "1\n")
	changed, _ := removeAccountFixture(t, beewire.PlatformAccount{Status: "ready", AccountFingerprint: strings.Repeat("cd", 32)}, 200)
	other, err := readState(changed)
	if err != nil {
		t.Fatal(err)
	}
	first, err := readState(m.configPath)
	if err != nil {
		t.Fatal(err)
	}
	// One address answers for the first account, then for the second.
	stopped := false
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := first.Hive
		if stopped {
			target = other.Hive
		}
		origin, _ := url.Parse(target)
		httputil.NewSingleHostReverseProxy(origin).ServeHTTP(w, r)
	}))
	defer hive.Close()
	moved := first
	moved.Hive = hive.URL
	if err := saveState(m.configPath, moved); err != nil {
		t.Fatal(err)
	}
	calls := runAsService(t, m, func() { stopped = true })
	if err := m.removeAccount("google"); err == nil || !strings.Contains(err.Error(), "账号发生了变化") {
		t.Fatalf("err = %v; %s", err, out)
	}
	if deletes() != 0 || !suppliesGoogle(t, m) || !slices.Equal(*calls, []string{"stop", "start"}) {
		t.Fatalf("removals = %d, calls = %v", deletes(), *calls)
	}
}
