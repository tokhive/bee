package bee

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/tokhive/bee/beewire"
	"github.com/tokhive/bee/logx"
	"github.com/tokhive/bee/relay"
	"github.com/tokhive/tee/tee"
	"github.com/tokhive/tee/tunnel"
)

type egressConfig struct {
	ConnectProxy string `json:"connect_proxy,omitempty"`
	// desktopProxy is set when ConnectProxy came from the desktop app's own
	// network settings rather than from this file.
	desktopProxy bool
	// hiveProxy is set when the desktop app's network settings also send
	// Bee's connections to Hive through that proxy.
	hiveProxy bool
	// keysLater leaves each key file to be read when its source
	// synchronizes, as the desktop app's Bee does (readEgressKeysLater).
	keysLater    bool
	Targets      []string           `json:"targets"`
	InboxKeyID   string             `json:"inbox_key_id"`
	Credential   tee.Secret         `json:"credential"`
	Codex        *codexSource       `json:"codex,omitempty"`
	Claude       *claudeSource      `json:"claude,omitempty"`
	Antigravity  *antigravitySource `json:"antigravity,omitempty"`
	OpenAIAPI    *openaiAPISource   `json:"openai_api,omitempty"`
	ClaudeAPI    *officialAPISource `json:"claude_api,omitempty"`
	GeminiAPI    *officialAPISource `json:"gemini_api,omitempty"`
	VertexAPI    *officialAPISource `json:"vertex_api,omitempty"`
	ZhipuAPI     *officialAPISource `json:"zhipu_api,omitempty"`
	ZhipuCoding  *officialAPISource `json:"zhipu_coding,omitempty"`
	KimiCoding   *officialAPISource `json:"kimi_coding,omitempty"`
	KimiAPI      *officialAPISource `json:"kimi_api,omitempty"`
	DeepSeekAPI  *officialAPISource `json:"deepseek_api,omitempty"`
	Reseller     *resellerSource    `json:"reseller,omitempty"`
	Capabilities *capabilitySource  `json:"capabilities,omitempty"`
	Residential  *residentialConfig `json:"residential,omitempty"`
	residential  *residential
	// review runs Agent mode review tasks. A Bee that serves the control
	// interface makes it before it serves it; connect makes it otherwise.
	review *reviewWorker
	// synchronizeOverride replaces the platform workers in connection tests.
	synchronizeOverride     func(context.Context, localState, string, io.Writer) (<-chan error, func())
	accountGeneration       int64
	authorization           *codexCredential
	lastRegistration        time.Time
	lastAccountState        string
	maintenanceTask         *beewire.MaintenanceTask
	lastCapabilitySync      time.Time
	lastCapabilityAttempt   time.Time
	capabilityRevision      string
	metadataReportedAt      time.Time
	metadataGeneration      int64
	metadataLease           string
	metadataModels          []string
	capabilityReportPending bool
	// announceReady is a capability recovery whose readiness line waits for
	// Hive to accept the report.
	announceReady bool
	// capabilityWanted, claudeCapabilityWanted and antigravityCapabilityWanted
	// are Hive asking for a capability report now.
	capabilityWanted            atomic.Bool
	claudeCapabilityWanted      atomic.Bool
	antigravityCapabilityWanted atomic.Bool
	pacer                       syncPacer
	failures                    *egressFailures
	// openaiKeys are the sources of openai_api's key_files (openaiAPIKeys).
	openaiKeys []*officialAPISource
	// sourceSet holds the account sources, which can change while connected.
	sourcesOnce sync.Once
	sourceSet   *sourceSet
	// liveSources keeps the tunnel and synchronization running with no
	// account source, so one can be added while connected.
	liveSources bool
	// streams counts the streams bridged to each upstream right now, so an
	// account can be removed once its work has finished. active counts all
	// bridged streams, including residential ones, for graceful drain.
	streamsMu sync.Mutex
	streams   map[string]int
	active    int
	// status tells the stream handler whether the Bee is draining.
	status *runStatus
}

// setDrainStatus points the egress handler at the run's drain state.
func (cfg *egressConfig) setDrainStatus(status *runStatus) {
	if cfg != nil {
		cfg.status = status
	}
}

func (cfg *egressConfig) drainController() *drainController {
	if cfg == nil || cfg.status == nil {
		return nil
	}
	return cfg.status.drainController()
}

// admitStream checks the drain state and registers one active stream under the
// drain controller's admission gate, so a drain cannot finish in the gap.
func (cfg *egressConfig) admitStream(host string) (func(), bool) {
	dc := cfg.drainController()
	if dc == nil {
		return cfg.beginStream(host), true
	}
	dc.mu.Lock()
	defer dc.mu.Unlock()
	if dc.draining || dc.stopping {
		return nil, false
	}
	return cfg.beginStream(host), true
}

// admitLeaseStream registers a residential stream on an already signed lease.
// While draining, only leases this Bee had already admitted before the drain
// began are in-flight work: a lease first seen after draining started would
// extend shutdown indefinitely.
func (cfg *egressConfig) admitLeaseStream(token string) (func(), bool) {
	dc := cfg.drainController()
	if dc == nil {
		return cfg.beginStream(""), true
	}
	dc.mu.Lock()
	defer dc.mu.Unlock()
	if dc.stopping {
		return nil, false
	}
	if dc.draining && !cfg.residential.admittedLease(token) {
		return nil, false
	}
	return cfg.beginStream(""), true
}

// beginStream counts one active stream; host, when set, is also counted for
// account removal waits.
func (cfg *egressConfig) beginStream(host string) func() {
	cfg.streamsMu.Lock()
	if cfg.streams == nil {
		cfg.streams = map[string]int{}
	}
	if host != "" {
		cfg.streams[host]++
	}
	cfg.active++
	cfg.streamsMu.Unlock()
	return func() {
		cfg.streamsMu.Lock()
		if host != "" {
			cfg.streams[host]--
			if cfg.streams[host] == 0 {
				delete(cfg.streams, host)
			}
		}
		if cfg.active > 0 {
			cfg.active--
		}
		cfg.streamsMu.Unlock()
	}
}

func (cfg *egressConfig) streamOpened(host string) func() {
	return cfg.beginStream(host)
}

// activeStreamCount is how many streams are bridged right now across every
// upstream, including residential egress.
func (cfg *egressConfig) activeStreamCount() int {
	cfg.streamsMu.Lock()
	defer cfg.streamsMu.Unlock()
	return cfg.active
}

// activeStreams is how many streams are bridged to host now.
func (cfg *egressConfig) activeStreams(host string) int {
	cfg.streamsMu.Lock()
	defer cfg.streamsMu.Unlock()
	return cfg.streams[host]
}

// useStateDirectory points the sources at a Bee-owned directory for what must
// outlive the process: the capability cooldown of the platforms whose quota
// endpoint may refuse a query without naming a time to come back, and the
// Antigravity sign-in, which is Bee's own to keep.
func (cfg *egressConfig) useStateDirectory(directory string) {
	if cfg == nil || directory == "" {
		return
	}
	cooldown := cooldownStoreIn(directory)
	if cfg.Claude != nil {
		cfg.Claude.capabilities.cooldown = cooldown
	}
	if cfg.Antigravity != nil {
		cfg.Antigravity.directory = directory
		cfg.Antigravity.capabilities.cooldown = cooldown
	}
}

var errInboxIdentity = errors.New("TEE inbox public key does not match the independently pinned identity; credentials were not submitted")
var errCodexAuthorization = errors.New("Codex authorization unavailable")

// platformTargets is the upstream address each official account source needs
// in targets. A platform configured without it registers its account with
// Hive and then refuses every connection Hive sends for it. A source served
// from more than one address is listed once for each: Hive sends an
// Antigravity account's requests to the address of its plan.
var platformTargets = []struct{ field, target string }{
	{"codex", "chatgpt.com:443"},
	{"claude", "api.anthropic.com:443"},
	{"antigravity", beewire.AntigravityHost},
	{"antigravity", beewire.AntigravityDailyHost},
}

// configures reports whether the configuration has the account source the
// egress file calls field.
func (cfg *egressConfig) configures(field string) bool {
	switch field {
	case "codex":
		return cfg.Codex != nil
	case "claude":
		return cfg.Claude != nil
	case "antigravity":
		return cfg.Antigravity != nil
	}
	return false
}

// officialAPIs lists the official Platform keys this Bee contributes, each of
// several OpenAI API keys on its own.
func (cfg *egressConfig) officialAPIs() []*officialAPISource {
	sources := cfg.openaiAPIKeys()
	for _, source := range []*officialAPISource{cfg.ClaudeAPI, cfg.GeminiAPI, cfg.VertexAPI, cfg.ZhipuAPI, cfg.ZhipuCoding, cfg.KimiCoding, cfg.KimiAPI, cfg.DeepSeekAPI} {
		if source != nil {
			sources = append(sources, source)
		}
	}
	return sources
}

// keyUpstreams is the targets the official API keys and the reseller supply
// need, which outlive any subscription account sharing one of them.
func (cfg *egressConfig) keyUpstreams() []string {
	var targets []string
	for _, source := range cfg.officialAPIs() {
		targets = append(targets, source.spec().target)
	}
	if cfg.Reseller != nil {
		targets = append(targets, resellerEndpoints[cfg.Reseller.Reseller].target)
	}
	return targets
}

func readEgress(ctx context.Context, path string) (*egressConfig, error) {
	cfg, err := readEgressShape(path)
	if err != nil {
		return nil, err
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// readEgressKeysLater is readEgress for the desktop app's Bee: a key file
// is not read until its source synchronizes, so one that cannot be read
// pauses that key alone, which the key list shows with its problem, and
// keeps neither Bee nor the other keys and accounts from running.
func readEgressKeysLater(path string) (*egressConfig, error) {
	cfg, err := readEgressShape(path)
	if err != nil {
		return nil, err
	}
	cfg.keysLater = true
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// readEgressShape reads the egress configuration as private, strict JSON
// without checking what it names, such as whether each key file can be read:
// enough to show the keys and to repair one that cannot.
func readEgressShape(path string) (*egressConfig, error) {
	raw, err := readEgressFile(path)
	if err != nil {
		return nil, err
	}
	cfg, err := decodeEgress(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// readEgressFile is the egress configuration as it is written, once it is
// known to be a private regular file.
func readEgressFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fail("BEE-CONFIG-NOT-FOUND", path)
	case err != nil:
		return nil, failCause("BEE-CONFIG-UNREADABLE", fmt.Errorf("read %s: %w", path, err))
	case !info.Mode().IsRegular():
		return nil, fail("BEE-CONFIG-NOT-REGULAR", path)
	case info.Size() > 65536:
		return nil, fail("BEE-CONFIG-TOO-LARGE", path)
	}
	file, err := openRegularNoFollow(path)
	if err != nil {
		return nil, failCause("BEE-CONFIG-UNREADABLE", fmt.Errorf("read %s: %w", path, err))
	}
	defer file.Close()
	if err := validatePrivateFile(file); err != nil {
		return nil, fail("BEE-CONFIG-PERMISSIONS", err.Error())
	}
	raw, err := io.ReadAll(io.LimitReader(file, 65537))
	if err != nil {
		return nil, failCause("BEE-CONFIG-UNREADABLE", fmt.Errorf("read %s: %w", path, err))
	}
	if len(raw) > 65536 {
		return nil, fail("BEE-CONFIG-TOO-LARGE", path)
	}
	return raw, nil
}

// decodeEgress parses the configuration strictly and says where it is wrong.
func decodeEgress(raw []byte) (*egressConfig, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var cfg egressConfig
	err := decoder.Decode(&cfg)
	var syntax *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	switch {
	case err == nil:
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return nil, fail("BEE-CONFIG-SYNTAX", "file ends before the JSON object is complete")
	case errors.As(err, &syntax):
		// Offset counts the offending byte as read.
		return nil, failf("BEE-CONFIG-SYNTAX", "%s at %s", syntax.Error(), position(raw, syntax.Offset-1))
	case errors.As(err, &typeErr):
		return nil, failf("BEE-CONFIG-FIELD-TYPE", "%q must be %s, not %s, at %s", typeErr.Field, jsonKind(typeErr.Type), typeErr.Value, position(raw, typeErr.Offset))
	default:
		// The decoder reports an unknown field only by name.
		if name, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
			field, _ := strconv.Unquote(name)
			detail := strconv.Quote(field)
			if at := bytes.Index(raw, []byte(name)); at >= 0 {
				detail += " at " + position(raw, int64(at))
			}
			return nil, fail("BEE-CONFIG-UNKNOWN-FIELD", detail)
		}
		return nil, fail("BEE-CONFIG-SYNTAX", err.Error())
	}
	if decoder.Decode(new(any)) != io.EOF {
		return nil, failf("BEE-CONFIG-TRAILING-DATA", "after %s", position(raw, decoder.InputOffset()))
	}
	return &cfg, nil
}

// position turns a byte offset into a 1-based line and column.
func position(raw []byte, offset int64) string {
	if offset < 0 || offset > int64(len(raw)) {
		offset = int64(len(raw))
	}
	before := raw[:offset]
	line := bytes.Count(before, []byte("\n")) + 1
	column := int(offset) - bytes.LastIndexByte(before, '\n')
	return fmt.Sprintf("line %d, column %d", line, column)
}

func jsonKind(t reflect.Type) string {
	switch t.Kind() {
	case reflect.String:
		return "a string"
	case reflect.Bool:
		return "true or false"
	case reflect.Slice, reflect.Array:
		return "a list"
	case reflect.Struct, reflect.Map, reflect.Pointer:
		return "an object"
	default:
		return "a number"
	}
}

func (cfg *egressConfig) validate() error {
	residentialEnabled := cfg.Residential != nil && cfg.Residential.Enabled
	if len(cfg.Targets) == 0 && !residentialEnabled {
		return fail("BEE-CONFIG-NO-TARGETS", "")
	}
	if len(cfg.Targets) > 16 {
		return failf("BEE-CONFIG-TOO-MANY-TARGETS", "%d targets", len(cfg.Targets))
	}
	for _, target := range cfg.Targets {
		host, port, err := net.SplitHostPort(target)
		number, portErr := strconv.Atoi(port)
		if err != nil || host == "" || portErr != nil || number < 1 || number > 65535 {
			return fail("BEE-CONFIG-TARGET-FORMAT", strconv.Quote(target))
		}
	}
	residentialOnly := residentialEnabled && len(cfg.Targets) == 0
	if cfg.dynamicAuthorization() {
		if cfg.Credential != (tee.Secret{}) {
			return fail("BEE-CONFIG-STATIC-MIXED", "")
		}
		// The live synchronizer reads the source so re-login can recover without restarting Bee.
	} else if residentialOnly {
		// A Bee selling only residential egress has no model credential to
		// register. It still authenticates to Hive with its device credential.
	} else if cfg.Credential == (tee.Secret{}) {
		return fail("BEE-CONFIG-NO-SOURCE", "")
	} else if cfg.Credential.Token == "" || cfg.Credential.Validate() != nil {
		return fail("BEE-CONFIG-STATIC-CREDENTIAL", "")
	}
	// A static inbox key pin is optional now that the TEE signs its key: an
	// attested key survives TEE restarts without an operator edit. When one is
	// given it must still be well formed.
	if cfg.InboxKeyID != "" {
		id, err := hex.DecodeString(cfg.InboxKeyID)
		if err != nil || len(id) != 32 {
			return fail("BEE-CONFIG-INBOX-KEY", "")
		}
		cfg.InboxKeyID = hex.EncodeToString(id)
	}
	if cfg.Claude != nil && cfg.Claude.Store != claudeStoreKeychain && cfg.Claude.Store != claudeStoreFile {
		return failf("BEE-CONFIG-CLAUDE-STORE", "store is %q", cfg.Claude.Store)
	}
	if cfg.OpenAIAPI != nil {
		cfg.OpenAIAPI.platform = &openaiAPI
	}
	if cfg.ClaudeAPI != nil {
		cfg.ClaudeAPI.platform = &claudeAPI
	}
	if cfg.GeminiAPI != nil {
		cfg.GeminiAPI.platform = &geminiAPI
	}
	if cfg.VertexAPI != nil {
		cfg.VertexAPI.platform = &vertexAPI
	}
	if cfg.ZhipuAPI != nil {
		cfg.ZhipuAPI.platform = &zhipuAPI
	}
	if cfg.ZhipuCoding != nil {
		cfg.ZhipuCoding.platform = &zhipuCoding
	}
	if cfg.KimiCoding != nil {
		cfg.KimiCoding.platform = &kimiCoding
	}
	if cfg.KimiAPI != nil {
		cfg.KimiAPI.platform = &kimiAPI
	}
	if cfg.DeepSeekAPI != nil {
		cfg.DeepSeekAPI.platform = &deepseekAPI
	}
	for _, source := range []*officialAPISource{cfg.OpenAIAPI, cfg.ClaudeAPI, cfg.GeminiAPI, cfg.VertexAPI, cfg.ZhipuAPI, cfg.ZhipuCoding, cfg.KimiCoding, cfg.KimiAPI, cfg.DeepSeekAPI} {
		if source == nil {
			continue
		}
		if err := source.validateKeyFiles(); err != nil {
			return err
		}
	}
	for _, source := range cfg.officialAPIs() {
		if err := source.validate(!cfg.keysLater); err != nil {
			return err
		}
	}
	// Keys read later are told apart when they synchronize, a duplicate
	// supplied once.
	if !cfg.keysLater {
		if err := cfg.distinctOpenAIAPIKeys(); err != nil {
			return err
		}
	}
	if cfg.Reseller != nil {
		if err := cfg.Reseller.validate(!cfg.keysLater); err != nil {
			return err
		}
	}
	if cfg.Capabilities != nil && cfg.Codex == nil {
		return fail("BEE-CONFIG-CAPABILITIES-SOURCE", "")
	}
	if cfg.Capabilities != nil && !cfg.Capabilities.valid() {
		return fail("BEE-CONFIG-CAPABILITIES-URL", "")
	}
	if !cfg.loopbackTargets() {
		for _, source := range cfg.officialAPIs() {
			p := source.spec()
			if source.LocalURL != "" {
				return fail(p.code, "local_url requires loopback egress targets")
			}
			if !slices.Contains(cfg.Targets, p.target) {
				return fail("BEE-CONFIG-TARGET-MISSING", p.name+" requires "+p.target)
			}
		}
		for _, platform := range platformTargets {
			if cfg.configures(platform.field) && !slices.Contains(cfg.Targets, platform.target) {
				return failf("BEE-CONFIG-TARGET-MISSING", "%q is configured but targets lacks %s", platform.field, platform.target)
			}
		}
		if cfg.Reseller != nil {
			if target := resellerEndpoints[cfg.Reseller.Reseller].target; !slices.Contains(cfg.Targets, target) {
				return failf("BEE-CONFIG-TARGET-MISSING", "%q is configured but targets lacks %s", "reseller", target)
			}
		}
	}
	if residentialEnabled {
		if cfg.Residential.AllowPrivate {
			return fail("BEE-CONFIG-EGRESS-PRIVATE", "")
		}
		plane, err := newResidential(cfg.Residential)
		if err != nil {
			return err
		}
		cfg.residential = plane
	}
	return cfg.applyProxy()
}

// applyProxy checks connect_proxy and points every official source at it.
func (cfg *egressConfig) applyProxy() error {
	if cfg.ConnectProxy != "" {
		address, err := localConnectProxy(cfg.ConnectProxy)
		if err != nil {
			// The value may carry proxy credentials, so it is not echoed.
			return fail("BEE-CONFIG-PROXY", "")
		}
		official := officialTransport(address)
		for _, source := range cfg.officialAPIs() {
			source.transport = official
		}
		// Through the same proxy, as the client those requests name.
		codex := codexCLITransport(address)
		if cfg.Codex != nil {
			cfg.Codex.transport = codex
		}
		if cfg.Capabilities != nil {
			cfg.Capabilities.transport = codex
		}
		if cfg.Claude != nil {
			cfg.Claude.transport = official
		}
		if cfg.Antigravity != nil {
			// Through the same proxy, as the client those requests name.
			cfg.Antigravity.transport = antigravityCLITransport(address)
		}
		if cfg.Reseller != nil {
			cfg.Reseller.transport = official
		}
	}
	return nil
}

// loopbackTargets reports a configuration whose every target is a loopback IP:
// a local acceptance fixture standing in for the official upstreams, which
// therefore cannot be expected among its targets.
func (cfg *egressConfig) loopbackTargets() bool {
	for _, target := range cfg.Targets {
		host, _, _ := net.SplitHostPort(target)
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			return false
		}
	}
	return true
}

func (cfg *egressConfig) dynamicAuthorization() bool {
	return cfg.liveSources || cfg.synchronizeOverride != nil || cfg.Codex != nil || cfg.Claude != nil || cfg.Antigravity != nil || cfg.Reseller != nil || cfg.OpenAIAPI != nil || cfg.ClaudeAPI != nil || cfg.GeminiAPI != nil || cfg.VertexAPI != nil || cfg.ZhipuAPI != nil || cfg.ZhipuCoding != nil || cfg.KimiCoding != nil || cfg.KimiAPI != nil || cfg.DeepSeekAPI != nil
}

func (cfg *egressConfig) accountMessage(out io.Writer, state, message string) {
	if cfg.lastAccountState != state {
		notify(out, supplyStateLevel(state), "sync", message, "platform", "openai", "state", state)
		cfg.lastAccountState = state
	}
}

func (cfg *egressConfig) synchronize(ctx context.Context, state localState, lease string, out io.Writer, force bool) error {
	// The local source is read every cycle whatever the pacer says: it is what
	// notices that the provider logged in again, and waiting out an
	// observation window before looking would make a re-login take as long as
	// the window. Only the Hive round trip below is paced, because that is the
	// part that costs a write transaction.
	credential, sourceErr := cfg.Codex.readForMaintenance(ctx)
	changed := sourceErr == nil && (cfg.authorization == nil || !cfg.authorization.sameAuthorization(credential))
	if !force && sourceErr == nil && !changed && !capabilityRequestDue(&cfg.capabilityWanted, cfg.lastCapabilityAttempt) && cfg.pacer.skip(time.Now()) {
		return nil
	}
	// The previous cycle's response already carried the account version this
	// one has to claim, so the read is only for a cycle that has none.
	observed, known := cfg.pacer.expected()
	cfg.pacer.unsettled()
	if !known {
		if err := callState(ctx, httpClient(), state, "/api/bee/platforms/openai/account", "GET", nil, &observed); err != nil {
			if sourceErr != nil {
				return &unreadSourceError{err}
			}
			return err
		}
	}
	if sourceErr != nil {
		cfg.authorization = nil
		if force || cfg.lastAccountState != "source_unavailable" || time.Since(cfg.lastRegistration) >= 10*time.Second {
			if err := callState(ctx, httpClient(), state, "/api/bee/platforms/openai/account/source", "PUT", map[string]string{"lease": lease}, nil); err != nil {
				return &unreadSourceError{err}
			}
			cfg.lastRegistration = time.Now()
		}
		cfg.accountMessage(out, "source_unavailable", "new OpenAI jobs paused; waiting for official Codex authorization recovery: "+sourceErr.Error())
		return nil
	}
	var result beewire.MaintenanceResponse
	revision := credential.metadata().CredentialRevision
	staleToken := cfg.Capabilities.wantsRefresh(revision, time.Now())
	err := callState(ctx, httpClient(), state, "/api/bee/maintenance", "POST",
		beewire.MaintenanceRequest{Lease: lease, Codex: credential.metadata(), ExpectedGeneration: observed.Generation, ExpectedRevision: observed.CredentialRevision, RefreshRequired: staleToken}, &result)
	if err != nil {
		return err
	}
	if staleToken {
		cfg.Capabilities.askedRefresh(revision, time.Now())
		slog.Info("openai authorization stale; refresh requested", "module", "maintenance")
	}
	if result.Account.Status == "account_in_use" {
		label, _ := accountStateLabel(result.Account)
		cfg.accountMessage(out, "account_in_use", label+"; new OpenAI jobs paused")
		return nil
	}
	if result.Account.Status == "confirmation_required" {
		cfg.accountMessage(out, "confirmation_required", "different OpenAI account detected; new jobs paused; run bee account-status --platform openai and explicitly confirm with bee confirm-account")
		return nil
	}
	if result.Task == nil && result.Account.Status != "ready" {
		cfg.accountMessage(out, "maintenance_wait", "OpenAI authorization maintenance incomplete; new jobs paused")
		return nil
	}
	cfg.accountGeneration = result.Account.Generation
	if result.Task != nil {
		task := result.Task
		if task.ID == "" || task.DeviceID != state.Identity.ID || task.Platform != "openai" || task.AccountGeneration != result.Account.Generation || task.AccountFingerprint != credential.metadata().AccountFingerprint || task.KeyVersion < 1 {
			return errors.New("invalid Hive authorization maintenance task binding")
		}
		slog.Info("openai maintenance task received", "module", "maintenance", "task", task.ID, "key_version", task.KeyVersion)
		credential, err = cfg.Codex.executeMaintenance(ctx, *task)
		if err != nil {
			cfg.authorization = nil
			if stopErr := callState(ctx, httpClient(), state, "/api/bee/platforms/openai/account/source", "PUT", map[string]string{"lease": lease}, nil); stopErr != nil {
				return sourceStopFailed(err, stopErr)
			}
			cfg.accountMessage(out, "maintenance_wait", "new OpenAI jobs paused; waiting for official Codex authorization recovery: "+err.Error())
			return sourceStopped(err)
		}
		cfg.authorization, cfg.maintenanceTask = &credential, task
		slog.Info("openai maintenance task completed", "module", "maintenance", "task", task.ID)
		if err = cfg.register(ctx, state, lease); err != nil {
			var failure *apiFailure
			if errors.Is(err, errCodexExpired) || errors.As(err, &failure) && failure.Code == "invalid_codex_authorization" {
				cfg.authorization = nil
				if stopErr := callState(ctx, httpClient(), state, "/api/bee/platforms/openai/account/source", "PUT", map[string]string{"lease": lease}, nil); stopErr != nil {
					return &unreadSourceError{stopErr}
				}
				cfg.accountMessage(out, "maintenance_wait", "OpenAI authorization expired during synchronization; waiting for a new authorization maintenance task")
				return nil
			}
			return err
		}
	}
	cfg.authorization = &credential
	cfg.lastRegistration = time.Now()
	cfg.accountMessage(out, "ready", "OpenAI authorization synchronized and account confirmed")
	if cfg.Capabilities != nil && cfg.capabilitiesDue(force, changed, credential) {
		cfg.lastCapabilityAttempt = time.Now()
		cfg.capabilityWanted.Store(false)
		cfg.capabilityReportPending = true
		if err := cfg.synchronizeCapabilities(ctx, state, lease, force); err != nil {
			return &submittedError{err}
		}
		if cfg.announceReady {
			cfg.announceReady = false
			go reportReadiness(ctx, state, "openai", out)
		}
	}
	// A cycle that handled a task leaves Hive in a state worth confirming at
	// once, so only a quiet one may idle, and only until the observation needs
	// renewing or the next capability report falls due.
	if result.Task == nil && cfg.authorization != nil && !cfg.capabilityReportPending {
		cfg.pacer.settled(result.Account, time.Now(), cfg.capabilityWorkAt())
	}
	return nil
}

func (cfg *egressConfig) capabilityInterval() time.Duration {
	if cfg.Capabilities.LocalURL != "" {
		// Explicit loopback fixtures retain a short cycle for lifecycle tests.
		return 10 * time.Second
	}
	return beewire.CapabilityUsageInterval
}

// capabilityRequestDue reports whether Hive asked for a report and the last
// attempt is far enough back to make another; until then the request waits.
func capabilityRequestDue(wanted *atomic.Bool, lastAttempt time.Time) bool {
	return wanted != nil && wanted.Load() && time.Since(lastAttempt) >= 10*time.Second
}

func (cfg *egressConfig) capabilitiesDue(force, changed bool, credential codexCredential) bool {
	if force || changed || capabilityRequestDue(&cfg.capabilityWanted, cfg.lastCapabilityAttempt) || !cfg.Capabilities.retryAt.IsZero() && !time.Now().Before(cfg.Capabilities.retryAt) {
		return true
	}
	return time.Since(cfg.lastCapabilityAttempt) >= 10*time.Second && (cfg.capabilityReportPending || cfg.capabilityRevision != credential.metadata().CredentialRevision || time.Since(cfg.lastCapabilitySync) >= cfg.capabilityInterval())
}

// capabilityWorkAt is when this platform next owes a capability report, so the
// pacer never idles past work the cycle would otherwise have picked up. A
// cooldown that expires sooner than the interval is the earlier of the two.
func (cfg *egressConfig) capabilityWorkAt() time.Time {
	if cfg.Capabilities == nil {
		return time.Time{}
	}
	at := cfg.lastCapabilitySync.Add(cfg.capabilityInterval())
	if !cfg.Capabilities.retryAt.IsZero() && cfg.Capabilities.retryAt.Before(at) {
		at = cfg.Capabilities.retryAt
	}
	return at
}

func (cfg *egressConfig) register(ctx context.Context, state localState, lease string) error {
	secret := cfg.Credential
	var codex *beewire.CodexAuthorization
	if cfg.authorization != nil {
		if !time.Now().Before(cfg.authorization.ExpiresAt.Add(-30 * time.Second)) {
			return errCodexExpired
		}
		secret = cfg.authorization.Secret
		metadata := cfg.authorization.metadata()
		codex = &metadata
	}
	// A static credential is sealed to the key its operator pinned. An official
	// Codex source follows the keys Hive rotates in through maintenance tasks,
	// as it always has: the task's key is checked below, and a release still
	// verifies the TEE's signature over it. A leftover pin from an older
	// static setup must not stop that source at the first TEE restart.
	pin := cfg.InboxKeyID
	if cfg.Codex != nil {
		pin = ""
	}
	key, err := fetchInboxKey(ctx, state, pin)
	if err != nil {
		return err
	}
	taskID := ""
	if cfg.Codex != nil {
		if cfg.maintenanceTask == nil || cfg.maintenanceTask.Key.KeyID != key.KeyID {
			return errors.New("TEE inbox public key changed; waiting for a new maintenance task")
		}
		latest, err := cfg.Codex.read(ctx)
		if err != nil || !latest.sameAuthorization(*cfg.authorization) {
			return errSourceChanged
		}
		taskID = cfg.maintenanceTask.ID
	}
	envelope, err := tee.EncryptCredential(key, beewire.ProviderID(state.Identity.ID), secret)
	if err != nil {
		return errInboxIdentity
	}
	var registered struct {
		Generation int64 `json:"account_generation"`
	}
	err = callState(ctx, httpClient(), state, "/api/bee/credentials", "POST",
		struct {
			Lease    string                      `json:"lease"`
			Envelope tee.Envelope                `json:"envelope"`
			Codex    *beewire.CodexAuthorization `json:"codex,omitempty"`
			TaskID   string                      `json:"task_id,omitempty"`
		}{lease, envelope, codex, taskID}, &registered)
	if err == nil {
		cfg.accountGeneration = registered.Generation
		slog.Debug("openai credential registered", "module", "maintenance", "generation", registered.Generation)
	}
	return err
}

// egressDebug reports why a stream was dropped. Every rejection below is silent
// by design — the agent is not party to the session — but that leaves an
// operator with no way to tell a whitelist miss from a dial failure, so this
// prints a date-time stamped line to stderr when BEE_DEBUG is set (or
// HIVE_LOG_LEVEL=debug). Hosts only; never stream contents.
func egressDebug(format string, args ...any) {
	if !egressDebugEnabled() {
		return
	}
	logx.Stamp("[bee-debug]", "egress", format, args...)
}

func egressDebugEnabled() bool { return os.Getenv("BEE_DEBUG") != "" || logx.DebugOn() }

// countingConn tallies bytes each way so a debug run can tell a stalled TLS
// handshake from an upstream that never answered. Counts bytes, never
// contents, and is installed only under BEE_DEBUG: this wraps the buyer's own
// inference stream, and a default run should carry nothing it will not read.
type countingConn struct {
	net.Conn
	read, written atomic.Int64
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err
}

func (c *countingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.written.Add(int64(n))
	return n, err
}

// start serves one connection. hiveKey is EgressPublicKeyHeader from Hive's
// answer to it, the key leases on this connection are verified with.
func (cfg *egressConfig) start(ctx context.Context, conn *websocket.Conn, out io.Writer, identity *beewire.Identity, hiveKey string) *relay.Session {
	if cfg.failures == nil {
		cfg.failures = newEgressFailures()
	}
	if cfg.residential != nil {
		var seller string
		if identity != nil {
			// The device ID is what Hive lists and dials by, so the token must
			// name the same seller or the lease is refused here.
			seller = identity.ID
		} else {
			slog.Warn("residential egress unusable: Bee has no identity", "module", "egress")
		}
		key, err := beewire.ParseEgressPublicKey(hiveKey)
		if err != nil {
			// A Hive that does not sell egress sends no key; leases are then
			// refused rather than trusted unverified.
			key = nil
			slog.Warn("residential egress unusable: Hive sent no lease key on this connection", "module", "egress", "header", beewire.EgressPublicKeyHeader)
		}
		cfg.residential.setConnection(seller, key)
	}
	return relay.New(ctx, conn, tunnel.High, cfg.serveStream(out), relay.Options{MaxStreams: relay.BeeStreams})
}

// serveStream bridges one stream Hive opened to its upstream target.
func (cfg *egressConfig) serveStream(out io.Writer) func(context.Context, *tunnel.Stream, []byte) {
	return func(live context.Context, stream *tunnel.Stream, metadata []byte) {
		var open struct {
			Host  string `json:"host"`
			Lease string `json:"lease,omitempty"`
			// Entry names the Hive endpoint the buyer came in through (a
			// CONNECT proxy or the VLESS listener). The Bee serves both the
			// same way; it is here so an operator can tell which path a
			// refused or stalled stream used.
			Entry string `json:"entry,omitempty"`
			beewire.Control
		}
		if len(metadata) > 4096 || json.Unmarshal(metadata, &open) != nil {
			egressDebug("stream rejected: unreadable open metadata (%d bytes)", len(metadata))
			cfg.failures.report(out, failf("BEE-EGRESS-METADATA", "%d bytes", len(metadata)), "")
			return
		}
		if open.Control.Control != "" {
			cfg.control(open.Control)
			return
		}
		if open.Lease != "" {
			if cfg.residential == nil {
				egressDebug("stream rejected: residential egress is not configured")
				return
			}
			// A stream on a lease this Bee already admitted is in-flight work:
			// it continues while draining and holds the graceful stop open.
			release, ok := cfg.admitLeaseStream(open.Lease)
			if !ok {
				_ = stream.Reset()
				return
			}
			defer release()
			egressDebug("residential stream for %q entered through %q", open.Host, open.Entry)
			cfg.residential.serve(live, stream, open.Host, open.Lease)
			return
		}
		egressDebug("stream opened for %q", open.Host)
		if !cfg.allowed(open.Host) {
			egressDebug("stream rejected: %q is not in the target allowlist %v", open.Host, cfg.Targets)
			cfg.failures.report(out, fail("BEE-EGRESS-NOT-ALLOWED", strconv.Quote(open.Host)), open.Host)
			return
		}
		release, ok := cfg.admitStream(open.Host)
		if !ok {
			egressDebug("stream rejected: the Bee is draining")
			_ = stream.Reset()
			return
		}
		defer release()
		live, timing := startBeeStream(live, open.Host, cfg.ConnectProxy != "")
		upstream, err := cfg.dialEgress(live, open.Host)
		timing.Open(err)
		if err != nil {
			timing.Close(relay.BridgeResult{Direction: "connect", Reason: dialCloseReason(live, err)})
			egressDebug("dial %q failed: %v", open.Host, err)
			if live.Err() == nil {
				cfg.failures.report(out, dialProblem(open.Host, err), open.Host)
			}
			return
		}
		defer upstream.Close()
		var observer relay.BridgeObserver
		if timing != nil {
			observer = timing
		}
		var counter *countingConn
		started := time.Now()
		if egressDebugEnabled() {
			egressDebug("bridging to %q", open.Host)
			counter = &countingConn{Conn: upstream}
			upstream = counter
		}
		result := relay.BridgeObserved(live, stream, upstream, observer)
		timing.Close(result)
		if counter != nil {
			egressDebug("stream to %q closed after %s: sent %d bytes upstream, received %d bytes",
				open.Host, time.Since(started).Round(time.Millisecond), counter.written.Load(), counter.read.Load())
		}
	}
}
