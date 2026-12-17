package bee

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
)

func TestMenuForegroundCancellationDoesNotCreateSupply(t *testing.T) {
	m, out := pairedMenu(t, "0\n")
	if err := m.foreground(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.egressPath); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "仅保持在线") || !strings.Contains(out.String(), "Ctrl+C") {
		t.Fatal(out.String())
	}
}

func TestMenuForegroundKeepsConfigurationLock(t *testing.T) {
	m, out := pairedMenu(t, "1\n")
	unlock, err := lockState(m.configPath)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err = m.foreground(); err == nil {
		t.Fatal("foreground bypassed running lock")
	}
	if strings.Contains(out.String(), "持续运行中") {
		t.Fatal("reported success before acquiring configuration lock")
	}
}

func TestMenuForegroundUsesExplicitEgress(t *testing.T) {
	m, _ := pairedMenu(t, "1\n")
	m.egressExplicit = true
	m.egressPath += ".missing"
	if err := m.foreground(); err == nil || !strings.Contains(err.Error(), m.egressPath) {
		t.Fatal(err)
	}
}

func TestMenuGuidedStartUsesDefaultSupplyAndRestoresSession(t *testing.T) {
	m, _ := pairedMenu(t, "1\n")
	validStartIdentity(t, m)
	custom := m.egressPath + ".custom"
	m.egressPath, m.egressExplicit = custom, true
	m.configure = func() error {
		if m.egressPath != defaultEgressPath(m.configPath) || m.egressExplicit {
			t.Fatal("guided target", m.egressPath)
		}
		return context.Canceled
	}
	m.service = &managedService{platform: "darwin"}
	if err := m.starts(); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if m.egressPath != custom || !m.egressExplicit {
		t.Fatal("session target lost")
	}
}

func TestMenuPairingUsesRequestedDeviceName(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(beewire.Identity{ID: "synthetic", Name: "Worker One"})
	}))
	defer server.Close()
	m, _ := menuFixture(t, server.URL+"\nWorker One\n1\n")
	if err := m.pairingWithNext(false); err != nil {
		t.Fatal(err)
	}
	state, err := readState(m.configPath)
	if err != nil || state.Name != "Worker One" {
		t.Fatal(state.Name, err)
	}
}

func TestMenuGuidedCancelPairingReturnsWithoutError(t *testing.T) {
	m, _ := menuFixture(t, "0\n")
	m.service = &managedService{platform: "darwin"}
	if err := m.starts(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.configPath); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestMenuGuidedCancelAccountSetupReturnsWithoutError(t *testing.T) {
	m, _ := pairedMenu(t, "0\n")
	validStartIdentity(t, m)
	m.configure = func() error { return m.accountSetup(false) }
	m.service = &managedService{platform: "darwin"}
	if err := m.starts(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.egressPath); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestMenuGuidedSetupCannotRedirectSupplyFile(t *testing.T) {
	m, _ := pairedMenu(t, "1\n/tmp/another-bee-egress.json\n")
	validStartIdentity(t, m)
	m.configure = func() error {
		if err := m.selectEgress(); err != nil {
			return err
		}
		if m.egressPath != defaultEgressPath(m.configPath) {
			t.Fatal("guided setup changed supply target", m.egressPath)
		}
		return context.Canceled
	}
	m.service = &managedService{platform: "darwin"}
	if err := m.starts(); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestMenuGuidedStartOnMacOSRunsForeground(t *testing.T) {
	t.Setenv("CODEX_HOME", codexHome(t, time.Now().Add(time.Hour)))
	m, out := pairedMenu(t, "1\n")
	validStartIdentity(t, m)
	m.setup = menuSetupOptions{platform: "openai", all: true}
	if err := m.configureAccountsWithNext(false); err != nil {
		t.Fatal(err)
	}
	m.service = &managedService{platform: "darwin"}
	m.in.Reset(strings.NewReader("1\n"))
	out.Reset()
	unlock, err := lockState(m.configPath)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	// The lock makes the run end at once; Start Bee's own check for a
	// running Bee is left out so the run is reached.
	m.inUse = func() bool { return false }
	m.service = &managedService{platform: "darwin"}
	if err := m.starts(); !errors.Is(err, ErrAlreadyRunning) || !strings.Contains(out.String(), "正在启动 Bee") {
		t.Fatalf("foreground not attempted: %v\n%s", err, out)
	}
	// Nothing was logged, so no empty log heading sits above the error.
	if strings.Contains(out.String(), "运行日志（原文）") {
		t.Fatal(out.String())
	}
}

func TestMenuStartSeesBeeRunningElsewhere(t *testing.T) {
	m, out, _ := automaticStartFixture(t, "")
	m.service = &managedService{platform: "darwin"}
	unlock, err := lockState(m.configPath)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if !m.deviceInUse() || !strings.Contains(m.serviceSummary(), "另一个终端运行") {
		t.Fatal("a held lock is a Bee running elsewhere")
	}
	if err := m.starts(); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	if !strings.Contains(text, "Bee 已在另一个终端运行") || strings.Contains(text, "正在启动") || strings.Contains(text, "正在验证") {
		t.Fatal(text)
	}
	// Reported from anywhere else, the same condition reads the same way, once.
	out.Reset()
	m.reportError(fmt.Errorf("%w\nIt is the background service or bee run in another terminal.", ErrAlreadyRunning))
	text = out.String()
	if !strings.Contains(text, "已有一个 Bee 在用这份设备配置运行") || strings.Contains(text, "本次操作未完成") || strings.Contains(text, "技术详情") {
		t.Fatal(text)
	}
}

func TestMenuErrorWithHintAfterIsReportedOnce(t *testing.T) {
	m, out := menuFixture(t, "")
	m.reportError(fmt.Errorf("%w\nhint after", errors.New("first line")))
	if got := strings.Count(out.String(), "first line"); got != 1 {
		t.Fatal(got, out.String())
	}
}

func TestMenuErrorContextFollowsTheError(t *testing.T) {
	m, out := menuFixture(t, "")
	m.reportError(fmt.Errorf("Hive request http://hive.test /api/bee/platforms/openai: %w", &apiFailure{Status: 503, Code: "unavailable"}))
	text := out.String()
	failed, context := strings.Index(text, "Hive 请求失败"), strings.Index(text, "/api/bee/platforms/openai")
	if failed < 0 || context < failed || strings.Count(text, "技术详情") != 1 {
		t.Fatal(text)
	}
}

func TestMenuConfirmationIsIndentedLikeThePage(t *testing.T) {
	m, out := menuFixture(t, "0\n")
	if ok, e := m.confirm("第一行\n第二行"); ok || e != nil {
		t.Fatal(ok, e)
	}
	if text := out.String(); !strings.Contains(text, "  第一行\n  第二行\n") || !strings.Contains(text, "  已取消。") {
		t.Fatal(text)
	}
}
