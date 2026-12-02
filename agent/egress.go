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
	"path/filepath"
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
	"github.com/tokhive/bee/workspace"
	"github.com/tokhive/tee/tee"
	"github.com/tokhive/tee/tunnel"
)

type egressConfig struct {
	desktop                 *DesktopRuntime
	desktopAction           func(context.Context, localState, string, io.Writer) (<-chan error, func())
	synchronized            *desktopSynchronizationReceipt
	ConnectProxy            string             `json:"connect_proxy,omitempty"`
	Targets                 []string           `json:"targets"`
	InboxKeyID              string             `json:"inbox_key_id"`
	Credential              tee.Secret         `json:"credential"`
	Codex                   *codexSource       `json:"codex,omitempty"`
	Claude                  *claudeSource      `json:"claude,omitempty"`
	OpenAIAPI               *openaiAPISource   `json:"openai_api,omitempty"`
	ClaudeAPI               *officialAPISource `json:"claude_api,omitempty"`
	Reseller                *resellerSource    `json:"reseller,omitempty"`
	Capabilities            *capabilitySource  `json:"capabilities,omitempty"`
	Workspace               *workspaceSettings `json:"workspace,omitempty"`
	workspaceOnce           sync.Once
	workspaceMgr            *workspace.Manager
	workspaceErr            error
	workspaceLive           atomic.Pointer[workspace.Manager]
	sessionMu               sync.Mutex
	session                 *relay.Session
	sessionGen              uint64
	capabilitySequence      int64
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
	// capabilityWanted and claudeCapabilityWanted are Hive asking for a
	// capability report now.
	capabilityWanted       atomic.Bool
	claudeCapabilityWanted atomic.Bool
	pacer                  syncPacer
	failures               *egressFailures
}

// useStateDirectory points the sources at a Bee-owned directory for the small
// runtime state that must outlive the process. Only the capability cooldown
// needs it today, and only on Claude, whose quota endpoint is the one that
// answers a refusal without naming a time to come back.
func (cfg *egressConfig) useStateDirectory(directory string) {
	if cfg == nil || cfg.Claude == nil || directory == "" {
		return
	}
	cfg.Claude.capabilities.cooldown = cooldownStore{path: filepath.Join(directory, "capability-cooldown.json")}
}

var errInboxIdentity = errors.New("TEE inbox public key does not match the independently pinned identity; credentials were not submitted")
var errCodexAuthorization = errors.New("Codex authorization unavailable")

// platformTargets is the upstream address each official account source needs
// in targets. A platform configured without it registers its account with
// Hive and then refuses every connection Hive sends for it.
var platformTargets = []struct{ field, target string }{
	{"codex", "chatgpt.com:443"},
	{"claude", "api.anthropic.com:443"},
}

// officialAPIs lists the official Platform keys this Bee contributes.
func (cfg *egressConfig) officialAPIs() []*officialAPISource {
	sources := []*officialAPISource{}
	for _, source := range []*officialAPISource{cfg.OpenAIAPI, cfg.ClaudeAPI} {
		if source != nil {
			sources = append(sources, source)
		}
	}
	return sources
}

func readEgress(ctx context.Context, path string) (*egressConfig, error) {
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
	cfg, err := decodeEgress(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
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
	if len(cfg.Targets) == 0 {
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
	if cfg.dynamicAuthorization() {
		if cfg.Credential != (tee.Secret{}) {
			return fail("BEE-CONFIG-STATIC-MIXED", "")
		}
		// The live synchronizer reads the source so re-login can recover without restarting Bee.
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
	for _, source := range cfg.officialAPIs() {
		if err := source.validate(); err != nil {
			return err
		}
	}
	if cfg.Reseller != nil {
		if err := cfg.Reseller.validate(); err != nil {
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
			configured := platform.field == "codex" && cfg.Codex != nil || platform.field == "claude" && cfg.Claude != nil
			if configured && !slices.Contains(cfg.Targets, platform.target) {
				return failf("BEE-CONFIG-TARGET-MISSING", "%q is configured but targets lacks %s", platform.field, platform.target)
			}
		}
		if cfg.Reseller != nil {
			if target := resellerEndpoints[cfg.Reseller.Reseller].target; !slices.Contains(cfg.Targets, target) {
				return failf("BEE-CONFIG-TARGET-MISSING", "%q is configured but targets lacks %s", "reseller", target)
			}
		}
	}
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
		if cfg.Codex != nil {
			cfg.Codex.transport = official
		}
		if cfg.Capabilities != nil {
			cfg.Capabilities.transport = official
		}
		if cfg.Claude != nil {
			cfg.Claude.transport = official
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
	return cfg.desktopAction != nil || cfg.desktop != nil || cfg.Codex != nil || cfg.Claude != nil || cfg.Reseller != nil || cfg.OpenAIAPI != nil || cfg.ClaudeAPI != nil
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
	cfg.synchronized = nil
	// The previous cycle's response already carried the account version this
	// one has to claim, so the read is only for a cycle that has none.
	observed, known := cfg.pacer.expected()
	cfg.pacer.unsettled()
	if !known {
		if err := callState(ctx, httpClient(), state, "/api/bee/platforms/openai/account", "GET", nil, &observed); err != nil {
			return err
		}
	}
	if sourceErr != nil {
		cfg.authorization = nil
		if force || cfg.lastAccountState != "source_unavailable" || time.Since(cfg.lastRegistration) >= 10*time.Second {
			if err := callState(ctx, httpClient(), state, "/api/bee/platforms/openai/account/source", "PUT", map[string]string{"lease": lease}, nil); err != nil {
				return err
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
		cfg.accountMessage(out, "account_in_use", accountStateLabels["account_in_use"]+"; new OpenAI jobs paused")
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
				return stopErr
			}
			cfg.accountMessage(out, "maintenance_wait", "new OpenAI jobs paused; waiting for official Codex authorization recovery: "+err.Error())
			return nil
		}
		cfg.authorization, cfg.maintenanceTask = &credential, task
		slog.Info("openai maintenance task completed", "module", "maintenance", "task", task.ID)
		if err = cfg.register(ctx, state, lease); err != nil {
			var failure *apiFailure
			if errors.Is(err, errCodexExpired) || errors.As(err, &failure) && failure.Code == "invalid_codex_authorization" {
				cfg.authorization = nil
				if stopErr := callState(ctx, httpClient(), state, "/api/bee/platforms/openai/account/source", "PUT", map[string]string{"lease": lease}, nil); stopErr != nil {
					return stopErr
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
			return err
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
	auth := credential.metadata()
	cfg.synchronized = &desktopSynchronizationReceipt{lease: lease, generation: cfg.accountGeneration, fingerprint: auth.AccountFingerprint, revision: auth.CredentialRevision}
	return nil
}

func (cfg *egressConfig) capabilityInterval() time.Duration {
	if cfg.Capabilities.LocalURL != "" {
		// Explicit loopback fixtures retain a short cycle for lifecycle tests.
		return 10 * time.Second
	}
	return beewire.CapabilityUsageInterval
}

// control acts on a control stream Hive opened. A platform this Bee does not
// observe is ignored.
func (cfg *egressConfig) control(control beewire.Control) {
	if control.Control != beewire.ControlCapabilities {
		egressDebug("control stream ignored: unknown control %q", control.Control)
		return
	}
	slog.Info("capability report requested by Hive", "module", "sync", "platform", control.Platform)
	switch {
	case control.Platform == "openai" && cfg.Capabilities != nil:
		cfg.capabilityWanted.Store(true)
	case control.Platform == "claude" && cfg.Claude != nil:
		cfg.claudeCapabilityWanted.Store(true)
	}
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

// workspaceSettings is the Provider's consent to host buyer sandboxes. It is
// absent by default: a Bee that never asks to host one is never sent one, and
// its connection does not advertise the capability.
type workspaceSettings struct {
	// Runtime is "gvisor" (one OCI container per session, rootless, the
	// supported path) or "process" (no isolation, development only).
	Runtime string `json:"runtime"`
	// Environment is the absolute path of an unpacked root filesystem that
	// every session runs from, read-only. The Provider builds it once with
	// docker, podman or buildah and exports it; nothing here installs or runs
	// Docker itself.
	Environment string `json:"environment,omitempty"`
	// Runsc is the gVisor binary; empty means "runsc" from PATH.
	Runsc string `json:"runsc,omitempty"`
	// Cgroups enforces each sandbox's memory, CPU and process ceilings through
	// the host's cgroups; it needs a cgroup tree delegated to the Bee and is
	// required for gvisor sessions.
	Cgroups bool `json:"cgroups,omitempty"`
	// Command is the default terminal command when Hive names none.
	Command []string `json:"command,omitempty"`
	// Harnesses are the official agent harnesses this Bee offers. A harness
	// sandbox has no network; its model traffic crosses the tunnel through the
	// inference bridge.
	Harnesses []string `json:"harnesses,omitempty"`
	// InferenceBridge is the static binary mounted into harness sandboxes.
	InferenceBridge string `json:"inference_bridge,omitempty"`
	// MemoryMB is the default memory ceiling for one sandbox.
	MemoryMB int `json:"memory_mb,omitempty"`
	// CPU is the vCPU ceiling this Provider rents out. Zero means the host's
	// CPU count; a higher value is capped to it.
	CPU float64 `json:"cpu,omitempty"`
	// TTLSeconds bounds one sandbox, including a Hive that stopped talking.
	TTLSeconds int `json:"ttl_seconds,omitempty"`
	// VolumeMB bounds one sandbox's writable volume; zero means 2048.
	VolumeMB int `json:"volume_mb,omitempty"`
	// AllowNetwork is refused: v1 sandboxes have no outbound network.
	AllowNetwork bool `json:"allow_network,omitempty"`
	// MaxSessions is how many sandboxes may run at once.
	MaxSessions int `json:"max_sessions,omitempty"`
}

// workspaces builds the sandbox manager on first use. The root is kept out of
// the egress schema so an older Bee that only reads that file still loads.
func (cfg *egressConfig) workspaces() (*workspace.Manager, error) {
	cfg.workspaceOnce.Do(func() {
		if cfg.Workspace == nil {
			cfg.workspaceErr = errors.New("workspace hosting is not configured")
			return
		}
		root := os.Getenv("BEE_WORKSPACE_ROOT")
		if root == "" {
			directory, err := os.UserConfigDir()
			if err != nil {
				cfg.workspaceErr = err
				return
			}
			root = filepath.Join(directory, "tokhive", "workspaces")
		}
		cfg.workspaceMgr, cfg.workspaceErr = workspace.New(workspace.Config{
			Runtime:         cfg.Workspace.Runtime,
			Environment:     cfg.Workspace.Environment,
			Runsc:           cfg.Workspace.Runsc,
			Cgroups:         cfg.Workspace.Cgroups,
			Command:         cfg.Workspace.Command,
			Harnesses:       cfg.Workspace.Harnesses,
			InferenceBridge: cfg.Workspace.InferenceBridge,
			MemoryMB:        cfg.Workspace.MemoryMB,
			CPU:             cfg.Workspace.CPU,
			TTLSeconds:      cfg.Workspace.TTLSeconds,
			VolumeMB:        cfg.Workspace.VolumeMB,
			AllowNetwork:    cfg.Workspace.AllowNetwork,
			MaxSessions:     cfg.Workspace.MaxSessions,
		}, root)
		if cfg.workspaceErr == nil {
			cfg.workspaceMgr.SetExitNotifier(cfg.reportWorkspaceExit)
			cfg.workspaceMgr.SetInferenceDialer(cfg.dialWorkspaceInference)
			cfg.workspaceLive.Store(cfg.workspaceMgr)
		}
	})
	return cfg.workspaceMgr, cfg.workspaceErr
}

// workspaceLimits is what Hive may schedule against. An unset ceiling means the
// Manager's default of one sandbox.
func (cfg *egressConfig) workspaceLimits() beewire.WorkspaceLimits {
	limits := beewire.WorkspaceLimits{MaxSessions: 1}
	if cfg != nil && cfg.Workspace != nil {
		if cfg.Workspace.MaxSessions > 0 {
			limits.MaxSessions = cfg.Workspace.MaxSessions
		}
		limits.Harnesses = append([]string(nil), cfg.Workspace.Harnesses...)
		limits.Inference = cfg.Workspace.InferenceBridge != ""
	}
	return limits
}

// dialWorkspaceInference opens the stream a harness sandbox's model requests
// travel on. Hive authenticates the Provider from the tunnel and the workspace
// from the stream's open metadata, so the sandbox never holds a buyer key.
func (cfg *egressConfig) dialWorkspaceInference(id string) (io.ReadWriteCloser, error) {
	cfg.sessionMu.Lock()
	session := cfg.session
	cfg.sessionMu.Unlock()
	if session == nil || session.Context.Err() != nil {
		return nil, errors.New("workspace inference: the tunnel to Hive is offline")
	}
	return session.Mux.Dial(beewire.WorkspaceInferenceMetadata(id))
}

// reportLost sends the sandboxes the previous tunnel could not be told about.
func (cfg *egressConfig) reportLost() {
	mgr := cfg.workspaceLive.Load()
	if mgr == nil {
		return
	}
	for _, id := range mgr.TakeLost() {
		cfg.sendWorkspaceEvent(beewire.WorkspaceEvent{ID: id, State: beewire.WorkspaceLost})
	}
}

// closeWorkspaces destroys every sandbox when the Bee itself is going away.
func (cfg *egressConfig) closeWorkspaces() {
	if mgr := cfg.workspaceLive.Load(); mgr != nil {
		mgr.Close()
	}
}

// reportWorkspaceExit tells Hive that a sandbox ended while nobody was
// attached. It runs in its own goroutine and skips reporting when the tunnel
// is gone; the status query on the next connection covers that case.
func (cfg *egressConfig) reportWorkspaceExit(id string, code int) {
	cfg.sendWorkspaceEvent(beewire.WorkspaceEvent{ID: id, State: beewire.WorkspaceExited, Code: code})
}

// sendWorkspaceEvent opens a Bee-initiated stream carrying one notification.
// The stream carries no payload: the metadata is the message, and Hive closes
// it after reading.
func (cfg *egressConfig) sendWorkspaceEvent(event beewire.WorkspaceEvent) {
	cfg.sessionMu.Lock()
	session := cfg.session
	cfg.sessionMu.Unlock()
	if session == nil || session.Context.Err() != nil {
		return
	}
	metadata, err := json.Marshal(struct {
		WorkspaceEvent beewire.WorkspaceEvent `json:"workspace_event"`
	}{WorkspaceEvent: event})
	if err != nil {
		return
	}
	stream, err := session.Mux.Dial(metadata)
	if err != nil {
		egressDebug("workspace event %s for %s not reported: %v", event.State, event.ID, err)
		return
	}
	_ = stream.Close()
}

func (cfg *egressConfig) start(ctx context.Context, conn *websocket.Conn, out io.Writer) *relay.Session {
	if cfg.failures == nil {
		cfg.failures = newEgressFailures()
	}
	session := relay.New(ctx, conn, tunnel.High, cfg.serveStream(out), relay.Options{MaxStreams: relay.BeeStreams})
	// Online and offline transitions are serialized on sessionMu together with
	// the generation, so a slow disconnect handler cannot arm the destruction
	// deadline after the next connection has already cancelled it.
	cfg.sessionMu.Lock()
	cfg.session = session
	cfg.sessionGen++
	generation := cfg.sessionGen
	if mgr := cfg.workspaceLive.Load(); mgr != nil {
		mgr.Connected()
	}
	cfg.sessionMu.Unlock()
	go cfg.reportLost()
	go func() {
		<-session.Context.Done()
		cfg.sessionMu.Lock()
		if cfg.session != session || cfg.sessionGen != generation {
			cfg.sessionMu.Unlock()
			return
		}
		cfg.session = nil
		if mgr := cfg.workspaceLive.Load(); mgr != nil {
			mgr.Disconnected(workspace.DisconnectGrace)
		}
		cfg.sessionMu.Unlock()
	}()
	return session
}

// serveStream bridges one stream Hive opened to its upstream target.
func (cfg *egressConfig) serveStream(out io.Writer) func(context.Context, *tunnel.Stream, []byte) {
	return func(live context.Context, stream *tunnel.Stream, metadata []byte) {
		var open struct {
			Host string `json:"host"`
			beewire.Control
			Workspace *beewire.WorkspaceSpec `json:"workspace,omitempty"`
		}
		if len(metadata) > 1024 || json.Unmarshal(metadata, &open) != nil {
			egressDebug("stream rejected: unreadable open metadata (%d bytes)", len(metadata))
			cfg.failures.report(out, failf("BEE-EGRESS-METADATA", "%d bytes", len(metadata)), "")
			return
		}
		if open.Control.Control != "" {
			cfg.control(open.Control)
			return
		}
		if open.Workspace != nil {
			manager, err := cfg.workspaces()
			if err != nil {
				egressDebug("workspace stream rejected: %v", err)
				cfg.failures.report(out, failf("BEE-WORKSPACE-CONFIG", "%v", err), "")
				return
			}
			manager.Serve(live, stream, *open.Workspace)
			return
		}
		egressDebug("stream opened for %q", open.Host)
		allowed := false
		for _, target := range cfg.Targets {
			if open.Host == target {
				allowed = true
				break
			}
		}
		if cfg.desktop != nil {
			allowed = cfg.desktop.allowsTarget(open.Host)
		}
		if !allowed {
			egressDebug("stream rejected: %q is not in the target allowlist %v", open.Host, cfg.Targets)
			cfg.failures.report(out, fail("BEE-EGRESS-NOT-ALLOWED", strconv.Quote(open.Host)), open.Host)
			return
		}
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
