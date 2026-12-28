package bee

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tokhive/bee/beewire"
)

type capabilitySource struct {
	LocalURL       string `json:"local_url,omitempty"`
	retryAt        time.Time
	account, user  string
	cached         beewire.Capabilities
	cachedAt       time.Time
	metadataModels []string
	metadataPlan   string
	metadataAt     time.Time
	transport      http.RoundTripper
	// home is the official Codex directory, read for the release it runs;
	// version is the release the current queries speak as, and
	// metadataVersion the one metadataModels were listed for.
	home                     string
	version, metadataVersion string
	// failure is why the last observation came out unknown, empty when it
	// did not; logged is the failure the operator was last told about.
	failure, logged string
	// staleToken is the revision of an authorization upstream no longer
	// honours as issued: the usage report contradicted its plan, or an
	// official endpoint rejected it with 401. Both happen when the plan
	// changes, well before the token's own expiry, and a refreshed token
	// fixes both. refreshRevision and refreshAt record the last time Bee
	// asked Hive to refresh for that, so one stale token asks once, and a
	// refresh that is still stale cannot turn into a refresh loop.
	staleToken      string
	refreshRevision string
	refreshAt       time.Time
}

// staleRefreshInterval bounds how often a stale token asks for a refresh.
const staleRefreshInterval = time.Hour

// wantsRefresh reports whether the authorization with revision should be
// refreshed because it is stale and Bee has not asked for it yet.
func (s *capabilitySource) wantsRefresh(revision string, now time.Time) bool {
	return s != nil && s.staleToken != "" && s.staleToken == revision && s.refreshRevision != revision &&
		(s.refreshAt.IsZero() || !now.Before(s.refreshAt.Add(staleRefreshInterval)))
}

// askedRefresh records that Hive took a refresh request for revision.
func (s *capabilitySource) askedRefresh(revision string, now time.Time) {
	s.refreshRevision, s.refreshAt = revision, now
}

// reusable avoids extra upstream queries on reconnect while the observation
// remains current. Reset windows and expired metadata require a new query.
func (s *capabilitySource) reusable(now time.Time) bool {
	// A local fixture upstream has no quota endpoint to spare, and a test that
	// changes what it reports expects the next report to say so.
	if s.LocalURL != "" {
		return false
	}
	if s.cached.Status != "ready" || s.cachedAt.IsZero() || !now.Before(s.cachedAt.Add(capabilityTTL)) || !now.Before(s.metadataAt.Add(capabilityMetadataTTL)) {
		return false
	}
	for _, window := range s.cached.Windows {
		if !now.Before(window.ResetAt) {
			return false
		}
	}
	return true
}

func (s capabilitySource) valid() bool {
	if s.LocalURL == "" {
		return true
	}
	u, err := url.Parse(s.LocalURL)
	if err != nil {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return u.Scheme == "http" && ip != nil && ip.IsLoopback() && u.User == nil && u.RawQuery == "" && u.Fragment == "" && (u.Path == "" || u.Path == "/")
}

// defaultCodexClientVersion is the Codex release Bee speaks as when neither
// the installed Codex nor its directory says which one runs. Keep it equal to
// Hive's.
const defaultCodexClientVersion = "0.175.0"

// installedCodexVersion reads the release of the codex on PATH; tests
// replace it.
var installedCodexVersion = codexOnPath

// localCodexVersion is the newest release this machine runs with the account:
// the codex on PATH, or the release the official Codex last listed its models
// as (models_cache.json in its directory), which is also where a client that
// is not on PATH, such as the desktop app, leaves its release. The models
// endpoint lists only the models a release knows, so an older one hides models
// the account can use; and Hive sends this account's requests as the release
// Bee reports. Reading the installed codex means an upgrade counts at once,
// not only after Codex next refreshes its cache.
func localCodexVersion(ctx context.Context, home string) string {
	version := ""
	for _, candidate := range []string{installedCodexVersion(ctx), cachedCodexVersion(home)} {
		if beewire.ValidClientVersion(candidate) && (version == "" || newerVersion(candidate, version)) {
			version = candidate
		}
	}
	if version == "" {
		return defaultCodexClientVersion
	}
	return version
}

// codexOnPath asks the codex on PATH for its release, empty when it cannot.
func codexOnPath(ctx context.Context) string {
	path, err := exec.LookPath("codex")
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, path, "--version")
	// A wrapper can exit while a descendant retains its output pipes.
	// Bound pipe cleanup as well as the directly owned process.
	command.WaitDelay = 100 * time.Millisecond
	out, err := command.Output()
	if err != nil {
		return ""
	}
	// "codex-cli 0.163.0"
	fields := strings.Fields(string(out))
	if len(fields) != 2 || fields[0] != "codex-cli" {
		return ""
	}
	return fields[1]
}

// cachedCodexVersion is the release recorded in models_cache.json, empty
// when there is no regular file to read. Auxiliary metadata must not block
// official account checks on a FIFO or follow a replaced symlink.
func cachedCodexVersion(home string) string {
	if home == "" {
		return ""
	}
	file, err := openRegularNoFollow(filepath.Join(home, "models_cache.json"))
	if err != nil {
		return ""
	}
	defer file.Close()
	var cache struct {
		ClientVersion string `json:"client_version"`
	}
	if json.NewDecoder(io.LimitReader(file, 16<<20)).Decode(&cache) != nil {
		return ""
	}
	return cache.ClientVersion
}

// newerVersion reports whether release a is later than release b, both valid
// release numbers. A prerelease (0.163.0-alpha.2) comes before its release.
func newerVersion(a, b string) bool {
	coreA, preA, _ := strings.Cut(a, "-")
	coreB, preB, _ := strings.Cut(b, "-")
	partsA, partsB := strings.Split(coreA, "."), strings.Split(coreB, ".")
	for i := range partsA {
		x, _ := strconv.Atoi(partsA[i])
		y, _ := strconv.Atoi(partsB[i])
		if x != y {
			return x > y
		}
	}
	switch {
	case preA == preB:
		return false
	case preA == "":
		return true
	case preB == "":
		return false
	}
	return preA > preB
}

// officialCapabilityQueryTimeout bounds one Codex models or usage read, including the response body.
const officialCapabilityQueryTimeout = 10 * time.Minute

// query fetches one official endpoint into target. It returns why it failed,
// empty on success, the time a 429 asked to be left alone until, and whether
// upstream rejected the token itself.
func (s capabilitySource) query(ctx context.Context, credential codexCredential, path string, target any) (failure string, retry time.Time, rejected bool) {
	observed := observedOfficialTransport(codexTransport(s.transport))
	defer func() {
		if failure != "" {
			failure = finishOfficialFailure(observed, errors.New(failure)).Error()
		}
	}()

	base := "https://chatgpt.com"
	if s.LocalURL != "" {
		base = s.LocalURL
	}
	u, err := url.Parse(base)
	if err != nil {
		return "invalid capability query URL", time.Time{}, false
	}
	reference, _ := url.Parse(path)
	req, err := http.NewRequestWithContext(ctx, "GET", u.ResolveReference(reference).String(), nil)
	if err != nil {
		return "invalid capability query URL", time.Time{}, false
	}
	// Codex sends the two with different clients, and each writes its own
	// head (see codexWireTransport). The models catalog goes through its API
	// client: the release, the account, then the originator and User-Agent
	// every request of that client carries. The usage goes through its
	// account client, which names itself by User-Agent alone, ahead of the
	// account, and sends neither originator nor version.
	bearer, agent := "Bearer "+credential.Secret.Token, "codex_cli_rs/"+s.version+codexUserAgentSuffix()
	if strings.HasPrefix(reference.Path, "/backend-api/codex/") {
		req = codexHead(req, "version", s.version, "authorization", bearer, "chatgpt-account-id", credential.AccountID, "originator", "codex_cli_rs", "user-agent", agent)
	} else {
		req = codexHead(req, "user-agent", agent, "authorization", bearer, "chatgpt-account-id", credential.AccountID)
	}
	// The models catalog is hundreds of kilobytes. A slow link needs more than a
	// minute; 5 seconds returns a truncated body that cannot be decoded.
	client := &http.Client{Transport: observed, Timeout: officialCapabilityQueryTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return capabilityTransportFailure(err), time.Time{}, false
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusTooManyRequests {
		retry := res.Header.Get("Retry-After")
		at, _ := http.ParseTime(retry)
		if seconds, err := strconv.ParseInt(retry, 10, 32); err == nil && seconds > 0 {
			at = wallNow().Add(time.Duration(seconds) * time.Second)
		}
		return reference.Path + " answered 429 without a usable Retry-After", at, false
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Sprintf("%s answered HTTP %d", reference.Path, res.StatusCode), time.Time{}, res.StatusCode == http.StatusUnauthorized
	}
	decoder := json.NewDecoder(io.LimitReader(res.Body, 1<<20))
	if err := decoder.Decode(target); err != nil {
		return fmt.Sprintf("decode %s response HTTP %d: %s; required=capability JSON", reference.Path, res.StatusCode, safeText(err.Error(), credential.Secret.Token)), time.Time{}, false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fmt.Sprintf("decode %s response: trailing JSON result=%v; required=EOF", reference.Path, err), time.Time{}, false
	}
	return "", time.Time{}, false
}

// capabilityTransportFailure names a request that never got an answer. The
// usual cause is a proxy the official hosts need and did not get: HTTPS_PROXY
// when the process sets it, otherwise the egress connect_proxy.
func capabilityTransportFailure(err error) string {
	return "request failed (check HTTPS_PROXY, or connect_proxy when HTTPS_PROXY is unset): " + err.Error()
}

// logCapabilityFailure tells the operator once why a platform's capabilities
// are unknown, and once when they recover. Hive only ever sees "unknown"; the
// reason exists nowhere but here. It reports whether this observation is the
// recovery, so the caller can announce readiness once Hive has the report: a
// terminal shows only warnings from this log, and the readiness line printed
// after the first synchronization would otherwise be the last word.
func logCapabilityFailure(platform string, logged *string, failure string) bool {
	if failure == *logged {
		return false
	}
	if failure != "" {
		slog.Warn("capability query unknown", "module", "capabilities", "platform", platform, "reason", failure)
	} else {
		slog.Info("capability query recovered", "module", "capabilities", "platform", platform)
	}
	*logged = failure
	return failure == ""
}

type usageWindow struct {
	Used    *int   `json:"used_percent"`
	Seconds *int   `json:"limit_window_seconds"`
	After   *int   `json:"reset_after_seconds"`
	At      *int64 `json:"reset_at"`
}

// openAIProPlans are the Pro tiers ($100, $200, $500), the plans whose usage
// report carries additional_rate_limits.
var openAIProPlans = map[string]bool{"pro": true, "prolite": true, "promax": true}

// Separately metered models cannot inherit the main subscription window.
func excludedQuotaModels(scopes []json.RawMessage) (map[string]bool, bool) {
	excluded := map[string]bool{"gpt-5.3-codex-spark": true, "gpt-reserve": true}
	seen := map[string]bool{}
	for _, raw := range scopes {
		var scope struct {
			Feature string          `json:"metered_feature"`
			Name    string          `json:"limit_name"`
			Model   string          `json:"normal_model_slug"`
			Limit   json.RawMessage `json:"rate_limit"`
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&scope) != nil || seen[scope.Feature] {
			return nil, false
		}
		seen[scope.Feature] = true
		switch scope.Feature {
		case "codex_bengalfox":
			if scope.Name != "GPT-5.3-Codex-Spark" || scope.Model != "" {
				return nil, false
			}
		case "base_model_inference":
			if scope.Name != "gpt-reserve" || scope.Model == "" {
				return nil, false
			}
			excluded[scope.Model] = true
		default:
			return nil, false
		}
	}
	return excluded, true
}

func subscriptionSpendAvailable(raw json.RawMessage) bool {
	if len(raw) == 0 || string(raw) == "null" {
		return true
	}
	var spend struct {
		Reached    *bool           `json:"reached"`
		Individual json.RawMessage `json:"individual_limit"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(&spend) == nil && spend.Reached != nil && !*spend.Reached && (len(spend.Individual) == 0 || string(spend.Individual) == "null")
}

// wallNow reads the clock without its monotonic reading. The monotonic clock
// stops while a Mac sleeps, so a time kept across a sleep and compared on it
// lags the wall clock Hive judges every report by: after a long sleep, Bee
// would keep sending model metadata it still thinks is fresh and Hive rejects
// as expired. Times without the reading compare on the wall clock.
func wallNow() time.Time { return time.Now().Round(0) }

// capabilitySequences numbers capability reports for the whole process.
//
// Hive keeps a platform's newest report per connection and refuses one whose
// sequence is not above it (409 stale_observation). A counter kept by each
// source started again at one whenever a desktop account was removed and added
// back, because adding builds a new source on the connection already open, and
// Hive then refused that account's reports until Bee reconnected. One counter
// for every source only ever rises, so no source on the connection can fall
// behind a number an earlier one used.
var capabilitySequences atomic.Int64

func nextCapabilitySequence() int64 { return capabilitySequences.Add(1) }

func (s *capabilitySource) observe(ctx context.Context, credential codexCredential, sequence int64) beewire.Capabilities {
	now := wallNow()
	unknown := beewire.Capabilities{Sequence: sequence, ObservedAt: now, Status: "unknown", Models: []string{}, Windows: []beewire.QuotaWindow{}}
	s.failure, s.staleToken = "", ""
	fail := func(reason string) beewire.Capabilities {
		s.failure = reason
		return unknown
	}
	if s.account != credential.AccountID || s.user != credential.UserID {
		s.retryAt, s.cached, s.cachedAt = time.Time{}, beewire.Capabilities{}, time.Time{}
		s.metadataModels, s.metadataPlan, s.metadataAt, s.metadataVersion = nil, "", time.Time{}, ""
		s.account, s.user = credential.AccountID, credential.UserID
	}
	s.version = localCodexVersion(ctx, s.home)
	if s.retryAt.IsZero() && s.reusable(now) && s.metadataPlan == credential.Plan && s.metadataVersion == s.version {
		result := s.cached
		result.Sequence, result.ObservedAt = sequence, now
		result.Models = append([]string(nil), s.cached.Models...)
		result.Windows = append([]beewire.QuotaWindow(nil), s.cached.Windows...)
		if result.Valid(now) {
			return result
		}
		s.cached, s.cachedAt = beewire.Capabilities{}, time.Time{}
	}
	if now.Before(s.retryAt) {
		limited := unknown
		limited.Status, limited.RetryAt = "rate_limited", &s.retryAt
		if limited.Valid(now) {
			return limited
		}
		return fail("rate limit cooldown outside the accepted range")
	}
	s.retryAt = time.Time{}
	var models struct {
		Models []struct {
			Slug string `json:"slug"`
		} `json:"models"`
	}
	var usage struct {
		Plan  string `json:"plan_type"`
		Limit *struct {
			Allowed   *bool        `json:"allowed"`
			Reached   *bool        `json:"limit_reached"`
			Primary   *usageWindow `json:"primary_window"`
			Secondary *usageWindow `json:"secondary_window"`
		} `json:"rate_limit"`
		Additional []json.RawMessage `json:"additional_rate_limits"`
		Spend      json.RawMessage   `json:"spend_control"`
		Credits    *struct {
			Has       *bool `json:"has_credits"`
			Unlimited *bool `json:"unlimited"`
			Overage   bool  `json:"overage_limit_reached"`
		} `json:"credits"`
		ModelUsage map[string]struct {
			Available *bool `json:"available"`
		} `json:"model_usage"`
	}
	refreshMetadata := s.LocalURL != "" || s.metadataAt.IsZero() || !now.Before(s.metadataAt.Add(capabilityMetadataTTL)) || s.metadataPlan != credential.Plan || s.metadataVersion != s.version
	queries := []struct {
		path   string
		target any
	}{}
	if refreshMetadata {
		queries = append(queries, struct {
			path   string
			target any
		}{"/backend-api/codex/models?client_version=" + s.version, &models})
	}
	queries = append(queries, struct {
		path   string
		target any
	}{"/backend-api/wham/usage", &usage})
	for _, query := range queries {
		if failure, retry, rejected := s.query(ctx, credential, query.path, query.target); failure != "" {
			if rejected {
				// Codex refreshes on a 401 too; Bee asks Hive to, as Hive
				// directs every refresh.
				s.staleToken = credential.metadata().CredentialRevision
			}
			if retry.After(time.Now()) {
				s.retryAt = retry
				limited := unknown
				limited.Status, limited.RetryAt = "rate_limited", &retry
				if limited.Valid(time.Now()) {
					return limited
				}
			}
			return fail(failure)
		}
	}
	if usage.Limit == nil || usage.Limit.Allowed == nil || usage.Limit.Reached == nil {
		return fail("usage response has no rate_limit allowed/limit_reached")
	}
	if !subscriptionSpendAvailable(usage.Spend) {
		return fail("usage spend_control not recognised or reached")
	}
	single := beewire.OpenAISingleWindow(credential.Plan)
	if usage.Plan != "" && usage.Plan != credential.Plan || single != 0 && usage.Plan != credential.Plan {
		if usage.Plan != "" {
			// The account changed plan after this token was issued; a
			// refreshed token carries the current one.
			s.staleToken = credential.metadata().CredentialRevision
		}
		return fail(fmt.Sprintf("usage plan %q does not match authorization plan %q", usage.Plan, credential.Plan))
	}
	excluded, known := excludedQuotaModels(usage.Additional)
	if !known || len(usage.Additional) != 0 && !openAIProPlans[credential.Plan] {
		return fail("usage additional_rate_limits not recognised")
	}
	result := unknown
	result.Status = "ready"
	result.Plan = credential.Plan
	result.ClientVersion = s.version
	// The machine these queries named, for Hive to send the account's
	// relayed requests with.
	if platform := strings.TrimPrefix(codexUserAgentSuffix(), " "); beewire.ValidClientPlatform(platform) {
		result.ClientPlatform = platform
	}
	catalog := s.metadataModels
	result.MetadataObservedAt = s.metadataAt
	if refreshMetadata {
		catalog = make([]string, 0, len(models.Models))
		for _, model := range models.Models {
			catalog = append(catalog, model.Slug)
		}
		result.MetadataObservedAt = now
	}
	if c := usage.Credits; c != nil && c.Has != nil && c.Unlimited != nil {
		result.Credits = &beewire.Credits{HasCredits: *c.Has, Unlimited: *c.Unlimited, OverageReached: c.Overage}
	}
	for _, model := range catalog {
		// The usage report names the models this account cannot use now.
		if use, listed := usage.ModelUsage[model]; listed && use.Available != nil && !*use.Available {
			continue
		}
		if !excluded[model] {
			result.Models = append(result.Models, model)
		}
	}
	exhausted := false
	for _, window := range []*usageWindow{usage.Limit.Primary, usage.Limit.Secondary} {
		if window == nil && single != 0 {
			continue
		}
		if window == nil || window.Used == nil || window.Seconds == nil || window.After == nil || window.At == nil || *window.After < 0 || *window.After > *window.Seconds {
			return fail("usage quota window missing or incomplete")
		}
		reset := time.Unix(*window.At, 0)
		delta := reset.Sub(now.Add(time.Duration(*window.After) * time.Second))
		if delta < -time.Minute || delta > time.Minute {
			return fail("usage quota window reset times disagree (check the system clock)")
		}
		result.Windows = append(result.Windows, beewire.QuotaWindow{Seconds: *window.Seconds, UsedPercent: window.Used, ResetAt: reset})
		exhausted = exhausted || *window.Used >= 100
	}
	if (!*usage.Limit.Allowed || *usage.Limit.Reached) && !exhausted {
		return fail("usage reports the limit reached but no window is exhausted")
	}
	if !result.Valid(time.Now()) {
		return fail("capability snapshot failed validation")
	}
	if refreshMetadata {
		s.metadataModels, s.metadataPlan, s.metadataAt, s.metadataVersion = catalog, credential.Plan, now, s.version
	}
	s.cached, s.cachedAt = result, now
	return result
}

func (cfg *egressConfig) synchronizeCapabilities(ctx context.Context, state localState, lease string, force bool) error {
	credential := *cfg.authorization
	cfg.Capabilities.home = cfg.Codex.Home
	snapshot := cfg.Capabilities.observe(ctx, credential, nextCapabilitySequence())
	if logCapabilityFailure("openai", &cfg.Capabilities.logged, cfg.Capabilities.failure) {
		cfg.announceReady = true
	}
	current, err := cfg.Codex.read(ctx)
	if err != nil || !current.sameAuthorization(credential) {
		// Do not publish a query from a source that changed while the requests ran.
		cfg.authorization = nil
		if err := callState(ctx, httpClient(), state, "/api/bee/platforms/openai/account/source", "PUT", map[string]string{"lease": lease}, nil); err != nil {
			return sourceStopFailed(errSourceChanged, err)
		}
		return sourceStopped(errSourceChanged)
	}
	fingerprint := sha256.Sum256([]byte(credential.AccountID + "\x00" + credential.UserID))
	revision := sha256.Sum256([]byte(credential.Secret.Token))
	report := beewire.CapabilityReport{Capabilities: snapshot, Lease: lease, AccountGeneration: cfg.accountGeneration, AccountFingerprint: hex.EncodeToString(fingerprint[:]), CredentialRevision: hex.EncodeToString(revision[:])}
	if snapshot.Status == "ready" && !force && cfg.capabilityRevision == report.CredentialRevision && cfg.metadataGeneration == cfg.accountGeneration && cfg.metadataLease == lease && !cfg.metadataReportedAt.IsZero() && cfg.metadataReportedAt.Equal(snapshot.MetadataObservedAt) && slices.Equal(cfg.metadataModels, snapshot.Models) {
		report.ReuseMetadata = true
		report.Plan, report.Models, report.MetadataObservedAt, report.ClientVersion, report.ClientPlatform = "", nil, time.Time{}, "", ""
	}
	if err := callState(ctx, httpClient(), state, "/api/bee/platforms/openai/capabilities", "POST", report, nil); err != nil {
		var failure *apiFailure
		if errors.As(err, &failure) && failure.Code == "capability_metadata_required" {
			cfg.metadataReportedAt = time.Time{}
		}
		return err
	}
	slog.Debug("openai capability report accepted", "module", "capabilities", "status", snapshot.Status, "models", len(snapshot.Models))
	cfg.lastCapabilitySync = wallNow()
	cfg.capabilityReportPending = false
	cfg.capabilityRevision = report.CredentialRevision
	cfg.metadataReportedAt = snapshot.MetadataObservedAt
	cfg.metadataModels = append([]string(nil), snapshot.Models...)
	cfg.metadataGeneration, cfg.metadataLease = cfg.accountGeneration, lease
	return nil
}
