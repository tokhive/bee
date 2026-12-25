package bee

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tokhive/bee/beewire"
)

// apiKeyCLIFixture is a paired device beside a Hive answering for its keys,
// with the providers' model listings stood in for.
func apiKeyCLIFixture(t *testing.T) (configPath string, hive *appKeysHive) {
	t.Helper()
	hive = newAppKeysHive(t)
	configPath = filepath.Join(t.TempDir(), "bee.json")
	if err := saveState(configPath, localState{Hive: hive.URL, Name: "server", Credential: "bee_" + strings.Repeat("c", 43), Identity: &beewire.Identity{ID: "dev_1"}}); err != nil {
		t.Fatal(err)
	}
	listing := newKeyListing(t)
	apiKeyCommandListing = listing
	input := setupInput
	t.Cleanup(func() { apiKeyCommandListing, setupInput = "", input })
	return configPath, hive
}

func apiKeyRun(t *testing.T, input string, args ...string) (string, error) {
	t.Helper()
	setupInput = strings.NewReader(input)
	var out bytes.Buffer
	err := run(context.Background(), append([]string{"api-key"}, args...), &out)
	return out.String(), err
}

func egressAt(t *testing.T, configPath string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(defaultEgressPath(configPath))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	return fields
}

func TestAPIKeyCommandAddsZhipuKeys(t *testing.T) {
	config, _ := apiKeyCLIFixture(t)
	out, err := apiKeyRun(t, "good-zhipu-AAAA\n", "add", "--config", config, "--kind", "zhipu_api", "--name", "team")
	if err != nil {
		t.Fatal(err, out)
	}
	if !strings.Contains(out, "…AAAA") || !strings.Contains(out, "glm-5.4, glm-5.3") || !strings.Contains(out, "next start") {
		t.Fatalf("out = %s", out)
	}
	fields := egressAt(t, config)
	entry := fields["zhipu_api"].(map[string]any)
	if !slices.Equal(anyStrings(entry["models"]), []string{"glm-5.4", "glm-5.3"}) || !slices.Contains(anyStrings(fields["targets"]), "open.bigmodel.cn:443") {
		t.Fatalf("egress = %v", fields)
	}
	if raw, _ := os.ReadFile(entry["key_file"].(string)); strings.TrimSpace(string(raw)) != "good-zhipu-AAAA" {
		t.Fatalf("key file holds %q", raw)
	}
	// One key of each kind: the Coding Plan key goes beside it, read from a
	// file, and a second pay-as-you-go key is refused.
	keyFile := filepath.Join(t.TempDir(), "coding.key")
	os.WriteFile(keyFile, []byte("good-coding-BBBB\n"), 0o600)
	if out, err := apiKeyRun(t, "", "add", "--config", config, "--kind", "zhipu_coding", "--key-file", keyFile); err != nil {
		t.Fatal(err, out)
	}
	if _, err := apiKeyRun(t, "good-zhipu-CCCC\n", "add", "--config", config, "--kind", "zhipu_api"); refusalCode(err) != "api_key_kind_taken" {
		t.Fatalf("a second zhipu_api key: %v", err)
	}
	if _, err := apiKeyRun(t, "bad-zhipu-DDDD\n", "add", "--config", config, "--kind", "zhipu_coding"); refusalCode(err) != "api_key_rejected" {
		t.Fatalf("a refused key: %v", err)
	}
	if _, err := apiKeyRun(t, "", "add", "--config", config, "--kind", "zhipu_coding"); err == nil || !strings.Contains(err.Error(), "no key given") {
		t.Fatalf("no key: %v", err)
	}
	if _, err := apiKeyRun(t, "good-x\n", "add", "--config", config, "--kind", "mistral_api"); err == nil || !strings.Contains(err.Error(), "--kind") {
		t.Fatalf("a kind Bee does not add: %v", err)
	}
}

func TestAPIKeyCommandListsKeysWithHive(t *testing.T) {
	config, _ := apiKeyCLIFixture(t)
	if out, err := apiKeyRun(t, "", "list", "--config", config); err != nil || !strings.Contains(out, "No API key") {
		t.Fatalf("empty list: %s %v", out, err)
	}
	apiKeyRun(t, "good-zhipu-AAAA\n", "add", "--config", config, "--kind", "zhipu_api", "--name", "team")
	out, err := apiKeyRun(t, "", "list", "--config", config)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Zhipu pay-as-you-go · team · …AAAA", "added by Bee", "models: glm-5.4, glm-5.3", "Hive: taking new work"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in %s", want, out)
		}
	}
	if strings.Contains(out, "good-zhipu") {
		t.Fatal("the list shows the key")
	}
	out, err = apiKeyRun(t, "", "list", "--config", config, "--json")
	var views []apiKeyView
	if err != nil || json.Unmarshal([]byte(out), &views) != nil || len(views) != 1 || views[0].Kind != "zhipu_api" || views[0].Supply == nil {
		t.Fatalf("json: %s %v", out, err)
	}
}

func TestAPIKeyCommandChoosesModels(t *testing.T) {
	config, _ := apiKeyCLIFixture(t)
	if _, err := apiKeyRun(t, "", "models", "--config", config, "--kind", "zhipu_api"); err == nil {
		t.Fatal("models of a kind with no key")
	}
	apiKeyRun(t, "good-zhipu-AAAA\n", "add", "--config", config, "--kind", "zhipu_api")
	if out, err := apiKeyRun(t, "", "models", "--config", config, "--kind", "zhipu_api", "--models", "glm-5.4, glm-5.4"); err != nil || !strings.Contains(out, "now supply: glm-5.4") {
		t.Fatalf("select: %s %v", out, err)
	}
	if got := anyStrings(egressAt(t, config)["zhipu_api"].(map[string]any)["models"]); !slices.Equal(got, []string{"glm-5.4"}) {
		t.Fatalf("models = %v", got)
	}
	out, err := apiKeyRun(t, "", "models", "--config", config, "--kind", "zhipu_api")
	if err != nil || !strings.Contains(out, "Selected: glm-5.4") || !strings.Contains(out, "added: glm-5.3") {
		t.Fatalf("show: %s %v", out, err)
	}
}

// Adding works while Bee runs and says it takes effect on a restart;
// removing waits until that Bee stops, since it would keep supplying the key.
func TestAPIKeyCommandWhileBeeRuns(t *testing.T) {
	config, hive := apiKeyCLIFixture(t)
	unlock, err := lockDevice(config)
	if err != nil {
		t.Fatal(err)
	}
	out, err := apiKeyRun(t, "good-zhipu-AAAA\n", "add", "--config", config, "--kind", "zhipu_api")
	if err != nil || !strings.Contains(out, "restart it") {
		t.Fatalf("add while running: %s %v", out, err)
	}
	views, _ := cliKeyFiles(config).views()
	if _, err := apiKeyRun(t, "", "remove", "--config", config, "--id", views[0].ID, "--yes"); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("remove while running: %v", err)
	}
	unlock()
	if len(hive.recorded()) != 0 {
		t.Fatalf("Hive was asked %v", hive.recorded())
	}
}

func TestAPIKeyCommandRemovesAKey(t *testing.T) {
	config, hive := apiKeyCLIFixture(t)
	apiKeyRun(t, "good-zhipu-AAAA\n", "add", "--config", config, "--kind", "zhipu_api")
	apiKeyRun(t, "good-key-BBBB\n", "add", "--config", config, "--kind", "openai_api")
	views, _ := cliKeyFiles(config).views()
	zhipu := views[slices.IndexFunc(views, func(v apiKeyView) bool { return v.Kind == "zhipu_api" })]
	if _, err := apiKeyRun(t, "", "remove", "--config", config, "--id", zhipu.ID); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("remove with no answer: %v", err)
	}
	if _, err := apiKeyRun(t, "", "remove", "--config", config); err == nil {
		t.Fatal("remove without an id")
	}
	out, err := apiKeyRun(t, "", "remove", "--config", config, "--id", zhipu.ID, "--yes")
	if err != nil || !strings.Contains(out, "Removed the key") {
		t.Fatalf("remove: %s %v", out, err)
	}
	fields := egressAt(t, config)
	if fields["zhipu_api"] != nil || slices.Contains(anyStrings(fields["targets"]), "open.bigmodel.cn:443") || fields["openai_api"] == nil {
		t.Fatalf("egress = %v", fields)
	}
	if _, err := os.Stat(filepath.Dir(zhipu.file)); !os.IsNotExist(err) {
		t.Fatalf("the key's directory stays: %v", err)
	}
	if calls := hive.recorded(); !slices.Equal(calls, []string{"RELEASE zhipu_api " + zhipu.KeyFingerprint[:8]}) {
		t.Fatalf("Hive calls = %v", calls)
	}
	records, _ := readAPIKeys(config)
	if len(records) != 1 || records[0].Kind != "openai_api" {
		t.Fatalf("records = %+v", records)
	}
}

// A key written in the egress configuration by hand can be removed too; its
// file is the operator's and stays.
func TestAPIKeyCommandRemovesAKeyWrittenByHand(t *testing.T) {
	config, _ := apiKeyCLIFixture(t)
	keyFile := filepath.Join(filepath.Dir(config), "zhipu.key")
	writePrivateFile(keyFile, []byte("good-hand-EEEE\n"), ".fixture-*")
	egress, _ := json.Marshal(map[string]any{"targets": []string{"open.bigmodel.cn:443"}, "zhipu_api": map[string]any{"key_file": keyFile, "models": []string{"glm-5.4"}}})
	writePrivateFile(defaultEgressPath(config), egress, ".fixture-*")
	views, _ := cliKeyFiles(config).views()
	if len(views) != 1 || views[0].Managed != apiKeyManagedEgress {
		t.Fatalf("views = %+v", views)
	}
	out, err := apiKeyRun(t, "", "remove", "--config", config, "--id", views[0].ID, "--yes")
	if err != nil || !strings.Contains(out, "is left where it is") {
		t.Fatalf("remove: %s %v", out, err)
	}
	if _, err := os.Stat(keyFile); err != nil {
		t.Fatalf("the operator's key file went: %v", err)
	}
}

func TestAPIKeyCommandUsage(t *testing.T) {
	if out, err := apiKeyRun(t, "", "-h"); err != nil || !strings.Contains(out, "bee api-key add --kind KIND") {
		t.Fatalf("help: %s %v", out, err)
	}
	if _, err := apiKeyRun(t, ""); err == nil {
		t.Fatal("no subcommand")
	}
	if _, err := apiKeyRun(t, "", "rotate"); err == nil {
		t.Fatal("unknown subcommand")
	}
	if _, err := apiKeyRun(t, "", "add", "--key", "good-zhipu-AAAA"); err == nil {
		t.Fatal("a key taken as an argument")
	}
}

func TestMenuAddsChoosesAndRemovesAKey(t *testing.T) {
	config, hive := apiKeyCLIFixture(t)
	m, out := menuFixture(t, "5\nteam\ngood-zhipu-AAAA\n")
	m.configPath, m.egressPath = config, defaultEgressPath(config)
	if err := m.addKey(); err != nil {
		t.Fatal(err, out)
	}
	if !strings.Contains(out.String(), "Key 已添加") || !strings.Contains(out.String(), "下次启动时开始生效") {
		t.Fatalf("add: %s", out)
	}
	// Models are chosen by number.
	m.in.Reset(strings.NewReader("2\n"))
	out.Reset()
	if err := m.chooseKeyModels("zhipu_api"); err != nil {
		t.Fatal(err, out)
	}
	if got := anyStrings(egressAt(t, config)["zhipu_api"].(map[string]any)["models"]); !slices.Equal(got, []string{"glm-5.3"}) {
		t.Fatalf("models = %v; %s", got, out)
	}
	views, _ := m.keyFiles().views()
	if len(views) != 1 || m.keyName(views[0]) != "智谱按量 · team · …AAAA" {
		t.Fatalf("views = %+v", views)
	}
	out.Reset()
	if m.drawKeyPage(m.readKeyPage(views[0].ID)); !strings.Contains(out.String(), "状态      正在接单") {
		t.Fatalf("details: %s", out)
	}
	m.in.Reset(strings.NewReader("1\n"))
	out.Reset()
	if err := m.removeKey(views[0].ID); err != nil || !strings.Contains(out.String(), "Key 已删除") {
		t.Fatalf("remove: %s %v", out, err)
	}
	if views, _ := cliKeyFiles(config).views(); len(views) != 0 {
		t.Fatalf("views = %+v", views)
	}
	if len(hive.recorded()) != 1 {
		t.Fatalf("Hive calls = %v", hive.recorded())
	}
	m.in.Reset(strings.NewReader("1\n\n"))
	out.Reset()
	if err := m.commandHelp("api-key"); err != nil || !strings.Contains(out.String(), "bee api-key list") {
		t.Fatalf("command help: %s %v", out, err)
	}
}

// serviceKeysFixture is a paired device run by an active background
// service that holds the device configuration until it is stopped.
func serviceKeysFixture(t *testing.T, releaseOnStop bool) (*managementMenu, *bytes.Buffer, *[]string) {
	t.Helper()
	s, _ := managedFixture(t)
	hive := newAppKeysHive(t)
	if err := saveState(s.configPath, localState{Hive: hive.URL, Name: "server", Credential: "bee_" + strings.Repeat("c", 43), Identity: &beewire.Identity{ID: "dev_1"}}); err != nil {
		t.Fatal(err)
	}
	apiKeyCommandListing = newKeyListing(t)
	input := setupInput
	t.Cleanup(func() { apiKeyCommandListing, setupInput = "", input })
	unlock, err := lockDevice(s.configPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unlock() })
	active := "active"
	calls := []string{}
	s.execute = func(_ context.Context, name string, args []string, _ io.Reader, _ io.Writer) (string, error) {
		if len(args) > 0 && args[0] == "show" {
			return "LoadState=loaded\nActiveState=" + active + "\nUnitFileState=enabled\nUser=dayong\nFragmentPath=" + s.unitPath + "\nDropInPaths=\nNeedDaemonReload=no\n", nil
		}
		action := args[len(args)-2]
		calls = append(calls, action)
		switch action {
		case "stop":
			active = "inactive"
			if releaseOnStop {
				unlock()
				unlock = func() {}
			}
		case "start":
			active = "active"
		}
		return "", nil
	}
	m, out := menuFixture(t, "")
	m.configPath, m.egressPath, m.service = s.configPath, s.egressPath, s
	return m, out, &calls
}

func addKeysForMenu(t *testing.T, m *managementMenu, keys map[string]string) {
	t.Helper()
	files := m.keyFiles()
	for kind, key := range keys {
		if _, err := files.add(context.Background(), apiKeyRequest{Kind: kind, Key: key}); err != nil {
			t.Fatal(err)
		}
	}
}

// firstKey is the id of the key of this kind.
func firstKey(t *testing.T, m *managementMenu, kind string) string {
	t.Helper()
	views, err := m.keyFiles().views()
	if err != nil {
		t.Fatal(err)
	}
	for _, view := range views {
		if view.Kind == kind {
			return view.ID
		}
	}
	t.Fatalf("no %s key in %+v", kind, views)
	return ""
}

// The service stops for the removal and starts again with what is left.
func TestMenuRemovesAKeyAroundTheBackgroundService(t *testing.T) {
	m, out, calls := serviceKeysFixture(t, true)
	addKeysForMenu(t, m, map[string]string{"zhipu_api": "good-zhipu-AAAA", "zhipu_coding": "good-coding-BBBB"})
	m.in.Reset(strings.NewReader("1\n"))
	if err := m.removeKey(firstKey(t, m, "zhipu_api")); err != nil {
		t.Fatal(err, out)
	}
	if !slices.Equal(*calls, []string{"stop", "start"}) || !strings.Contains(out.String(), "Key 已删除") {
		t.Fatalf("calls = %v; %s", *calls, out)
	}
	if views, _ := m.keyFiles().views(); len(views) != 1 || views[0].Kind != "zhipu_coding" {
		t.Fatalf("views = %+v", views)
	}
}

// With the last key gone there is no egress.json and the service would not
// start: the removal is reported and the service is left stopped.
func TestMenuRemovingTheLastKeyLeavesTheServiceStopped(t *testing.T) {
	m, out, calls := serviceKeysFixture(t, true)
	addKeysForMenu(t, m, map[string]string{"zhipu_api": "good-zhipu-AAAA"})
	m.in.Reset(strings.NewReader("1\n"))
	if err := m.removeKey(firstKey(t, m, "zhipu_api")); err != nil {
		t.Fatal(err, out)
	}
	if !slices.Equal(*calls, []string{"stop"}) || !strings.Contains(out.String(), "Key 已删除") || !strings.Contains(out.String(), "后台服务保持停止") {
		t.Fatalf("calls = %v; %s", *calls, out)
	}
}

// When the removal cannot run after the service stopped, the service starts
// again and nothing panics.
func TestMenuRestartsTheServiceWhenRemovalFails(t *testing.T) {
	m, out, calls := serviceKeysFixture(t, false)
	addKeysForMenu(t, m, map[string]string{"zhipu_api": "good-zhipu-AAAA"})
	m.in.Reset(strings.NewReader("1\n"))
	if err := m.removeKey(firstKey(t, m, "zhipu_api")); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("err = %v; %s", err, out)
	}
	if !slices.Equal(*calls, []string{"stop", "start"}) {
		t.Fatalf("calls = %v", *calls)
	}
	if views, _ := m.keyFiles().views(); len(views) != 1 {
		t.Fatalf("views = %+v", views)
	}
}

// The desktop app's proxy is used for the first key, before egress.json.
func TestAPIKeyFilesUseTheDesktopProxyWithoutEgress(t *testing.T) {
	config := filepath.Join(t.TempDir(), "bee.json")
	if err := writeDesktopNetwork(config, networkFile{ConnectProxy: "http://127.0.0.1:7890"}); err != nil {
		t.Fatal(err)
	}
	if files := cliKeyFiles(config); files.transport == nil {
		t.Fatal("no proxy transport without egress.json")
	}
	if files := cliKeyFiles(filepath.Join(t.TempDir(), "bee.json")); files.transport != nil {
		t.Fatal("a proxy transport with no proxy named")
	}
}

// Status lists the API keys after the platforms, each with what Hive says.
func TestMenuStatusListsTheAPIKeys(t *testing.T) {
	config, hive := apiKeyCLIFixture(t)
	m, out := menuFixture(t, "")
	m.configPath, m.egressPath = config, defaultEgressPath(config)
	addKeysForMenu(t, m, map[string]string{"zhipu_api": "good-zhipu-AAAA", "zhipu_coding": "good-coding-BBBB"})
	print := firstKey(t, m, "zhipu_coding")
	views, _ := m.keyFiles().views()
	for _, view := range views {
		if view.ID == print {
			hive.paused[view.KeyFingerprint] = true
		}
	}
	if err := m.status(); err != nil {
		t.Fatal(err, out)
	}
	for _, want := range []string{"智谱按量 · …AAAA：正在接单", "智谱 Coding Plan · …BBBB：暂不可接单", "原因      这个 Key 已暂停接单。", "下一步    在这个 Key 的页面选择「暂停 / 恢复接单」。", "共享模型  glm-5.4, glm-5.3"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q\n%s", want, out)
		}
	}
}

// The API keys page lists the keys; a key's page acts on that key and says
// so once it is gone.
func TestMenuAPIKeysListThenAct(t *testing.T) {
	config, _ := apiKeyCLIFixture(t)
	m, out := menuFixture(t, "1\n3\n1\n\n0\n0\n")
	m.configPath, m.egressPath = config, defaultEgressPath(config)
	m.depth = 1
	addKeysForMenu(t, m, map[string]string{"zhipu_api": "good-zhipu-AAAA"})
	if err := m.apiKeys(); err != nil {
		t.Fatal(err, out)
	}
	for _, want := range []string{"1  智谱按量 · …AAAA", "2  添加 Key", "Bee › API Key（智谱 / OpenAI） › 智谱按量 · …AAAA", "状态      正在接单", "1  暂停 / 恢复接单 · 联网查询", "2  选择共享模型", "3  删除此 Key", "Key 已删除", "这个 Key 已删除"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q\n%s", want, out)
		}
	}
	if views, _ := m.keyFiles().views(); len(views) != 0 {
		t.Fatalf("views = %+v", views)
	}
}

func TestAPIKeyCommandResumesAKey(t *testing.T) {
	config, hive := apiKeyCLIFixture(t)
	apiKeyRun(t, "good-zhipu-AAAA\n", "add", "--config", config, "--kind", "zhipu_api")
	views, _ := cliKeyFiles(config).views()
	if _, err := apiKeyRun(t, "", "resume", "--config", config); err == nil {
		t.Fatal("resume without an id")
	}
	out, err := apiKeyRun(t, "", "resume", "--config", config, "--id", views[0].ID)
	if err != nil || !strings.Contains(out, "Hive re-enabled") || !strings.Contains(out, "taking new work") {
		t.Fatalf("resume: %s %v", out, err)
	}
	if calls := hive.recorded(); !slices.Equal(calls, []string{"RESUME zhipu_api " + views[0].KeyFingerprint[:8]}) {
		t.Fatalf("Hive calls = %v", calls)
	}
}

func TestAPIKeyCommandAddsClaudeAndGeminiKeys(t *testing.T) {
	config, _ := apiKeyCLIFixture(t)
	out, err := apiKeyRun(t, "good-claude-AAAA\n", "add", "--config", config, "--kind", "claude_api")
	if err != nil || !strings.Contains(out, "Added the Claude API key …AAAA") || !strings.Contains(out, "claude-opus-5-5, claude-sonnet-5-5") {
		t.Fatalf("claude: %s %v", out, err)
	}
	if out, err := apiKeyRun(t, "good-gemini-BBBB\n", "add", "--config", config, "--kind", "gemini_api"); err != nil || !strings.Contains(out, "gemini-4-neon, gemini-4-argon") {
		t.Fatalf("gemini: %s %v", out, err)
	}
	fields := egressAt(t, config)
	if got := anyStrings(fields["claude_api"].(map[string]any)["models"]); !slices.Equal(got, []string{"claude-opus-5-5", "claude-sonnet-5-5"}) {
		t.Fatalf("claude_api = %v", fields["claude_api"])
	}
	targets := anyStrings(fields["targets"])
	if !slices.Contains(targets, "api.anthropic.com:443") || !slices.Contains(targets, "generativelanguage.googleapis.com:443") {
		t.Fatalf("targets = %v", targets)
	}
	// The egress configuration still loads as bee run reads it.
	if _, err := readEgressShape(defaultEgressPath(config)); err != nil {
		t.Fatal(err)
	}
	if _, err := apiKeyRun(t, "good-claude-CCCC\n", "add", "--config", config, "--kind", "claude_api"); refusalCode(err) != "api_key_kind_taken" {
		t.Fatalf("a second claude_api key: %v", err)
	}
	if _, err := apiKeyRun(t, "good-claude-DDDD\n", "add", "--config", config, "--kind", "claude_api", "--project", "good-project-1"); err == nil || !strings.Contains(err.Error(), "vertex_api key only") {
		t.Fatalf("a project for a Claude key: %v", err)
	}
	if out, err := apiKeyRun(t, "", "list", "--config", config); err != nil || !strings.Contains(out, "Claude API · …AAAA") || !strings.Contains(out, "Gemini API · …BBBB") {
		t.Fatalf("list: %s %v", out, err)
	}
}

func TestAPIKeyCommandAddsAVertexKey(t *testing.T) {
	config, _ := apiKeyCLIFixture(t)
	if _, err := apiKeyRun(t, "good-vertex-AAAA\n", "add", "--config", config, "--kind", "vertex_api"); err == nil || !strings.Contains(err.Error(), "--project is required") {
		t.Fatalf("no project: %v", err)
	}
	if _, err := apiKeyRun(t, "good-vertex-AAAA\n", "add", "--config", config, "--kind", "vertex_api", "--project", "other-project-1"); refusalCode(err) != "api_key_rejected" || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("a project the key cannot call: %v", err)
	}
	// Without --models, the key is checked with the Gemini text models Hive
	// offers, and supplies those it can call.
	out, err := apiKeyRun(t, "good-vertex-AAAA\n", "add", "--config", config, "--kind", "vertex_api", "--project", "good-project-1")
	if err != nil || !strings.Contains(out, "gemini-4-neon, gemini-4-argon, gemini-4-gone...") {
		t.Fatalf("vertex: %s %v", out, err)
	}
	entry := egressAt(t, config)["vertex_api"].(map[string]any)
	if entry["project"] != "good-project-1" || !slices.Equal(anyStrings(entry["models"]), []string{"gemini-4-neon", "gemini-4-argon"}) {
		t.Fatalf("vertex_api = %v", entry)
	}
	if _, err := readEgressShape(defaultEgressPath(config)); err != nil {
		t.Fatal(err)
	}
	// Choosing models keeps the project.
	if out, err := apiKeyRun(t, "", "models", "--config", config, "--kind", "vertex_api", "--models", "gemini-4-neon"); err != nil {
		t.Fatal(err, out)
	}
	entry = egressAt(t, config)["vertex_api"].(map[string]any)
	if entry["project"] != "good-project-1" || !slices.Equal(anyStrings(entry["models"]), []string{"gemini-4-neon"}) {
		t.Fatalf("vertex_api = %v", entry)
	}
}

func TestMenuAddsAVertexKey(t *testing.T) {
	config, _ := apiKeyCLIFixture(t)
	m, out := menuFixture(t, "4\ngood-project-1\n\ngood-vertex-AAAA\n")
	m.configPath, m.egressPath = config, defaultEgressPath(config)
	if err := m.addKey(); err != nil {
		t.Fatal(err, out)
	}
	for _, want := range []string{"Google Cloud 项目 ID", "待核对模型", "gemini-4-neon, gemini-4-argon, gemini-4-gone", "Key 已添加"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("no %q in %s", want, out)
		}
	}
	entry := egressAt(t, config)["vertex_api"].(map[string]any)
	if entry["project"] != "good-project-1" || !slices.Equal(anyStrings(entry["models"]), []string{"gemini-4-neon", "gemini-4-argon"}) {
		t.Fatalf("vertex_api = %v", entry)
	}
}

func TestDesktopAddsClaudeGeminiAndVertexKeys(t *testing.T) {
	r, _ := newKeysRunner(t)
	ctx := context.Background()
	claude, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "claude_api", Key: "good-claude-AAAA"})
	if err != nil || !slices.Equal(claude.Models, []string{"claude-opus-5-5", "claude-sonnet-5-5"}) {
		t.Fatalf("claude = %+v, %v", claude, err)
	}
	if _, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "vertex_api", Key: "good-vertex-BBBB"}); refusalCode(err) != "invalid_request" {
		t.Fatalf("a Vertex AI key with no project: %v", err)
	}
	// The app names only the project; Bee checks the key with the Gemini
	// models Hive offers.
	vertex, err := r.addAPIKey(ctx, apiKeyRequest{Kind: "vertex_api", Key: "good-vertex-BBBB", Project: "good-project-1"})
	if err != nil || vertex.Project != "good-project-1" || !slices.Equal(vertex.Models, []string{"gemini-4-neon", "gemini-4-argon"}) {
		t.Fatalf("vertex = %+v, %v", vertex, err)
	}
	views, err := r.apiKeys(ctx)
	if err != nil || len(views) != 2 || views[1].Kind != "vertex_api" || views[1].Project != "good-project-1" {
		t.Fatalf("views = %+v, %v", views, err)
	}
	// Replacing it keeps the project.
	replaced, err := r.replaceAPIKey(ctx, vertex.ID, "good-vertex-CCCC")
	if err != nil || replaced.Last4 != "CCCC" || replaced.Project != "good-project-1" {
		t.Fatalf("replaced = %+v, %v", replaced, err)
	}
	if _, err := readEgressShape(defaultEgressPath(r.configPath)); err != nil {
		t.Fatal(err)
	}
}

// A key's page offers to re-enable it only while Hive holds it back for the
// provider's refusal.
func TestMenuReenablesAnOutOfCreditKey(t *testing.T) {
	config, hive := apiKeyCLIFixture(t)
	m, out := menuFixture(t, "1\n1\n\n0\n")
	m.configPath, m.egressPath = config, defaultEgressPath(config)
	m.depth = 1
	addKeysForMenu(t, m, map[string]string{"zhipu_api": "good-zhipu-AAAA"})
	views, _ := m.keyFiles().views()
	hive.refused[views[0].KeyFingerprint] = beewire.ReasonAPIKeyOutOfCredit
	if err := m.keyMenu(views[0].ID); err != nil {
		t.Fatal(err, out)
	}
	before, after, ok := strings.Cut(out.String(), "已重新启用")
	if !ok {
		t.Fatalf("not re-enabled: %s", out)
	}
	for _, want := range []string{"账户余额不足", "选择「重新启用此 Key」", "1  重新启用此 Key", "2  暂停 / 恢复接单", "4  删除此 Key"} {
		if !strings.Contains(before, want) {
			t.Fatalf("missing %q\n%s", want, before)
		}
	}
	// Drawn again, the page has the key back at work and no longer offers it.
	if !strings.Contains(after, "正在接单") || !strings.Contains(after, "1  暂停 / 恢复接单") || strings.Contains(after, "重新启用此 Key") {
		t.Fatalf("after: %s", after)
	}
	if calls := hive.recorded(); !slices.Equal(calls, []string{"RESUME zhipu_api " + views[0].KeyFingerprint[:8]}) {
		t.Fatalf("Hive calls = %v", calls)
	}
}

func TestMenuReenableSaysWhyItCannot(t *testing.T) {
	config, hive := apiKeyCLIFixture(t)
	m, out := menuFixture(t, "")
	m.configPath, m.egressPath = config, defaultEgressPath(config)
	addKeysForMenu(t, m, map[string]string{"zhipu_api": "good-zhipu-AAAA"})
	views, _ := m.keyFiles().views()
	id, print := views[0].ID, views[0].KeyFingerprint
	// A key at work is left alone: re-enabling would have Hive check it anew.
	if err := m.resumeAPIKey(id); err != nil || !strings.Contains(out.String(), "无需重新启用") || len(hive.recorded()) != 0 {
		t.Fatalf("a working key: %v %v\n%s", err, hive.recorded(), out)
	}
	hive.refused[print] = beewire.ReasonAPIKeyInvalid
	m.in.Reset(strings.NewReader("1\n"))
	hive.unknown = true
	if err := m.resumeAPIKey(id); err == nil || !strings.Contains(err.Error(), "没有带着这个 Key 连上 Hive") {
		t.Fatalf("a key no Bee here carries: %v", err)
	}
	m.in.Reset(strings.NewReader("1\n"))
	hive.unknown, hive.old = false, true
	if err := m.resumeAPIKey(id); err == nil || !strings.Contains(err.Error(), "控制台") {
		t.Fatalf("an older Hive: %v", err)
	}
}

// Re-enabling a key does not by itself put it back to work: what else holds
// it back is said, and waiting is advised only when waiting is enough.
func TestMenuReenableSaysWhatStillHoldsTheKey(t *testing.T) {
	const wait = "通常一两分钟后恢复接单"
	for _, c := range []struct {
		name          string
		left          []string
		want, without []string
	}{
		{"verifying", []string{beewire.ReasonAPIKeyUnverified}, []string{wait}, []string{"原因"}},
		{"paused too", []string{beewire.ReasonManuallyPaused, beewire.ReasonAPIKeyUnverified}, []string{"暂不可接单", "已暂停接单", "「暂停 / 恢复接单」", "还不知道这个 Key 能用哪些模型"}, []string{wait}},
		{"banned", []string{beewire.ReasonBanned}, []string{"暂不可接单", "请联系市场管理员"}, []string{wait}},
	} {
		t.Run(c.name, func(t *testing.T) {
			config, hive := apiKeyCLIFixture(t)
			m, out := menuFixture(t, "1\n")
			m.configPath, m.egressPath = config, defaultEgressPath(config)
			addKeysForMenu(t, m, map[string]string{"zhipu_api": "good-zhipu-AAAA"})
			views, _ := m.keyFiles().views()
			hive.refused[views[0].KeyFingerprint], hive.resumed = beewire.ReasonAPIKeyOutOfCredit, c.left
			if err := m.resumeAPIKey(views[0].ID); err != nil {
				t.Fatal(err, out)
			}
			_, after, ok := strings.Cut(out.String(), "已重新启用")
			if !ok {
				t.Fatalf("not re-enabled: %s", out)
			}
			for _, want := range c.want {
				if !strings.Contains(after, want) {
					t.Fatalf("missing %q\n%s", want, after)
				}
			}
			for _, not := range c.without {
				if strings.Contains(after, not) {
					t.Fatalf("shows %q\n%s", not, after)
				}
			}
		})
	}
}
