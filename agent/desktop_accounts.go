package bee

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tokhive/bee/beewire"
)

// accountManager is what the control interface needs to manage accounts.
type accountManager interface {
	accounts() []accountRecord
	detect(ctx context.Context, platform string) accountDetection
	addAccount(ctx context.Context, request addAccountRequest) (accountRecord, error)
	removeAccount(ctx context.Context, id string) error
	confirmAccount(ctx context.Context, id string) (beewire.PlatformAccount, error)
	hiveAccounts(ctx context.Context) ([]hiveAccount, error)
	releaseHiveAccount(ctx context.Context, platform string) error
}

// accountDetection is what Bee found of a platform's official sign-in on
// this machine.
type accountDetection struct {
	Platform    string          `json:"platform"`
	Available   bool            `json:"available"`
	Email       string          `json:"email,omitempty"`
	Plan        string          `json:"plan,omitempty"`
	Fingerprint string          `json:"fingerprint,omitempty"`
	Problem     *controlProblem `json:"problem,omitempty"`
	codex       *codexSource
	claude      *claudeSource
	antigravity *antigravitySource
}

type addAccountRequest struct {
	Platform string `json:"platform"`
	Source   string `json:"source"`
	// File is the credential file to import: Codex's auth.json or Claude
	// Code's .credentials.json.
	File string `json:"file,omitempty"`
	// signedIn is the browser sign-in of an OpenAI or Claude account to add
	// with source "oauth"; the control interface never sets it.
	signedIn *oauthResult
}

// accountError is a refusal the control interface answers with its status.
type accountError struct {
	status  int
	problem controlProblem
}

func (e *accountError) Error() string { return e.problem.Message }

func refuse(status int, code, message string) error {
	return &accountError{status: status, problem: controlProblem{Code: code, Message: message}}
}

// maxImportBytes bounds a credential file to import.
const maxImportBytes = 65536

func (r *desktopRunner) accounts() []accountRecord {
	records, err := readAccounts(r.configPath)
	if err != nil {
		slog.Warn("account records unreadable", "module", "accounts", "error", err.Error())
		return []accountRecord{}
	}
	return records
}

// adoptConfiguredAccounts gives every account the egress configuration
// already names, for example one chosen with bee setup, a record, so the
// desktop app can show and remove it.
func (r *desktopRunner) adoptConfiguredAccounts() error {
	records, err := readAccounts(r.configPath)
	if err != nil {
		return err
	}
	changed := false
	adopt := func(platform, home string) {
		if slices.ContainsFunc(records, func(a accountRecord) bool { return a.Platform == platform }) {
			return
		}
		source := accountSourceLocal
		if platform == beewire.GooglePlatform {
			source = accountSourceOAuth
		} else if home != "" && strings.HasPrefix(filepath.Clean(home)+string(filepath.Separator), filepath.Join(filepath.Dir(r.configPath), "accounts")+string(filepath.Separator)) {
			source = accountSourceImport
		}
		records = append(records, accountRecord{ID: newAccountID(), Platform: platform, Source: source, AddedAt: time.Now().UTC()})
		changed = true
	}
	if r.egress.Codex != nil {
		adopt("openai", r.egress.Codex.Home)
	}
	if r.egress.Claude != nil {
		home := ""
		if r.egress.Claude.ConfigDir != nil {
			home = *r.egress.Claude.ConfigDir
		}
		adopt("claude", home)
	}
	if r.egress.Antigravity != nil {
		adopt(beewire.GooglePlatform, "")
	}
	if !changed {
		return nil
	}
	return writeAccounts(r.configPath, records)
}

// detect reads a platform's official sign-in on this machine. It reads the
// local store only, except that a Claude sign-in is asked for its account
// once so the person can see which one it is.
func (r *desktopRunner) detect(ctx context.Context, platform string) accountDetection {
	found := accountDetection{Platform: platform}
	switch platform {
	case "openai":
		local := detectCodex(ctx, "")
		if local.problem != nil {
			found.Problem = problemOf(local.problem)
			return found
		}
		credential, err := local.codex.readForMaintenance(ctx)
		if err != nil {
			found.Problem = problemOf(failCause("BEE-CODEX-SOURCE", err))
			return found
		}
		found.Available, found.codex = true, local.codex
		found.Email, found.Plan, found.Fingerprint = credential.email, credential.Plan, credential.metadata().AccountFingerprint
	case "claude":
		source, credential, err := r.localClaude(ctx)
		if err != nil {
			found.Problem = problemOf(err)
			return found
		}
		if !credential.hasProfileScope {
			found.Problem = &controlProblem{Code: "login_scope", Message: "this Claude Code sign-in cannot be shared: it lacks the user:profile permission; sign in to Claude Code again with a subscription account"}
			return found
		}
		// An expired access token cannot be shared and cannot say whose it
		// is, so it is not offered: the person is told to open Claude Code,
		// which renews it, instead of adding an account that cannot work.
		if !credential.available(time.Now()) {
			found.Problem = problemOf(fail("BEE-CLAUDE-EXPIRED", "the Claude Code access token has expired"))
			return found
		}
		// Claude Code renews its sign-in only while someone uses it, so a
		// desktop account would go offline whenever Claude Code sits
		// unopened. Bee renews it instead, under Claude Code's own locks;
		// Claude Code rereads the store and keeps working. The command-line
		// Bee keeps the configured choice.
		source.Refresh = true
		found.Available, found.claude, found.Plan = true, source, credential.plan
		if identity, err := r.claudeProfile(ctx, credential); err == nil {
			found.Email, found.Fingerprint = identity.email, identity.fingerprint()
		}
	case beewire.GooglePlatform:
		// The sign-in is Bee's own; bee antigravity-login puts it there.
		ui, _ := newInstallUI(io.Discard)
		local := detectAntigravity(filepath.Dir(r.configPath), ui)
		if local.problem != nil {
			found.Problem = problemOf(local.problem)
			return found
		}
		credential, err := local.antigravity.store().read()
		if err != nil {
			found.Problem = problemOf(failCause("BEE-ANTIGRAVITY-SOURCE", err))
			return found
		}
		found.Available, found.antigravity = true, local.antigravity
		found.Email, found.Plan, found.Fingerprint = credential.Email, credential.Plan, credential.fingerprint()
	}
	return found
}

// readLocalClaude reads the Claude Code sign-in on this machine.
func readLocalClaude(ctx context.Context) (*claudeSource, claudeCredential, error) {
	local := detectClaude(ctx, nil, nil)
	if local.problem != nil {
		return nil, claudeCredential{}, local.problem
	}
	credential, err := claudeReader(local.claude.Store, local.claude.ConfigDir)(ctx)
	if err != nil {
		return nil, claudeCredential{}, failCause("BEE-CLAUDE-SOURCE", err)
	}
	return local.claude, credential, nil
}

// completeIdentities gives a local account whose record lacks the account's
// email and fingerprint what the official sign-in says now. A Claude sign-in
// that could not be asked who it was when the account was added, because
// Anthropic did not answer, leaves such a record, and the app shows no
// account number for it.
func (r *desktopRunner) completeIdentities(ctx context.Context) {
	r.accountsMu.Lock()
	defer r.accountsMu.Unlock()
	records, err := readAccounts(r.configPath)
	if err != nil {
		return
	}
	changed := false
	for i := range records {
		record := &records[i]
		if record.Source != accountSourceLocal || record.Fingerprint != "" {
			continue
		}
		found := r.detect(ctx, record.Platform)
		if !found.Available || found.Fingerprint == "" {
			continue
		}
		record.Email, record.Plan, record.Fingerprint = found.Email, found.Plan, found.Fingerprint
		changed = true
	}
	if !changed {
		return
	}
	if err := writeAccounts(r.configPath, records); err != nil {
		slog.Warn("account identity not saved", "module", "accounts", "error", err.Error())
		return
	}
	r.status.publish(controlEvent{Name: "accounts", Data: map[string]string{"completed": "identity"}})
}

// needsIdentity reports whether a local account's record lacks its fingerprint.
func (r *desktopRunner) needsIdentity() bool {
	return slices.ContainsFunc(r.accounts(), func(a accountRecord) bool {
		return a.Source == accountSourceLocal && a.Fingerprint == ""
	})
}

// completeIdentitiesEvery keeps trying until ctx ends, because the sign-in
// may only recover later, for example when the person signs in again. It
// asks only while a record is incomplete.
func (r *desktopRunner) completeIdentitiesEvery(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if r.needsIdentity() {
				attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
				r.completeIdentities(attempt)
				cancel()
			}
		}
	}
}

// addAccount adds an account and starts sharing it. The account's source is
// written to the egress configuration and runs on the live connection.
func (r *desktopRunner) addAccount(ctx context.Context, request addAccountRequest) (accountRecord, error) {
	if !supplyPlatform(request.Platform) {
		return accountRecord{}, refuse(http.StatusNotFound, "unknown_platform", "platform must be openai, claude or google")
	}
	r.accountsMu.Lock()
	defer r.accountsMu.Unlock()
	records, err := readAccounts(r.configPath)
	if err != nil {
		return accountRecord{}, err
	}
	if slices.ContainsFunc(records, func(a accountRecord) bool { return a.Platform == request.Platform }) {
		return accountRecord{}, refuse(http.StatusConflict, "platform_has_account", "this version shares one account per platform; remove the current one first")
	}
	record := accountRecord{ID: newAccountID(), Platform: request.Platform, Source: request.Source, AddedAt: time.Now().UTC()}
	var found accountDetection
	switch request.Source {
	case accountSourceLocal:
		if found = r.detect(ctx, request.Platform); !found.Available {
			return accountRecord{}, &accountError{status: http.StatusUnprocessableEntity, problem: *found.Problem}
		}
	case accountSourceImport:
		if request.Platform == beewire.GooglePlatform {
			// There is no file of another client to import: Bee signs in itself.
			return accountRecord{}, refuse(http.StatusUnprocessableEntity, "import_unsupported", "a Google account cannot be imported from a file; run bee antigravity-login on this computer, then add the account from its sign-in")
		}
		if found, err = r.importCredential(ctx, record.ID, request); err != nil {
			return accountRecord{}, err
		}
	case accountSourceOAuth:
		// Bee's own browser sign-in: Google's is kept where bee
		// antigravity-login keeps it, the others in the account's directory.
		switch {
		case request.Platform == beewire.GooglePlatform:
			if found = r.detect(ctx, request.Platform); !found.Available {
				return accountRecord{}, &accountError{status: http.StatusUnprocessableEntity, problem: *found.Problem}
			}
		case request.signedIn != nil:
			if found, err = r.keepSignIn(record.ID, request.Platform, *request.signedIn); err != nil {
				return accountRecord{}, err
			}
		default:
			return accountRecord{}, refuse(http.StatusBadRequest, "invalid_request", `an account with source "oauth" is added by signing in to it in the browser: POST /v1/platforms/{platform}/authorize`)
		}
	default:
		return accountRecord{}, refuse(http.StatusBadRequest, "invalid_request", `source must be "local", "import" or "oauth"`)
	}
	record.Email, record.Plan, record.Fingerprint = found.Email, found.Plan, found.Fingerprint
	undo := func() {
		if ownsDirectory(record) {
			os.RemoveAll(importDirectory(r.configPath, record.ID))
		}
	}

	sub, setting := accountSource(request.Platform, found, r.egress.ConnectProxy)
	if err := sub.validate(); err != nil {
		undo()
		return accountRecord{}, err
	}
	sub.useStateDirectory(filepath.Dir(r.configPath))
	if err := addEgressSource(ctx, defaultEgressPath(r.configPath), request.Platform, setting); err != nil {
		undo()
		return accountRecord{}, err
	}
	if err := writeAccounts(r.configPath, append(records, record)); err != nil {
		removeEgressSource(ctx, defaultEgressPath(r.configPath), request.Platform)
		undo()
		return accountRecord{}, err
	}
	r.startSources(request.Platform, sub)
	slog.Info("account added", "module", "accounts", "platform", record.Platform, "source", record.Source, "email", maskEmail(record.Email))
	r.status.publish(controlEvent{Name: "accounts", Data: map[string]string{"added": record.ID}})
	r.goShare(record)
	return record, nil
}

// accountSource is the source that shares an account: a separate
// configuration holding only it, so nothing the connection already uses
// changes under it, and the setting the egress configuration keeps for it.
func accountSource(platform string, found accountDetection, connectProxy string) (*egressConfig, any) {
	sub := &egressConfig{Targets: platformUpstreams(platform), ConnectProxy: connectProxy}
	switch {
	case found.codex != nil:
		sub.Codex, sub.Capabilities = &codexSource{Home: found.codex.Home, Store: found.codex.Store}, &capabilitySource{}
		return sub, codexSource{Home: found.codex.Home, Store: found.codex.Store}
	case found.antigravity != nil:
		sub.Antigravity = &antigravitySource{Capabilities: true}
		return sub, antigravitySetting{Capabilities: true}
	default:
		sub.Claude = &claudeSource{Store: found.claude.Store, ConfigDir: found.claude.ConfigDir, Refresh: found.claude.Refresh, Capabilities: true}
		return sub, claudeSetting{Store: found.claude.Store, ConfigDir: found.claude.ConfigDir, Refresh: found.claude.Refresh, Capabilities: true}
	}
}

// startSources runs an account's source on the live connection.
func (r *desktopRunner) startSources(platform string, sub *egressConfig) {
	sub.review = r.egress.review
	for _, source := range sub.fileSources() {
		source.targets = sub.Targets
		if err := r.egress.sources().add(source); err != nil {
			slog.Warn("account source already running", "module", "accounts", "platform", platform, "error", err.Error())
		}
	}
}

// ownsDirectory reports whether the account keeps its sign-in in its own
// directory under accounts/: an imported one, or one Bee signed in to in the
// browser other than Google, whose sign-in bee antigravity-login keeps.
func ownsDirectory(record accountRecord) bool {
	return record.Source == accountSourceImport || record.Source == accountSourceOAuth && record.Platform != beewire.GooglePlatform
}

// keepSignIn stores a browser sign-in in the account's directory, the way
// the official client writes it, so the readers and the renewal of an
// imported sign-in serve it.
func (r *desktopRunner) keepSignIn(id, platform string, signedIn oauthResult) (accountDetection, error) {
	found := accountDetection{Platform: platform, Available: true, Email: signedIn.email, Plan: signedIn.plan, Fingerprint: signedIn.fingerprint}
	directory := importDirectory(r.configPath, id)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return found, failCause("BEE-OAUTH-STORE", err)
	}
	for _, dir := range []string{filepath.Dir(directory), directory} {
		if err := os.Chmod(dir, 0o700); err != nil {
			return found, failCause("BEE-OAUTH-STORE", err)
		}
	}
	if err := writePrivateFile(filepath.Join(directory, signedIn.file), signedIn.raw, ".signin-*"); err != nil {
		return found, failCause("BEE-OAUTH-STORE", err)
	}
	switch platform {
	case "openai":
		found.codex = &codexSource{Home: directory, Store: "file"}
	case "claude":
		// Nothing else renews Bee's own sign-in, so Bee does.
		found.claude = &claudeSource{Store: claudeStoreFile, ConfigDir: &directory, Refresh: true, Capabilities: true}
	}
	return found, nil
}

// resumeTimeout bounds the resume a startSharing sends, which a removal
// waits for rather than abandoning.
const resumeTimeout = 30 * time.Second

// sharingRun is a startSharing in progress: cancel stops it, and done is
// closed once it has returned.
type sharingRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// goShare runs startSharing for record in the background, after stopping
// any run still going for the same platform. The caller holds accountsMu,
// which keeps goShare and stopSharing from interleaving.
func (r *desktopRunner) goShare(record accountRecord) {
	r.stopSharing(record.Platform)
	ctx, cancel := context.WithTimeout(context.Background(), r.confirmWindow)
	run := &sharingRun{cancel: cancel, done: make(chan struct{})}
	r.sharingMu.Lock()
	if r.sharing == nil {
		r.sharing = map[string]*sharingRun{}
	}
	r.sharing[record.Platform] = run
	r.sharingMu.Unlock()
	go func() {
		defer close(run.done)
		defer cancel()
		r.startSharing(ctx, record)
		r.sharingMu.Lock()
		if r.sharing[record.Platform] == run {
			delete(r.sharing, record.Platform)
		}
		r.sharingMu.Unlock()
	}()
}

// stopSharing cancels platform's startSharing, if one is running, and waits
// for it to return: a resume already sent has then had Hive's answer, and
// nothing else of the run reaches Hive afterwards. It reports whether one
// was running. The caller holds accountsMu.
func (r *desktopRunner) stopSharing(platform string) bool {
	r.sharingMu.Lock()
	run := r.sharing[platform]
	delete(r.sharing, platform)
	r.sharingMu.Unlock()
	if run == nil {
		return false
	}
	run.cancel()
	<-run.done
	return true
}

// startSharing resumes the platform in Hive, which a removed account left
// paused, and confirms the switch Hive asks for when the new account differs
// from the one it last knew: adding it was the person's explicit choice.
func (r *desktopRunner) startSharing(ctx context.Context, record accountRecord) {
	state, binding := r.status.device()
	if binding != bindingPaired {
		return
	}
	if ctx.Err() != nil {
		return
	}
	// The resume runs to Hive's answer even when the run is stopped: giving
	// up on a request already sent would not stop Hive applying it, perhaps
	// after the pause of a removal waiting in stopSharing. Only what follows
	// is cancelled.
	resumeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resumeTimeout)
	_, err := updatePlatformSupply(resumeCtx, r.client, state, record.Platform, false)
	cancel()
	if err != nil {
		slog.Warn("resuming the platform after adding an account failed", "module", "accounts", "platform", record.Platform, "error", err.Error())
	}
	if record.Fingerprint == "" || ctx.Err() != nil {
		return
	}
	for ctx.Err() == nil {
		account, err := readPlatformAccount(ctx, state, record.Platform)
		if err == nil {
			if account.Status == "confirmation_required" && account.PendingFingerprint == record.Fingerprint {
				if _, err := submitAccountConfirmation(ctx, state, record.Platform, account.PendingFingerprint, account.ConfirmationID); err != nil {
					slog.Warn("confirming the new account failed", "module", "accounts", "platform", record.Platform, "error", err.Error())
				} else {
					slog.Info("new account confirmed", "module", "accounts", "platform", record.Platform)
					r.status.publish(controlEvent{Name: "accounts", Data: map[string]string{"confirmed": record.ID}})
				}
				return
			}
			if account.AccountFingerprint == record.Fingerprint && account.Status != "confirmation_required" {
				return
			}
		}
		if pause(ctx, r.confirmPoll) != nil {
			return
		}
	}
}

// importCredential checks a credential file and copies it into the
// account's private directory.
func (r *desktopRunner) importCredential(ctx context.Context, id string, request addAccountRequest) (accountDetection, error) {
	found := accountDetection{Platform: request.Platform}
	raw, err := readImportFile(request.File)
	if err != nil {
		return found, err
	}
	defer clear(raw)
	directory := importDirectory(r.configPath, id)
	var name string
	switch request.Platform {
	case "openai":
		credential, err := parseCodexCredential(raw)
		if err != nil {
			return found, refuse(http.StatusUnprocessableEntity, "import_invalid", "this is not a usable Codex sign-in (auth.json): "+err.Error())
		}
		if !time.Now().Before(credential.ExpiresAt) && credential.refreshToken == "" {
			return found, refuse(http.StatusUnprocessableEntity, "import_expired", "this Codex sign-in has expired and cannot be renewed; sign in again and export a new auth.json")
		}
		found.Email, found.Plan, found.Fingerprint = credential.email, credential.Plan, credential.metadata().AccountFingerprint
		found.codex, name = &codexSource{Home: directory, Store: "file"}, "auth.json"
	case "claude":
		credential, err := parseClaudeCredential(raw)
		if err != nil {
			return found, refuse(http.StatusUnprocessableEntity, "import_invalid", "this is not a usable Claude Code sign-in (.credentials.json): "+err.Error())
		}
		if !credential.hasInferenceScope || !credential.hasProfileScope {
			return found, refuse(http.StatusUnprocessableEntity, "import_scope", "this Claude Code sign-in cannot be shared: it lacks a required permission; sign in to Claude Code again with a subscription account and export again")
		}
		if !credential.available(time.Now()) && !credential.hasRefreshToken {
			return found, refuse(http.StatusUnprocessableEntity, "import_expired", "this Claude Code sign-in has expired and cannot be renewed; sign in again and export a new .credentials.json")
		}
		found.Plan = credential.plan
		if identity, err := r.claudeProfile(ctx, credential); err == nil {
			found.Email, found.Fingerprint = identity.email, identity.fingerprint()
		}
		// Nothing else renews an imported sign-in, so Bee does.
		found.claude, name = &claudeSource{Store: claudeStoreFile, ConfigDir: &directory, Refresh: true, Capabilities: true}, ".credentials.json"
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return found, err
	}
	for _, dir := range []string{filepath.Dir(directory), directory} {
		if err := os.Chmod(dir, 0o700); err != nil {
			return found, err
		}
	}
	if err := writePrivateFile(filepath.Join(directory, name), raw, ".import-*"); err != nil {
		os.RemoveAll(directory)
		return found, err
	}
	found.Available = true
	return found, nil
}

func readImportFile(path string) ([]byte, error) {
	if path == "" {
		return nil, refuse(http.StatusBadRequest, "invalid_request", "file is required to import an account")
	}
	file, err := openRegularNoFollow(path)
	if err != nil {
		return nil, refuse(http.StatusUnprocessableEntity, "import_unreadable", "cannot read the credential file: "+err.Error())
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxImportBytes+1))
	if err != nil {
		return nil, refuse(http.StatusUnprocessableEntity, "import_unreadable", "cannot read the credential file: "+err.Error())
	}
	if len(raw) > maxImportBytes {
		return nil, refuse(http.StatusUnprocessableEntity, "import_invalid", "the file is too large to be a credential file")
	}
	return raw, nil
}

// removeAccount stops sharing an account and forgets it, here and in Hive.
func (r *desktopRunner) removeAccount(ctx context.Context, id string) error {
	r.accountsMu.Lock()
	defer r.accountsMu.Unlock()
	record, ok := r.account(id)
	if !ok {
		return refuse(http.StatusNotFound, "not_found", "no account with this id")
	}
	if err := r.release(ctx, record); err != nil {
		return err
	}
	return r.forget(ctx, record)
}

// account is the record with id; the caller holds accountsMu.
func (r *desktopRunner) account(id string) (accountRecord, bool) {
	records := r.accounts()
	i := slices.IndexFunc(records, func(a accountRecord) bool { return a.ID == id })
	if i < 0 {
		return accountRecord{}, false
	}
	return records[i], true
}

// release stops sharing an account and has Hive forget it, keeping it on
// this computer. On a live connection the platform is paused in Hive first
// and its streams are given time to finish, so no buyer request is cut off.
// Hive then forgets the account and releases its ownership, so the
// Provider's pages no longer show it and anyone may register it again. If
// Hive does not confirm that, the account is shared again and nothing
// changed. The caller holds accountsMu.
func (r *desktopRunner) release(ctx context.Context, record accountRecord) (err error) {
	// A resume still on its way from adding the account must not land after
	// the pause below. If the removal then fails, the account stays, so it
	// gets the resume and confirmation it was waiting for.
	if r.stopSharing(record.Platform) {
		defer func() {
			if err != nil {
				r.goShare(record)
			}
		}()
	}
	state, binding := r.status.device()
	if binding == bindingPaired && r.status.currentConnection() == connectionConnected {
		if _, err := updatePlatformSupply(ctx, r.client, state, record.Platform, true); err != nil {
			return refuse(http.StatusBadGateway, "pause_unconfirmed", err.Error())
		}
		open := func() (n int) {
			for _, target := range platformUpstreams(record.Platform) {
				n += r.egress.activeStreams(target)
			}
			return n
		}
		deadline := time.Now().Add(r.drainTimeout)
		for open() > 0 && time.Now().Before(deadline) {
			if pause(ctx, 200*time.Millisecond) != nil {
				return ctx.Err()
			}
		}
		if n := open(); n > 0 {
			slog.Warn("releasing account with streams still open", "module", "accounts", "platform", record.Platform, "streams", n)
		}
	}
	// The source stops first, so it cannot register the account again
	// between Hive forgetting it and the account's files going.
	r.egress.sources().remove(sourceName(record.Platform))
	if binding == bindingPaired && supplyPlatform(record.Platform) {
		err := removePlatformAccount(ctx, r.client, state, record.Platform)
		if errors.Is(err, errAccountRemovalUnsupported) {
			slog.Warn("Hive keeps the released account: it does not support removing accounts", "module", "accounts", "platform", record.Platform)
		} else if err != nil {
			r.restartSource(ctx, record.Platform)
			return refuse(http.StatusBadGateway, "removal_unconfirmed", err.Error())
		}
	}
	return nil
}

// forget deletes a released account's record, egress setting and files.
// The caller holds accountsMu.
func (r *desktopRunner) forget(ctx context.Context, record accountRecord) error {
	if err := removeEgressSource(ctx, defaultEgressPath(r.configPath), record.Platform); err != nil {
		return err
	}
	records, err := readAccounts(r.configPath)
	if err != nil {
		return err
	}
	records = slices.DeleteFunc(records, func(a accountRecord) bool { return a.ID == record.ID })
	if err := writeAccounts(r.configPath, records); err != nil {
		return err
	}
	if ownsDirectory(record) {
		if err := os.RemoveAll(importDirectory(r.configPath, record.ID)); err != nil {
			slog.Warn("imported credential copy not removed", "module", "accounts", "error", err.Error())
		}
	}
	slog.Info("account removed", "module", "accounts", "platform", record.Platform)
	r.status.publish(controlEvent{Name: "accounts", Data: map[string]string{"removed": record.ID}})
	return nil
}

// share runs released accounts again and resumes their platforms in Hive,
// confirming the switch Hive asks for, as adding them did. They register
// with whichever TokHive account the device belongs to now. The caller
// holds accountsMu.
func (r *desktopRunner) share(records []accountRecord) {
	for _, record := range records {
		r.restartSource(context.Background(), record.Platform)
		r.goShare(record)
	}
	if len(records) > 0 {
		r.status.publish(controlEvent{Name: "accounts", Data: map[string]string{"shared": "again"}})
	}
}

// restartSource runs platform's source again from the egress configuration,
// after a removal that did not go through stopped it.
func (r *desktopRunner) restartSource(ctx context.Context, platform string) {
	sub, err := readEgressKeysLater(defaultEgressPath(r.configPath))
	if err != nil {
		slog.Warn("account source not restarted", "module", "accounts", "platform", platform, "error", err.Error())
		return
	}
	sub.review = r.egress.review
	for _, source := range sub.fileSources() {
		if source.name != sourceName(platform) {
			continue
		}
		source.targets = sub.Targets
		if err := r.egress.sources().add(source); err != nil {
			slog.Warn("account source not restarted", "module", "accounts", "platform", platform, "error", err.Error())
		}
	}
}

// confirmAccount accepts the account an official client switched to.
func (r *desktopRunner) confirmAccount(ctx context.Context, id string) (beewire.PlatformAccount, error) {
	r.accountsMu.Lock()
	defer r.accountsMu.Unlock()
	records, err := readAccounts(r.configPath)
	if err != nil {
		return beewire.PlatformAccount{}, err
	}
	i := slices.IndexFunc(records, func(a accountRecord) bool { return a.ID == id })
	if i < 0 {
		return beewire.PlatformAccount{}, refuse(http.StatusNotFound, "not_found", "no account with this id")
	}
	state, binding := r.status.device()
	if binding != bindingPaired {
		return beewire.PlatformAccount{}, refuse(http.StatusConflict, "not_paired", "this Bee is not paired with Hive")
	}
	platform := records[i].Platform
	account, err := readPlatformAccount(ctx, state, platform)
	if err != nil {
		return account, refuse(http.StatusBadGateway, "hive_unavailable", err.Error())
	}
	if account.Status != "confirmation_required" || account.PendingFingerprint == "" {
		return account, refuse(http.StatusConflict, "no_pending_switch", "Hive is not waiting for an account switch on this platform")
	}
	confirmed, err := submitAccountConfirmation(ctx, state, platform, account.PendingFingerprint, account.ConfirmationID)
	if err != nil {
		return confirmed, refuse(http.StatusBadGateway, "confirmation_unconfirmed", err.Error())
	}
	records[i].Fingerprint = confirmed.AccountFingerprint
	records[i].Email, records[i].Plan = "", ""
	if records[i].Source == accountSourceLocal {
		if found := r.detect(ctx, platform); found.Available && found.Fingerprint == confirmed.AccountFingerprint {
			records[i].Email, records[i].Plan = found.Email, found.Plan
		}
	}
	if err := writeAccounts(r.configPath, records); err != nil {
		return confirmed, fmt.Errorf("account confirmed, but its record was not updated: %w", err)
	}
	r.status.publish(controlEvent{Name: "accounts", Data: map[string]string{"confirmed": id}})
	return confirmed, nil
}
