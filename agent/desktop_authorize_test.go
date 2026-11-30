//go:build darwin || linux

package bee

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
)

// authorizeFixture is a desktop Bee whose browser sign-ins reach a synthetic
// Google.
type authorizeFixture struct {
	runner *desktopRunner
	hive   *accountsHive
	login  *antigravityLoginFixture
}

func newAuthorizeFixture(t *testing.T) *authorizeFixture {
	t.Helper()
	f := &authorizeFixture{hive: newAccountsHive(t), login: newAntigravityLogin(t)}
	f.runner = newAccountsRunner(t, f.hive.URL)
	f.runner.authorizeListen = "127.0.0.1:0"
	previous := antigravityTransport
	antigravityTransport = func(context.Context, string) http.RoundTripper { return f.login.google }
	t.Cleanup(func() { antigravityTransport = previous })
	// Hive already knows the account, so adding it waits on no confirmation.
	f.hive.mu.Lock()
	f.hive.account = beewire.PlatformAccount{Status: "ready", AccountFingerprint: antigravitySample(time.Now()).fingerprint()}
	f.hive.mu.Unlock()
	return f
}

// browserReturns is the browser coming back to the address the sign-in named.
func (f *authorizeFixture) browserReturns(t *testing.T, started authorization) {
	t.Helper()
	link, err := url.Parse(started.URL)
	if err != nil {
		t.Fatal(err)
	}
	f.login.link = link
	redirect, _ := url.Parse(link.Query().Get("redirect_uri"))
	values := url.Values{"state": {link.Query().Get("state")}, "code": {"synthetic-code"}}
	browser := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	res, err := browser.Get("http://127.0.0.1:" + redirect.Port() + redirect.Path + "?" + values.Encode())
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
}

func (f *authorizeFixture) waitFor(t *testing.T, id, want string) authorization {
	t.Helper()
	var status authorization
	waitUntil(t, "authorization "+want, func() bool {
		status, _ = f.runner.authorizeStatus(beewire.GooglePlatform, id)
		return status.Status == want
	})
	return status
}

func TestAuthorizeAddsAGoogleAccountSignedInInTheBrowser(t *testing.T) {
	f := newAuthorizeFixture(t)
	events, unsubscribe := f.runner.status.subscribe()
	defer unsubscribe()
	started, err := f.runner.startAuthorize(context.Background(), beewire.GooglePlatform, "")
	if err != nil {
		t.Fatal(err)
	}
	if started.Status != authorizePending || started.Manual || !strings.HasPrefix(started.URL, "https://accounts.google.com/") || time.Until(started.ExpiresAt) < 9*time.Minute {
		t.Fatalf("started = %+v", started)
	}
	f.browserReturns(t, started)
	done := f.waitFor(t, started.ID, authorizeCompleted)
	records := f.runner.accounts()
	if len(records) != 1 || records[0].Source != accountSourceOAuth || records[0].ID != done.AccountID || done.Email != "provider@example.test" || done.Plan != "pro" || done.Fingerprint != records[0].Fingerprint {
		t.Fatalf("done = %+v, records = %+v", done, records)
	}
	if stored, err := antigravityStoreIn(filepath.Dir(f.runner.configPath)).read(); err != nil || stored.UserID != antigravityTestUser {
		t.Fatal("the sign-in was not kept beside the device configuration", err)
	}
	waitUntil(t, "platform resumed", func() bool { return f.hive.called("PUT google paused=false") })
	// The window hears how it went without asking.
	deadline := time.After(2 * time.Second)
	for seen := false; !seen; {
		select {
		case event := <-events:
			if status, ok := event.Data.(authorization); ok && event.Name == "authorize" && status.Status == authorizeCompleted {
				seen = true
			}
		case <-deadline:
			t.Fatal("no authorize event for the completed sign-in")
		}
	}
	raw, _ := json.Marshal(done)
	assertNoAntigravitySecrets(t, string(raw))
}

func TestAuthorizeTakesTheAddressCarriedBackWhenThePortIsTaken(t *testing.T) {
	f := newAuthorizeFixture(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	f.runner.authorizeListen = taken.Addr().String()
	started, err := f.runner.startAuthorize(context.Background(), beewire.GooglePlatform, "")
	if err != nil {
		t.Fatal(err)
	}
	link, _ := url.Parse(started.URL)
	f.login.link = link
	if !started.Manual || link.Query().Get("redirect_uri") != antigravityRedirect {
		t.Fatalf("a sign-in nothing listens for is not marked manual: %+v", started)
	}
	// Something that is not this sign-in's reply leaves it waiting.
	if _, err := f.runner.carryAuthorize(context.Background(), beewire.GooglePlatform, started.ID, "it did not load"); refusalCode(err) != "BEE-ANTIGRAVITY-LOGIN" {
		t.Fatal("an unusable paste was not refused", err)
	}
	if status, _ := f.runner.authorizeStatus(beewire.GooglePlatform, started.ID); status.Status != authorizePending {
		t.Fatal("an unusable paste ended the sign-in", status)
	}
	if _, err := f.runner.carryAuthorize(context.Background(), beewire.GooglePlatform, started.ID, antigravityRedirect+"?code=synthetic-code&state="+link.Query().Get("state")); err != nil {
		t.Fatal(err)
	}
	f.waitFor(t, started.ID, authorizeCompleted)
}

func TestAuthorizeAgainKeepsTheSameAccount(t *testing.T) {
	f := newAuthorizeFixture(t)
	store := antigravityStoreIn(filepath.Dir(f.runner.configPath))
	if err := store.write(antigravitySample(time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	record, err := f.runner.addAccount(context.Background(), addAccountRequest{Platform: beewire.GooglePlatform, Source: accountSourceOAuth})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.runner.startAuthorize(context.Background(), beewire.GooglePlatform, ""); refusalCode(err) != "platform_has_account" {
		t.Fatal("a second Google account was offered", err)
	}
	if _, err := f.runner.startAuthorize(context.Background(), beewire.GooglePlatform, "acc_unknown"); refusalCode(err) != "not_found" {
		t.Fatal("an unknown account was signed in again", err)
	}

	// The same account: the record keeps its id and takes the new sign-in.
	started, err := f.runner.startAuthorize(context.Background(), beewire.GooglePlatform, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.browserReturns(t, started)
	if done := f.waitFor(t, started.ID, authorizeCompleted); done.AccountID != record.ID || len(f.runner.accounts()) != 1 {
		t.Fatalf("signing in again changed the account: %+v", done)
	}

	// Another account is refused, and the shared one's sign-in stays.
	earlier := antigravitySample(time.Now().Add(time.Hour))
	earlier.UserID = "998877665544332211009"
	if err := store.write(earlier); err != nil {
		t.Fatal(err)
	}
	started, err = f.runner.startAuthorize(context.Background(), beewire.GooglePlatform, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.browserReturns(t, started)
	failed := f.waitFor(t, started.ID, authorizeFailed)
	if failed.Problem == nil || failed.Problem.Code != "BEE-ANTIGRAVITY-OTHER-ACCOUNT" {
		t.Fatalf("failed = %+v", failed)
	}
	if stored, _ := store.read(); stored.UserID != earlier.UserID {
		t.Fatal("another account's sign-in replaced the shared one")
	}
}

func TestAuthorizeCanBeCancelledAndOnlyGoogleSignsIn(t *testing.T) {
	f := newAuthorizeFixture(t)
	for _, platform := range []string{"openai", "claude"} {
		if _, err := f.runner.startAuthorize(context.Background(), platform, ""); refusalCode(err) != "authorize_unsupported" {
			t.Fatalf("%s: %v", platform, err)
		}
	}
	first, err := f.runner.startAuthorize(context.Background(), beewire.GooglePlatform, "")
	if err != nil {
		t.Fatal(err)
	}
	// Starting again ends the first, so only one sign-in waits at a time.
	second, err := f.runner.startAuthorize(context.Background(), beewire.GooglePlatform, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.runner.authorizeStatus(beewire.GooglePlatform, first.ID); refusalCode(err) != "not_found" {
		t.Fatal("the replaced sign-in is still answered for", err)
	}
	cancelled, err := f.runner.cancelAuthorize(beewire.GooglePlatform, second.ID)
	if err != nil || cancelled.Status != authorizeCancelled {
		t.Fatalf("cancelled = %+v, %v", cancelled, err)
	}
	// Nothing listens for the browser any more.
	redirect, _ := url.Parse(func() string { u, _ := url.Parse(second.URL); return u.Query().Get("redirect_uri") }())
	if conn, err := net.DialTimeout("tcp", "127.0.0.1:"+redirect.Port(), 200*time.Millisecond); err == nil {
		conn.Close()
		t.Fatal("the cancelled sign-in still listens")
	}
	if _, err := f.runner.carryAuthorize(context.Background(), beewire.GooglePlatform, second.ID, "synthetic-code"); refusalCode(err) != "authorize_finished" {
		t.Fatal("a cancelled sign-in took a paste", err)
	}
	if len(f.runner.accounts()) != 0 {
		t.Fatal("a cancelled sign-in added an account")
	}
}

func TestAuthorizeRoutes(t *testing.T) {
	f := newAuthorizeFixture(t)
	handler := (&controlServer{manager: f.runner, status: f.runner.status}).handler()
	call := func(method, path, body string, out any) int {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(method, path, strings.NewReader(body)))
		if out != nil {
			json.Unmarshal(recorder.Body.Bytes(), out)
		}
		return recorder.Code
	}
	var started authorization
	if code := call("POST", "/v1/platforms/google/authorize", "", &started); code != http.StatusOK || started.Status != authorizePending {
		t.Fatalf("start: %d %+v", code, started)
	}
	var failure struct{ Error controlProblem }
	if code := call("POST", "/v1/platforms/openai/authorize", "{}", &failure); code != http.StatusUnprocessableEntity || failure.Error.Code != "authorize_unsupported" {
		t.Fatalf("openai: %d %+v", code, failure)
	}
	if code := call("POST", "/v1/platforms/google/authorize/"+started.ID+"/code", `{"code": ""}`, nil); code != http.StatusBadRequest {
		t.Fatalf("empty code: %d", code)
	}
	var status authorization
	if code := call("GET", "/v1/platforms/google/authorize/"+started.ID, "", &status); code != http.StatusOK || status.ID != started.ID {
		t.Fatalf("status: %d %+v", code, status)
	}
	if code := call("DELETE", "/v1/platforms/google/authorize/"+started.ID, "", &status); code != http.StatusOK || status.Status != authorizeCancelled {
		t.Fatalf("cancel: %d %+v", code, status)
	}
	if code := call("GET", "/v1/platforms/google/authorize/auth_missing", "", nil); code != http.StatusNotFound {
		t.Fatalf("missing: %d", code)
	}
	cli := (&controlServer{status: f.runner.status}).handler()
	recorder := httptest.NewRecorder()
	cli.ServeHTTP(recorder, httptest.NewRequest("POST", "/v1/platforms/google/authorize", nil))
	if recorder.Code != http.StatusConflict {
		t.Fatalf("a Bee run from the command line signed in: %d", recorder.Code)
	}
}
