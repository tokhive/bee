// Package workspace runs a buyer's sandbox on a Provider's machine and serves
// its terminal to Hive over one tunnel stream.
//
// Hive is the only authority over a workspace's life: it decides when one
// starts, how long it may live, and when it ends. What the Bee owns is the
// machine-time in between. A buyer who closes the tab makes Hive end the
// workspace, and the Bee destroys the sandbox when Hive says so or when the
// tunnel has been gone for DisconnectGrace.
package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/tokhive/bee/beewire"
)

var (
	// ErrWorkspaceBusy reports a second attach while one is already live. A
	// terminal has one reader; a second would split the stream.
	ErrWorkspaceBusy = errors.New("workspace: already attached")
	// ErrTooMany reports the Provider's configured ceiling on live sandboxes.
	ErrTooMany = errors.New("workspace: too many live sandboxes")
	// ErrStopped reports an attach to a sandbox that is being taken down.
	ErrStopped  = errors.New("workspace: stopped")
	errDetached = errors.New("workspace: detached")
)

// exitedError reports an attach to a sandbox that already ran and ended. It
// carries the exit code so the attach can answer like the original stream did
// instead of starting a second sandbox.
type exitedError struct{ code int }

func (e *exitedError) Error() string {
	return fmt.Sprintf("workspace: sandbox exited with code %d", e.code)
}

// maxBuffered bounds the output held for a buyer who is not attached. Past it
// the oldest bytes are dropped: a build that prints more than this while
// nobody is watching is not worth the Provider's memory.
const maxBuffered = 256 << 10

// volumeMarker is written into every sandbox volume. Orphan reaping removes
// only directories that carry it, so a misconfigured root cannot delete the
// operator's own files.
const volumeMarker = ".tokhive-workspace"

const (
	// diskCheckEvery is how often a sandbox volume is measured. The runtime has
	// no disk quota of its own, so this watchdog is what bounds it.
	diskCheckEvery = 15 * time.Second
	// finishedRetention is how long an exit code is remembered for a status
	// query or a reattach. A day covers any Hive retry; the sandbox itself is
	// already gone and its volume deleted.
	finishedRetention = 24 * time.Hour
	// DisconnectGrace is how long a sandbox outlives the tunnel to Hive. Hive
	// is the only authority that may keep a sandbox alive, so once it has been
	// unreachable for this long the Provider destroys what it can no longer be
	// told to stop. The window covers a reconnect with backoff.
	DisconnectGrace = 60 * time.Second
	// defaultTTLSeconds is the Bee's backstop when the Provider does not set
	// one. Hive normally ends a workspace well before this.
	defaultTTLSeconds = 3600
)

// Config is the Provider's consent to host workspaces: how many, with which
// runtime, and how much of the machine one may take.
type Config struct {
	// Runtime is "gvisor" (the supported one) or "process" (no isolation,
	// development only). Empty means gvisor.
	Runtime string `json:"runtime"`
	// Environment is the absolute path of an unpacked root filesystem — an
	// OCI image the Provider built once with docker, podman or buildah and
	// exported. Every session runs from it read-only, so it is also the only
	// environment this Bee can offer.
	Environment string `json:"environment,omitempty"`
	// Runsc is the gVisor binary; empty means "runsc" from PATH.
	Runsc string `json:"runsc,omitempty"`
	// Command is the default entrypoint when a spec names none.
	Command []string `json:"command,omitempty"`
	// Harnesses are the official agent harnesses this Bee offers to run in a
	// sandbox. Empty means plain terminals only. A spec naming one that is not
	// listed here is refused.
	Harnesses []string `json:"harnesses,omitempty"`
	// InferenceBridge is the Linux binary mounted into a harness sandbox. It
	// listens on the sandbox's loopback and forwards the harness's model
	// requests to the per-session socket the Bee serves. Required when
	// Harnesses is set.
	InferenceBridge string `json:"inference_bridge,omitempty"`
	// MemoryMB is the default memory ceiling. A workspace may ask for less but
	// never more than this.
	MemoryMB int `json:"memory_mb,omitempty"`
	// CPU is the vCPU ceiling this Provider agrees to rent. A workspace may ask
	// for less but never more. Zero means the host's CPU count.
	CPU float64 `json:"cpu,omitempty"`
	// TTLSeconds bounds how long one sandbox may live, including a Hive that
	// stopped talking. Zero means one hour.
	TTLSeconds int `json:"ttl_seconds,omitempty"`
	// AllowNetwork is refused: v1 sandboxes have no outbound network, because
	// model traffic stays on the Hub path and a NAT to the Provider's LAN is
	// exactly what the isolation boundary exists to prevent.
	AllowNetwork bool `json:"allow_network,omitempty"`
	// VolumeMB bounds one sandbox's writable volume. The runtime has no disk
	// quota, so a watcher measures the volume and stops a sandbox over it.
	VolumeMB int `json:"volume_mb,omitempty"`
	// MaxSessions is how many sandboxes may run at once.
	MaxSessions int `json:"max_sessions,omitempty"`
}

// Validate rejects a configuration that cannot work, before a stream arrives.
func (c Config) Validate() error {
	if c.AllowNetwork {
		return errors.New("workspace: sandbox network is disabled: model traffic stays on the Hub path, and a sandbox NAT would expose the Provider's LAN")
	}
	switch c.Runtime {
	case "gvisor":
		// The session's ceilings are cgroup limits, so a host that cannot apply
		// them cannot host a sandbox. There is no configuration that turns them
		// off: a buyer's build would otherwise be free to fill the machine.
		if err := checkGVisor(c); err != nil {
			return err
		}
	case "process":
		if !processRuntimeEnabled {
			return errors.New("workspace: the process runtime runs buyer commands on the Provider's own machine and is not in this build; rebuild with -tags workspace_process for development only")
		}
	default:
		return ErrUnsupportedRuntime
	}
	if c.CPU < 0 {
		return errors.New("workspace: cpu must not be negative")
	}
	if c.TTLSeconds < 0 {
		return errors.New("workspace: ttl_seconds must not be negative")
	}
	if c.MaxSessions < 0 {
		return errors.New("workspace: max_sessions must not be negative")
	}
	if err := c.validateHarnesses(); err != nil {
		return err
	}
	return nil
}

// validateHarnesses refuses a harness configuration the environment cannot
// honor before the first buyer is charged for a session that would fail. A
// harness runs from the read-only environment, and its model traffic can only
// leave the sandbox through the bridge, so all three must be present.
func (c Config) validateHarnesses() error {
	if len(c.Harnesses) == 0 {
		return nil
	}
	if c.Runtime != "gvisor" {
		return errors.New("workspace: harnesses need the gvisor runtime")
	}
	if c.InferenceBridge == "" {
		return errors.New("workspace: harnesses need inference_bridge: the static binary that carries model traffic to the Bee")
	}
	if !filepath.IsAbs(c.InferenceBridge) {
		return errors.New("workspace: inference_bridge must be an absolute path")
	}
	info, err := os.Stat(c.InferenceBridge)
	if err != nil {
		return fmt.Errorf("workspace: inference_bridge: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return errors.New("workspace: inference_bridge must be an executable file")
	}
	seen := make(map[string]bool, len(c.Harnesses))
	for _, harness := range c.Harnesses {
		switch harness {
		case beewire.HarnessCodex, beewire.HarnessClaude:
		default:
			return fmt.Errorf("workspace: unknown harness %q", harness)
		}
		if seen[harness] {
			return fmt.Errorf("workspace: harness %q is listed twice", harness)
		}
		seen[harness] = true
		if !harnessInstalled(c.Environment, harness) {
			return fmt.Errorf("workspace: environment has no %s executable for the %s harness", harness, harness)
		}
	}
	return nil
}

// harnessDirs are where an unpacked environment usually keeps executables.
// The sandbox PATH puts /usr/local/bin first, matching this order.
var harnessDirs = []string{"usr/local/bin", "usr/bin", "bin"}

// harnessInstalled reports an executable the sandbox can find on its PATH.
// A symlink is accepted on existence: npm and installer scripts link the
// harness into place from elsewhere in the environment.
func harnessInstalled(environment, harness string) bool {
	for _, dir := range harnessDirs {
		info, err := os.Lstat(filepath.Join(environment, dir, harness))
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return true
		}
		if info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return true
		}
	}
	return false
}

// supportsHarness reports whether this Provider offered the harness. Hive is
// expected to have scheduled only against what was advertised; the check is
// what keeps a stale or forged spec from running an unvetted command.
func (c Config) supportsHarness(harness string) bool {
	for _, offered := range c.Harnesses {
		if offered == harness {
			return true
		}
	}
	return false
}

// runsc is the gVisor binary this Bee drives.
func (c Config) runsc() string {
	if c.Runsc != "" {
		return c.Runsc
	}
	return "runsc"
}

// ttlFor clamps a workspace's requested life to the Provider's ceiling. A
// missing or oversized request gets the ceiling, never an unbounded lifetime.
func (c Config) ttlFor(seconds int) int {
	max := c.TTLSeconds
	if max <= 0 {
		max = defaultTTLSeconds
	}
	if seconds <= 0 || seconds > max {
		return max
	}
	return seconds
}

// exitedSandbox is what is left of a sandbox after it ended: the code, and
// when it ended. The volume is gone; this is only enough to answer Hive.
type exitedSandbox struct {
	code int
	at   time.Time
}

// Manager owns the sandboxes this Bee is running.
type Manager struct {
	cfg  Config
	root string

	mu       sync.Mutex
	live     map[string]*sandbox
	finished map[string]exitedSandbox
	// stopped remembers IDs that were stopped before their attach reached the
	// Manager. Without it, a stop that loses the race to target would be lost
	// and the sandbox would run untracked until its own TTL.
	stopped map[string]time.Time
	// notify reports a natural exit to Hive while no buyer stream is attached.
	// It is set by the agent and may be nil before the first tunnel.
	notify func(id string, code int)
	// inference opens the tunnel stream that carries a harness sandbox's model
	// traffic to Hive. It is set by the agent and may be nil while offline.
	inference inferenceDialer
	// lost holds the sandboxes this Provider destroyed while Hive was
	// unreachable. They are reported on the next connection, so Hive refunds
	// them instead of waiting for the next status poll.
	lost []string
	// offline is the armed destruction deadline, nil while Hive is reachable.
	offline *time.Timer
}

// New prepares the workspace root and returns a Manager. root is where every
// sandbox volume lives; it is created 0700 and never points at a home
// directory.
func New(cfg Config, root string) (*Manager, error) {
	if cfg.Runtime == "" {
		cfg.Runtime = "gvisor"
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.MaxSessions <= 0 {
		cfg.MaxSessions = 1
	}
	if cfg.MemoryMB <= 0 {
		cfg.MemoryMB = 1024
	}
	if cfg.CPU <= 0 || cfg.CPU > float64(runtime.NumCPU()) {
		cfg.CPU = float64(runtime.NumCPU())
	}
	if cfg.TTLSeconds <= 0 {
		cfg.TTLSeconds = defaultTTLSeconds
	}
	if cfg.VolumeMB <= 0 {
		cfg.VolumeMB = 2048
	}
	if !filepath.IsAbs(root) {
		return nil, errors.New("workspace: root must be absolute")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	// Refuse a bad environment before touching anything: a Bee that cannot host
	// must not reap the orphans, let alone someone else's state.
	if err := scanEnvironment(cfg.Environment); err != nil {
		return nil, err
	}
	// A previous Bee may have died with sandboxes still running. They belong to
	// sessions this process cannot serve, so they are killed and their volumes
	// removed before the first stream arrives.
	reapOrphans(cfg, root)
	return &Manager{
		cfg: cfg, root: root,
		live:     map[string]*sandbox{},
		finished: map[string]exitedSandbox{},
		stopped:  map[string]time.Time{},
	}, nil
}

// Serve handles one workspace stream: attach to a sandbox, stop it, or report
// what this Bee still holds.
func (m *Manager) Serve(ctx context.Context, rw io.ReadWriteCloser, spec beewire.WorkspaceSpec) {
	defer rw.Close()
	if !validWorkspaceID(spec.ID) {
		writeProblem(rw, "BEE-WORKSPACE-SPEC", "workspace id must be 1-128 letters, digits, '-' or '_'")
		return
	}
	switch spec.Action {
	case beewire.WorkspaceStop:
		m.Stop(spec.ID)
		// Hive ends its side of the workspace on its own clock, but an
		// acknowledgement tells it whether this Bee actually destroyed the
		// sandbox instead of only believing it did.
		state, code := m.status(spec.ID)
		_ = writeFrame(rw, beewire.FrameStatus, beewire.WorkspaceStatusReport{ID: spec.ID, State: state, Code: code})
		return
	case beewire.WorkspaceStatus:
		state, code := m.status(spec.ID)
		_ = writeFrame(rw, beewire.FrameStatus, beewire.WorkspaceStatusReport{ID: spec.ID, State: state, Code: code})
		return
	}
	sb, err := m.target(spec)
	if err != nil {
		var exited *exitedError
		if errors.As(err, &exited) {
			_ = writeExit(rw, exited.code)
			return
		}
		slog.Warn("workspace did not start", "module", "workspace", "workspace", spec.ID, "error", err)
		writeProblem(rw, "BEE-WORKSPACE-START", err.Error())
		return
	}
	if err := sb.attach(ctx, rw); err != nil && !errors.Is(err, errDetached) {
		slog.Warn("workspace attach failed", "module", "workspace", "workspace", spec.ID, "error", err)
		writeProblem(rw, attachProblem(err), err.Error())
	}
}

// attachProblem is the code Hive sees when an attach fails. "busy" is
// separated because a second terminal is not a lost Provider: the first
// terminal is still being served, so Hive must not refund its block.
func attachProblem(err error) string {
	if errors.Is(err, ErrWorkspaceBusy) {
		return beewire.WorkspaceBusyCode
	}
	return "BEE-WORKSPACE-ATTACH"
}

// status answers a status stream without changing anything. A sandbox that
// exited is reported with its code; one this Bee never had is unknown, which
// Hive treats as a lost Provider rather than a free restart.
func (m *Manager) status(id string) (string, int) {
	m.mu.Lock()
	sb := m.live[id]
	record, recorded := m.finished[id]
	m.mu.Unlock()
	if sb != nil {
		sb.mu.Lock()
		exited, stopped, code := sb.exited, sb.stopped, sb.code
		sb.mu.Unlock()
		if exited || stopped {
			return beewire.WorkspaceExited, code
		}
		return beewire.WorkspaceRunning, 0
	}
	if recorded {
		return beewire.WorkspaceExited, record.code
	}
	return beewire.WorkspaceUnknown, 0
}

// target returns the sandbox for spec, starting one if this is its first
// attach. A sandbox that already exited is reported, not restarted: the buyer
// pays for a session, not for however many attempts it takes.
func (m *Manager) target(spec beewire.WorkspaceSpec) (*sandbox, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if sb := m.live[spec.ID]; sb != nil {
		sb.mu.Lock()
		exited, code, stopped := sb.exited, sb.code, sb.stopped
		sb.mu.Unlock()
		if stopped {
			return nil, ErrStopped
		}
		if exited {
			return nil, &exitedError{code: code}
		}
		return sb, nil
	}
	if record, ok := m.finished[spec.ID]; ok {
		return nil, &exitedError{code: record.code}
	}
	if _, ok := m.stopped[spec.ID]; ok {
		return nil, ErrStopped
	}
	if len(m.live) >= m.cfg.MaxSessions {
		return nil, ErrTooMany
	}
	dir := filepath.Join(m.root, volumeName(spec.ID))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// The marker tells a later Bee that this directory is a sandbox volume it
	// may remove, not whatever else the operator happened to keep under root.
	if err := os.WriteFile(filepath.Join(dir, volumeMarker), []byte("tokhive workspace volume\n"), 0o600); err != nil {
		return nil, err
	}
	// The runtime's own state sits beside the volume, never inside it: a buyer
	// is root in the sandbox and could otherwise reach the sockets that are
	// running it.
	state := filepath.Join(m.root, "run", volumeName(spec.ID))
	var proxy *inferenceProxy
	if spec.Harness != "" {
		// Hive is expected to have scheduled only against what this Bee
		// advertised; a stale spec must not run a harness the Provider did not
		// offer, and there is no bridge to carry its traffic.
		if !m.cfg.supportsHarness(spec.Harness) {
			_ = os.RemoveAll(dir)
			return nil, fmt.Errorf("workspace: harness %q is not offered by this bee", spec.Harness)
		}
		var err error
		proxy, err = newInferenceProxy(spec.ID, m.dialInference)
		if err != nil {
			_ = os.RemoveAll(dir)
			return nil, err
		}
	}
	inferenceDir := ""
	if proxy != nil {
		inferenceDir = proxy.dir
	}
	proc, err := m.cfg.start(spec, dir, state, inferenceDir)
	if err != nil {
		// A failed start leaves an empty volume behind; nothing else will ever
		// remove it because the sandbox never entered the live map.
		if proxy != nil {
			proxy.Close()
		}
		_ = os.RemoveAll(dir)
		return nil, err
	}
	sb := newSandbox(spec, proc, dir, m, proxy)
	m.live[spec.ID] = sb
	go sb.run()
	ttl := m.cfg.ttlFor(spec.TTL)
	// The TTL is the Bee's own backstop. Hive ends a workspace on its clock;
	// this only catches a Hive that stopped talking. It is bound to this
	// sandbox so a timer left over from an exited session cannot erase the exit
	// record a later status query depends on.
	time.AfterFunc(time.Duration(ttl)*time.Second, func() { m.expire(spec.ID, sb) })
	slog.Info("workspace started", "module", "workspace", "workspace", spec.ID,
		"runtime", m.cfg.Runtime, "environment", m.cfg.Environment, "ttl_s", ttl)
	return sb, nil
}

// expire stops the sandbox a TTL was armed for, if it is still the live one.
func (m *Manager) expire(id string, sb *sandbox) {
	m.mu.Lock()
	current := m.live[id] == sb
	m.mu.Unlock()
	if current {
		m.Stop(id)
	}
}

// Stop takes a sandbox down and forgets it, including any exit record: Hive
// saying stop is the end of the session, not a question about it.
func (m *Manager) Stop(id string) {
	m.mu.Lock()
	sb := m.live[id]
	delete(m.live, id)
	delete(m.finished, id)
	m.recordStopped(id)
	m.mu.Unlock()
	if sb == nil {
		return
	}
	sb.stop()
	slog.Info("workspace stopped", "module", "workspace", "workspace", id)
}

// recordStopped remembers a stop even when the sandbox has not started yet.
// target checks it under the same lock, so a stop that arrives before the
// attach cannot be overwritten by the sandbox it was meant to prevent.
// Caller holds m.mu.
func (m *Manager) recordStopped(id string) {
	now := time.Now()
	for key, at := range m.stopped {
		if now.Sub(at) > finishedRetention {
			delete(m.stopped, key)
		}
	}
	m.stopped[id] = now
}

// SetExitNotifier installs the callback that reports a natural exit while no
// buyer stream is attached. It is called from a goroutine, so it may block.
func (m *Manager) SetExitNotifier(fn func(id string, code int)) {
	m.mu.Lock()
	m.notify = fn
	m.mu.Unlock()
}

// SetInferenceDialer installs the callback that opens the tunnel stream for a
// harness sandbox's model traffic. Without it a harness session refuses its
// requests rather than reaching any upstream directly.
func (m *Manager) SetInferenceDialer(fn inferenceDialer) {
	m.mu.Lock()
	m.inference = fn
	m.mu.Unlock()
}

// dialInference reads the current dialer under the lock, so a reconnect can
// replace it while a sandbox is running.
func (m *Manager) dialInference(id string) (io.ReadWriteCloser, error) {
	m.mu.Lock()
	dial := m.inference
	m.mu.Unlock()
	if dial == nil {
		return nil, errors.New("workspace: inference is not connected")
	}
	return dial(id)
}

// Disconnected arms the destruction of every sandbox unless Hive is reachable
// again within the grace period. Re-arming replaces the previous deadline.
func (m *Manager) Disconnected(after time.Duration) {
	m.mu.Lock()
	if m.offline != nil {
		m.offline.Stop()
	}
	m.offline = time.AfterFunc(after, m.destroyOffline)
	m.mu.Unlock()
}

// Connected cancels a destruction deadline armed by Disconnected.
func (m *Manager) Connected() {
	m.mu.Lock()
	if m.offline != nil {
		m.offline.Stop()
		m.offline = nil
	}
	m.mu.Unlock()
}

// destroyOffline kills what the Provider can no longer be told to stop. The
// sandboxes are not recorded as finished: they were not the buyer's exit, and
// a status query must answer unknown so Hive refunds the lost block. Their IDs
// are kept for the next successful connection.
func (m *Manager) destroyOffline() {
	m.mu.Lock()
	m.offline = nil
	live := m.live
	m.live = map[string]*sandbox{}
	ids := make([]string, 0, len(live))
	for id := range live {
		ids = append(ids, id)
	}
	m.lost = append(m.lost, ids...)
	m.mu.Unlock()
	for _, sb := range live {
		sb.stop()
	}
	if len(ids) > 0 {
		slog.Warn("workspace sandboxes destroyed while Hive was unreachable",
			"module", "workspace", "count", len(ids))
	}
}

// TakeLost drains the sandboxes destroyed during a disconnect, for reporting
// on the next connection.
func (m *Manager) TakeLost() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	lost := m.lost
	m.lost = nil
	return lost
}

// Close takes every sandbox down, for shutdown.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.offline != nil {
		m.offline.Stop()
		m.offline = nil
	}
	live := m.live
	m.live = map[string]*sandbox{}
	m.mu.Unlock()
	for _, sb := range live {
		sb.stop()
	}
}

// Live reports how many sandboxes are running, for the console and tests.
func (m *Manager) Live() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.live)
}

// sandbox is one running sandbox and the bytes waiting for its buyer.
type sandbox struct {
	id    string
	spec  beewire.WorkspaceSpec
	proc  *process
	dir   string
	m     *Manager
	proxy *inferenceProxy

	mu       sync.Mutex
	cond     *sync.Cond
	pending  []byte
	exited   bool
	code     int
	attached bool
	stopped  bool
	pumpStop bool
	// attachSeq numbers attaches so a detached stream cannot stop the pump of
	// the one that replaced it.
	attachSeq int64
}

func newSandbox(spec beewire.WorkspaceSpec, proc *process, dir string, m *Manager, proxy *inferenceProxy) *sandbox {
	sb := &sandbox{id: spec.ID, spec: spec, proc: proc, dir: dir, m: m, proxy: proxy}
	sb.cond = sync.NewCond(&sb.mu)
	go sb.collect()
	go sb.watchDisk()
	return sb
}

// watchDisk stops the sandbox when its volume outgrows the Provider's quota.
// The runtime has no disk quota, so this poll is the only bound; 15 s is short
// enough that a runaway build fills a few hundred MiB, not the whole disk.
func (sb *sandbox) watchDisk() {
	ticker := time.NewTicker(diskCheckEvery)
	defer ticker.Stop()
	limit := int64(sb.m.cfg.VolumeMB) << 20
	for range ticker.C {
		sb.mu.Lock()
		done := sb.exited || sb.stopped
		sb.mu.Unlock()
		if done {
			return
		}
		size, err := treeSize(sb.dir)
		if err != nil || size <= limit {
			continue
		}
		slog.Warn("workspace volume over its quota; stopping", "module", "workspace",
			"workspace", sb.id, "bytes", size, "limit_bytes", limit)
		sb.stop()
		return
	}
}

// treeSize adds up the regular files under root. A file that vanished while
// the scan ran is not a reason to fail the measurement.
func treeSize(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		total += info.Size()
		return nil
	})
	return total, err
}

// collect copies the sandbox's output into the buffer until it exits.
func (sb *sandbox) collect() {
	buf := make([]byte, 16<<10)
	for {
		n, err := sb.proc.stdout.Read(buf)
		if n > 0 {
			sb.mu.Lock()
			sb.pending = append(sb.pending, buf[:n]...)
			if over := len(sb.pending) - maxBuffered; over > 0 {
				sb.pending = sb.pending[:copy(sb.pending, sb.pending[over:])]
			}
			sb.mu.Unlock()
			sb.cond.Broadcast()
		}
		if err != nil {
			return
		}
	}
}

// run waits for the exit and releases the sandbox.
func (sb *sandbox) run() {
	code := sb.proc.Wait()
	sb.mu.Lock()
	sb.exited, sb.code = true, code
	sb.mu.Unlock()
	sb.cond.Broadcast()
	sb.m.retire(sb, code)
}

// retire removes the sandbox, keeps its exit code for status and reattach, and
// deletes its volume. A detached exit is visible this way instead of vanishing
// with the sandbox.
func (m *Manager) retire(sb *sandbox, code int) {
	m.mu.Lock()
	natural := m.live[sb.id] == sb
	if natural {
		delete(m.live, sb.id)
		m.recordFinished(sb.id, code)
	}
	notify := m.notify
	m.mu.Unlock()
	sb.mu.Lock()
	attached := sb.attached
	sb.mu.Unlock()
	sb.discard()
	// An attached terminal gets FrameExit on its stream; a second notification
	// would make Hive process the same exit twice.
	if natural && !attached && notify != nil {
		go notify(sb.id, code)
	}
}

// recordFinished stores an exit code and prunes records older than the
// retention window. The map is bounded by the number of sessions a day.
func (m *Manager) recordFinished(id string, code int) {
	now := time.Now()
	for key, record := range m.finished {
		if now.Sub(record.at) > finishedRetention {
			delete(m.finished, key)
		}
	}
	m.finished[id] = exitedSandbox{code: code, at: now}
}

func (sb *sandbox) discard() {
	if sb.proxy != nil {
		sb.proxy.Close()
	}
	if sb.proc.cleanup != nil {
		sb.proc.cleanup()
	}
	if err := os.RemoveAll(sb.dir); err != nil {
		slog.Warn("workspace volume not removed", "module", "workspace", "workspace", sb.id, "error", err)
	}
}

func (sb *sandbox) stop() {
	sb.mu.Lock()
	sb.stopped = true
	sb.pumpStop = true
	sb.mu.Unlock()
	sb.cond.Broadcast()
	sb.proc.kill()
}

// attach streams the terminal to rw until the sandbox exits or rw fails.
func (sb *sandbox) attach(ctx context.Context, rw io.ReadWriteCloser) error {
	sb.mu.Lock()
	if sb.stopped {
		sb.mu.Unlock()
		return ErrStopped
	}
	if sb.attached {
		sb.mu.Unlock()
		return ErrWorkspaceBusy
	}
	if sb.exited {
		code := sb.code
		sb.mu.Unlock()
		return writeExit(rw, code)
	}
	sb.attached = true
	sb.pumpStop = false
	sb.attachSeq++
	attach := sb.attachSeq
	sb.mu.Unlock()
	defer func() {
		sb.mu.Lock()
		sb.attached = false
		sb.mu.Unlock()
	}()

	if err := writeFrame(rw, beewire.FrameReady, beewire.WorkspaceReady{ID: sb.id}); err != nil {
		return err
	}
	go sb.feed(rw, attach)

	// A buyer that goes away must not leave the pump waiting on a condition
	// the sandbox will never signal.
	watch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			sb.detach(attach)
		case <-watch:
		}
	}()
	err := sb.pump(rw)
	close(watch)
	_ = rw.Close()
	return err
}

// feed copies the buyer's input into the sandbox until the stream fails, then
// releases the pump: the stream is how an attach learns the buyer is gone. An
// input-EOF frame closes stdin without ending the attach, which is how a
// one-shot harness is told its prompt is complete and left to answer.
func (sb *sandbox) feed(rw io.Reader, attach int64) {
	defer sb.detach(attach)
	for {
		kind, payload, err := beewire.ReadWorkspaceFrame(rw)
		if err != nil {
			return
		}
		switch kind {
		case beewire.FrameData:
			if _, err := sb.proc.stdin.Write(payload); err != nil {
				return
			}
		case beewire.FrameInputEOF:
			// The pump keeps running: the harness answers after its prompt is
			// complete, and its output is what the attach is for.
			_ = sb.proc.stdin.Close()
		}
	}
}

// detach stops the pump of the attach it belongs to, if that attach is still
// the current one.
func (sb *sandbox) detach(attach int64) {
	sb.mu.Lock()
	if sb.attachSeq == attach {
		sb.pumpStop = true
	}
	sb.mu.Unlock()
	sb.cond.Broadcast()
}

// pump drains buffered output to the buyer, then reports the exit.
func (sb *sandbox) pump(rw io.Writer) error {
	for {
		sb.mu.Lock()
		for len(sb.pending) == 0 && !sb.exited && !sb.pumpStop {
			sb.cond.Wait()
		}
		if sb.pumpStop {
			sb.mu.Unlock()
			return errDetached
		}
		if len(sb.pending) > 0 {
			chunk := sb.pending
			if len(chunk) > beewire.MaxWorkspaceFrame {
				chunk = chunk[:beewire.MaxWorkspaceFrame]
			}
			sb.pending = sb.pending[len(chunk):]
			if len(sb.pending) == 0 {
				sb.pending = nil
			}
			out := append([]byte(nil), chunk...)
			sb.mu.Unlock()
			if err := beewire.WriteWorkspaceFrame(rw, beewire.FrameData, out); err != nil {
				return err
			}
			continue
		}
		code := sb.code
		sb.mu.Unlock()
		return writeExit(rw, code)
	}
}

func writeFrame(w io.Writer, kind byte, value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return beewire.WriteWorkspaceFrame(w, kind, payload)
}

func writeExit(w io.Writer, code int) error {
	return writeFrame(w, beewire.FrameExit, beewire.WorkspaceExit{Code: code})
}

func writeProblem(w io.Writer, code, message string) {
	_ = writeFrame(w, beewire.FrameError, beewire.WorkspaceError{Code: code, Message: message})
}

// validWorkspaceID keeps an id a single safe path element. Hive generates
// URL-safe ids, and a Bee must not turn a malformed one into a host path.
func validWorkspaceID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

// volumeName maps a workspace id onto a single safe path element.
func volumeName(id string) string {
	name := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, id)
	if name == "" || name == "." || name == ".." {
		return "workspace"
	}
	return name
}
