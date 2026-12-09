package bee

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/tokhive/bee/beewire"
)

// refresh carries out a refresh_authorization task: a new access token from
// Google, saved before Hive is told anything.
//
// Google neither rotates a refresh token nor consumes it, so a refresh whose
// result was lost is simply made again with the next task, and nothing has to
// remember one in flight the way the journal does for Claude. What is
// remembered is a refresh Google refused for good: the store records it, so
// the dead token is not offered again by this Bee or the next one started.
//
// The store is locked to read it and to write it, never while Google is being
// asked. The token refresh, the account query and the privacy calls can take
// far longer than a sign-in from another terminal waits for the lock
// (antigravityStore.lock), and that person has already finished signing in
// with the browser. What the refresh learned is saved only over the sign-in it
// started from: one stored while Google was being asked is newer, and is kept.
func (source *antigravitySource) refresh(ctx context.Context, task beewire.MaintenanceTask) (antigravityCredential, error) {
	var empty antigravityCredential
	store := source.store()
	// given reports whether the store holds the sign-in the task was given for.
	given := func(stored antigravityCredential) bool {
		return stored.fingerprint() == task.AccountFingerprint && antigravityDigest(stored.AccessToken) == task.CredentialRevision
	}
	unlock, err := store.lock(ctx)
	if err != nil {
		return empty, err
	}
	current, err := store.read()
	unlock()
	if err != nil || !given(current) {
		return empty, errAntigravitySourceChanged
	}
	if current.RefreshToken == "" {
		return empty, errAntigravityExpired
	}
	// save writes what the refresh learned under the lock, unless the store
	// holds another sign-in by now.
	save := func(learned antigravityCredential) error {
		unlock, err := store.lock(ctx)
		if err != nil {
			return err
		}
		defer unlock()
		if stored, err := store.read(); err != nil || !given(stored) {
			return errAntigravitySourceChanged
		}
		return store.write(learned)
	}
	updated, err := refreshAntigravity(ctx, current, source.transport)
	var rejection *antigravityRejection
	if errors.As(err, &rejection) {
		slog.Warn("google refused the Antigravity refresh token", "module", "maintenance", "answer", rejection.code)
		current.Rejected = rejection.code
		saveErr := save(current)
		if errors.Is(saveErr, errAntigravitySourceChanged) {
			// The refusal was of a sign-in that has since been replaced.
			return empty, errAntigravitySourceChanged
		}
		if saveErr != nil {
			slog.Warn("rejected Antigravity sign-in not recorded", "module", "maintenance", "error", saveErr.Error())
		}
		return empty, errAntigravitySignIn
	}
	if err != nil {
		return empty, err
	}
	// The project and plan follow the account. They are asked for again with
	// the new token, and kept as they were when Google does not say.
	if account, err := antigravityLoad(updated.AccessToken, antigravityAnywhere(ctx, source.transport, updated.AccessToken)); err != nil {
		slog.Warn("the Antigravity account's project and plan were not read again after the refresh; keeping the stored ones", "module", "maintenance", "error", safeText(err.Error(), updated.AccessToken, updated.RefreshToken))
	} else {
		updated.Tier, updated.Plan = account.tier, account.plan
		if beewire.ValidProjectID(account.project) {
			updated.ProjectID = account.project
		}
	}
	if !updated.Private {
		if err := antigravityKeepPrivate(ctx, source.transport, updated.AccessToken, updated.ProjectID); err != nil {
			slog.Warn("Google's product-improvement setting is not confirmed off yet", "module", "antigravity", "error", safeText(err.Error(), updated.AccessToken))
		} else {
			updated.Private = true
			slog.Info("turned off Google's product-improvement setting for the Antigravity account", "module", "antigravity")
		}
	}
	if err := save(updated); err != nil {
		if errors.Is(err, errAntigravitySourceChanged) {
			return empty, err
		}
		return empty, fmt.Errorf("save the refreshed Antigravity sign-in: %w", err)
	}
	saved, err := store.read()
	if err != nil || !saved.same(updated) {
		return empty, errAntigravitySourceChanged
	}
	return saved, nil
}
