package bee

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

// oauthClient is the public sign-in of an official client, which Bee uses to
// sign an OpenAI or Claude account in by itself. The values are the official
// clients' own; Bee follows them when a client changes its sign-in.
type oauthClient struct {
	platform  string
	clientID  string
	authorize string
	token     string
	scope     string
	// extra are the authorization parameters the client adds after the
	// standard ones, in its order.
	extra [][2]string
	// listen is where the browser's return is awaited: a fixed port when the
	// client registered only that one.
	listen string
	path   string
	// manual is the address that shows the person a code to paste, or ""
	// when there is none and the person copies the address the browser
	// stops on instead.
	manual string
	// form sends the token request form-encoded rather than as JSON.
	form bool
}

var (
	codexSignIn = oauthClient{
		platform: "openai", clientID: "app_EMoamEEZ73f0CkXaXp7hrann",
		authorize: "https://auth.openai.com/oauth/authorize", token: "https://auth.openai.com/oauth/token",
		scope:  "openid profile email offline_access api.connectors.read api.connectors.invoke",
		extra:  [][2]string{{"id_token_add_organizations", "true"}, {"codex_cli_simplified_flow", "true"}},
		listen: "127.0.0.1:1455", path: "/auth/callback", form: true,
	}
	claudeSignIn = oauthClient{
		platform: "claude", clientID: "9d1c250a-e61b-44d9-88ed-5944d1962f5e",
		authorize: "https://claude.com/cai/oauth/authorize", token: "https://platform.claude.com/v1/oauth/token",
		scope:  "org:create_api_key user:profile user:inference user:sessions:claude_code user:mcp_servers user:file_upload user:plugins user:privacy_consents:write",
		listen: "127.0.0.1:0", path: "/callback", manual: "https://platform.claude.com/oauth/code/callback",
	}
)

func oauthClientOf(platform string) (oauthClient, bool) {
	switch platform {
	case "openai":
		return codexSignIn, true
	case "claude":
		return claudeSignIn, true
	}
	return oauthClient{}, false
}

// oauthState is a state or verifier the way the official clients make one:
// 32 random bytes in base64url. Claude refuses a shorter state.
func oauthState() string {
	seed := make([]byte, 32)
	rand.Read(seed)
	return base64.RawURLEncoding.EncodeToString(seed)
}

// link is the address that starts the sign-in, returning to redirect.
func (c oauthClient) link(redirect, state, challenge string) string {
	pairs := [][2]string{{"response_type", "code"}, {"client_id", c.clientID}, {"redirect_uri", redirect}, {"scope", c.scope}, {"code_challenge", challenge}, {"code_challenge_method", "S256"}}
	if c.platform == "claude" {
		pairs = [][2]string{{"code", "true"}, {"client_id", c.clientID}, {"response_type", "code"}, {"redirect_uri", redirect}, {"scope", c.scope}, {"code_challenge", challenge}, {"code_challenge_method", "S256"}}
	}
	pairs = append(append(pairs, c.extra...), [2]string{"state", state})
	if c.platform == "openai" {
		pairs = append(pairs, [2]string{"originator", "codex_cli_rs"})
	}
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = url.QueryEscape(p[0]) + "=" + url.QueryEscape(p[1])
	}
	return c.authorize + "?" + strings.Join(parts, "&")
}

// oauthLinks are the addresses a sign-in offers the person.
type oauthLinks struct {
	// url opens the sign-in; manual is set when nothing listens for the
	// browser's return, so the person carries it back by hand.
	url    string
	manual bool
	// codeURL opens the same sign-in ending on a page that shows a code to
	// paste, for a client that has such a page.
	codeURL string
}

// oauthSignInTransport is how an OpenAI or Claude sign-in's token request
// leaves for a device configuration: on the official transport, through the
// connect_proxy of its egress configuration, as Bee's other requests to those
// hosts do while it runs. With no connect_proxy it is nil, the default
// transport. Tests replace it.
var oauthSignInTransport = func(ctx context.Context, directory string) http.RoundTripper {
	if address := deviceConnectProxy(ctx, directory); address != "" {
		return officialTransport(address)
	}
	return nil
}

// oauthSignIn is one browser sign-in of an OpenAI or Claude account.
type oauthSignIn struct {
	client    oauthClient
	transport http.RoundTripper
	// listen replaces the client's listening address; tests take a free port.
	listen string
	// opened hears the addresses once they are known.
	opened func(oauthLinks)
	// carried takes what the person copied back from the browser.
	carried <-chan carriedReply
	// profile asks Anthropic which account a Claude sign-in is.
	profile func(context.Context, claudeCredential) (claudeIdentity, error)
}

// oauthResult is a finished sign-in, written the way the official client
// writes its own: Codex's auth.json or Claude Code's .credentials.json.
type oauthResult struct {
	raw                      []byte
	file                     string
	email, plan, fingerprint string
}

// run signs in and returns the sign-in. It ends when ctx does.
func (s oauthSignIn) run(ctx context.Context) (oauthResult, error) {
	state, verifier := oauthState(), oauth2.GenerateVerifier()
	challenge := oauth2.S256ChallengeFromVerifier(verifier)
	listen := s.listen
	if listen == "" {
		listen = s.client.listen
	}
	var local string
	listener, err := net.Listen("tcp", listen)
	if err == nil {
		defer listener.Close()
		local = fmt.Sprintf("http://localhost:%d%s", listener.Addr().(*net.TCPAddr).Port, s.client.path)
	} else if s.client.manual == "" {
		// The only address the client registered: the browser stops there
		// unanswered, and the person copies it.
		_, port, _ := net.SplitHostPort(listen)
		local = "http://localhost:" + port + s.client.path
	}
	links := oauthLinks{manual: listener == nil}
	if s.client.manual != "" {
		links.codeURL = s.client.link(s.client.manual, state, challenge)
	}
	if local != "" {
		links.url = s.client.link(local, state, challenge)
	} else {
		links.url = links.codeURL
	}
	if s.opened != nil {
		s.opened(links)
	}

	reply, err := s.await(ctx, listener, state, local)
	if err != nil {
		return oauthResult{}, err
	}
	switch s.client.platform {
	case "openai":
		return s.finishCodex(ctx, reply, verifier)
	default:
		return s.finishClaude(ctx, reply, verifier, state)
	}
}

// oauthReply is an authorization code and the address it was sent to.
type oauthReply struct {
	code, redirect string
}

// await takes the browser's return, or what the person carried back.
func (s oauthSignIn) await(ctx context.Context, listener net.Listener, state, local string) (oauthReply, error) {
	replies := make(chan oauthReply, 1)
	failures := make(chan error, 1)
	if listener != nil {
		mux := http.NewServeMux()
		mux.HandleFunc("GET "+s.client.path, func(w http.ResponseWriter, r *http.Request) {
			code, err := s.reply(r.URL.Query(), state)
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, "The sign-in did not complete. Return to Bee to see why.\n")
				select {
				case failures <- err:
				default:
				}
				return
			}
			io.WriteString(w, "Signed in. You can close this tab and return to Bee.\n")
			select {
			case replies <- oauthReply{code, local}:
			default:
			}
		})
		server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go server.Serve(listener)
		defer func() {
			closing, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			server.Shutdown(closing)
			server.Close()
		}()
	}
	for {
		select {
		case <-ctx.Done():
			return oauthReply{}, fail("BEE-OAUTH-LOGIN", "the browser did not come back before the sign-in ended")
		case got := <-replies:
			return got, nil
		case err := <-failures:
			return oauthReply{}, err
		case paste := <-s.carried:
			got, err := s.pasted(paste.text, state, local)
			paste.reply <- err
			if err == nil {
				return got, nil
			}
		}
	}
}

// reply takes the code out of the query the browser came back with, once it
// is the reply to this sign-in.
func (s oauthSignIn) reply(query url.Values, state string) (string, error) {
	if subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(state)) != 1 {
		return "", fail("BEE-OAUTH-LOGIN", "the reply carries a different state than this sign-in began with")
	}
	if refusal := query.Get("error"); refusal != "" {
		return "", fail("BEE-OAUTH-LOGIN", s.client.platform+" answered "+boundedFailureText(safeText(refusal), 128))
	}
	code := query.Get("code")
	if code == "" || len(code) > 4096 {
		return "", fail("BEE-OAUTH-LOGIN", "the reply carries no authorization code")
	}
	return code, nil
}

// pasted reads what the person copied back: the whole address the browser
// was sent to, Claude's code#state, or the code alone.
func (s oauthSignIn) pasted(text, state, local string) (oauthReply, error) {
	text = strings.Trim(strings.TrimSpace(text), `"'`)
	if base, query, address := strings.Cut(text, "?"); address {
		query, _, _ = strings.Cut(query, "#")
		values, err := url.ParseQuery(query)
		if err != nil {
			return oauthReply{}, fail("BEE-OAUTH-LOGIN", "the pasted address cannot be read")
		}
		code, err := s.reply(values, state)
		if err != nil {
			return oauthReply{}, err
		}
		redirect := local
		if s.client.manual != "" && strings.HasPrefix(base, s.client.manual) {
			redirect = s.client.manual
		}
		if redirect == "" {
			return oauthReply{}, fail("BEE-OAUTH-LOGIN", "the pasted address is not where this sign-in returns")
		}
		return oauthReply{code, redirect}, nil
	}
	if text == "" || len(text) > 4096 || strings.ContainsAny(text, " \t\r\n") {
		return oauthReply{}, fail("BEE-OAUTH-LOGIN", "what was pasted is neither the address nor an authorization code")
	}
	code, pastedState, withState := strings.Cut(text, "#")
	if withState && subtle.ConstantTimeCompare([]byte(pastedState), []byte(state)) != 1 {
		return oauthReply{}, fail("BEE-OAUTH-LOGIN", "the pasted code belongs to another sign-in")
	}
	// A code alone came from the page that shows one, or from the address.
	redirect := s.client.manual
	if redirect == "" {
		redirect = local
	}
	return oauthReply{code, redirect}, nil
}

// exchange trades the code for tokens.
func (s oauthSignIn) exchange(ctx context.Context, body []byte, headers map[string]string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.client.token, bytes.NewReader(body))
	if err != nil {
		return nil, fail("BEE-OAUTH-LOGIN", "the token request cannot be made")
	}
	req.Header.Set("Accept", "application/json")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	client := &http.Client{Transport: s.transport, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return nil, fail("BEE-OAUTH-UPSTREAM", capabilityTransportFailure(err))
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 65537))
	if err != nil || len(raw) > 65536 {
		return nil, fail("BEE-OAUTH-UPSTREAM", "the token answer cannot be read")
	}
	if res.StatusCode != http.StatusOK {
		var refusal struct {
			Error       any    `json:"error"`
			Description string `json:"error_description"`
		}
		json.Unmarshal(raw, &refusal)
		detail := fmt.Sprintf("HTTP %d", res.StatusCode)
		if code, ok := refusal.Error.(string); ok && code != "" {
			detail += " " + boundedFailureText(safeText(code), 64)
		}
		if res.StatusCode >= 500 {
			return nil, fail("BEE-OAUTH-UPSTREAM", "the token endpoint answered "+detail)
		}
		return nil, fail("BEE-OAUTH-LOGIN", "the authorization code was not accepted: "+detail)
	}
	return raw, nil
}

func (s oauthSignIn) finishCodex(ctx context.Context, reply oauthReply, verifier string) (oauthResult, error) {
	form := url.Values{"grant_type": {"authorization_code"}, "code": {reply.code}, "redirect_uri": {reply.redirect}, "client_id": {s.client.clientID}, "code_verifier": {verifier}}
	version := defaultCodexClientVersion
	raw, err := s.exchange(ctx, []byte(form.Encode()), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Originator":   "codex_cli_rs", "Version": version, "User-Agent": "codex_cli_rs/" + version + codexUserAgentSuffix()})
	defer clear(raw)
	if err != nil {
		return oauthResult{}, err
	}
	var tokens struct {
		ID      string `json:"id_token"`
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	if json.Unmarshal(raw, &tokens) != nil || tokens.ID == "" || tokens.Access == "" || tokens.Refresh == "" {
		return oauthResult{}, fail("BEE-OAUTH-LOGIN", "OpenAI's answer lacks an ID, access or refresh token")
	}
	// Codex's own auth.json, so every reader and the renewal of an imported
	// sign-in serve it unchanged.
	build := func(account string) []byte {
		saved, _ := json.MarshalIndent(map[string]any{
			"auth_mode": "chatgpt", "OPENAI_API_KEY": nil,
			"tokens":       map[string]string{"id_token": tokens.ID, "access_token": tokens.Access, "refresh_token": tokens.Refresh, "account_id": account},
			"last_refresh": time.Now().UTC().Format(time.RFC3339Nano),
		}, "", "  ")
		return saved
	}
	credential, err := parseCodexCredential(build(""))
	if err != nil {
		return oauthResult{}, fail("BEE-OAUTH-ACCOUNT", "OpenAI: "+err.Error())
	}
	saved := build(credential.AccountID)
	if _, err := parseCodexCredential(saved); err != nil {
		return oauthResult{}, fail("BEE-OAUTH-ACCOUNT", "OpenAI: "+err.Error())
	}
	return oauthResult{raw: saved, file: "auth.json", email: credential.email, plan: credential.Plan, fingerprint: credential.metadata().AccountFingerprint}, nil
}

func (s oauthSignIn) finishClaude(ctx context.Context, reply oauthReply, verifier, state string) (oauthResult, error) {
	body, _ := json.Marshal(map[string]string{"grant_type": "authorization_code", "code": reply.code, "redirect_uri": reply.redirect, "client_id": s.client.clientID, "code_verifier": verifier, "state": state})
	raw, err := s.exchange(ctx, body, map[string]string{"Content-Type": "application/json"})
	defer clear(raw)
	if err != nil {
		return oauthResult{}, err
	}
	var tokens struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Expires int64  `json:"expires_in"`
		Scope   string `json:"scope"`
	}
	if json.Unmarshal(raw, &tokens) != nil || tokens.Access == "" || tokens.Refresh == "" || tokens.Expires < 60 || tokens.Expires > 30*24*3600 {
		return oauthResult{}, fail("BEE-OAUTH-LOGIN", "Anthropic's answer lacks an access or refresh token")
	}
	oauth := map[string]any{"accessToken": tokens.Access, "refreshToken": tokens.Refresh,
		"expiresAt": time.Now().Add(time.Duration(tokens.Expires) * time.Second).UnixMilli(),
		"scopes":    strings.Fields(tokens.Scope), "subscriptionType": nil, "rateLimitTier": nil}
	build := func() []byte {
		saved, _ := json.MarshalIndent(map[string]any{"claudeAiOauth": oauth}, "", "  ")
		return saved
	}
	credential, err := parseClaudeCredential(build())
	if err != nil {
		return oauthResult{}, fail("BEE-OAUTH-ACCOUNT", "Claude: "+err.Error())
	}
	if !credential.hasInferenceScope || !credential.hasProfileScope {
		return oauthResult{}, fail("BEE-OAUTH-ACCOUNT", "Claude granted "+boundedFailureText(safeText(tokens.Scope), 256)+" without user:inference and user:profile")
	}
	// The plan is the organization's, which only the profile names; Claude
	// Code stores it the same way.
	identity, err := s.profile(ctx, credential)
	if err != nil {
		return oauthResult{}, fail("BEE-OAUTH-UPSTREAM", "Claude account profile: "+err.Error())
	}
	if plan := identity.subscriptionType(); plan != nil {
		oauth["subscriptionType"] = *plan
	}
	if identity.rateLimitTier != "" {
		oauth["rateLimitTier"] = identity.rateLimitTier
	}
	saved := build()
	if credential, err = parseClaudeCredential(saved); err != nil {
		return oauthResult{}, fail("BEE-OAUTH-ACCOUNT", "Claude: "+err.Error())
	}
	return oauthResult{raw: saved, file: ".credentials.json", email: identity.email, plan: credential.plan, fingerprint: identity.fingerprint()}, nil
}
