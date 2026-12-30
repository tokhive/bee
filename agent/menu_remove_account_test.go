package bee

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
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
	for status, want := range map[int]string{409: "本机没有做任何更改", 405: "还不支持释放账号"} {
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
	if err := m.removeAccount("google"); err == nil || !strings.Contains(err.Error(), "没有删除任何内容") {
		t.Fatalf("err = %v; %s", err, out)
	}
	if deletes() != 0 || !suppliesGoogle(t, m) || !slices.Equal(*calls, []string{"stop", "start"}) {
		t.Fatalf("removals = %d, calls = %v", deletes(), *calls)
	}
}

// whileConfirming answers the confirmation with 1, after running change.
func whileConfirming(m *managementMenu, change func()) {
	m.in.Reset(&confirmReader{change: change, answer: strings.NewReader("1\n")})
}

type confirmReader struct {
	change func()
	answer io.Reader
}

func (r *confirmReader) Read(p []byte) (int, error) {
	if r.change != nil {
		r.change()
		r.change = nil
	}
	return r.answer.Read(p)
}

// Another menu can start supplying the platform while the confirmation is
// open, whether or not the service runs, since that needs no device lock. The page
// did not say that entry would go, and releasing the account beside it would
// have Bee register it again, so nothing is removed.
func TestMenuRemoveAccountStopsWhenTheLocalSupplyChanged(t *testing.T) {
	record := []accountRecord{{ID: "acc_1", Platform: "google", Source: accountSourceOAuth}}
	for name, change := range map[string]func(t *testing.T, m *managementMenu){
		"supply added": func(t *testing.T, m *managementMenu) {
			if err := addEgressSource(m.ctx, m.egressPath, "google", &antigravitySetting{Capabilities: true}); err != nil {
				t.Error(err)
			}
		},
		"desktop record added": func(t *testing.T, m *managementMenu) {
			if err := writeAccounts(m.configPath, record); err != nil {
				t.Error(err)
			}
		},
	} {
		for _, service := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/service=%v", name, service), func(t *testing.T) {
				m, out, deletes := menuRemovalFixture(t, confirmedAccount, 200, "")
				if err := removeEgressSource(m.ctx, m.egressPath, "google"); err != nil {
					t.Fatal(err)
				}
				var calls *[]string
				if service {
					calls = runAsService(t, m, nil)
				}
				whileConfirming(m, func() { change(t, m) })
				if err := m.removeAccount("google"); err == nil || !strings.Contains(err.Error(), "没有删除任何内容") {
					t.Errorf("err = %v; %s", err, out)
				}
				if deletes() != 0 {
					t.Errorf("Hive removals = %d", deletes())
				}
				records, err := platformRecords(m.configPath, "google")
				if err != nil {
					t.Fatal(err)
				}
				if added := name == "supply added"; suppliesGoogle(t, m) != added || (len(records) == 1) == added {
					t.Errorf("supplied = %v, records = %v", suppliesGoogle(t, m), records)
				}
				if service && !slices.Equal(*calls, []string{"stop", "start"}) {
					t.Errorf("calls = %v", *calls)
				}
			})
		}
	}
}

// A supply file that cannot be looked at is not a missing one: Hive must not
// release the account while the entry may still be there.
func TestMenuRemoveAccountNeedsToReadTheSupplyFile(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory this user cannot search")
	}
	for _, when := range []string{"before confirming", "while confirming", "as the service stops"} {
		t.Run(when, func(t *testing.T) {
			m, out, deletes := menuRemovalFixture(t, confirmedAccount, 200, "1\n")
			directory := filepath.Join(filepath.Dir(m.configPath), "supply")
			if err := os.Mkdir(directory, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(directory, "egress.json")
			if err := os.Rename(m.egressPath, path); err != nil {
				t.Fatal(err)
			}
			m.egressPath = path
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(directory, 0o700) })
			hide := func() { os.Chmod(directory, 0) }
			var calls *[]string
			switch when {
			case "before confirming":
				hide()
			case "while confirming":
				whileConfirming(m, hide)
			default:
				calls = runAsService(t, m, hide)
			}
			if err := m.removeAccount("google"); !errors.Is(err, os.ErrPermission) {
				t.Errorf("err = %v; %s", err, out)
			}
			os.Chmod(directory, 0o700)
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) || deletes() != 0 || strings.Contains(out.String(), "账号已删除") {
				t.Errorf("read = %v, removals = %d; %s", err, deletes(), out)
			}
			if calls != nil && !slices.Equal(*calls, []string{"stop", "start"}) {
				t.Errorf("calls = %v", *calls)
			}
		})
	}
}

// A confirmation holds only for the removal it described.
func TestAccountRemovalSameAs(t *testing.T) {
	base := func() accountRemoval {
		return accountRemoval{account: confirmedAccount, inEgress: true, source: `{"capabilities":true}`, records: []accountRecord{{ID: "acc_1", Platform: "google", Source: accountSourceLocal}}}
	}
	for name, test := range map[string]struct {
		change func(*accountRemoval)
		same   bool
	}{
		"unchanged":              {func(*accountRemoval) {}, true},
		"Bee stopped":            {func(r *accountRemoval) { r.account.Status = "source_unavailable" }, true},
		"another account":        {func(r *accountRemoval) { r.account.AccountFingerprint = strings.Repeat("cd", 32) }, false},
		"another pending one":    {func(r *accountRemoval) { r.account.PendingFingerprint = strings.Repeat("cd", 32) }, false},
		"held by another":        {func(r *accountRemoval) { r.account.Status = "account_in_use" }, false},
		"released by an admin":   {func(r *accountRemoval) { r.account.Released = true }, false},
		"no longer supplied":     {func(r *accountRemoval) { r.inEgress, r.source = false, "" }, false},
		"another source":         {func(r *accountRemoval) { r.source = `{}` }, false},
		"another desktop record": {func(r *accountRemoval) { r.records[0].ID = "acc_2" }, false},
		"a sign-in to delete":    {func(r *accountRemoval) { r.records[0].Source = accountSourceImport }, false},
		"no desktop record":      {func(r *accountRemoval) { r.records = nil }, false},
	} {
		now := base()
		test.change(&now)
		if now.sameAs(base()) != test.same {
			t.Errorf("%s: sameAs = %v", name, !test.same)
		}
	}
}

// Restarted with the entry still in the supply file, Bee would register an
// account Hive did release, so a lost answer is looked into first.
func TestMenuRemoveAccountWhenTheReplyIsLost(t *testing.T) {
	for name, test := range map[string]struct {
		lost          int32
		commits, down bool
		then          int
		want          string
		calls         []string
	}{
		"once":                    {lost: 1, calls: []string{"stop", "start"}},
		"twice, released":         {lost: 2, commits: true, calls: []string{"stop", "start"}},
		"twice, held as yet":      {lost: 2, want: "无法确定", calls: []string{"stop"}},
		"and nothing is answered": {lost: 2, down: true, want: "无法确定", calls: []string{"stop"}},
		"then 429, released":      {lost: 1, commits: true, then: 429, calls: []string{"stop", "start"}},
		"then 429, held as yet":   {lost: 1, then: 429, want: "无法确定", calls: []string{"stop"}},
		"then 405, held as yet":   {lost: 1, then: 405, want: "无法确定", calls: []string{"stop"}},
	} {
		t.Run(name, func(t *testing.T) {
			m, out, _ := menuRemovalFixture(t, confirmedAccount, 200, "1\n")
			loseRemovalReply(t, m.configPath, test.lost, test.commits, test.down, test.then)
			calls := runAsService(t, m, nil)
			err := m.removeAccount("google")
			if (err == nil) != (test.want == "") || err != nil && !strings.Contains(err.Error(), test.want) {
				t.Errorf("err = %v; %s", err, out)
			}
			if suppliesGoogle(t, m) != (test.want != "") || !slices.Equal(*calls, test.calls) {
				t.Errorf("supplied = %v, calls = %v", suppliesGoogle(t, m), *calls)
			}
			if stays := strings.Contains(out.String(), "后台服务保持停止"); stays != (test.want != "") {
				t.Errorf("says the service stays stopped = %v; %s", stays, out)
			}
		})
	}
}

// With no account in Hive nothing was released, so a supply file that cannot
// be written changes nothing, and the service goes on with the rest.
func TestMenuRestartsTheServiceWhenOnlyTheSupplyFileFails(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory this user cannot write")
	}
	m, out, deletes := menuRemovalFixture(t, beewire.PlatformAccount{Status: "not_configured"}, 200, "1\n")
	directory := filepath.Dir(m.egressPath)
	t.Cleanup(func() { os.Chmod(directory, 0o700) })
	calls := runAsService(t, m, func() { os.Chmod(directory, 0o500) })
	err := m.removeAccount("google")
	if err == nil || errors.Is(err, errStayStopped) || strings.Contains(err.Error(), "已注销") || deletes() != 0 {
		t.Errorf("err = %v, removals = %d; %s", err, deletes(), out)
	}
	if !slices.Equal(*calls, []string{"stop", "start"}) {
		t.Errorf("calls = %v", *calls)
	}
}

// The platform's entry can be replaced by one for another sign-in while the
// confirmation is open; that one was not confirmed.
func TestMenuRemoveAccountStopsWhenTheSourceWasReplaced(t *testing.T) {
	m, out, deletes := menuRemovalFixture(t, confirmedAccount, 200, "")
	whileConfirming(m, func() {
		if err := addEgressSource(m.ctx, m.egressPath, "google", &antigravitySetting{}); err != nil {
			t.Error(err)
		}
	})
	if err := m.removeAccount("google"); err == nil || !strings.Contains(err.Error(), "没有删除任何内容") {
		t.Errorf("err = %v; %s", err, out)
	}
	if deletes() != 0 || !suppliesGoogle(t, m) {
		t.Errorf("removals = %d, supplied = %v", deletes(), suppliesGoogle(t, m))
	}
}

// An entry another menu adds while Hive is releasing the account would have
// a restarted Bee register it again.
func TestMenuKeepsTheServiceStoppedWhenSupplyWasAddedWhileReleasing(t *testing.T) {
	m, out, _ := menuRemovalFixture(t, confirmedAccount, 200, "1\n")
	if err := removeEgressSource(m.ctx, m.egressPath, "google"); err != nil {
		t.Fatal(err)
	}
	deletes := whileReleasing(t, m.configPath, func() {
		if err := addEgressSource(m.ctx, m.egressPath, "google", &antigravitySetting{Capabilities: true}); err != nil {
			t.Error(err)
		}
	})
	calls := runAsService(t, m, nil)
	err := m.removeAccount("google")
	if !errors.Is(err, errStayStopped) || !strings.Contains(err.Error(), "期间开始供给") || deletes.Load() != 1 {
		t.Errorf("err = %v, removals = %d; %s", err, deletes.Load(), out)
	}
	if !suppliesGoogle(t, m) || !slices.Equal(*calls, []string{"stop"}) {
		t.Errorf("supplied = %v, calls = %v", suppliesGoogle(t, m), *calls)
	}
}

// A supply path chosen under Settings that is not there may be a typo, and
// the real file would register the account again; the default one may be
// missing, as bee remove-account has it.
func TestMenuRemoveAccountNeedsAChosenSupplyFile(t *testing.T) {
	for _, chosen := range []bool{true, false} {
		m, out, deletes := menuRemovalFixture(t, confirmedAccount, 200, "1\n")
		if chosen {
			m.egressPath, m.egressExplicit = filepath.Join(filepath.Dir(m.configPath), "typo.json"), true
		} else if err := os.Remove(m.egressPath); err != nil {
			t.Fatal(err)
		}
		err := m.removeAccount("google")
		if chosen && (!errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "恢复默认路径") || deletes() != 0) {
			t.Errorf("chosen path: err = %v, removals = %d; %s", err, deletes(), out)
		}
		if !chosen && (err != nil || deletes() != 1) {
			t.Errorf("default path: err = %v, removals = %d; %s", err, deletes(), out)
		}
	}
}

func TestMenuKeepsTheServiceStoppedWhenTheSourceWasReplacedWhileReleasing(t *testing.T) {
	m, out, _ := menuRemovalFixture(t, confirmedAccount, 200, "1\n")
	whileReleasing(t, m.configPath, func() {
		if err := addEgressSource(m.ctx, m.egressPath, "google", &antigravitySetting{}); err != nil {
			t.Error(err)
		}
	})
	calls := runAsService(t, m, nil)
	if err := m.removeAccount("google"); !errors.Is(err, errStayStopped) || !errors.Is(err, errSourceReplaced) {
		t.Errorf("err = %v; %s", err, out)
	}
	if !suppliesGoogle(t, m) || !slices.Equal(*calls, []string{"stop"}) {
		t.Errorf("supplied = %v, calls = %v", suppliesGoogle(t, m), *calls)
	}
}

// What to do about an unknown release is shown in the menu itself, which
// used to take the connection Hive closed for the end of its input.
func TestMenuShowsHowToSettleAnUnknownRelease(t *testing.T) {
	m, out, _ := menuRemovalFixture(t, confirmedAccount, 200, "10\n1\n0\n")
	loseRemovalReply(t, m.configPath, 2, false, true, 0)
	calls := runAsService(t, m, nil)
	if err := m.platformMenu("google"); err != nil {
		t.Errorf("err = %v", err)
	}
	if !strings.Contains(out.String(), "无法确定账号是否已释放") || !strings.Contains(out.String(), "后台服务保持停止") || !slices.Equal(*calls, []string{"stop"}) {
		t.Errorf("calls = %v; %s", *calls, out)
	}
}
