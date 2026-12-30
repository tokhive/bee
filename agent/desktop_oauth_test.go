//go:build darwin || linux

package bee

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

// signInUpstream is a synthetic OpenAI and Anthropic token endpoint.
type signInUpstream struct {
	mu sync.Mutex
	// email, user and scope are what the next sign-in is.
	email, user, scope string
	// refuse answers the next token request with this status.
	refuse int
	// requests are the token requests, by platform.
	requests map[string]url.Values
	// challenge is the code challenge of the address the browser opened.
	challenge string
}

func (u *signInUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	answer := func(status int, body any) (*http.Response, error) {
		raw, _ := json.Marshal(body)
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(raw))), Request: r}, nil
	}
	values := url.Values{}
	switch r.URL.Host + r.URL.Path {
	case "auth.openai.com/oauth/token":
		if r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" || r.Header.Get("Originator") != "codex_cli_rs" {
			return answer(400, map[string]string{"error": "invalid_request"})
		}
		raw, _ := io.ReadAll(r.Body)
		values, _ = url.ParseQuery(string(raw))
		u.requests["openai"] = values
	case "platform.claude.com/v1/oauth/token":
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		for key, value := range body {
			values.Set(key, value)
		}
		u.requests["claude"] = values
	default:
		return answer(404, map[string]string{"error": "not_found"})
	}
	if u.refuse != 0 {
		status := u.refuse
		u.refuse = 0
		return answer(status, map[string]string{"error": "invalid_grant"})
	}
	if values.Get("code") != "synthetic-code" || values.Get("grant_type") != "authorization_code" || oauth2.S256ChallengeFromVerifier(values.Get("code_verifier")) != u.challenge {
		return answer(400, map[string]string{"error": "invalid_grant"})
	}
	if strings.Contains(r.URL.Host, "openai") {
		auth := map[string]any{"chatgpt_account_id": "synthetic-account", "chatgpt_user_id": u.user, "chatgpt_plan_type": "plus"}
		return answer(200, map[string]any{
			"id_token":      syntheticJWT(map[string]any{"email": u.email, "https://api.openai.com/auth": auth}),
			"access_token":  syntheticJWT(map[string]any{"exp": time.Now().Add(10 * 24 * time.Hour).Unix(), "https://api.openai.com/auth": auth}),
			"refresh_token": "synthetic-openai-refresh", "expires_in": 864000})
	}
	return answer(200, map[string]any{"access_token": "synthetic-claude-access", "refresh_token": "synthetic-claude-refresh", "expires_in": 28800, "scope": u.scope,
		"account": map[string]string{"uuid": "11111111-1111-1111-1111-111111111111", "email_address": u.email}})
}

type oauthFixture struct {
	runner   *desktopRunner
	hive     *accountsHive
	upstream *signInUpstream
}

func newOAuthFixture(t *testing.T) *oauthFixture {
	t.Helper()
	f := &oauthFixture{hive: newAccountsHive(t), upstream: &signInUpstream{email: "provider@example.test", user: "synthetic-user",
		scope: "user:file_upload user:inference user:mcp_servers user:profile user:sessions:claude_code", requests: map[string]url.Values{}}}
	f.runner = newAccountsRunner(t, f.hive.URL)
	f.runner.authorizeListen = "127.0.0.1:0"
	f.runner.claudeProfile = func(_ context.Context, credential claudeCredential) (claudeIdentity, error) {
		f.upstream.mu.Lock()
		defer f.upstream.mu.Unlock()
		if credential.secret.Token != "synthetic-claude-access" {
			return claudeIdentity{}, errClaudeProfileRejected
		}
		return claudeIdentity{account: "11111111-1111-1111-1111-11111111111" + f.upstream.user[len(f.upstream.user)-1:], organization: "22222222-2222-2222-2222-222222222222", email: f.upstream.email, organizationType: "claude_max", rateLimitTier: "default_claude_max_5x"}, nil
	}
	previous, google := oauthSignInTransport, antigravityTransport
	oauthSignInTransport = func(context.Context, string) http.RoundTripper { return f.upstream }
	// Google's transport speaks as the Antigravity CLI does, which is not how
	// OpenAI's or Anthropic's own clients reach them.
	antigravityTransport = func(context.Context, string) http.RoundTripper {
		t.Error("an OpenAI or Claude sign-in asked for the transport of Bee's requests to Google")
		return f.upstream
	}
	t.Cleanup(func() { oauthSignInTransport, antigravityTransport = previous, google })
	return f
}

// start begins a sign-in and notes the challenge the browser will carry.
func (f *oauthFixture) start(t *testing.T, platform, accountID string) authorization {
	t.Helper()
	started, err := f.runner.startAuthorize(context.Background(), platform, accountID)
	if err != nil {
		t.Fatal(err)
	}
	link, _ := url.Parse(started.URL)
	f.upstream.mu.Lock()
	f.upstream.challenge = link.Query().Get("code_challenge")
	f.upstream.mu.Unlock()
	return started
}

// returns is the browser coming back to the address the sign-in named.
func (f *oauthFixture) returns(t *testing.T, started authorization, state string) int {
	t.Helper()
	link, _ := url.Parse(started.URL)
	redirect, _ := url.Parse(link.Query().Get("redirect_uri"))
	if state == "" {
		state = link.Query().Get("state")
	}
	values := url.Values{"state": {state}, "code": {"synthetic-code"}}
	browser := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	res, err := browser.Get("http://127.0.0.1:" + redirect.Port() + redirect.Path + "?" + values.Encode())
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func (f *oauthFixture) waitFor(t *testing.T, platform, id, want string) authorization {
	t.Helper()
	var status authorization
	waitUntil(t, "authorization "+want, func() bool {
		status, _ = f.runner.authorizeStatus(platform, id)
		return status.Status == want
	})
	return status
}

func TestAuthorizeAddsAnOpenAIAccountSignedInInTheBrowser(t *testing.T) {
	f := newOAuthFixture(t)
	started := f.start(t, "openai", "")
	link, _ := url.Parse(started.URL)
	query := link.Query()
	if started.Manual || started.CodeURL != "" || link.Host != "auth.openai.com" || query.Get("client_id") != "app_EMoamEEZ73f0CkXaXp7hrann" || query.Get("originator") != "codex_cli_rs" ||
		len(query.Get("state")) != 43 || query.Get("code_challenge_method") != "S256" || !strings.Contains(query.Get("scope"), "offline_access") ||
		!strings.HasPrefix(query.Get("redirect_uri"), "http://localhost:") || !strings.HasSuffix(query.Get("redirect_uri"), "/auth/callback") {
		t.Fatalf("started = %+v", started)
	}
	if f.returns(t, started, "") != http.StatusOK {
		t.Fatal("the browser was not answered")
	}
	done := f.waitFor(t, "openai", started.ID, authorizeCompleted)
	records := f.runner.accounts()
	if len(records) != 1 || records[0].Source != accountSourceOAuth || records[0].ID != done.AccountID || done.Email != "provider@example.test" || done.Plan != "plus" || done.Fingerprint != records[0].Fingerprint || len(done.Fingerprint) != 64 {
		t.Fatalf("done = %+v, records = %+v", done, records)
	}
	if sent := f.upstream.requests["openai"]; sent.Get("redirect_uri") != query.Get("redirect_uri") || sent.Get("client_id") != "app_EMoamEEZ73f0CkXaXp7hrann" {
		t.Fatalf("token request %v", sent)
	}
	directory := importDirectory(f.runner.configPath, done.AccountID)
	info, err := os.Stat(filepath.Join(directory, "auth.json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("the sign-in was not kept privately in the account's directory", err)
	}
	if credential, err := (codexSource{Home: directory, Store: "file"}).read(context.Background()); err != nil || credential.AccountID != "synthetic-account" {
		t.Fatal("the kept sign-in does not read as Codex's own", err)
	}
	if home := egressFields(t, f.runner)["codex"].(map[string]any)["home"]; home != directory {
		t.Fatalf("egress codex home = %v", home)
	}
	waitUntil(t, "platform resumed", func() bool { return f.hive.called("PUT openai paused=false") })
	raw, _ := json.Marshal(done)
	for _, secret := range []string{"synthetic-openai-refresh", "synthetic-code"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("the status exposes %q", secret)
		}
	}

	// Removing the account forgets the sign-in too.
	if err := f.runner.removeAccount(context.Background(), done.AccountID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatal("the removed account's sign-in is still kept", err)
	}
}

func TestAuthorizeAddsAClaudeAccountWithItsPlan(t *testing.T) {
	f := newOAuthFixture(t)
	started := f.start(t, "claude", "")
	link, _ := url.Parse(started.URL)
	code, _ := url.Parse(started.CodeURL)
	if started.Manual || link.Host != "claude.com" || link.Query().Get("code") != "true" || !strings.HasSuffix(link.Query().Get("redirect_uri"), "/callback") ||
		code.Query().Get("redirect_uri") != "https://platform.claude.com/oauth/code/callback" || code.Query().Get("state") != link.Query().Get("state") ||
		!strings.Contains(link.Query().Get("scope"), "user:profile") || !strings.Contains(link.Query().Get("scope"), "user:inference") {
		t.Fatalf("started = %+v", started)
	}
	f.returns(t, started, "")
	done := f.waitFor(t, "claude", started.ID, authorizeCompleted)
	if done.Plan != "max" || done.Email != "provider@example.test" {
		t.Fatalf("done = %+v", done)
	}
	if sent := f.upstream.requests["claude"]; sent.Get("state") != link.Query().Get("state") || sent.Get("redirect_uri") != link.Query().Get("redirect_uri") {
		t.Fatalf("token request %v", sent)
	}
	directory := importDirectory(f.runner.configPath, done.AccountID)
	raw, err := os.ReadFile(filepath.Join(directory, ".credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stored struct {
		OAuth struct {
			Plan  string   `json:"subscriptionType"`
			Tier  string   `json:"rateLimitTier"`
			Scope []string `json:"scopes"`
		} `json:"claudeAiOauth"`
	}
	json.Unmarshal(raw, &stored)
	if stored.OAuth.Plan != "max" || stored.OAuth.Tier != "default_claude_max_5x" || len(stored.OAuth.Scope) != 5 {
		t.Fatalf("stored = %+v", stored)
	}
	claude := egressFields(t, f.runner)["claude"].(map[string]any)
	if claude["store"] != "file" || claude["config_dir"] != directory || claude["refresh"] != true {
		t.Fatalf("egress claude = %v", claude)
	}
}

func TestAuthorizeTakesClaudesPastedCode(t *testing.T) {
	f := newOAuthFixture(t)
	started := f.start(t, "claude", "")
	state := func() string { u, _ := url.Parse(started.CodeURL); return u.Query().Get("state") }()
	if _, err := f.runner.carryAuthorize(context.Background(), "claude", started.ID, "synthetic-code#another-state"); refusalCode(err) != "BEE-OAUTH-LOGIN" {
		t.Fatal("a code of another sign-in was taken", err)
	}
	if status, _ := f.runner.authorizeStatus("claude", started.ID); status.Status != authorizePending {
		t.Fatal("an unusable paste ended the sign-in", status)
	}
	if _, err := f.runner.carryAuthorize(context.Background(), "claude", started.ID, " synthetic-code#"+state+"\n"); err != nil {
		t.Fatal(err)
	}
	f.waitFor(t, "claude", started.ID, authorizeCompleted)
	if sent := f.upstream.requests["claude"]; sent.Get("redirect_uri") != "https://platform.claude.com/oauth/code/callback" {
		t.Fatalf("the pasted code was exchanged for %q", sent.Get("redirect_uri"))
	}
}

func TestAuthorizeOpenAIWhenItsPortIsTaken(t *testing.T) {
	f := newOAuthFixture(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	f.runner.authorizeListen = taken.Addr().String()
	started := f.start(t, "openai", "")
	link, _ := url.Parse(started.URL)
	redirect := link.Query().Get("redirect_uri")
	_, port, _ := net.SplitHostPort(taken.Addr().String())
	if !started.Manual || redirect != "http://localhost:"+port+"/auth/callback" {
		t.Fatalf("a sign-in nothing listens for: %+v", started)
	}
	// The person copies the address the browser stopped on.
	if _, err := f.runner.carryAuthorize(context.Background(), "openai", started.ID, redirect+"?code=synthetic-code&scope=openid&state="+link.Query().Get("state")); err != nil {
		t.Fatal(err)
	}
	f.waitFor(t, "openai", started.ID, authorizeCompleted)
}

func TestAuthorizeRefusesWhatCannotBeShared(t *testing.T) {
	f := newOAuthFixture(t)
	// A sign-in without the permissions sharing needs.
	f.upstream.scope = "user:profile"
	started := f.start(t, "claude", "")
	f.returns(t, started, "")
	if failed := f.waitFor(t, "claude", started.ID, authorizeFailed); failed.Problem == nil || failed.Problem.Code != "BEE-OAUTH-ACCOUNT" {
		t.Fatalf("failed = %+v", failed)
	}
	// A code OpenAI does not accept.
	f.upstream.refuse = http.StatusBadRequest
	started = f.start(t, "openai", "")
	f.returns(t, started, "")
	if failed := f.waitFor(t, "openai", started.ID, authorizeFailed); failed.Problem == nil || failed.Problem.Code != "BEE-OAUTH-LOGIN" || !strings.Contains(failed.Problem.Message, "invalid_grant") {
		t.Fatalf("failed = %+v", failed)
	}
	// A browser that comes back from another sign-in.
	started = f.start(t, "openai", "")
	if f.returns(t, started, "another-state") != http.StatusBadRequest {
		t.Fatal("a reply of another sign-in was taken")
	}
	if failed := f.waitFor(t, "openai", started.ID, authorizeFailed); failed.Problem == nil || failed.Problem.Code != "BEE-OAUTH-LOGIN" {
		t.Fatalf("failed = %+v", failed)
	}
	if len(f.runner.accounts()) != 0 {
		t.Fatal("a refused sign-in added an account")
	}
	if entries, _ := os.ReadDir(filepath.Join(filepath.Dir(f.runner.configPath), "accounts")); len(entries) != 0 {
		t.Fatal("a refused sign-in left a directory", entries)
	}
}

func TestAuthorizeAgainMovesALocalAccountToBeesOwnSignIn(t *testing.T) {
	f := newOAuthFixture(t)
	home := t.TempDir()
	os.WriteFile(filepath.Join(home, "auth.json"), codexAuth("provider@example.test", time.Now().Add(time.Hour), "refresh"), 0o600)
	t.Setenv("CODEX_HOME", home)
	record, err := f.runner.addAccount(context.Background(), addAccountRequest{Platform: "openai", Source: accountSourceLocal})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.runner.startAuthorize(context.Background(), "openai", ""); refusalCode(err) != "platform_has_account" {
		t.Fatal("a second OpenAI account was offered", err)
	}

	// Another account is refused and nothing changes.
	f.upstream.user = "another-user"
	started := f.start(t, "openai", record.ID)
	f.returns(t, started, "")
	failed := f.waitFor(t, "openai", started.ID, authorizeFailed)
	if failed.Problem == nil || failed.Problem.Code != "BEE-OAUTH-OTHER-ACCOUNT" {
		t.Fatalf("failed = %+v", failed)
	}
	if records := f.runner.accounts(); records[0].Source != accountSourceLocal || egressFields(t, f.runner)["codex"].(map[string]any)["home"] != home {
		t.Fatal("another account's sign-in changed the shared one", records)
	}
	if _, err := os.Stat(importDirectory(f.runner.configPath, record.ID)); !os.IsNotExist(err) {
		t.Fatal("a refused sign-in left a directory", err)
	}

	// The same account: the id stays, and Bee keeps the sign-in from now on.
	f.upstream.user = "synthetic-user"
	started = f.start(t, "openai", record.ID)
	f.returns(t, started, "")
	done := f.waitFor(t, "openai", started.ID, authorizeCompleted)
	records := f.runner.accounts()
	if done.AccountID != record.ID || len(records) != 1 || records[0].ID != record.ID || records[0].Source != accountSourceOAuth || records[0].Fingerprint != record.Fingerprint {
		t.Fatalf("done = %+v, records = %+v", done, records)
	}
	directory := importDirectory(f.runner.configPath, record.ID)
	if home := egressFields(t, f.runner)["codex"].(map[string]any)["home"]; home != directory {
		t.Fatalf("egress codex home = %v", home)
	}
	if names := f.runner.egress.sources().list(); len(names) != 1 || names[0].name != "openai" {
		t.Fatalf("running sources = %v", names)
	}
}

func TestAuthorizeRoutesEveryPlatform(t *testing.T) {
	f := newOAuthFixture(t)
	handler := (&controlServer{manager: f.runner, status: f.runner.status}).handler()
	call := func(method, path, body string, out any) int {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(method, path, strings.NewReader(body)))
		if out != nil {
			json.Unmarshal(recorder.Body.Bytes(), out)
		}
		return recorder.Code
	}
	for _, platform := range []string{"openai", "claude"} {
		var started authorization
		if code := call("POST", "/v1/platforms/"+platform+"/authorize", "{}", &started); code != http.StatusOK || started.Status != authorizePending || started.Platform != platform {
			t.Fatalf("%s: %d %+v", platform, code, started)
		}
		var status authorization
		if code := call("DELETE", "/v1/platforms/"+platform+"/authorize/"+started.ID, "", &status); code != http.StatusOK || status.Status != authorizeCancelled {
			t.Fatalf("%s cancel: %d %+v", platform, code, status)
		}
	}
	if code := call("POST", "/v1/platforms/azure/authorize", "{}", nil); code != http.StatusNotFound {
		t.Fatalf("an unknown platform: %d", code)
	}
}
