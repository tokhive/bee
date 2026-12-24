package bee

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

// antigravityLoginWindow bounds one sign-in, from the address being shown to
// the browser coming back.
const antigravityLoginWindow = 10 * time.Minute

// antigravityLogin is one run of bee antigravity-login.
type antigravityLogin struct {
	store     antigravityStore
	transport http.RoundTripper
	// listen is where the browser's return is awaited; tests take a free port.
	listen string
	// open shows the sign-in address in a browser; nil shows nothing.
	open func(string) error
	// paste reads the address the person copies back from the browser.
	paste func() (string, error)
	out   io.Writer
	// manual has the person carry the return address back by hand.
	manual bool
	// carried takes an address the person copied from the browser while
	// the browser's return is still awaited: the desktop app's way back when
	// the browser does not come back by itself. Each paste is answered on
	// its reply channel; one that is not this sign-in's leaves it waiting.
	carried <-chan carriedReply
	// sameAccount refuses to store a sign-in of another account than the
	// stored one: signing an account in again must not swap it.
	sameAccount bool
	// typed is the lines of the terminal the person may paste the address
	// into while the browser's return is still awaited: the way back when
	// the browser runs on another machine, as it does over SSH. Nil takes no
	// paste then. It is the terminal's one reader, so that replace can read
	// its answer from it too.
	typed <-chan string
	// replace asks the person whether a sign-in of another Google account
	// than the stored one replaces it; nil replaces it without asking.
	replace func(previous, next antigravityCredential) (bool, error)
	// text picks the language of what the person reads; nil is English.
	text func(en, zh string) string
	// egress is the supply configuration a stored sign-in is added to; ""
	// leaves the configuration alone.
	egress string
}

// errAntigravityKept is the person keeping the stored account when asked
// whether another one replaces it.
var errAntigravityKept = errors.New("the stored Google account was kept")

func (l antigravityLogin) say(en, zh string) string {
	if l.text == nil {
		return en
	}
	return l.text(en, zh)
}

// carriedReply is one address or code the person copied back.
type carriedReply struct {
	text  string
	reply chan<- error
}

// run signs in and stores the result. It returns the stored sign-in and the
// one it replaced, if any.
func (l antigravityLogin) run(ctx context.Context) (credential, previous antigravityCredential, err error) {
	ctx, cancel := context.WithTimeout(ctx, antigravityLoginWindow)
	defer cancel()
	state, verifier := rand.Text(), oauth2.GenerateVerifier()
	redirect := antigravityRedirect
	var listener net.Listener
	if !l.manual {
		if listener, err = net.Listen("tcp", l.listen); err != nil {
			fmt.Fprintf(l.out, l.say("%s is in use or cannot be opened, so the browser cannot hand the sign-in back by itself.\n", "%s 已被占用或无法打开，浏览器无法自动把登录结果交回 Bee。\n"), l.listen)
		} else {
			defer listener.Close()
			redirect = fmt.Sprintf("http://localhost:%d/oauth-callback", listener.Addr().(*net.TCPAddr).Port)
		}
	}
	config := antigravityOAuth(redirect)
	link := config.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.S256ChallengeOption(verifier),
		oauth2.SetAuthURLParam("prompt", "consent"), oauth2.SetAuthURLParam("include_granted_scopes", "true"))
	fmt.Fprintln(l.out, l.say("Google's sign-in page names the app Antigravity: Bee signs in as the Antigravity client and uses the account as Antigravity does. The permissions it lists are the ones that client asks for.",
		"Google 授权页上显示的应用是 Antigravity：Bee 以 Antigravity 客户端的身份登录，并像 Antigravity 一样使用这个账号。页面列出的权限就是该客户端所需的权限。"))
	fmt.Fprintf(l.out, l.say("Open this address in a browser and sign in with the Google account to supply:\n\n  %s\n\n", "在浏览器中打开以下地址，登录要供给的 Google 账号：\n\n  %s\n\n"), link)
	if l.open != nil {
		// Best effort: the address above is there for when nothing opens.
		_ = l.open(link)
	}
	var code string
	if listener != nil {
		carried := l.carried
		waiting, waited := context.WithCancel(ctx)
		var typing <-chan struct{}
		if carried == nil && l.typed != nil {
			fmt.Fprintf(l.out, l.say("Waiting for the sign-in to finish in the browser.\nIf the browser is on another machine, it ends on an address beginning %s that does not load:\ncopy that whole address and paste it here: ",
				"正在等待浏览器中的登录完成。\n如果浏览器在另一台设备上，登录后会停在一个以 %s 开头、无法打开的地址：\n请复制这个完整地址并粘贴到这里："), redirect)
			carried, typing = l.antigravityTyped(waiting)
		} else {
			fmt.Fprintln(l.out, l.say("Waiting for the sign-in to finish in the browser...", "正在等待浏览器中的登录完成……"))
		}
		code, err = antigravityReturn(ctx, listener, state, carried)
		// The terminal is free again for what the sign-in asks next, and
		// nothing more is printed for the paste.
		waited()
		if typing != nil {
			<-typing
			// End the line the paste prompt left open.
			fmt.Fprintln(l.out)
		}
	} else if l.carried != nil {
		code, err = antigravityCarried(ctx, l.carried, state)
	} else {
		fmt.Fprintf(l.out, l.say("After signing in, the browser is sent to an address beginning %s that does not load.\nCopy that whole address from the browser and paste it here: ",
			"登录后浏览器会跳到一个以 %s 开头、无法打开的地址。\n请从浏览器复制这个完整地址并粘贴到这里："), antigravityRedirect)
		code, err = antigravityPasted(ctx, l.paste, state)
	}
	if err != nil {
		return credential, previous, err
	}

	token, err := config.Exchange(antigravityOAuthContext(ctx, l.transport), code, oauth2.VerifierOption(verifier))
	if err != nil {
		return credential, previous, fail("BEE-ANTIGRAVITY-LOGIN", "the authorization code was not accepted: "+antigravityOAuthFailure(err, code, verifier))
	}
	credential = antigravityCredential{AccessToken: token.AccessToken, RefreshToken: token.RefreshToken, ExpiresAt: token.Expiry.UTC().Truncate(time.Second)}
	if credential.RefreshToken == "" || !strings.EqualFold(token.Type(), "Bearer") || !credential.available(time.Now()) {
		return antigravityCredential{}, previous, fail("BEE-ANTIGRAVITY-LOGIN", "Google's answer lacks a refresh token or a usable access token")
	}
	if credential.UserID, credential.Email, err = antigravityUser(ctx, l.transport, credential.AccessToken); err != nil {
		return antigravityCredential{}, previous, antigravityProblem(err)
	}
	post := antigravityAnywhere(ctx, l.transport, credential.AccessToken)
	account, err := antigravityLoad(credential.AccessToken, post)
	if err == nil && account.project == "" {
		fmt.Fprintln(l.out, l.say("Google is setting this account up for Antigravity...", "Google 正在为这个账号开通 Antigravity……"))
		account.project, err = antigravityOnboard(ctx, account, post)
	}
	if err != nil {
		return antigravityCredential{}, previous, antigravityProblem(err)
	}
	credential.ProjectID, credential.Tier, credential.Plan = account.project, account.tier, account.plan
	// Supply does not wait on the product-improvement setting: a refresh
	// tries again until Google confirms it off.
	if err := antigravityKeepPrivate(ctx, l.transport, credential.AccessToken, credential.ProjectID); err != nil {
		fmt.Fprintln(l.out, l.say("Could not turn off Google's product-improvement setting for this account yet; Bee will try again:", "暂时没能关闭这个账号的 Google 产品改进设置，Bee 会再试："), safeText(err.Error(), credential.AccessToken))
	} else {
		credential.Private = true
		fmt.Fprintln(l.out, l.say("Turned off Google's product-improvement setting for this account.", "已关闭这个账号的 Google 产品改进设置。"))
	}
	if !credential.valid() {
		return antigravityCredential{}, previous, fail("BEE-ANTIGRAVITY-LOGIN", "Google's answers do not make a complete sign-in")
	}
	// The person is asked before the store is locked, so that a running Bee
	// refreshing the stored sign-in does not wait on their answer.
	asked, _ := l.store.read()
	if !l.sameAccount && l.replace != nil && asked.UserID != "" && asked.UserID != credential.UserID {
		replace, err := l.replace(asked, credential)
		if err != nil {
			return antigravityCredential{}, asked, err
		}
		if !replace {
			return antigravityCredential{}, asked, errAntigravityKept
		}
	}
	unlock, err := l.store.lock(ctx)
	if err != nil {
		return antigravityCredential{}, previous, failCause("BEE-ANTIGRAVITY-STORE", err)
	}
	defer unlock()
	previous, _ = l.store.read()
	if l.replace != nil && previous.UserID != asked.UserID && previous.UserID != credential.UserID {
		return antigravityCredential{}, previous, fail("BEE-ANTIGRAVITY-STORE", "another sign-in was stored while this one waited for an answer; nothing was changed")
	}
	if l.sameAccount && previous.UserID != "" && previous.UserID != credential.UserID {
		return antigravityCredential{}, previous, fail("BEE-ANTIGRAVITY-OTHER-ACCOUNT", "the browser signed in to a different Google account than the one being shared")
	}
	if err := l.store.write(credential); err != nil {
		return antigravityCredential{}, previous, failCause("BEE-ANTIGRAVITY-STORE", err)
	}
	return credential, previous, nil
}

// antigravityReply takes the authorization code out of the address Google
// sent the browser to, once it is the reply to this sign-in.
func antigravityReply(query url.Values, state string) (string, error) {
	if subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(state)) != 1 {
		return "", fail("BEE-ANTIGRAVITY-LOGIN", "the reply carries a different state than this sign-in began with")
	}
	if refusal := query.Get("error"); refusal != "" {
		return "", fail("BEE-ANTIGRAVITY-LOGIN", "Google answered "+boundedFailureText(safeText(refusal), 128))
	}
	code := query.Get("code")
	if code == "" || len(code) > 4096 {
		return "", fail("BEE-ANTIGRAVITY-LOGIN", "the reply carries no authorization code")
	}
	return code, nil
}

// antigravityReturn serves the one request Google sends the browser back
// with, answers it with a page, and stops listening.
func antigravityReturn(ctx context.Context, listener net.Listener, state string, carried <-chan carriedReply) (string, error) {
	type reply struct {
		code string
		err  error
	}
	replies := make(chan reply, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /oauth-callback", func(w http.ResponseWriter, r *http.Request) {
		code, err := antigravityReply(r.URL.Query(), state)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, "The sign-in did not complete. Return to Bee to see why.\n")
		} else {
			io.WriteString(w, "Signed in. You can close this tab and return to Bee.\n")
		}
		select {
		case replies <- reply{code, err}:
		default:
		}
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go server.Serve(listener)
	defer func() {
		// The page is written before the listener goes away.
		closing, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		server.Shutdown(closing)
		server.Close()
	}()
	for {
		select {
		case <-ctx.Done():
			return "", fail("BEE-ANTIGRAVITY-LOGIN", "the browser did not come back before the sign-in ended")
		case got := <-replies:
			return got.code, got.err
		case paste := <-carried:
			code, err := antigravityPastedText(paste.text, state)
			paste.reply <- err
			if err == nil {
				return code, nil
			}
		}
	}
}

// antigravityTyped carries the lines the person types into the terminal to
// the sign-in while ctx lasts, telling them when a line is not this
// sign-in's address. done closes once it has stopped and printed its last.
func (l antigravityLogin) antigravityTyped(ctx context.Context) (carried <-chan carriedReply, done <-chan struct{}) {
	pastes, stopped := make(chan carriedReply), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			var line string
			var open bool
			select {
			case line, open = <-l.typed:
				if !open {
					return
				}
			case <-ctx.Done():
				return
			}
			if strings.TrimSpace(line) == "" {
				continue
			}
			// Only a whole address is taken here: a stray word typed while
			// waiting is not sent to Google as an authorization code.
			if !strings.Contains(line, "?") {
				fmt.Fprint(l.out, l.say("Paste the whole address the browser ends on, or finish in the browser: ", "请粘贴浏览器最后停留的完整地址，或在浏览器中完成登录："))
				continue
			}
			reply := make(chan error, 1)
			select {
			case pastes <- carriedReply{text: line, reply: reply}:
			case <-ctx.Done():
				return
			}
			if problem := <-reply; problem == nil {
				return
			} else {
				fmt.Fprintf(l.out, l.say("Bee cannot use what was pasted: %s\nPaste the whole address again, or finish in the browser: ", "Bee 无法使用粘贴的内容：%s\n请重新粘贴完整地址，或在浏览器中完成登录："), l.why(problem))
			}
		}
	}()
	return pastes, stopped
}

// why is a refused paste's reason in the person's language, Google's own
// words left as they are.
func (l antigravityLogin) why(problem error) string {
	var coded *codedError
	if !errors.As(problem, &coded) {
		return problem.Error()
	}
	zh, translated := menuProblemsZH[coded.code]
	if !translated {
		return coded.Summary()
	}
	return l.say(coded.Summary(), "["+coded.code+"] "+zh.cause+"："+coded.detail)
}

// terminalLines reads the terminal a line at a time for every question one
// command asks, so that no line goes to a reader left over from an earlier
// question. The channel closes at the end of the input.
func terminalLines(input io.Reader) <-chan string {
	lines := make(chan string)
	go func() {
		defer close(lines)
		reader := bufio.NewReader(io.LimitReader(input, 1<<20))
		for {
			line, err := reader.ReadString('\n')
			if line != "" {
				lines <- line
			}
			if err != nil {
				return
			}
		}
	}()
	return lines
}

// nextLine is the next line typed, or the end of the input as an error.
func nextLine(ctx context.Context, lines <-chan string) (string, error) {
	select {
	case line, open := <-lines:
		if !open {
			return "", errInputEnded
		}
		return line, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// antigravityCarried waits for the person to carry the address back, when
// nothing listens for the browser.
func antigravityCarried(ctx context.Context, carried <-chan carriedReply, state string) (string, error) {
	for {
		select {
		case <-ctx.Done():
			return "", fail("BEE-ANTIGRAVITY-LOGIN", "nothing was pasted before the sign-in ended")
		case paste := <-carried:
			code, err := antigravityPastedText(paste.text, state)
			paste.reply <- err
			if err == nil {
				return code, nil
			}
		}
	}
}

// antigravityPasted reads what the person copied from the browser: the whole
// address it was sent to, or the authorization code alone.
func antigravityPasted(ctx context.Context, paste func() (string, error), state string) (string, error) {
	lines := make(chan string, 1)
	go func() {
		line, _ := paste()
		lines <- line
	}()
	var line string
	select {
	case <-ctx.Done():
		return "", fail("BEE-ANTIGRAVITY-LOGIN", "nothing was pasted before the sign-in ended")
	case line = <-lines:
	}
	return antigravityPastedText(line, state)
}

// antigravityPastedText reads one paste: the whole address the browser was
// sent to, or the authorization code alone.
func antigravityPastedText(line, state string) (string, error) {
	line = strings.Trim(strings.TrimSpace(line), `"'`)
	if _, query, address := strings.Cut(line, "?"); address {
		query, _, _ = strings.Cut(query, "#")
		values, err := url.ParseQuery(query)
		if err != nil {
			return "", fail("BEE-ANTIGRAVITY-LOGIN", "the pasted address cannot be read")
		}
		return antigravityReply(values, state)
	}
	if line == "" || len(line) > 4096 || strings.ContainsAny(line, " \t") {
		return "", fail("BEE-ANTIGRAVITY-LOGIN", "what was pasted is neither the address nor an authorization code")
	}
	return line, nil
}

// openBrowser asks the desktop to show an address.
func openBrowser(address string) error {
	var command *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		command = exec.Command("open", address)
	case "windows":
		command = exec.Command("rundll32", "url.dll,FileProtocolHandler", address)
	default:
		command = exec.Command("xdg-open", address)
	}
	if err := command.Start(); err != nil {
		return err
	}
	go command.Wait()
	return nil
}

// browserUnavailable says Bee should not open a browser here, so the person
// opens the address themselves. Tests replace it.
var browserUnavailable = func() bool { return noLocalBrowser(os.Getenv, runtime.GOOS) }

// noLocalBrowser is an SSH session, where a browser would open, if at all, on
// a screen the person cannot see, or a Unix machine with no display to open
// one on.
func noLocalBrowser(env func(string) string, goos string) bool {
	if env("SSH_CONNECTION") != "" || env("SSH_TTY") != "" {
		return true
	}
	if goos == "darwin" || goos == "windows" {
		return false
	}
	return env("DISPLAY") == "" && env("WAYLAND_DISPLAY") == ""
}

// antigravityDirectory is the directory the sign-in is kept under for a
// device configuration, "" being the default one.
func antigravityDirectory(configPath string) (string, error) {
	if configPath == "" {
		configPath = defaultConfigPath()
	}
	if configPath == "" {
		return "", errors.New("failed to locate user configuration directory; use --config")
	}
	return filepath.Dir(configPath), nil
}

// antigravityTransport is how Bee's own requests to Google leave for a device
// configuration: through the connect_proxy of its egress configuration, as
// they do while Bee runs. HTTPS_PROXY applies either way. With no
// connect_proxy it is nil, which antigravityHTTP reads as the direct transport
// of the same kind. It is for requests to Google alone: another platform's
// sign-in has oauthSignInTransport. Tests replace it.
var antigravityTransport = func(ctx context.Context, directory string) http.RoundTripper {
	if address := deviceConnectProxy(ctx, directory); address != "" {
		return antigravityCLITransport(address)
	}
	return nil
}

func antigravityLoginCommand(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("bee antigravity-login", flag.ContinueOnError)
	flags.SetOutput(out)
	configPath := flags.String("config", "", "device configuration file; the sign-in is kept in its directory")
	noBrowser := flags.Bool("no-browser", false, "open no browser and wait for none: print the sign-in address, then read the address the browser was sent to from standard input")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("antigravity-login accepts no extra arguments")
	}
	directory, err := antigravityDirectory(*configPath)
	if err != nil {
		return err
	}
	ui, err := newInstallUI(out)
	if err != nil {
		return err
	}
	lines := terminalLines(setupInput)
	login := antigravityLogin{store: antigravityStoreIn(directory), transport: antigravityTransport(ctx, directory), listen: antigravityListen, open: openBrowser, out: out, manual: *noBrowser,
		paste: func() (string, error) { return nextLine(ctx, lines) },
		typed: lines, text: ui.text, egress: filepath.Join(directory, "egress.json")}
	login.replace = login.askReplace(ctx, lines)
	if *noBrowser {
		login.open = nil
	} else if browserUnavailable() {
		fmt.Fprintln(out, ui.text("This is an SSH session or a machine without a desktop, so Bee opens no browser here.", "当前是 SSH 会话或没有桌面的机器，Bee 不会在这里打开浏览器。"))
		login.open = nil
	}
	_, err = login.report(ctx)
	return err
}

// replacing says what signing in to another Google account than the stored
// one does, for the person to decide whether it does.
func (l antigravityLogin) replacing(previous, next antigravityCredential) string {
	return fmt.Sprintf(l.say("\nBee keeps one Google account here, and %s is stored already. Signing in to %s replaces it,\nand a Bee supplying %s pauses until you confirm the change (bee account-status --platform google, then bee confirm-account).",
		"\nBee 在这里只保存一个 Google 账号，目前保存的是 %s。保存 %s 的登录会替换它，\n正在供给 %s 的 Bee 会暂停接单，直到你确认账号变更（bee account-status --platform google，然后 bee confirm-account）。"),
		previous.Email, next.Email, previous.Email)
}

// askReplace is replace for a terminal: another account replaces the stored
// one only on a yes, and the end of the input keeps it.
func (l antigravityLogin) askReplace(ctx context.Context, lines <-chan string) func(previous, next antigravityCredential) (bool, error) {
	return func(previous, next antigravityCredential) (bool, error) {
		fmt.Fprintln(l.out, l.replacing(previous, next))
		fmt.Fprint(l.out, l.say("Replace it? [y/N]: ", "要替换吗？[y/N]："))
		for {
			line, err := nextLine(ctx, lines)
			if err != nil {
				fmt.Fprintln(l.out)
				return false, nil
			}
			switch strings.ToLower(strings.TrimSpace(line)) {
			case "y", "yes":
				return true, nil
			case "", "n", "no":
				return false, nil
			}
			fmt.Fprint(l.out, l.say("Please answer yes or no [y/N]: ", "请输入 yes 或 no [y/N]："))
		}
	}
}

// antigravityPlanName is how a plan reads to the person.
func (l antigravityLogin) antigravityPlanName(plan string) string {
	switch plan {
	case "free":
		return l.say("Free", "免费版")
	case "pro":
		return "Google AI Pro"
	case "ultra":
		return "Google AI Ultra"
	}
	return plan
}

// report runs the sign-in, adds the account to supply and tells the person
// what was stored and what changed.
func (l antigravityLogin) report(ctx context.Context) (antigravitySupply, error) {
	credential, previous, err := l.run(ctx)
	if errors.Is(err, errAntigravityKept) {
		fmt.Fprintf(l.out, l.say("Kept %s; nothing was changed.\n", "已保留 %s，没有做任何改动。\n"), previous.Email)
		return antigravityNotSupplied, nil
	}
	if err != nil {
		return antigravityNotSupplied, err
	}
	fmt.Fprintf(l.out, l.say("\nSigned in to Google as %s\n  plan    %s\n  stored  %s\n", "\n已登录 Google 账号 %s\n  方案    %s\n  保存于  %s\n"), credential.Email, l.antigravityPlanName(credential.Plan), l.store.path)
	if previous.UserID != "" && previous.UserID != credential.UserID && l.replace == nil {
		fmt.Fprintln(l.out, l.say("This is a different account than the one stored before. A Bee that supplies the earlier one pauses until you confirm the change: bee account-status --platform google, then bee confirm-account.",
			"这和之前保存的不是同一个账号。正在供给原账号的 Bee 会暂停接单，直到你确认变更：bee account-status --platform google，然后 bee confirm-account。"))
	}
	l.checkCapabilities(ctx, credential)
	if l.egress == "" {
		fmt.Fprintln(l.out, l.say("Next: bee setup offers this account for supply.", "下一步：bee setup 会提供这个账号供你选择是否供给。"))
		return antigravityNotSupplied, nil
	}
	supply, err := addAntigravitySupply(ctx, l.egress)
	switch {
	case err != nil:
		fmt.Fprintf(l.out, l.say("Could not add Google to the supply configuration %s:\n%v\nRun bee setup to choose it.\n", "没能把 Google 自动加入供给配置 %s：\n%v\n请运行 bee setup 选择它。\n"), l.egress, err)
	case supply == antigravityAdded:
		fmt.Fprintf(l.out, l.say("Added Google to the supply configuration %s.\nBee supplies it from its next start: restart a running Bee to pick it up.\n", "已把 Google 加入供给配置 %s。\nBee 下次启动时开始供给；正在运行的 Bee 需要重启才会加载。\n"), l.egress)
	case supply == antigravityAlreadySupplied:
		fmt.Fprintln(l.out, l.say("This Bee already supplies Google. A running Bee picks the new sign-in up by itself.", "这个 Bee 已经在供给 Google，正在运行的 Bee 会自动使用新的登录。"))
	default:
		fmt.Fprintln(l.out, l.say("Next: bee start chooses the accounts to supply, this one among them.", "下一步：运行 bee start 选择要供给的账号，其中会包括这个账号。"))
	}
	return supply, nil
}

// checkCapabilities asks Google once for the account's models and quota, as
// bee run does before the account takes work. Google can accept a sign-in and
// still refuse the account Antigravity until its owner verifies it, which only
// this query shows; finding it here saves waiting on a Bee that never becomes
// ready. The sign-in stays stored whatever the answer.
func (l antigravityLogin) checkCapabilities(ctx context.Context, credential antigravityCredential) {
	snapshot, err := readAntigravityCapabilities(ctx, l.store, l.transport)
	if err == nil {
		fmt.Fprintf(l.out, l.say("  checked Google lists %d models for this account\n", "  检查    Google 为这个账号列出了 %d 个模型\n"), len(snapshot.Models))
		return
	}
	code, summary, _, _ := Coded(err)
	link := CodedLink(err)
	switch code {
	case "BEE-ANTIGRAVITY-VERIFY":
		fmt.Fprintln(l.out, l.say("\nGoogle asks you to verify this account before it can take work.", "\nGoogle 要求先验证这个账号，验证之前它不能接单。"))
		if link != "" {
			fmt.Fprintf(l.out, l.say("Open this address in a browser signed in to %s and finish Google's check:\n  %s\n", "在登录了 %s 的浏览器里打开下面的地址，完成 Google 的验证：\n  %s\n"), credential.Email, link)
		} else {
			fmt.Fprintf(l.out, l.say("Sign in to %s in a browser and finish the check Google asks for.\n", "在浏览器里登录 %s，完成 Google 要求的验证。\n"), credential.Email)
		}
		fmt.Fprintln(l.out, l.say("A running Bee picks the account up by itself within 5 minutes of the verification; bee account-status --platform google --capabilities checks it at once.",
			"验证完成后，正在运行的 Bee 会在 5 分钟内自动开始供给；运行 bee account-status --platform google --capabilities 可以立刻检查。"))
	case "BEE-ANTIGRAVITY-DISABLED":
		fmt.Fprintln(l.out, l.say("\nGoogle has disabled Antigravity for this account, so it can't supply while that lasts.", "\nGoogle 停用了这个账号的 Antigravity，停用期间它不能供给。"))
		if link != "" {
			fmt.Fprintf(l.out, l.say("Google's appeal: %s\n", "Google 的申诉地址：%s\n"), link)
		}
	default:
		if summary == "" {
			summary = err.Error()
		}
		fmt.Fprintf(l.out, l.say("\nCould not check the account's models and quota with Google yet: %s\nbee account-status --platform google --capabilities checks it again.\n",
			"\n暂时没能向 Google 查询这个账号的模型和额度：%s\n可以运行 bee account-status --platform google --capabilities 再查一次。\n"), summary)
	}
}
