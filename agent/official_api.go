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
	// quota, for a plan's key, reads what the plan has left, which goes to
	// Hive with the key's status at most every quotaEvery.
	quota      func(ctx context.Context, client *http.Client, origin, key string) (*keyUsage, error)
	quotaEvery time.Duration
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
	zhipuCoding = zhipuKey("zhipu_coding", "Zhipu Coding Plan", "BEE-CONFIG-ZHIPU-CODING", "/api/bee/zhipu-coding/status", beewire.VendorModeCoding).withQuota(zhipuQuota, keyUsageInterval)
	// kimiCoding and kimiAPI are Kimi keys (Hive ADR 0063): a Kimi Code
	// membership's, and a pay-as-you-go one of the mainland open platform. The
	// two belong to separate sites, each refusing the other's key, and name
	// the models differently: k3.1-pro and kimi-k3.1-pro.
	kimiCoding = vendorKey("kimi_coding", "Kimi Code", "BEE-CONFIG-KIMI-CODING", "/api/bee/kimi-coding/status", "api.kimi.com", "/coding/v1/models", beewire.KimiVendor, beewire.VendorModeCoding).withQuota(kimiCodingQuota, kimiQuotaInterval)
	kimiAPI    = vendorKey("kimi_api", "Kimi API", "BEE-CONFIG-KIMI-API", "/api/bee/kimi-api/status", "api.moonshot.cn", "/v1/models", beewire.KimiVendor, beewire.VendorModePAYG)
	// deepseekAPI is a DeepSeek key (Hive ADR 0066), which is always billed to
	// the account's balance.
	deepseekAPI = vendorKey("deepseek_api", "DeepSeek API", "BEE-CONFIG-DEEPSEEK-API", "/api/bee/deepseek-api/status", "api.deepseek.com", "/models", beewire.DeepSeekVendor, beewire.VendorModePAYG)
)

// zhipuKey is a Zhipu key of either mode. Zhipu lists the same models for
// both, a Coding Plan's included.
func zhipuKey(name, label, code, statusPath, mode string) officialAPIPlatform {
	return vendorKey(name, label, code, statusPath, "open.bigmodel.cn", "/api/paas/v4/models", beewire.ZhipuVendor, mode)
}

func (p officialAPIPlatform) withQuota(read func(context.Context, *http.Client, string, string) (*keyUsage, error), every time.Duration) officialAPIPlatform {
	p.quota, p.quotaEvery = read, every
	return p
}

// vendorKey is a compatible vendor's key, which the vendor takes as a bearer
// token on every endpoint and lists models for at listing.
func vendorKey(name, label, code, statusPath, host, listing, vendor, mode string) officialAPIPlatform {
	return officialAPIPlatform{
		name: name, label: label, code: code,
		target: host + ":443", origin: "https://" + host, statusPath: statusPath,
		secret: func(key string) tee.Secret { return tee.Secret{Header: "authorization", Scheme: "Bearer", Token: key} },
		listing: func(req *http.Request, key string) {
			req.Header.Set("Authorization", "Bearer "+key)
		},
		page: func(origin, _ string) string { return origin + listing },
		read: readDataListing,
		register: func(r *beewire.CredentialRegistration, k *beewire.OfficialAPIKey) {
			r.VendorAPI = &beewire.VendorAPIKey{Vendor: vendor, Region: beewire.VendorRegionCN, Mode: mode, KeyFingerprint: k.KeyFingerprint}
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
	LocalURL string `json:"local_url,omitempty"`
	KeyFile  string `json:"key_file,omitempty"`
	// KeyFiles, in place of KeyFile, names several key files, each holding
	// one OpenAI API key that shares Models: only openai_api takes it. The
	// Bee supplies each key as a source of its own (openaiAPIKeys).
	KeyFiles []string `json:"key_files,omitempty"`
	Models   []string `json:"models"`
	// Project is the Google Cloud project a Vertex AI key's calls name, at
	// its global location: required for a Vertex AI key, refused for any
	// other.
	Project                        string `json:"project,omitempty"`
	platform                       *officialAPIPlatform
	transport                      http.RoundTripper
	registeredLease, registeredKey string
	// multi is one of several OpenAI API keys, named by its file in what
	// the Bee prints. hiveKeys is how many OpenAI API keys Hive said it
	// takes from one Provider when it last registered this key: 1 for a
	// Hive that takes only one. refusedUntil is when a key Hive refused for
	// holding too many is offered again.
	multi bool
	// everyModel lists every model the key reaches, selected or not: the
	// desktop app's check of a key it is about to add.
	everyModel   bool
	hiveKeys     int
	refusedUntil time.Time
	// retired is a key this file no longer supplies whose withdrawal Hive
	// has not confirmed, and retiredAt when it was retired.
	retired    string
	retiredAt  time.Time
	reportedAt time.Time
	lastState  string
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
	// quota is a plan key's last quota, for its reports to a Hive that takes
	// it.
	quota keyQuotaReading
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

// keyName names the key in what the Bee prints, by its file when it is one of
// several OpenAI API keys.
func (s *officialAPISource) keyName() string {
	if s.multi {
		return s.spec().label + " key in " + s.KeyFile
	}
	return s.spec().label + " key"
}

// maxOpenAIAPIKeys is how many OpenAI API keys one Bee may supply.
const maxOpenAIAPIKeys = 16

// validateKeyFiles checks key_files, which only openai_api takes, in place of
// key_file. Each file is then checked as a source of its own.
func (s *officialAPISource) validateKeyFiles() error {
	if s.KeyFiles == nil {
		return nil
	}
	code := s.spec().code
	if s.spec() != &openaiAPI {
		return fail(code, "only openai_api takes key_files")
	}
	if s.KeyFile != "" {
		return fail(code, "set key_file or key_files, not both")
	}
	if len(s.KeyFiles) == 0 || len(s.KeyFiles) > maxOpenAIAPIKeys {
		return fail(code, "key_files must name 1 to 16 key files")
	}
	for i, file := range s.KeyFiles {
		if slices.Contains(s.KeyFiles[:i], file) {
			return fail(code, "key_files names "+file+" twice")
		}
	}
	return nil
}

// openaiAPIKeys are the OpenAI API keys this Bee supplies, a source each:
// openai_api's key_file, or each of its key_files with the models they share.
func (cfg *egressConfig) openaiAPIKeys() []*officialAPISource {
	base := cfg.OpenAIAPI
	if base == nil {
		return nil
	}
	if len(base.KeyFiles) == 0 {
		return []*officialAPISource{base}
	}
	if cfg.openaiKeys == nil {
		for _, file := range base.KeyFiles {
			cfg.openaiKeys = append(cfg.openaiKeys, &officialAPISource{LocalURL: base.LocalURL, KeyFile: file, Models: base.Models, platform: &openaiAPI, transport: base.transport, multi: len(base.KeyFiles) > 1})
		}
	}
	return cfg.openaiKeys
}

// distinctOpenAIAPIKeys refuses key files holding the same key, which Hive
// would hold as one.
func (cfg *egressConfig) distinctOpenAIAPIKeys() error {
	seen := map[string]string{}
	for _, source := range cfg.openaiAPIKeys() {
		key, err := source.key()
		if err != nil {
			return err
		}
		if other, ok := seen[fingerprint(key)]; ok {
			return fail(openaiAPI.code, source.KeyFile+" holds the same key as "+other)
		}
		seen[fingerprint(key)] = source.KeyFile
	}
	return nil
}

// validate checks the source's settings and, with readKey, that its key
// file holds a key.
func (s *officialAPISource) validate(readKey bool) error {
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
	if !readKey {
		return nil
	}
	_, err := s.key()
	return err
}

func (s *officialAPISource) message(out io.Writer, state, message string) {
	if s.lastState != state {
		attrs := []any{"platform", s.spec().name, "state", state}
		if s.multi {
			attrs = append(attrs, "key_file", s.KeyFile)
		}
		notify(out, supplyStateLevel(state), "sync", message, attrs...)
		s.lastState = state
	}
}

// reportOpenAIAPI reports a synchronization failure of the OpenAI API keys
// under each of them.
func (cfg *egressConfig) reportOpenAIAPI(out io.Writer, state, message string) {
	for _, source := range cfg.openaiAPIKeys() {
		source.message(out, state, message)
	}
}

func (cfg *egressConfig) synchronizeOpenAIAPI(ctx context.Context, state localState, lease string, out io.Writer, force bool) error {
	keys := cfg.openaiAPIKeys()
	if len(keys) == 1 {
		return keys[0].synchronize(ctx, state, lease, out, force, cfg.InboxKeyID)
	}
	return cfg.synchronizeOpenAIAPIKeys(ctx, state, lease, out, force, keys)
}

// synchronizeOpenAIAPIKeys registers and reports each of several OpenAI API
// keys. A Hive that takes one key from a Provider would hold only the last
// registered, each replacing the one before: so until Hive says how many it
// takes (hiveKeys), keys are offered one at a time, the next only when Hive
// refused the one before; and on a Hive that takes one, only the first
// readable key, even in a cycle where offering it failed. Hive
// refuses a key past the most it holds for one Provider, across their Bees;
// such a key is offered again a minute later. A key's failure is reported
// under that key alone and does not keep the others from synchronizing; only
// a failure that stops the source is returned.
func (cfg *egressConfig) synchronizeOpenAIAPIKeys(ctx context.Context, state localState, lease string, out io.Writer, force bool, keys []*officialAPISource) error {
	takes := 0
	for _, source := range keys {
		if source.registeredLease == lease && source.hiveKeys > 0 {
			takes = source.hiveKeys
			break
		}
	}
	// held is the file each key now read first appears in.
	prints := make([]string, len(keys))
	held := map[string]string{}
	for i, source := range keys {
		if key, err := source.key(); err == nil {
			prints[i] = fingerprint(key)
			if _, ok := held[prints[i]]; !ok {
				held[prints[i]] = source.KeyFile
			}
		}
	}
	offered := 0
	for i, source := range keys {
		if _, kept := held[source.registeredKey]; kept && prints[i] != source.registeredKey {
			// The key this file held is now another file's, whether this
			// file is gone or holds another key: that file supplies it,
			// so it is not withdrawn.
			source.registeredKey = ""
		}
		if _, kept := held[source.retired]; kept {
			source.retired = ""
		}
		source.retryWithdrawal(ctx, state, lease)
		if print := prints[i]; print != "" {
			if other := held[print]; other != source.KeyFile {
				// A file now holding another file's key no longer
				// holds the key it had: withdraw that one at once,
				// unless another file still holds it.
				if _, kept := held[source.registeredKey]; source.registeredKey != "" && source.registeredKey != print && !kept {
					source.withdraw(ctx, state, lease)
				}
				source.message(out, "duplicate_key", source.keyName()+" holds the same key as "+other+"; it is supplied once")
				continue
			}
			switch {
			case offered > 0 && takes == 0:
				// A key offered this cycle registered without saying
				// how many keys Hive takes: offer no more until it does.
				continue
			case offered > 0 && takes == 1:
				source.message(out, "unsupported", "this Hive takes one OpenAI API key from a Provider; "+source.keyName()+" is not supplied")
				continue
			case time.Now().Before(source.refusedUntil) && !force:
				continue
			}
			offered++
		}
		_, err := source.sync(ctx, state, lease, out, force, cfg.InboxKeyID)
		if takes == 0 && source.registeredLease == lease {
			takes = source.hiveKeys
		}
		var failure *apiFailure
		switch {
		case err == nil:
		case errors.As(err, &failure) && failure.Code == "too_many_official_api_keys":
			// Only a Hive that holds several keys refuses one as too many.
			takes = max(takes, 2)
			source.refusedUntil = time.Now().Add(time.Minute)
			source.message(out, "too_many_keys", "Hive holds the most OpenAI API keys one Provider may supply; "+source.keyName()+" is not supplied")
		case errors.Is(err, errInboxIdentity) || errors.As(err, &failure) && (failure.Status == 401 || failure.Status == 403):
			// These stop every key's synchronization.
			return err
		case ctx.Err() != nil:
			// The connection ended or the Bee is stopping: no key's
			// synchronization is in doubt.
			return err
		default:
			source.message(out, "sync_unconfirmed", source.keyName()+" synchronization unconfirmed; retrying; Hive will stop dispatching it when its synchronization deadline is reached: "+err.Error())
		}
		if takes == 0 && err != nil && prints[i] != "" {
			// Hive refused this key before saying how many it takes, so
			// it holds none of these keys for this lease that the next
			// could replace: the next readable key is offered instead.
			offered--
		}
	}
	return nil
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

func (cfg *egressConfig) synchronizeKimiCoding(ctx context.Context, state localState, lease string, out io.Writer, force bool) error {
	return cfg.KimiCoding.synchronize(ctx, state, lease, out, force, cfg.InboxKeyID)
}

func (cfg *egressConfig) synchronizeKimiAPI(ctx context.Context, state localState, lease string, out io.Writer, force bool) error {
	return cfg.KimiAPI.synchronize(ctx, state, lease, out, force, cfg.InboxKeyID)
}

func (cfg *egressConfig) synchronizeDeepSeekAPI(ctx context.Context, state localState, lease string, out io.Writer, force bool) error {
	return cfg.DeepSeekAPI.synchronize(ctx, state, lease, out, force, cfg.InboxKeyID)
}

func (s *officialAPISource) synchronize(ctx context.Context, state localState, lease string, out io.Writer, force bool, inboxKeyID string) error {
	_, err := s.sync(ctx, state, lease, out, force, inboxKeyID)
	return err
}

// withdraw reports the key last registered without models, so Hive stops
// sending it work at once, and forgets it. A report Hive does not take is
// sent again in later cycles (retryWithdrawal), whatever this file registers
// meanwhile.
func (s *officialAPISource) withdraw(ctx context.Context, state localState, lease string) {
	s.retired, s.retiredAt, s.registeredKey = s.registeredKey, time.Now(), ""
	s.retryWithdrawal(ctx, state, lease)
}

// retiredKeyDeadline is how long a retired key's withdrawal is retried: past
// it Hive no longer dispatches the key anyway, its reports having stopped.
const retiredKeyDeadline = 45 * time.Second

// retryWithdrawal reports the retired key without models again, until Hive
// takes the report or the key's synchronization deadline has passed.
func (s *officialAPISource) retryWithdrawal(ctx context.Context, state localState, lease string) {
	if s.retired == "" {
		return
	}
	if time.Since(s.retiredAt) > retiredKeyDeadline || callState(ctx, httpClient(), state, s.spec().statusPath, "POST", beewire.OfficialAPIStatus{Lease: lease, KeyFingerprint: s.retired, Models: []string{}}, nil) == nil {
		s.retired = ""
	}
}

// sync is synchronize, also reporting whether the key is supplied: its file
// holds a key, which Hive took on this lease.
func (s *officialAPISource) sync(ctx context.Context, state localState, lease string, out io.Writer, force bool, inboxKeyID string) (supplied bool, err error) {
	print := ""
	defer func() {
		if ctx.Err() != nil {
			return
		}
		problem := submissionProblemOf(err)
		var failure *apiFailure
		if supplied || errors.As(err, &failure) && failure.Code == "too_many_official_api_keys" {
			// Hive took the key, or will not hold another: neither is a key
			// that could not be handed over.
			problem = nil
		}
		runStatusFrom(ctx).setSubmission(submissionKey(s.spec().name, s.KeyFile), print, problem, controlEvent{Name: "api_keys", Data: map[string]string{"submission": s.spec().name}})
	}()
	p := s.spec()
	if !s.multi {
		// Several keys' withdrawals are retried by their loop, which
		// knows the keys the other files hold.
		s.retryWithdrawal(ctx, state, lease)
	}
	key, err := s.key()
	if err != nil {
		// Expire supply immediately when the local file is removed, rather than
		// waiting for the source lease to time out.
		if s.registeredKey != "" {
			s.withdraw(ctx, state, lease)
		}
		what := p.label + " key file"
		if s.multi {
			what = s.keyName()
		}
		s.message(out, "source_unavailable", what+" unavailable; supply paused")
		return false, nil
	}
	print = fingerprint(key)
	// Re-seal periodically as well as on rotation, so TEE inbox rotation does
	// not leave a long-lived static key bound to an obsolete recipient.
	if !(force || s.registeredLease != lease || s.registeredKey != print || time.Since(s.reportedAt) >= 10*time.Second) {
		return true, nil
	}
	// An OpenAI API key replaced in its file stops taking work at once:
	// Hive holds a Provider's OpenAI keys side by side, so it keeps the old
	// key beside the new one rather than replacing it, as it does other keys.
	if p == &openaiAPI && s.registeredKey != "" && s.registeredKey != print {
		s.withdraw(ctx, state, lease)
	}
	inbox, err := fetchInboxKey(ctx, state, inboxKeyID)
	if err != nil {
		return false, err
	}
	envelope, err := tee.EncryptCredential(inbox, beewire.ProviderID(state.Identity.ID), p.secret(key))
	if err != nil {
		return false, errInboxIdentity
	}
	registration := beewire.CredentialRegistration{Lease: lease, Envelope: envelope}
	p.register(&registration, &beewire.OfficialAPIKey{KeyFingerprint: print, Project: s.Project})
	// A Hive that holds several OpenAI API keys for a Provider says how many;
	// one that uses a plan key's quota says it takes one.
	var registered struct {
		MaxKeys  int  `json:"max_keys"`
		KeyQuota bool `json:"key_quota"`
	}
	if err = callState(ctx, httpClient(), state, "/api/bee/credentials", "POST", registration, &registered); err != nil {
		return false, err
	}
	s.registeredLease, s.registeredKey, s.hiveKeys = lease, print, max(registered.MaxKeys, 1)
	models, failure := s.listModels(ctx, key, force)
	report := beewire.OfficialAPIStatus{Lease: lease, KeyFingerprint: print, Models: models}
	report.Ready = report.Models != nil
	if report.Models == nil {
		report.Models = []string{}
	}
	if registered.KeyQuota && p.quota != nil {
		report.Quota = s.quota.last(p, print, func(ctx context.Context) (*keyUsage, error) {
			origin := p.origin
			if s.LocalURL != "" {
				origin = s.LocalURL
			}
			client := &http.Client{Transport: s.transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			return p.quota(ctx, client, origin, key)
		})
	}
	if err = callState(ctx, httpClient(), state, p.statusPath, "POST", report, nil); err != nil {
		return true, err
	}
	s.reportedAt = time.Now()
	if report.Ready {
		s.message(out, "ready", s.keyName()+" synchronized")
	} else {
		subject := p.label
		if s.multi {
			subject = s.keyName() + ":"
		}
		s.message(out, "source_unavailable", subject+" model access unavailable ("+failure+"); supply paused")
	}
	return true, nil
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
			if s.everyModel {
				if beewire.ValidModelIDs([]string{id}) && !slices.Contains(found, id) {
					found = append(found, id)
				}
				continue
			}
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
