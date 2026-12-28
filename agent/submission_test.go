package bee

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
	"github.com/tokhive/tee/tee"
)

func TestSubmissionProblemOf(t *testing.T) {
	unreachable := &url.Error{Op: "Get", URL: "https://hive.example", Err: errors.New("connection refused")}
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"none":          {nil, ""},
		"untrusted TEE": {fmt.Errorf("%w: attested image %q", errUntrustedTEE, "snp-app:7b6e"), submissionUntrustedTEE},
		"Hive error":    {&connectionRequestFailure{cause: &apiFailure{Status: 409, Code: "stale"}}, submissionHiveError},
		"unreachable":   {&connectionRequestFailure{cause: unreachable}, submissionUnreachable},
		// Not reaching an official service says nothing of Hive.
		"elsewhere": {fmt.Errorf("Google token refresh: %w", unreachable), submissionFailed},
		"other":     {errors.New("TEE inbox public key changed"), submissionFailed},
		// Hive was told to stop, though the sign-in is good.
		"usable sign-in": {sourceStopped(signInUsable(errors.New("no lock"))), submissionFailed},
		"lost sign-in":   {sourceStopped(errRefreshRecovery), ""},
		// The sign-in itself could not be read: that is what to fix.
		"after submitting": {&submittedError{&connectionRequestFailure{cause: &apiFailure{Status: 503}}}, ""},
		"unread sign-in":   {&unreadSourceError{&connectionRequestFailure{cause: unreachable}}, ""},
	} {
		problem := submissionProblemOf(c.err)
		if c.want == "" {
			if problem != nil {
				t.Errorf("%s: %+v, want none", name, problem)
			}
			continue
		}
		if problem == nil || problem.Code != c.want || problem.Message == "" {
			t.Errorf("%s: %+v, want %s", name, problem, c.want)
		}
	}
	for _, path := range []string{"/Users/someone/.codex/.bee-oauth.lock", "/home/someone/.codex/.bee-oauth.lock"} {
		if message := submissionProblemOf(&os.PathError{Op: "open", Path: path, Err: os.ErrPermission}).Message; strings.Contains(message, "someone") || !strings.Contains(message, "permission denied") {
			t.Errorf("a private path is shown, or not why it failed: %s", message)
		}
	}
	if message := submissionProblemOf(fmt.Errorf("%w: attested image %q", errUntrustedTEE, "snp-app:7b6e")).Message; !strings.Contains(message, "snp-app:7b6e") {
		t.Errorf("the image is not named: %s", message)
	}
}

// An account whose credential Bee cannot hand over is not one whose sign-in
// was lost, though Hive gives the same reason for both; and what Hive knows
// for itself stands.
func TestControlTellsAnUnsubmittedCredentialFromALostSignIn(t *testing.T) {
	var supply atomic.Pointer[beewire.PlatformSupply]
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			json.NewEncoder(w).Encode(beewire.Capabilities{Status: "unknown"})
			return
		}
		json.NewEncoder(w).Encode(supply.Load())
	}))
	defer hive.Close()
	client, status, state := startControl(t, hive.URL, nil)
	events, unsubscribe := status.subscribe()
	defer unsubscribe()
	read := func(reasons ...string) controlPlatform {
		t.Helper()
		supply.Store(&beewire.PlatformSupply{Platform: "openai", Reasons: reasons, Paused: reasons[0] == "manually_paused"})
		var platform controlPlatform
		if code := getJSON(t, client, "GET", "/v1/platforms/openai", "", &platform); code != 200 {
			t.Fatalf("platform = %d", code)
		}
		return platform
	}

	interval := SourceSyncInterval
	SourceSyncInterval = 5 * time.Millisecond
	defer func() { SourceSyncInterval = interval }()
	var trusted atomic.Bool
	ctx, cancel := context.WithCancel(withRunStatus(context.Background(), status))
	set := &sourceSet{}
	set.add(syncSource{name: "openai", platform: "openai", report: func(io.Writer, string, string) {},
		synchronize: func(context.Context, localState, string, io.Writer, bool) error {
			if trusted.Load() {
				return nil
			}
			return fmt.Errorf("%w: attested image %q", errUntrustedTEE, "snp-app:7b6e")
		}})
	_, wait := set.begin(ctx, state, "lease", io.Discard)
	defer func() { cancel(); wait() }()
	waitUntil(t, "the failure is recorded", func() bool { problem, _ := status.submission("openai", ""); return problem != nil })
	select {
	case event := <-events:
		if event.Name != "supply" {
			t.Fatalf("event = %+v", event)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the desktop app was not told")
	}

	got := read("codex_source_unavailable", "authorization_unavailable")
	if got.Status.ID != statusUnsubmitted || got.Status.Severity != beewire.SeverityWarning || got.Status.Reason != submissionUntrustedTEE {
		t.Fatalf("status = %+v", got.Status)
	}
	if got.SubmissionProblem == nil || !strings.Contains(got.SubmissionProblem.Message, "snp-app:7b6e") {
		t.Fatalf("problem = %+v", got.SubmissionProblem)
	}
	for want, reason := range map[string]string{"paused": "manually_paused", "rejected": "codex_authorization_rejected", "suspended": "banned", "syncing": "capabilities_unknown"} {
		if got := read(reason); got.Status.ID != want || got.SubmissionProblem != nil {
			t.Errorf("%s: status %s, problem %+v", reason, got.Status.ID, got.SubmissionProblem)
		}
	}

	// Behind the missing credential, what submitting it would not clear shows;
	// what follows from it, or clears by itself, does not.
	for want, reasons := range map[string][]string{
		"paused":          {"manually_paused", "codex_source_unavailable", "authorization_unavailable"},
		"pending":         {"codex_source_unavailable", "plan_not_configured"},
		statusUnsubmitted: {"codex_source_unavailable", "authorization_unavailable", "capabilities_unknown", "quota_exhausted"},
	} {
		if got := read(reasons...); got.Status.ID != want {
			t.Errorf("%v: status %s, want %s", reasons, got.Status.ID, want)
		}
	}

	trusted.Store(true)
	waitUntil(t, "the failure clears", func() bool { problem, _ := status.submission("openai", ""); return problem == nil })
	if got := read("codex_source_unavailable"); got.Status.ID != "expired" || got.SubmissionProblem != nil {
		t.Fatalf("a lost sign-in = %+v", got.Status)
	}
}

// Hive holds no credential until a Bee that just connected has submitted it:
// until then the account is syncing, and a reconnection keeps the known cause.
func TestSubmissionAcrossConnections(t *testing.T) {
	status := newRunStatus()
	ctx := withRunStatus(context.Background(), status)
	arrived, results := make(chan struct{}), make(chan error)
	set := &sourceSet{}
	source := syncSource{name: "openai", platform: "openai", report: func(io.Writer, string, string) {},
		synchronize: func(ctx context.Context, _ localState, _ string, _ io.Writer, _ bool) error {
			select {
			case arrived <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
			select {
			case err := <-results:
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		}}
	set.add(source)
	shown := func() string {
		supply := beewire.PlatformSupply{Platform: "openai", Reasons: []string{"codex_source_unavailable"}}
		platform := controlPlatform{Supply: supply, Status: beewire.SupplyStatusOf(supply, nil, time.Now())}
		problem, submitting := status.submission("openai", "")
		platform.explainSubmission("openai", problem, submitting)
		return platform.Status.ID
	}
	state := localState{Hive: "http://127.0.0.1:1", Credential: "secret"}

	first, cancel := context.WithCancel(ctx)
	_, wait := set.begin(first, state, "lease", io.Discard)
	<-arrived
	if got := shown(); got != "syncing" {
		t.Fatalf("while first submitting: %s", got)
	}
	results <- errUntrustedTEE
	waitUntil(t, "the failure shows", func() bool { return shown() == statusUnsubmitted })
	cancel()
	wait()
	if got := shown(); got != statusUnsubmitted {
		t.Fatalf("after the connection ended: %s", got)
	}

	second, cancel := context.WithCancel(ctx)
	defer cancel()
	_, wait = set.begin(second, state, "lease", io.Discard)
	<-arrived
	if got := shown(); got != statusUnsubmitted {
		t.Fatalf("while submitting on the next connection: %s", got)
	}
	set.remove("openai")
	if problem, submitting := status.submission("openai", ""); problem != nil || submitting {
		t.Fatalf("a removed source left %+v, %t", problem, submitting)
	}
	cancel()
	wait()

	// Removed once the connection has ended, or in the middle of its first
	// attempt there, a source leaves nothing behind either.
	for name, attempted := range map[string]bool{"after a failure": true, "during the first attempt": false} {
		if err := set.add(source); err != nil {
			t.Fatal(err)
		}
		third, cancel := context.WithCancel(ctx)
		_, wait = set.begin(third, state, "lease", io.Discard)
		<-arrived
		if attempted {
			results <- errUntrustedTEE
			waitUntil(t, "the failure shows again", func() bool { return shown() == statusUnsubmitted })
		}
		cancel()
		wait()
		if got := shown(); got == "expired" {
			t.Fatalf("%s: the end of the connection cleared it", name)
		}
		set.remove("openai")
		if problem, submitting := status.submission("openai", ""); problem != nil || submitting {
			t.Fatalf("%s: a source removed while disconnected left %+v, %t", name, problem, submitting)
		}
	}
}

// A sign-in replaced while it was being submitted is neither lost nor
// impossible to submit: the account is syncing until the new one was tried.
func TestSignInReplacedDuringASubmission(t *testing.T) {
	interval := SourceSyncInterval
	SourceSyncInterval = 5 * time.Millisecond
	defer func() { SourceSyncInterval = interval }()
	for name, replaced := range map[string]error{
		"openai": errSourceChanged, "antigravity": errAntigravitySourceChanged,
		"claude": &sourceStoppedError{errClaudeSourceChanged}, "after a report": &submittedError{&sourceStoppedError{errSourceChanged}},
	} {
		status := newRunStatus()
		events, unsubscribe := status.subscribe()
		ctx, cancel := context.WithCancel(withRunStatus(context.Background(), status))
		arrived, results := make(chan struct{}), make(chan error)
		var reports atomic.Int32
		set := &sourceSet{}
		set.add(syncSource{name: name, platform: "openai", report: func(io.Writer, string, string) { reports.Add(1) },
			synchronize: func(ctx context.Context, _ localState, _ string, _ io.Writer, _ bool) error {
				select {
				case arrived <- struct{}{}:
				case <-ctx.Done():
					return ctx.Err()
				}
				return <-results
			}})
		_, wait := set.begin(ctx, localState{Hive: "http://127.0.0.1:1", Credential: "secret"}, "lease", io.Discard)
		// On the first attempt, after one that succeeded and after one that
		// failed, whose problem is not the new sign-in's.
		for _, result := range []error{replaced, nil, replaced, errUntrustedTEE, replaced} {
			<-arrived
			for len(events) > 0 {
				<-events
			}
			_, was := status.submission(name, "")
			reported := reports.Load()
			results <- result
			<-arrived
			problem, submitting := status.submission(name, "")
			if (problem != nil) != (result == errUntrustedTEE) || submitting != (result == replaced) {
				t.Errorf("%s after %v: %+v, submitting %t", name, result, problem, submitting)
			}
			if !was && len(events) == 0 && result == replaced {
				t.Errorf("%s: the desktop app was not told of the replaced sign-in", name)
			}
			// One Hive was told of ended as it should.
			var told *sourceStoppedError
			if errors.As(result, &told) && reports.Load() != reported {
				t.Errorf("%s: a replaced sign-in was reported as unconfirmed", name)
			}
			results <- result
		}
		cancel()
		wait()
		unsubscribe()
	}
}

// Codex replaced while Bee refreshes it or reads its quota is told apart from
// a sign-in that is gone, also when Hive cannot be told.
func TestCodexReplacedDuringMaintenanceOrItsReport(t *testing.T) {
	inbox, err := tee.GenerateInboxKey()
	if err != nil {
		t.Fatal(err)
	}
	for _, during := range []string{"maintenance", "report"} {
		for _, stops := range []int{http.StatusOK, http.StatusServiceUnavailable} {
			t.Run(fmt.Sprintf("%s, Hive answers %d", during, stops), func(t *testing.T) {
				home := t.TempDir()
				write := func(raw []byte) {
					if err := os.WriteFile(filepath.Join(home, "auth.json"), raw, 0o600); err != nil {
						t.Error(err)
					}
				}
				write(codexAuth("codex@example.com", time.Now().Add(time.Hour), "refresh"))
				replace := func() {
					auth := map[string]any{"chatgpt_account_id": "another-account", "chatgpt_user_id": "another-user", "chatgpt_plan_type": "plus"}
					token := syntheticJWT(map[string]any{"exp": time.Now().Add(2 * time.Hour).Unix(), "https://api.openai.com/auth": auth})
					other, _ := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": map[string]any{"id_token": token, "access_token": token, "refresh_token": "another-refresh", "account_id": "another-account"}})
					write(other)
				}
				var told atomic.Int32
				hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					account := beewire.PlatformAccount{Platform: "openai", Status: "ready", Generation: 1}
					switch r.URL.Path {
					case "/api/bee/platforms/openai/account":
						json.NewEncoder(w).Encode(account)
					case "/api/bee/maintenance":
						var input beewire.MaintenanceRequest
						json.NewDecoder(r.Body).Decode(&input)
						answer := beewire.MaintenanceResponse{Account: account}
						if during == "maintenance" {
							replace()
							answer.Task = &beewire.MaintenanceTask{ID: "task", Kind: "reencrypt_authorization", DeviceID: "dev_1", Platform: "openai", AccountFingerprint: input.Codex.AccountFingerprint, AccountGeneration: 1, CredentialRevision: input.Codex.CredentialRevision, KeyVersion: 1, Key: inbox.Public()}
						}
						json.NewEncoder(w).Encode(answer)
					case "/api/bee/platforms/openai/account/source":
						told.Add(1)
						w.WriteHeader(stops)
						io.WriteString(w, `{}`)
					default:
						t.Errorf("unexpected request: %s", r.URL.Path)
					}
				}))
				defer hive.Close()
				usage := &openaiControlFixture{plan: "plus"}
				cfg := &egressConfig{Codex: &codexSource{Home: home, Store: "file"}, Capabilities: &capabilitySource{transport: claudeTransport(func(r *http.Request) (*http.Response, error) {
					replace()
					return usage.RoundTrip(r)
				})}}
				err := cfg.synchronize(context.Background(), localState{Hive: hive.URL, Credential: "secret", Identity: &beewire.Identity{ID: "dev_1"}}, "lease", io.Discard, true)
				var replaced *sourceStoppedError
				if !signInChanged(err) || errors.As(err, &replaced) != (stops == http.StatusOK) || told.Load() != 1 {
					t.Fatalf("%v, Hive told %d times", err, told.Load())
				}
			})
		}
	}
}

// A lock Bee cannot take leaves the sign-in as good as it was.
func TestCodexLockFailureIsASubmissionProblem(t *testing.T) {
	inbox, err := tee.GenerateInboxKey()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "auth.json"), codexAuth("codex@example.com", time.Now().Add(time.Hour), "refresh"), 0o600); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := lockState(filepath.Join(real, ".bee-oauth"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		account := beewire.PlatformAccount{Platform: "openai", Status: "source_unavailable", Generation: 1}
		if r.URL.Path != "/api/bee/maintenance" {
			json.NewEncoder(w).Encode(account)
			return
		}
		var input beewire.MaintenanceRequest
		json.NewDecoder(r.Body).Decode(&input)
		json.NewEncoder(w).Encode(beewire.MaintenanceResponse{Account: account, Task: &beewire.MaintenanceTask{ID: "task", Kind: "reencrypt_authorization", DeviceID: "dev_1", Platform: "openai", AccountFingerprint: input.Codex.AccountFingerprint, AccountGeneration: 1, CredentialRevision: input.Codex.CredentialRevision, KeyVersion: 1, Key: inbox.Public()}})
	}))
	defer hive.Close()
	cfg := &egressConfig{Codex: &codexSource{Home: home, Store: "file"}}
	err = cfg.synchronize(context.Background(), localState{Hive: hive.URL, Credential: "secret", Identity: &beewire.Identity{ID: "dev_1"}}, "lease", io.Discard, true)
	var stopped *sourceStoppedError
	problem := submissionProblemOf(err)
	if !errors.As(err, &stopped) || problem == nil || problem.Code != submissionFailed || !strings.Contains(problem.Message, "lock") {
		t.Fatalf("%v, %+v", err, problem)
	}
}

// A record Bee cannot keep is not a refresh gone wrong, so it does not send
// anyone to sign in again.
func TestMaintenanceRecordFailuresLeaveTheSignInUsable(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("not a record"), 0o600); err != nil {
		t.Fatal(err)
	}
	credential, err := parseClaudeCredential(claudeSample(time.Now().Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	maintenance := &claudeMaintenance{directory: filepath.Join(file, "records"), readRaw: func(context.Context) ([]byte, error) { return claudeSample(credential.expiresAt), nil }}
	_, invalid := readRefreshJournal(file)
	for name, err := range map[string]error{
		"directory": maintenance.remember(context.Background(), credential, credential.metadata(claudeIdentity{})),
		"journal":   saveRefreshJournal(filepath.Join(file, "journal"), refreshJournal{State: "started"}),
		"invalid":   invalid,
	} {
		if err == nil || signInLost(err) || signInChanged(err) || errors.Is(err, errRefreshRecovery) || strings.Contains(err.Error(), "sign in again") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A submission that finishes while Hive is being asked leaves an answer from
// before it, which must not pass for a lost sign-in.
func TestSubmissionFinishingDuringAReading(t *testing.T) {
	var during func()
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			during()
			json.NewEncoder(w).Encode(beewire.Capabilities{Status: "unknown"})
			return
		}
		json.NewEncoder(w).Encode(beewire.PlatformSupply{Platform: "openai", Reasons: []string{"codex_source_unavailable"}})
	}))
	defer hive.Close()
	client, status, _ := startControl(t, hive.URL, nil)
	untrusted := submissionProblemOf(errUntrustedTEE)
	finish := func() { status.setSubmission("openai", "", nil, supplyChanged("openai")) }
	for name, test := range map[string]struct {
		before, during func()
		want           string
	}{
		"first attempt succeeds": {func() { status.beginSubmission("openai") }, finish, "syncing"},
		"recovery succeeds":      {func() { status.setSubmission("openai", "", untrusted, supplyChanged("openai")) }, finish, statusUnsubmitted},
		"attempt fails":          {finish, func() { status.setSubmission("openai", "", untrusted, supplyChanged("openai")) }, statusUnsubmitted},
		"nothing happens":        {finish, func() {}, "expired"},
	} {
		test.before()
		during = test.during
		var platform controlPlatform
		if code := getJSON(t, client, "GET", "/v1/platforms/openai", "", &platform); code != 200 || platform.Status.ID != test.want {
			t.Errorf("%s: %d, status %s, want %s", name, code, platform.Status.ID, test.want)
		}
	}
}

// A sign-in that cannot be read is what stops the account, also while Hive
// does not answer.
func TestUnreadSignInIsNotASubmissionProblem(t *testing.T) {
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"code":"unavailable"}}`, http.StatusServiceUnavailable)
	}))
	defer hive.Close()
	state := localState{Hive: hive.URL, Credential: "secret", Identity: &beewire.Identity{ID: "dev_1"}}
	home := t.TempDir()
	cfg := &egressConfig{Codex: &codexSource{Home: home, Store: "file"}}
	if err := cfg.synchronize(context.Background(), state, "lease", io.Discard, true); err == nil || submissionProblemOf(err) != nil {
		t.Fatalf("without a sign-in: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), codexAuth("codex@example.com", time.Now().Add(time.Hour), "refresh"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := cfg.synchronize(context.Background(), state, "lease", io.Discard, true)
	if problem := submissionProblemOf(err); problem == nil || problem.Code != submissionHiveError {
		t.Fatalf("with a sign-in: %v, %+v", err, problem)
	}
}

func TestAPIKeyListSaysWhyAKeyWasNotSubmitted(t *testing.T) {
	r, _ := newKeysRunner(t)
	added, err := r.addAPIKey(context.Background(), apiKeyRequest{Kind: "zhipu_api", Key: "good-add-BBBB"})
	if err != nil {
		t.Fatal(err)
	}
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"code":"unavailable"}}`, http.StatusServiceUnavailable)
	}))
	defer refusing.Close()
	source := &officialAPISource{KeyFile: apiKeyFile(r.configPath, added.ID), platform: &zhipuAPI}
	ctx := withRunStatus(context.Background(), r.status)
	if err := source.synchronize(ctx, localState{Hive: refusing.URL, Credential: "secret", Identity: &beewire.Identity{ID: "dev_1"}}, "lease", io.Discard, true, ""); err == nil {
		t.Fatal("a refusing Hive took the key")
	}
	keys, err := r.apiKeys(context.Background())
	if err != nil || len(keys) != 1 || keys[0].SubmissionProblem == nil || keys[0].SubmissionProblem.Code != submissionHiveError {
		t.Fatalf("keys = %+v, %v", keys, err)
	}
	// Another kind's key in the same file has its own result.
	r.status.setSubmission(submissionKey("zhipu_coding", source.KeyFile), added.KeyFingerprint, nil, controlEvent{Name: "api_keys"})
	if keys, _ := r.apiKeys(context.Background()); keys[0].SubmissionProblem == nil {
		t.Fatal("another kind's success cleared the failure")
	}
	// A replaced key has not been tried yet, though its file is the same.
	if _, err := r.replaceAPIKey(context.Background(), added.ID, "good-new-CCCC"); err != nil {
		t.Fatal(err)
	}
	if keys, _ := r.apiKeys(context.Background()); keys[0].SubmissionProblem != nil {
		t.Fatalf("the new key shows the old key's failure: %+v", keys[0].SubmissionProblem)
	}
	// Without its file the key is unreadable, which the list says by itself.
	if err := os.Remove(source.KeyFile); err != nil {
		t.Fatal(err)
	}
	if err := source.synchronize(ctx, localState{Hive: refusing.URL, Credential: "secret", Identity: &beewire.Identity{ID: "dev_1"}}, "lease", io.Discard, true, ""); err != nil {
		t.Fatal(err)
	}
	if keys, _ := r.apiKeys(context.Background()); keys[0].SubmissionProblem != nil || keys[0].Problem == nil {
		t.Fatalf("without its file: %+v", keys[0])
	}
	// A removed key leaves nothing behind.
	r.status.setSubmission(submissionKey("zhipu_api", source.KeyFile), added.KeyFingerprint, submissionProblemOf(errUntrustedTEE), controlEvent{Name: "api_keys"})
	if err := r.removeAPIKey(context.Background(), added.ID); err != nil {
		t.Fatal(err)
	}
	if left := r.status.submissions; len(left) != 0 {
		t.Fatalf("after its removal: %+v", left)
	}
}
