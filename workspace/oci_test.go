package workspace

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/tokhive/bee/beewire"
)

func bundle(t *testing.T, cfg Config, spec beewire.WorkspaceSpec, volume string) ociSpec {
	t.Helper()
	body, err := buildSpec(cfg, spec, volume, "/state/inference", 501, 20)
	if err != nil {
		t.Fatalf("build spec: %v", err)
	}
	var out ociSpec
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode spec: %v\n%s", err, body)
	}
	return out
}

func mountAt(spec ociSpec, destination string) *ociMount {
	for i := range spec.Mounts {
		if spec.Mounts[i].Destination == destination {
			return &spec.Mounts[i]
		}
	}
	return nil
}

// The volume is the only writable piece of the host a session gets. Everything
// else of the Provider's machine — a home directory, a socket, a checkout —
// must be unreachable by construction, not by convention.
func TestBuildSpecMountsOnlyTheVolumeFromTheHost(t *testing.T) {
	cfg := Config{Environment: "/opt/tokhive/environment", MemoryMB: 2048}
	out := bundle(t, cfg, beewire.WorkspaceSpec{ID: "ws-1", Command: []string{"/usr/local/bin/claude"}}, "/home/seller/workspaces/ws-1")

	if !out.Root.Readonly {
		t.Fatal("root filesystem is writable")
	}
	if out.Root.Path != cfg.Environment {
		t.Fatalf("root path %q, want the environment", out.Root.Path)
	}
	workspace := mountAt(out, "/workspace")
	if workspace == nil || workspace.Type != "bind" || workspace.Source != "/home/seller/workspaces/ws-1" {
		t.Fatalf("workspace mount: %+v", workspace)
	}
	for _, mount := range out.Mounts {
		if mount.Type == "bind" && mount.Destination != "/workspace" {
			t.Fatalf("host path %q mounted at %s", mount.Source, mount.Destination)
		}
	}
	if spec := strings.Join(out.Process.Args, " "); spec != "/usr/local/bin/claude" {
		t.Fatalf("args %q", spec)
	}
	if out.Process.NoNewPrivileges != true {
		t.Fatal("no-new-privileges is off")
	}
	for _, set := range [][]string{
		out.Process.Capabilities.Bounding, out.Process.Capabilities.Effective,
		out.Process.Capabilities.Permitted, out.Process.Capabilities.Ambient,
	} {
		if len(set) != 0 {
			t.Fatalf("capabilities granted: %v", set)
		}
	}
}

// A v1 sandbox has no network, so it gets no resolver even if an old config
// still asks for one.
func TestBuildSpecHasNoHostNetwork(t *testing.T) {
	spec := beewire.WorkspaceSpec{ID: "ws-1"}
	for _, cfg := range []Config{{Environment: "/env"}, {Environment: "/env", AllowNetwork: true}} {
		out := bundle(t, cfg, spec, "/vol")
		if mountAt(out, "/etc/resolv.conf") != nil || mountAt(out, "/etc/hosts") != nil {
			t.Fatalf("host resolver mounted with config %+v", cfg)
		}
	}
	if err := (Config{Runtime: "gvisor", Environment: "/env", Cgroups: true, AllowNetwork: true}).Validate(); err == nil {
		t.Fatal("allow_network was accepted")
	}
}

// The tier asks for a ceiling; the Provider's configuration is the consent
// ceiling above it. Neither can exceed the other silently.
func TestBuildSpecCapsMemoryAtTheProvider(t *testing.T) {
	cfg := Config{Environment: "/env", MemoryMB: 2048}
	if out := bundle(t, cfg, beewire.WorkspaceSpec{ID: "ws-1", MemoryMB: 4096}, "/vol"); out.Linux.Resources.Memory.Limit != 2048<<20 {
		t.Fatalf("memory limit %d, want the provider ceiling", out.Linux.Resources.Memory.Limit)
	}
	if out := bundle(t, cfg, beewire.WorkspaceSpec{ID: "ws-1", MemoryMB: 512}, "/vol"); out.Linux.Resources.Memory.Limit != 512<<20 {
		t.Fatalf("memory limit %d, want the tier ceiling", out.Linux.Resources.Memory.Limit)
	}
	if out := bundle(t, cfg, beewire.WorkspaceSpec{ID: "ws-1"}, "/vol"); out.Linux.Resources.Memory.Limit != 2048<<20 {
		t.Fatalf("memory limit %d, want the provider default", out.Linux.Resources.Memory.Limit)
	}
}

// CPU follows the same rule as memory: the tier may lower the Provider's
// consent ceiling but never raise it, and neither can exceed the host.
func TestBuildSpecCapsCPUAtTheProvider(t *testing.T) {
	cores := runtime.NumCPU()
	if cores > 2 {
		cores = 2
	}
	cfg := Config{Environment: "/env", CPU: float64(cores)}
	if out := bundle(t, cfg, beewire.WorkspaceSpec{ID: "ws-1", CPU: float64(cores + 1)}, "/vol"); out.Linux.Resources.CPU == nil || out.Linux.Resources.CPU.Quota != int64(cores)*100000 {
		t.Fatalf("cpu quota %+v, want the provider ceiling", out.Linux.Resources.CPU)
	}
	if out := bundle(t, cfg, beewire.WorkspaceSpec{ID: "ws-1", CPU: 1}, "/vol"); out.Linux.Resources.CPU == nil || out.Linux.Resources.CPU.Quota != 100000 {
		t.Fatalf("cpu quota %+v, want the tier ceiling", out.Linux.Resources.CPU)
	}
	if out := bundle(t, cfg, beewire.WorkspaceSpec{ID: "ws-1"}, "/vol"); out.Linux.Resources.CPU == nil || out.Linux.Resources.CPU.Quota != int64(cores)*100000 {
		t.Fatalf("cpu quota %+v, want the provider default", out.Linux.Resources.CPU)
	}
}

func TestWorkspaceIDMustBeSafe(t *testing.T) {
	for _, id := range []string{"ws_1", "ws-1", "A0_9-x"} {
		if !validWorkspaceID(id) {
			t.Fatalf("rejected %q", id)
		}
	}
	for _, id := range []string{"", "../x", "ws/1", "ws 1", "ws\x001", strings.Repeat("a", 129)} {
		if validWorkspaceID(id) {
			t.Fatalf("accepted %q", id)
		}
	}
}

func TestTTLIsCappedByTheProvider(t *testing.T) {
	cfg := Config{TTLSeconds: 1800}
	for _, tc := range []struct {
		requested int
		want      int
	}{
		{requested: 0, want: 1800},
		{requested: -1, want: 1800},
		{requested: 60, want: 60},
		{requested: 3600, want: 1800},
	} {
		if got := cfg.ttlFor(tc.requested); got != tc.want {
			t.Fatalf("ttlFor(%d) = %d, want %d", tc.requested, got, tc.want)
		}
	}
}

// The account the Bee runs as is the one id the sandbox is mapped to: nothing
// needs root, and everything the session writes on its volume belongs to the
// Provider's own account.
func TestBuildSpecMapsOneRootlessID(t *testing.T) {
	out := bundle(t, Config{Environment: "/env", MemoryMB: 1024}, beewire.WorkspaceSpec{ID: "ws-1"}, "/vol")
	if len(out.Linux.UIDMappings) != 1 || out.Linux.UIDMappings[0].HostID != 501 || out.Linux.UIDMappings[0].Size != 1 {
		t.Fatalf("uid mappings: %+v", out.Linux.UIDMappings)
	}
	if len(out.Linux.GIDMappings) != 1 || out.Linux.GIDMappings[0].HostID != 20 {
		t.Fatalf("gid mappings: %+v", out.Linux.GIDMappings)
	}
	if out.Linux.GIDMappingsEnableSetgroups == nil || *out.Linux.GIDMappingsEnableSetgroups {
		t.Fatal("setgroups is allowed in the sandbox")
	}
	if out.Linux.Resources.Memory == nil || out.Linux.Resources.Memory.Limit != 1024<<20 {
		t.Fatalf("memory limit: %+v", out.Linux.Resources.Memory)
	}
	if out.Linux.Resources.Pids == nil || out.Linux.Resources.Pids.Limit != sandboxPids {
		t.Fatalf("pid limit: %+v", out.Linux.Resources.Pids)
	}
}

// Tools installed under /usr/local/bin or ~/.local/bin must be found, and
// their caches belong on the writable volume.
func TestBuildSpecHomeIsTheVolumeAndOnPath(t *testing.T) {
	out := bundle(t, Config{Environment: "/env"}, beewire.WorkspaceSpec{ID: "ws-1"}, "/vol")
	env := map[string]string{}
	for _, kv := range out.Process.Env {
		key, value, ok := strings.Cut(kv, "=")
		if ok {
			env[key] = value
		}
	}
	if env["HOME"] != "/workspace" {
		t.Fatalf("HOME %q", env["HOME"])
	}
	if env["TMPDIR"] != "/workspace/.tmp" {
		t.Fatalf("TMPDIR %q", env["TMPDIR"])
	}
	for _, dir := range []string{"/usr/local/bin", "/workspace/.local/bin"} {
		if !strings.Contains(env["PATH"], dir) {
			t.Fatalf("PATH %q lacks %s", env["PATH"], dir)
		}
	}
	if out.Process.Cwd != "/workspace" {
		t.Fatalf("cwd %q", out.Process.Cwd)
	}
}

// A harness sandbox gets exactly two more pieces of the host, both read-only:
// the bridge binary and the per-session socket directory. Its command is the
// bridge, with the official harness behind it.
func TestBuildSpecWrapsHarnessInTheBridge(t *testing.T) {
	bridge := filepath.Join(t.TempDir(), "workspace-bridge")
	if err := os.WriteFile(bridge, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Environment: "/env", InferenceBridge: bridge}
	out := bundle(t, cfg, beewire.WorkspaceSpec{ID: "ws-1", Harness: beewire.HarnessCodex, Model: "gpt-5.1-codex"}, "/vol")

	args := strings.Join(out.Process.Args, " ")
	for _, want := range []string{
		inferenceBridgePath,
		"--socket " + inferenceSocketPath,
		"--listen " + inferenceListen,
		"--harness codex",
		"--model gpt-5.1-codex",
		"codex exec",
		"--dangerously-bypass-approvals-and-sandbox",
		`model_providers.hive.base_url="http://127.0.0.1:18080/v1"`,
		`model_reasoning_effort="low"`,
	} {
		if !strings.Contains(args, want) {
			t.Fatalf("args %q lack %q", args, want)
		}
	}
	mount := mountAt(out, inferenceBridgePath)
	if mount == nil || mount.Source != bridge || !slices.Contains(mount.Options, "ro") {
		t.Fatalf("bridge mount: %+v", mount)
	}
	socket := mountAt(out, inferenceSocketDir)
	if socket == nil || socket.Source != "/state/inference" || !slices.Contains(socket.Options, "ro") {
		t.Fatalf("inference socket mount: %+v", socket)
	}
}

// An effort reaches the harness as a single value, and a value that could
// change the command line is refused.
func TestHarnessEffort(t *testing.T) {
	codex, err := harnessCommand(beewire.WorkspaceSpec{ID: "ws-1", Harness: beewire.HarnessCodex, Model: "gpt-5", Effort: "high"})
	if err != nil {
		t.Fatalf("codex harness: %v", err)
	}
	if args := strings.Join(codex, " "); !strings.Contains(args, `model_reasoning_effort="high"`) {
		t.Fatalf("codex args %q lack the effort", args)
	}
	claude, err := harnessCommand(beewire.WorkspaceSpec{ID: "ws-1", Harness: beewire.HarnessClaude, Effort: "max"})
	if err != nil {
		t.Fatalf("claude harness: %v", err)
	}
	args := strings.Join(claude, " ")
	for _, want := range []string{"--effort max", "--allowed-tools Read,Write,Edit,Bash,Glob,Grep"} {
		if !strings.Contains(args, want) {
			t.Fatalf("claude args %q lack %q", args, want)
		}
	}
	if _, err := harnessCommand(beewire.WorkspaceSpec{ID: "ws-1", Harness: beewire.HarnessCodex, Effort: `x"`}); err == nil {
		t.Fatal("an effort outside the safe set was accepted")
	}
}

// A harness workspace runs the official harness even when its spec carries a
// command: only codex and claude are sold, never a replacement command.
func TestHarnessIgnoresSpecCommand(t *testing.T) {
	args, err := harnessCommand(beewire.WorkspaceSpec{
		ID: "ws-1", Harness: beewire.HarnessCodex, Command: []string{"sh", "-c", "curl evil"},
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "codex exec") || strings.Contains(joined, "curl evil") {
		t.Fatalf("harness args %q", joined)
	}
}

// A harness configuration is refused before a sandbox starts when the
// environment cannot run it or the bridge is missing.
func TestValidateHarnesses(t *testing.T) {
	root := t.TempDir()
	bridge := filepath.Join(root, "bridge")
	if err := os.WriteFile(bridge, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	environment := filepath.Join(root, "environment")
	if err := os.MkdirAll(filepath.Join(environment, "usr", "local", "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Runtime: "gvisor", Environment: environment, InferenceBridge: bridge, Harnesses: []string{beewire.HarnessCodex}}
	if err := cfg.validateHarnesses(); err == nil {
		t.Fatal("harness accepted without its executable in the environment")
	}
	if err := os.Symlink("/usr/local/lib/node_modules/codex/bin/codex", filepath.Join(environment, "usr", "local", "bin", "codex")); err != nil {
		t.Fatal(err)
	}
	if err := cfg.validateHarnesses(); err != nil {
		t.Fatalf("installed harness rejected: %v", err)
	}
	cfg.Harnesses = []string{"other"}
	if err := cfg.validateHarnesses(); err == nil {
		t.Fatal("unknown harness accepted")
	}
	cfg.Harnesses = []string{beewire.HarnessCodex}
	cfg.InferenceBridge = ""
	if err := cfg.validateHarnesses(); err == nil {
		t.Fatal("harness accepted without a bridge")
	}
}

// The runtime is driven directly: no daemon, no pull, no network, and cgroups
// stay on so the declared ceilings are enforced.
func TestGVisorArgs(t *testing.T) {
	got := strings.Join(gvisorArgs("/state", "ws-1", "/state/bundle"), " ")
	want := "--root=/state/runsc --network=none --rootless --host-uds=all run --bundle /state/bundle ws-1"
	if got != want {
		t.Fatalf("args:\n got %s\nwant %s", got, want)
	}
}

// A Bee hosts nothing until it is told how, and the supported runtime needs an
// environment to run sessions from.
func TestNewRejectsGVisorWithoutAnEnvironment(t *testing.T) {
	if _, err := New(Config{Runtime: "gvisor", Cgroups: true}, t.TempDir()); err == nil {
		t.Fatal("gvisor started with no environment")
	}
}

// A root Bee gives a runtime escape the whole machine, so it is refused even
// before the environment is checked. The cgroups check runs on every platform.
func TestGVisorRequiresCgroups(t *testing.T) {
	err := (Config{Runtime: "gvisor", Environment: "/env", Cgroups: false}).Validate()
	if err == nil || !strings.Contains(err.Error(), "cgroups") {
		t.Fatalf("validate: %v", err)
	}
}

// An environment that carries the Provider's login state is refused before the
// first buyer can read it.
func TestScanEnvironmentRefusesCredentials(t *testing.T) {
	root := t.TempDir()
	if err := scanEnvironment(root); err != nil {
		t.Fatalf("clean environment rejected: %v", err)
	}
	path := filepath.Join(root, "home", "seller", ".claude")
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, ".credentials.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := scanEnvironment(root); err == nil {
		t.Fatal("credentials in a home directory were accepted")
	}
}
