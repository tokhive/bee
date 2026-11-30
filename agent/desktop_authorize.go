package bee

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"time"

	"github.com/tokhive/bee/beewire"
)

// Authorization states.
const (
	authorizePending   = "pending"
	authorizeCompleted = "completed"
	authorizeFailed    = "failed"
	authorizeExpired   = "expired"
	authorizeCancelled = "cancelled"
)

// authorization is one browser sign-in the desktop app started.
type authorization struct {
	ID       string `json:"id"`
	Platform string `json:"platform"`
	Status   string `json:"status"`
	// URL is the address to open in the browser.
	URL       string    `json:"url,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
	// Manual is set when nothing listens for the browser's return, so the
	// person must copy the address the browser ends on back to the app.
	Manual bool `json:"manual"`
	// AccountID is the account signed in again, or the one the sign-in added.
	AccountID   string          `json:"account_id,omitempty"`
	Email       string          `json:"email,omitempty"`
	Plan        string          `json:"plan,omitempty"`
	Fingerprint string          `json:"fingerprint,omitempty"`
	Problem     *controlProblem `json:"problem,omitempty"`
}

type authorizeRun struct {
	status  authorization
	cancel  context.CancelFunc
	carried chan carriedReply
	// cancelled tells a cancellation from the window running out.
	cancelled bool
}

// authorizer is the part of the desktop runner that signs accounts in.
type authorizer interface {
	startAuthorize(ctx context.Context, platform, accountID string) (authorization, error)
	authorizeStatus(platform, id string) (authorization, error)
	carryAuthorize(ctx context.Context, platform, id, text string) (authorization, error)
	cancelAuthorize(platform, id string) (authorization, error)
}

func (r *desktopRunner) authorizeListenAddress() string {
	if r.authorizeListen != "" {
		return r.authorizeListen
	}
	return antigravityListen
}

// startAuthorize begins a browser sign-in for platform: a new account, or
// accountID's again. A sign-in still pending for the platform ends first, so
// there is never more than one.
func (r *desktopRunner) startAuthorize(ctx context.Context, platform, accountID string) (authorization, error) {
	if platform != beewire.GooglePlatform {
		return authorization{}, refuse(http.StatusUnprocessableEntity, "authorize_unsupported", "this Bee signs in to Google accounts only; add this platform's account from its official client")
	}
	records := r.accounts()
	current := slices.IndexFunc(records, func(a accountRecord) bool { return a.Platform == platform })
	if accountID != "" {
		if current < 0 || records[current].ID != accountID {
			return authorization{}, refuse(http.StatusNotFound, "not_found", "no "+platform+" account with this id")
		}
	} else if current >= 0 {
		return authorization{}, refuse(http.StatusConflict, "platform_has_account", "this version shares one account per platform; sign the current one in again, or remove it first")
	}

	// The sign-in outlives the request that starts it.
	signIn, cancel := context.WithTimeout(context.Background(), antigravityLoginWindow)
	run := &authorizeRun{carried: make(chan carriedReply), cancel: cancel}
	run.status = authorization{ID: "auth_" + rand.Text()[:16], Platform: platform, Status: authorizePending, ExpiresAt: time.Now().Add(antigravityLoginWindow).UTC().Truncate(time.Second), AccountID: accountID}
	r.authMu.Lock()
	if previous := r.authorizing; previous != nil && previous.status.Status == authorizePending {
		previous.cancelled = true
		previous.cancel()
	}
	r.authorizing = run
	r.authMu.Unlock()

	login, opened := r.antigravityLogin(filepath.Dir(r.configPath), accountID != "")
	login.carried = run.carried
	done := make(chan error, 1)
	go func() {
		credential, _, err := login.run(signIn)
		cancel()
		done <- err
		r.finishAuthorize(run, credential, err)
	}()
	select {
	case link := <-opened:
		r.authMu.Lock()
		run.status.URL, run.status.Manual = link.url, link.manual
		status := run.status
		r.authMu.Unlock()
		slog.Info("authorization started", "module", "accounts", "platform", platform, "id", status.ID, "manual", status.Manual)
		r.status.publish(controlEvent{Name: "authorize", Data: status})
		return status, nil
	case err := <-done:
		return authorization{}, err
	case <-ctx.Done():
		r.authMu.Lock()
		run.cancelled = true
		r.authMu.Unlock()
		cancel()
		return authorization{}, ctx.Err()
	}
}

// openedLink is the sign-in address and whether the browser can come back by itself.
type openedLink struct {
	url    string
	manual bool
}

// antigravityLogin is a sign-in for the desktop app: it shows nothing, and
// reports the address to open instead.
func (r *desktopRunner) antigravityLogin(directory string, sameAccount bool) (antigravityLogin, <-chan openedLink) {
	opened := make(chan openedLink, 1)
	login := antigravityLogin{store: antigravityStoreIn(directory), transport: antigravityTransport(context.Background(), directory), listen: r.authorizeListenAddress(), out: io.Discard, sameAccount: sameAccount}
	login.open = func(link string) error {
		// The redirect names the loopback address only when it listens there.
		opened <- openedLink{url: link, manual: !antigravityListening(link)}
		return nil
	}
	return login, opened
}

// antigravityListening reports whether a sign-in address returns to a
// listener of this run rather than to the fixed address nothing serves.
func antigravityListening(link string) bool {
	address, err := url.Parse(link)
	return err == nil && address.Query().Get("redirect_uri") != antigravityRedirect
}

// finishAuthorize records how the sign-in ended. A new account is added and
// starts sharing; an account signed in again takes the new sign-in, which
// its running source reads by itself.
func (r *desktopRunner) finishAuthorize(run *authorizeRun, credential antigravityCredential, err error) {
	r.authMu.Lock()
	status := run.status
	cancelled := run.cancelled
	r.authMu.Unlock()
	if err == nil && status.AccountID == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		var record accountRecord
		record, err = r.addAccount(ctx, addAccountRequest{Platform: status.Platform, Source: accountSourceOAuth})
		cancel()
		status.AccountID = record.ID
	} else if err == nil {
		r.refreshAccountIdentity(status.AccountID, credential)
	}
	switch {
	case err == nil:
		status.Status = authorizeCompleted
		status.Email, status.Plan, status.Fingerprint = credential.Email, credential.Plan, credential.fingerprint()
	case cancelled:
		status.Status = authorizeCancelled
	case !time.Now().Before(status.ExpiresAt):
		status.Status = authorizeExpired
		status.Problem = &controlProblem{Code: "authorize_expired", Message: "the browser sign-in was not finished in time"}
	default:
		status.Status = authorizeFailed
		var refused *accountError
		if errors.As(err, &refused) {
			status.Problem = &refused.problem
		} else {
			status.Problem = problemOf(err)
		}
	}
	r.authMu.Lock()
	run.status = status
	r.authMu.Unlock()
	slog.Info("authorization ended", "module", "accounts", "platform", status.Platform, "id", status.ID, "status", status.Status, "email", maskEmail(status.Email))
	r.status.publish(controlEvent{Name: "authorize", Data: status})
}

// refreshAccountIdentity keeps an account's record in step with the sign-in
// it was given again: the same account, whose plan may have changed.
func (r *desktopRunner) refreshAccountIdentity(id string, credential antigravityCredential) {
	r.accountsMu.Lock()
	defer r.accountsMu.Unlock()
	records, err := readAccounts(r.configPath)
	if err != nil {
		return
	}
	for i := range records {
		if records[i].ID == id {
			records[i].Email, records[i].Plan, records[i].Fingerprint = credential.Email, credential.Plan, credential.fingerprint()
		}
	}
	if err := writeAccounts(r.configPath, records); err == nil {
		r.status.publish(controlEvent{Name: "accounts", Data: map[string]string{"signed_in": id}})
	}
}

// authorization returns the sign-in id of platform, the latest one only.
func (r *desktopRunner) authorization(platform, id string) (*authorizeRun, error) {
	if r.authorizing == nil || r.authorizing.status.ID != id || r.authorizing.status.Platform != platform {
		return nil, refuse(http.StatusNotFound, "not_found", "no such authorization; start a new one")
	}
	return r.authorizing, nil
}

func (r *desktopRunner) authorizeStatus(platform, id string) (authorization, error) {
	r.authMu.Lock()
	defer r.authMu.Unlock()
	run, err := r.authorization(platform, id)
	if err != nil {
		return authorization{}, err
	}
	return run.status, nil
}

// carryAuthorize takes the address the person copied from the browser, or
// the code alone, for a sign-in whose browser did not come back.
func (r *desktopRunner) carryAuthorize(ctx context.Context, platform, id, text string) (authorization, error) {
	r.authMu.Lock()
	run, err := r.authorization(platform, id)
	if err == nil && run.status.Status != authorizePending {
		err = refuse(http.StatusConflict, "authorize_finished", "this authorization has already ended")
	}
	r.authMu.Unlock()
	if err != nil {
		return authorization{}, err
	}
	reply := make(chan error, 1)
	select {
	case run.carried <- carriedReply{text: text, reply: reply}:
	case <-ctx.Done():
		return authorization{}, ctx.Err()
	case <-time.After(5 * time.Second):
		return authorization{}, refuse(http.StatusConflict, "authorize_finished", "this authorization is no longer waiting")
	}
	if err := <-reply; err != nil {
		problem := problemOf(err)
		return authorization{}, &accountError{status: http.StatusUnprocessableEntity, problem: *problem}
	}
	return r.authorizeStatus(platform, id)
}

// cancelAuthorize ends a pending sign-in and stops listening for the browser.
func (r *desktopRunner) cancelAuthorize(platform, id string) (authorization, error) {
	r.authMu.Lock()
	run, err := r.authorization(platform, id)
	if err == nil && run.status.Status == authorizePending {
		run.cancelled = true
		run.cancel()
	}
	r.authMu.Unlock()
	if err != nil {
		return authorization{}, err
	}
	// The sign-in ends by itself once cancelled; wait briefly so the answer
	// says it did.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		status, _ := r.authorizeStatus(platform, id)
		if status.Status != authorizePending {
			return status, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return r.authorizeStatus(platform, id)
}
