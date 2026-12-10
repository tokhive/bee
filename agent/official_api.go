package bee

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tokhive/bee/beewire"
	"github.com/tokhive/tee/tee"
)

// officialAPIPlatform is what differs between the official Platform keys a
// Provider may contribute: where the key is checked, how it is presented and
// under which name Hive registers it.
type officialAPIPlatform struct {
	name, label, code string
	target, origin    string
	statusPath        string
	secret            func(key string) tee.Secret
	listing           func(req *http.Request, key string)
	// page is the address of one page of the key's model listing, cursor
	// naming the page after the first; read takes a page apart into the
	// model IDs on it and the cursor of the next, empty after the last.
	page func(origin, cursor string) string
	read func(body io.Reader) (ids []string, next string, ok bool)
	// probe, for a key that may not read a listing, is the address at which
	// a selected model counts the tokens of a short request instead, under
	// the source's project when it names one.
	probe    func(origin, project, model string) string
	register func(r *beewire.CredentialRegistration, k *beewire.OfficialAPIKey)
}

var (
	openaiAPI = officialAPIPlatform{
		name: "openai_api", label: "OpenAI API", code: "BEE-CONFIG-OPENAI-API",
		target: "api.openai.com:443", origin: "https://api.openai.com", statusPath: "/api/bee/openai-api/status",
		secret: func(key string) tee.Secret { return tee.Secret{Header: "authorization", Scheme: "Bearer", Token: key} },
		listing: func(req *http.Request, key string) {
			req.Header.Set("Authorization", "Bearer "+key)
		},
		page:     func(origin, _ string) string { return origin + "/v1/models" },
		read:     readDataListing,
		register: func(r *beewire.CredentialRegistration, k *beewire.OfficialAPIKey) { r.OpenAIAPI = k },
	}
	claudeAPI = officialAPIPlatform{
		name: "claude_api", label: "Claude API", code: "BEE-CONFIG-CLAUDE-API",
		target: "api.anthropic.com:443", origin: "https://api.anthropic.com", statusPath: "/api/bee/claude-api/status",
		// The Claude API takes its key bare in x-api-key, not as a bearer token.
		secret: func(key string) tee.Secret { return tee.Secret{Header: "x-api-key", Token: key} },
		listing: func(req *http.Request, key string) {
			req.Header.Set("X-Api-Key", key)
			req.Header.Set("Anthropic-Version", "2023-06-01")
		},
		page: func(origin, cursor string) string {
			target := origin + "/v1/models?limit=1000"
			if cursor != "" {
				target += "&after_id=" + url.QueryEscape(cursor)
			}
			return target
		},
		read:     readDataListing,
		register: func(r *beewire.CredentialRegistration, k *beewire.OfficialAPIKey) { r.ClaudeAPI = k },
	}
	// geminiAPI is a Gemini API key made in Google AI Studio. Google takes it
	// bare in x-goog-api-key and lists models as "models/<id>".
	geminiAPI = officialAPIPlatform{
		name: "gemini_api", label: "Gemini API", code: "BEE-CONFIG-GEMINI-API",
		target: "generativelanguage.googleapis.com:443", origin: "https://generativelanguage.googleapis.com", statusPath: "/api/bee/gemini-api/status",
		secret: func(key string) tee.Secret { return tee.Secret{Header: "x-goog-api-key", Token: key} },
		listing: func(req *http.Request, key string) {
			req.Header.Set("X-Goog-Api-Key", key)
		},
		page: func(origin, cursor string) string {
			target := origin + "/v1beta/models?pageSize=1000"
			if cursor != "" {
				target += "&pageToken=" + url.QueryEscape(cursor)
			}
			return target
		},
		read:     readGeminiListing,
		register: func(r *beewire.CredentialRegistration, k *beewire.OfficialAPIKey) { r.GeminiAPI = k },
	}
	// vertexAPI is a Vertex AI API key: an express-mode key, or a Google Cloud
	// API key bound to a service account. Google takes it bare in
	// x-goog-api-key on the global host, at the project's global location,
	// which offers every model Vertex AI serves globally; so the source must
	// name its project. Vertex AI lists publisher models to OAuth callers only,
	// so each selected model is probed with countTokens instead, which Google
	// does not charge for.
	vertexAPI = officialAPIPlatform{
		name: "vertex_api", label: "Vertex AI API", code: "BEE-CONFIG-VERTEX-API",
		target: "aiplatform.googleapis.com:443", origin: "https://aiplatform.googleapis.com", statusPath: "/api/bee/vertex-api/status",
		secret: func(key string) tee.Secret { return tee.Secret{Header: "x-goog-api-key", Token: key} },
		listing: func(req *http.Request, key string) {
			req.Header.Set("X-Goog-Api-Key", key)
		},
		probe: func(origin, project, model string) string {
			return origin + beewire.VertexModelPath(project, model) + ":countTokens"
		},
		register: func(r *beewire.CredentialRegistration, k *beewire.OfficialAPIKey) { r.VertexAPI = k },
	}
	// zhipuAPI and zhipuCoding are Zhipu keys from its mainland site (Hive
	// ADR 0059): a standard pay-as-you-go key, and a Coding Plan key. Zhipu
	// bills by the key, whichever endpoint it calls, so which of the two a
	// key is is the Provider's choice of where to put it.
	zhipuAPI    = zhipuKey("zhipu_api", "Zhipu API", "BEE-CONFIG-ZHIPU-API", "/api/bee/zhipu-api/status", beewire.VendorModePAYG)
	zhipuCoding = zhipuKey("zhipu_coding", "Zhipu Coding Plan", "BEE-CONFIG-ZHIPU-CODING", "/api/bee/zhipu-coding/status", beewire.VendorModeCoding)
)

// zhipuKey is a Zhipu key of either mode. Zhipu takes both as a bearer token
// on every endpoint, and lists the same models for both, a Coding Plan's
// included.
func zhipuKey(name, label, code, statusPath, mode string) officialAPIPlatform {
	return officialAPIPlatform{
		name: name, label: label, code: code,
		target: "open.bigmodel.cn:443", origin: "https://open.bigmodel.cn", statusPath: statusPath,
		secret: func(key string) tee.Secret { return tee.Secret{Header: "authorization", Scheme: "Bearer", Token: key} },
		listing: func(req *http.Request, key string) {
			req.Header.Set("Authorization", "Bearer "+key)
		},
		page: func(origin, _ string) string { return origin + "/api/paas/v4/models" },
		read: readDataListing,
		register: func(r *beewire.CredentialRegistration, k *beewire.OfficialAPIKey) {
			r.VendorAPI = &beewire.VendorAPIKey{Vendor: beewire.ZhipuVendor, Region: beewire.VendorRegionCN, Mode: mode, KeyFingerprint: k.KeyFingerprint}
		},
	}
}

// readDataListing reads OpenAI's and Anthropic's listing: models under data,
// and with Anthropic's paging, the last ID as the next page's cursor.
func readDataListing(body io.Reader) ([]string, string, bool) {
	var listed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		HasMore bool   `json:"has_more"`
		LastID  string `json:"last_id"`
	}
	if json.NewDecoder(body).Decode(&listed) != nil {
		return nil, "", false
	}
	ids := make([]string, 0, len(listed.Data))
	for _, m := range listed.Data {
		ids = append(ids, m.ID)
	}
	if !listed.HasMore {
		return ids, "", true
	}
	return ids, listed.LastID, true
}

// readGeminiListing reads Google's listing, which names each model
// "models/<id>" and pages with a token.
func readGeminiListing(body io.Reader) ([]string, string, bool) {
	var listed struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
		NextPageToken string `json:"nextPageToken"`
	}
	if json.NewDecoder(body).Decode(&listed) != nil {
		return nil, "", false
	}
	ids := make([]string, 0, len(listed.Models))
	for _, m := range listed.Models {
		ids = append(ids, strings.TrimPrefix(m.Name, "models/"))
	}
	return ids, listed.NextPageToken, true
}

// officialAPISource contributes one official Platform key (Hive ADR 0033,
// 0037, 0050, 0051).
// The key file is read again on every cycle, so replacing it needs no restart.
type officialAPISource struct {
	LocalURL string   `json:"local_url,omitempty"`
	KeyFile  string   `json:"key_file"`
	Models   []string `json:"models"`
	// Project is the Google Cloud project a Vertex AI key's calls name, at
	// its global location: required for a Vertex AI key, refused for any
	// other.
	Project                        string `json:"project,omitempty"`
	platform                       *officialAPIPlatform
	transport                      http.RoundTripper
	registeredLease, registeredKey string
	reportedAt                     time.Time
	lastState                      string
	// listed is what the key listedKey's listing, or a Vertex AI key's
	// probes, last showed: the selected models, or nil with listFailure
	// saying why. It is reported again until listedUntil
	// (officialListingWait); listFailures counts the key's listings that
	// failed one after another.
	listed       []string
	listedKey    string
	listedUntil  time.Time
	listFailure  string
	listFailures int
}

// The key is re-sealed every 10 seconds, and each re-seal reports the models
// the key reaches. Asking the provider that often would page a whole listing,
// or probe every selected model, every 10 seconds, so the answer is reused for
// officialListingReuse. A listing that failed is not asked again for
// officialListingRetry, and for twice as long after each further failure, up
// to officialListingRetryMax: a provider that keeps failing is asked less and
// less often.
const (
	officialListingReuse    = time.Minute
	officialListingRetry    = 30 * time.Second
	officialListingRetryMax = 10 * time.Minute
)

// officialListingWait is how long a listing is reused after that many
// listings of one key failed in a row; none is an answer.
func officialListingWait(failures int) time.Duration {
	if failures <= 0 {
		return officialListingReuse
	}
	wait := officialListingRetry
	for ; failures > 1 && wait < officialListingRetryMax; failures-- {
		wait *= 2
	}
	return min(wait, officialListingRetryMax)
}

// openaiAPISource is the name the OpenAI source was first introduced under.
type openaiAPISource = officialAPISource

func (s *officialAPISource) spec() *officialAPIPlatform {
	if s.platform == nil {
		return &openaiAPI
	}
	return s.platform
}

func (s *officialAPISource) key() (string, error) {
	return readStaticKeyFile(s.KeyFile, s.spec().code+"-KEY")
}

func (s *officialAPISource) validate() error {
	code := s.spec().code
	if s.LocalURL != "" {
		u, err := url.Parse(s.LocalURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || net.ParseIP(u.Hostname()) == nil || !net.ParseIP(u.Hostname()).IsLoopback() || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" {
			return fail(code, "local_url must be a loopback test endpoint")
		}
	}
	if len(s.Models) == 0 || !beewire.ValidModelIDs(s.Models) {
		return fail(code, "models must select 1 to 512 distinct model IDs")
	}
	if vertex := s.spec().probe != nil; vertex && !beewire.ValidProjectID(s.Project) {
		return fail(code, "project must be the Google Cloud project ID of the Vertex AI key")
	} else if !vertex && s.Project != "" {
		return fail(code, "only a Vertex AI key takes a project")
	}
	_, err := s.key()
	return err
}

func (s *officialAPISource) message(out io.Writer, state, message string) {
	if s.lastState != state {
		notify(out, supplyStateLevel(state), "sync", message, "platform", s.spec().name, "state", state)
		s.lastState = state
	}
}

func (cfg *egressConfig) synchronizeOpenAIAPI(ctx context.Context, state localState, lease string, out io.Writer, force bool) error {
	return cfg.OpenAIAPI.synchronize(ctx, state, lease, out, force, cfg.InboxKeyID)
}

func (cfg *egressConfig) synchronizeClaudeAPI(ctx context.Context, state localState, lease string, out io.Writer, force bool) error {
	return cfg.ClaudeAPI.synchronize(ctx, state, lease, out, force, cfg.InboxKeyID)
}

func (cfg *egressConfig) synchronizeGeminiAPI(ctx context.Context, state localState, lease string, out io.Writer, force bool) error {
	return cfg.GeminiAPI.synchronize(ctx, state, lease, out, force, cfg.InboxKeyID)
}

func (cfg *egressConfig) synchronizeVertexAPI(ctx context.Context, state localState, lease string, out io.Writer, force bool) error {
	return cfg.VertexAPI.synchronize(ctx, state, lease, out, force, cfg.InboxKeyID)
}

func (cfg *egressConfig) synchronizeZhipuAPI(ctx context.Context, state localState, lease string, out io.Writer, force bool) error {
	return cfg.ZhipuAPI.synchronize(ctx, state, lease, out, force, cfg.InboxKeyID)
}

func (cfg *egressConfig) synchronizeZhipuCoding(ctx context.Context, state localState, lease string, out io.Writer, force bool) error {
	return cfg.ZhipuCoding.synchronize(ctx, state, lease, out, force, cfg.InboxKeyID)
}

func (s *officialAPISource) synchronize(ctx context.Context, state localState, lease string, out io.Writer, force bool, inboxKeyID string) error {
	p := s.spec()
	key, err := s.key()
	if err != nil {
		// Expire supply immediately when the local file is removed, rather than
		// waiting for the source lease to time out.
		if s.registeredKey != "" {
			_ = callState(ctx, httpClient(), state, p.statusPath, "POST", beewire.OfficialAPIStatus{Lease: lease, KeyFingerprint: s.registeredKey, Models: []string{}}, nil)
		}
		s.message(out, "source_unavailable", p.label+" key file unavailable; supply paused")
		return nil
	}
	print := fingerprint(key)
	// Re-seal periodically as well as on rotation, so TEE inbox rotation does
	// not leave a long-lived static key bound to an obsolete recipient.
	if !(force || s.registeredLease != lease || s.registeredKey != print || time.Since(s.reportedAt) >= 10*time.Second) {
		return nil
	}
	inbox, err := fetchInboxKey(ctx, state, inboxKeyID)
	if err != nil {
		return err
	}
	envelope, err := tee.EncryptCredential(inbox, beewire.ProviderID(state.Identity.ID), p.secret(key))
	if err != nil {
		return errInboxIdentity
	}
	registration := beewire.CredentialRegistration{Lease: lease, Envelope: envelope}
	p.register(&registration, &beewire.OfficialAPIKey{KeyFingerprint: print, Project: s.Project})
	if err = callState(ctx, httpClient(), state, "/api/bee/credentials", "POST", registration, nil); err != nil {
		return err
	}
	s.registeredLease, s.registeredKey = lease, print
	models, failure := s.listModels(ctx, key, force)
	report := beewire.OfficialAPIStatus{Lease: lease, KeyFingerprint: print, Models: models}
	report.Ready = report.Models != nil
	if report.Models == nil {
		report.Models = []string{}
	}
	if err = callState(ctx, httpClient(), state, p.statusPath, "POST", report, nil); err != nil {
		return err
	}
	s.reportedAt = time.Now()
	if report.Ready {
		s.message(out, "ready", p.label+" key synchronized")
	} else {
		s.message(out, "source_unavailable", p.label+" model access unavailable ("+failure+"); supply paused")
	}
	return nil
}

// listModels returns the selected models the key reaches, or nil and why not.
// The answer the key last had is returned again until it is due to be asked
// for again (officialListingWait); a new key, or force, asks at once.
func (s *officialAPISource) listModels(ctx context.Context, key string, force bool) ([]string, string) {
	print := fingerprint(key)
	if !force && s.listedKey == print && time.Now().Before(s.listedUntil) {
		return s.listed, s.listFailure
	}
	models, failure := s.askModels(ctx, key)
	if ctx.Err() != nil {
		// The cycle is ending, not the provider failing.
		return models, failure
	}
	if s.listedKey != print || failure == "" {
		s.listFailures = 0
	}
	if failure != "" {
		s.listFailures++
	}
	wait := officialListingWait(s.listFailures)
	s.listed, s.listedKey, s.listFailure, s.listedUntil = models, print, failure, time.Now().Add(wait)
	if failure != "" {
		slog.Warn("official API key's models could not be read", "module", "sync", "platform", s.spec().name, "cause", failure, "failures", s.listFailures, "retry_in", wait.String())
	}
	return models, failure
}

// askModels returns the selected models the key's official listing shows, or
// nil and why the listing could not be read: the status it answered with, or
// that it was unreachable or timed out. The Claude and Gemini listings are
// paged; a listing may name an unpinned alias by its dated snapshot, which
// counts as the alias the Provider selected. A Vertex AI key, which may not
// read a listing, probes the selected models instead.
func (s *officialAPISource) askModels(ctx context.Context, key string) ([]string, string) {
	p := s.spec()
	observe, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	origin := p.origin
	if s.LocalURL != "" {
		origin = s.LocalURL
	}
	client := &http.Client{Transport: s.transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if p.probe != nil {
		return s.probeModels(observe, client, origin, key)
	}
	found := []string{}
	cursor := ""
	for page := 0; page < 10; page++ {
		req, _ := http.NewRequestWithContext(observe, http.MethodGet, p.page(origin, cursor), nil)
		p.listing(req, key)
		res, err := client.Do(req)
		if err != nil {
			return nil, unanswered("model listing", err)
		}
		if res.StatusCode != http.StatusOK {
			res.Body.Close()
			return nil, "model listing answered HTTP " + strconv.Itoa(res.StatusCode)
		}
		ids, next, ok := p.read(io.LimitReader(res.Body, 2<<20))
		res.Body.Close()
		if !ok && observe.Err() != nil {
			return nil, unanswered("model listing", observe.Err())
		}
		if !ok {
			return nil, "model listing not understood"
		}
		for _, id := range ids {
			if selected := s.selected(id); selected != "" && !slices.Contains(found, selected) {
				found = append(found, selected)
			}
		}
		if next == "" || next == cursor {
			return found, ""
		}
		cursor = next
	}
	return found, ""
}

// unanswered says why a request to the provider got no answer: it ran out of
// time, or the provider could not be reached.
func unanswered(what string, err error) string {
	var timeout net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout() {
		return what + " timed out"
	}
	return what + " unreachable"
}

// probeRequest is the request a probe counts the tokens of.
const probeRequest = `{"contents":[{"role":"user","parts":[{"text":"ping"}]}]}`

// probeModels returns the selected models that count probeRequest's tokens
// for the key, or nil and why when none does: the statuses the probes answered
// with, or that one was unreachable or timed out. A rate-limited model counts:
// the limit is the key's quota, not a refusal of the model, and Hive reads it
// when the key serves.
func (s *officialAPISource) probeModels(ctx context.Context, client *http.Client, origin, key string) ([]string, string) {
	p := s.spec()
	found, refused := []string{}, []string{}
	for _, model := range s.Models {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.probe(origin, s.Project, model), strings.NewReader(probeRequest))
		req.Header.Set("Content-Type", "application/json")
		p.listing(req, key)
		res, err := client.Do(req)
		if err != nil {
			return nil, unanswered("model check", err)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
		res.Body.Close()
		if res.StatusCode == http.StatusOK || res.StatusCode == http.StatusTooManyRequests {
			found = append(found, model)
		} else if status := strconv.Itoa(res.StatusCode); !slices.Contains(refused, status) {
			refused = append(refused, status)
		}
	}
	if len(found) == 0 {
		return nil, "model check answered HTTP " + strings.Join(refused, ", ")
	}
	return found, ""
}

// selected maps a listed model to the Provider's selection: the same name, or
// a selected alias the listing shows as its dated snapshot.
func (s *officialAPISource) selected(listed string) string {
	if slices.Contains(s.Models, listed) {
		return listed
	}
	for _, model := range s.Models {
		if suffix, ok := strings.CutPrefix(listed, model+"-"); ok && datedSnapshot(suffix) {
			return model
		}
	}
	return ""
}

// datedSnapshot reports a snapshot suffix: 2025-08-07 (OpenAI) or 20251001
// (Anthropic).
func datedSnapshot(suffix string) bool {
	if _, err := time.Parse("2006-01-02", suffix); err == nil {
		return true
	}
	_, err := time.Parse("20060102", suffix)
	return len(suffix) == 8 && err == nil
}
