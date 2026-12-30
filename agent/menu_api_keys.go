package bee

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/tokhive/bee/beewire"
	"golang.org/x/term"
)

// The API keys page manages the official API keys this device supplies, as
// bee api-key does and in the same files.

func (m *managementMenu) apiKeys() error {
	var problem error
	return m.loopBuilt(m.text("API keys (Zhipu / OpenAI)", "API Key（智谱 / OpenAI）"), func() {
		if problem != nil {
			m.reportError(problem)
		}
	}, func() []menuAction {
		// Each key is an item, named by what this machine knows of it, so
		// the list opens without waiting on Hive; its page asks Hive.
		var views []apiKeyView
		views, problem = m.keyFiles().views()
		var actions []menuAction
		for _, view := range views {
			label := m.keyName(view) + "  " + m.styled("90", fmt.Sprintf(m.text("%d models", "%d 个模型"), len(view.Models)))
			actions = append(actions, menuAction{label, label, func() error { return m.keyMenu(view.ID) }})
		}
		return append(actions, menuAction{"Add a key", "添加 Key", m.addKey})
	})
}

func (m *managementMenu) keyFiles() apiKeyFiles { return cliKeyFiles(m.configPath) }

// keyView is the key with this id as the files say now; ok is false once it
// is gone.
func (m *managementMenu) keyView(id string) (apiKeyView, bool, error) {
	views, err := m.keyFiles().views()
	if err != nil {
		return apiKeyView{}, false, err
	}
	for _, view := range views {
		if view.ID == id {
			return view, true, nil
		}
	}
	return apiKeyView{}, false, nil
}

// keyMenu is one key's page: what it is and what Hive says of it, then what
// can be done with it.
func (m *managementMenu) keyMenu(id string) error {
	view, ok, err := m.keyView(id)
	if err != nil || !ok {
		return err
	}
	// Asked once each time the page is drawn, for its items and its details.
	var page keyPage
	return m.loopBuilt(m.keyName(view), func() { m.drawKeyPage(page) }, func() []menuAction {
		page = m.readKeyPage(id)
		if page.err != nil || !page.ok {
			// Removed: the page says so and offers only the way back.
			return nil
		}
		// The items stay on screen after a removal until the page is drawn
		// again, so each checks the key is still there.
		present := func(run func() error) func() error {
			return func() error {
				if _, ok, err := m.keyView(id); err != nil || !ok {
					if err == nil {
						m.note("This key has been removed.", "这个 Key 已删除。")
					}
					return err
				}
				return run()
			}
		}
		var actions []menuAction
		if page.view.Supply != nil && keyRefused(page.view.Supply.Reasons) {
			// What the page says to do next, so it comes first.
			actions = append(actions, menuAction{"Re-enable this key · online", "重新启用此 Key · 联网操作", present(func() error { return m.resumeAPIKey(id) })})
		}
		return append(actions, []menuAction{
			{"Pause or resume new work · online", "暂停 / 恢复接单 · 联网查询", present(func() error { return m.toggleKeyPause(id) })},
			{"Choose models", "选择共享模型", present(func() error { return m.chooseKeyModels(view.Kind) })},
			{"Remove this key", "删除此 Key", present(func() error { return m.removeKey(id) })},
		}...)
	})
}

// keyPage is a key as its page shows it: ok is false once the key is gone,
// and paired says Hive was asked about it.
type keyPage struct {
	view       apiKeyView
	ok, paired bool
	err        error
}

// readKeyPage reads the key with this id, with what Hive says of it.
func (m *managementMenu) readKeyPage(id string) (page keyPage) {
	page.view, page.ok, page.err = m.keyView(id)
	if page.err != nil || !page.ok {
		return page
	}
	if state, err := pairedState(m.configPath); err == nil {
		page.paired = true
		views := []apiKeyView{page.view}
		keySupplies(m.ctx, httpClient(), state, views)
		page.view = views[0]
	}
	return page
}

func (m *managementMenu) drawKeyPage(page keyPage) {
	switch {
	case page.err != nil:
		m.reportError(page.err)
		return
	case !page.ok:
		m.note("This key has been removed.", "这个 Key 已删除。")
		return
	}
	view := page.view
	rows := append(m.keyRows(view, page.paired, m.localRun()), [3]string{"Models supplied", "共享模型", strings.Join(view.Models, ", ")})
	if view.KeyFingerprint != "" {
		rows = append(rows, [3]string{"Fingerprint", "指纹", view.KeyFingerprint[:12] + "…"})
	}
	added := m.text("added by Bee", "由 Bee 添加")
	if view.Managed != apiKeyManagedDesktop {
		added = m.text("written in the supply file", "手写在供给配置中")
	}
	m.fields(append(rows, [3]string{"Key ID", "Key ID", view.ID + " · " + added})...)
	if view.Kind == "openai_api" {
		m.note("The OpenAI API keys share one model selection.", "OpenAI API 的 Key 共用一份模型选择。")
	}
}

// keyKind asks which kind of key; empty when the person goes back.
func (m *managementMenu) keyKind(kinds []string) (string, error) {
	var labels []string
	for _, kind := range kinds {
		label := apiKeyKindLabels[kind]
		labels = append(labels, m.text(label.en, label.zh)+"  ("+kind+")")
	}
	n, err := m.pick(m.text("Key kind: ", "请选择 Key 类型："), labels, m.text("Back", "返回上级"))
	if err != nil || n == 0 {
		return "", err
	}
	return kinds[n-1], nil
}

// keyWhere says where a key of each kind comes from.
var keyWhere = map[string]struct{ en, zh string }{
	"openai_api":   {"Create one on the API keys page of platform.openai.com.", "在 platform.openai.com 的 API keys 页面创建。"},
	"claude_api":   {"Create one on the API keys page of console.anthropic.com.", "在 console.anthropic.com 的 API Keys 页面创建。"},
	"gemini_api":   {"Create one in Google AI Studio (aistudio.google.com).", "在 Google AI Studio（aistudio.google.com）创建。"},
	"vertex_api":   {"A Vertex AI express-mode key, or a Google Cloud API key bound to a service account allowed to call Vertex AI. You also need the ID of the project it belongs to.", "Vertex AI express mode 的 Key，或绑定了服务账号（需有调用 Vertex AI 的权限）的 Google Cloud API Key。还需要 Key 所在项目的 ID。"},
	"zhipu_api":    {"Create one on the API keys page of open.bigmodel.cn; it is billed by use.", "在 open.bigmodel.cn 的 API Keys 页面创建，按量计费。"},
	"zhipu_coding": {"Find the plan's key on Zhipu's Coding Plan page.", "在智谱 Coding Plan 页面上找到套餐的 Key。"},
	"kimi_coding":  {"Create one in the Kimi Code console (www.kimi.com/code), with a membership that includes Kimi Code. Turn Extra Usage off there, or cap it: while it is on, Kimi charges your balance once the plan's quota is spent.", "在 Kimi Code 控制台（www.kimi.com/code）创建，需要含 Kimi Code 的会员。请在那里关掉 Extra Usage，或设置上限：开着时，套餐额度用完后 Kimi 会从你的余额扣费。"},
	"kimi_api":     {"Create one on the API keys page of platform.kimi.com; it is billed by use. Top up at least ¥50 in total first: below that Kimi allows 3 requests a minute.", "在 platform.kimi.com 的 API Keys 页面创建，按量计费。先累计充值满 50 元：不到 50 元时 Kimi 每分钟只允许 3 次请求。"},
	"deepseek_api": {"Create one on the API keys page of platform.deepseek.com; it is billed by use. DeepSeek's terms forbid sharing a key with others and hold its owner to what is sent through it: by adding one you accept that risk.", "在 platform.deepseek.com 的 API keys 页面创建，按量计费。DeepSeek 的协议不允许与他人共享 Key，并要求 Key 的所有者对经它发送的内容负责；添加即表示你接受这一风险。"},
}

func (m *managementMenu) addKey() error {
	m.page(m.text("Add a key", "添加 Key"))
	m.note("Up to 16 OpenAI API keys share one model selection; every other kind takes one key.", "OpenAI API 最多可添加 16 个 Key，共用一份模型选择；其他类型每种只能添加一个。")
	kind, err := m.keyKind(apiKeyKinds)
	if err != nil || kind == "" {
		if err == nil {
			return m.back()
		}
		return err
	}
	where := keyWhere[kind]
	m.note(where.en, where.zh)
	request := apiKeyRequest{Kind: kind}
	if kind == "vertex_api" {
		ok, err := m.vertexRequest(&request)
		if err != nil || !ok {
			return err
		}
	}
	name, err := m.ask("Name (optional, Enter to skip): ", "名称（可选，回车跳过）：")
	if err != nil {
		return err
	}
	key, err := m.secret("  " + m.text("Paste the key (it is not shown): ", "粘贴 Key（输入内容不会显示）："))
	if err != nil {
		return err
	}
	if key == "" {
		m.note("No key entered; nothing was changed.", "未输入 Key，未做任何更改。")
		return nil
	}
	request.Name, request.Key = name, key
	if kind == "vertex_api" {
		m.note("Checking each model with Vertex AI (a free token count)...", "正在逐个向 Vertex AI 核对模型（只计算 Token 数，不收费）…")
	} else {
		m.note("Checking the key with its provider...", "正在向服务商校验 Key…")
	}
	unlock, running, err := holdUnlessRunning(m.configPath)
	if err != nil {
		return err
	}
	view, err := m.keyFiles().add(m.ctx, request)
	unlock()
	if err != nil {
		return err
	}
	m.ui.status(m.out, "✓", "32", "Key added.", "Key 已添加。")
	rows := [][3]string{{"Key", "Key", "…" + view.Last4}, {"Models supplied", "共享模型", strings.Join(view.Models, ", ")}}
	if len(view.UnselectedModels) > 0 {
		rows = append(rows, [3]string{"Also listed, not selected", "可用但未选中", strings.Join(view.UnselectedModels, ", ")})
	}
	m.fields(rows...)
	if len(view.UnselectedModels) > 0 {
		ok, err := m.confirm(m.text("Choose the models the keys of this kind supply now?", "现在调整这类 Key 的共享模型？"))
		if err != nil {
			return err
		}
		if ok {
			// The choice is supplied together with the key.
			return m.chooseKeyModels(kind)
		}
	}
	return m.applyKeyChange(running)
}

// vertexRequest asks for what a Vertex AI key needs besides itself: its
// project, and the models to check it with, which are the Gemini models Hive
// offers unless Hive cannot be asked. ok is false when the person gave none.
func (m *managementMenu) vertexRequest(request *apiKeyRequest) (ok bool, err error) {
	project, err := m.ask("Google Cloud project ID: ", "Google Cloud 项目 ID：")
	if err != nil {
		return false, err
	}
	if project == "" {
		m.note("No project entered; nothing was changed.", "未输入项目 ID，未做任何更改。")
		return false, nil
	}
	if !beewire.ValidProjectID(project) {
		m.note("That is not a Google Cloud project ID, such as my-project-123456; nothing was changed.", "项目 ID 格式不对（例如 my-project-123456），未做任何更改。")
		return false, nil
	}
	request.Project = project
	err = m.keyFiles().vertexModels(m.ctx, request, nil)
	models := request.Models
	if err == nil {
		request.Models = models
		m.field("Models to check", "待核对模型", strings.Join(models, ", "))
		return true, nil
	}
	m.note(fmt.Sprintf("Could not read the Gemini models Hive offers: %v", err), fmt.Sprintf("无法从 Hive 读取 Gemini 模型：%v", err))
	answer, err := m.ask("Models to check, separated by commas: ", "要核对的模型，用逗号分隔：")
	if err != nil {
		return false, err
	}
	request.Models = modelList(strings.ReplaceAll(answer, "，", ","))
	if len(request.Models) == 0 {
		m.note("No model entered; nothing was changed.", "未输入模型，未做任何更改。")
		return false, nil
	}
	return true, nil
}

// chooseKeyModels asks which models the keys of this kind supply.
func (m *managementMenu) chooseKeyModels(kind string) error {
	m.page(m.text("Choose models", "选择共享模型"))
	files := m.keyFiles()
	views, err := files.views()
	if err != nil {
		return err
	}
	selected, listed := kindModels(views, kind)
	candidates := append(slices.Clone(selected), listed...)
	for i, model := range candidates {
		mark := "  "
		if slices.Contains(selected, model) {
			mark = "✓ "
		}
		m.option(i+1, mark+model)
	}
	m.note("Enter the numbers to supply, separated by commas or spaces; you may also type other model IDs. Enter keeps the selection.", "输入要共享的模型编号，用逗号或空格分隔；也可以直接输入其他模型 ID。直接回车保持不变。")
	answer, err := m.ask("Models: ", "模型：")
	if err != nil {
		return err
	}
	if answer == "" {
		m.note("Selection kept.", "已保持原有选择。")
		return nil
	}
	var chosen []string
	for _, item := range strings.FieldsFunc(answer, func(r rune) bool { return r == ',' || r == ' ' || r == '，' }) {
		model := item
		if n, err := strconv.Atoi(item); err == nil {
			if n < 1 || n > len(candidates) {
				return fmt.Errorf(m.text("no model numbered %d", "没有编号为 %d 的模型"), n)
			}
			model = candidates[n-1]
		}
		if !slices.Contains(chosen, model) {
			chosen = append(chosen, model)
		}
	}
	unlock, running, err := holdUnlessRunning(m.configPath)
	if err != nil {
		return err
	}
	err = files.selectModels(kind, chosen, false)
	unlock()
	if err != nil {
		return err
	}
	m.ui.status(m.out, "✓", "32", "Selection saved.", "模型选择已保存。")
	m.field("Models supplied", "共享模型", strings.Join(chosen, ", "))
	return m.applyKeyChange(running)
}

// removeKey removes the key with this id, after asking.
func (m *managementMenu) removeKey(id string) error {
	m.page(m.text("Remove this key", "删除此 Key"))
	files := m.keyFiles()
	view, ok, err := m.keyView(id)
	if err != nil {
		return err
	}
	if !ok {
		m.note("This key has been removed.", "这个 Key 已删除。")
		return nil
	}
	m.note(m.keyName(view), m.keyName(view))
	unlock, service, err := m.holdForRemoval()
	if err != nil {
		return err
	}
	defer unlock()
	summary := m.text("Remove this key? Bee stops supplying it and Hive forgets it.", "删除这个 Key？Bee 将停止共享它，Hive 也会注销它。")
	if view.Managed != apiKeyManagedDesktop {
		summary += "\n" + fmt.Sprintf(m.text("The key file %s is left where it is.", "Key 文件 %s 会保留。"), view.file)
	}
	if service {
		summary += "\n" + m.serviceRestartNote()
	}
	ok, err = m.confirm(summary)
	if err != nil || !ok {
		return err
	}
	return m.removeStopped(service, func() error {
		warning, err := removeKeyHere(m.ctx, files, view)
		if err != nil {
			return err
		}
		m.keyRemoved(warning)
		return nil
	})
}

// holdForRemoval makes sure no Bee supplies what is about to be removed: a
// running one keeps what it started with, so it stops first. It takes the
// device configuration's lock, or reports that the background service holds
// it, which removeStopped then stops; any other running Bee is an error, as
// it has to be stopped by hand.
func (m *managementMenu) holdForRemoval() (unlock func(), service bool, err error) {
	unlock, running, err := holdUnlessRunning(m.configPath)
	if err != nil || !running {
		return unlock, false, err
	}
	if state, err := m.serviceState(); err == nil && state.ActiveState == "active" {
		return unlock, true, nil
	}
	unlock, err = lockDevice(m.configPath)
	return unlock, false, err
}

func (m *managementMenu) serviceRestartNote() string {
	return m.text("The background service is stopped and started again; current work may be interrupted.", "后台服务会先停止再重新启动，可能中断当前任务。")
}

// errStayStopped wraps a removal's failure after which Bee must not start
// again, since it would undo the part that was done.
var errStayStopped = errors.New("Bee must stay stopped until this is settled")

// removeStopped runs remove under the lock holdForRemoval took, or, when
// the background service holds it, with that service stopped around it.
func (m *managementMenu) removeStopped(service bool, remove func() error) error {
	if !service {
		return remove()
	}
	if _, err := m.service.apply(m.ctx, "stop"); err != nil {
		return err
	}
	removed := func() error {
		held, err := lockDevice(m.configPath)
		if err != nil {
			return err
		}
		defer held()
		return remove()
	}()
	if errors.Is(removed, errStayStopped) {
		m.note("The background service stays stopped.", "后台服务保持停止。")
		return removed
	}
	// The service was running, so it starts again whether or not the
	// removal went through, unless it took the last thing supplied: then
	// egress.json is gone and the service would not start.
	if _, err := os.Lstat(m.egressPath); errors.Is(err, os.ErrNotExist) {
		m.note("Nothing is left to supply, so the background service stays stopped. Add a key or start supplying an account under Supplied accounts, then start it.", "已经没有可供给的内容，后台服务保持停止。请先添加 Key 或在「供给账号」中开始供给，再启动服务。")
		return removed
	}
	if _, err := m.service.apply(m.ctx, "start"); err != nil {
		return errors.Join(removed, fmt.Errorf("%s: %w", m.text("the background service did not start again; start it under Background service", "后台服务未能重新启动，请在「后台服务」中启动"), err))
	}
	return removed
}

// keyRemoved reports a removal and what Hive did not confirm about it.
func (m *managementMenu) keyRemoved(warning string) {
	m.ui.status(m.out, "✓", "32", "Key removed.", "Key 已删除。")
	if warning != "" {
		m.note(warning, warning)
	}
}

// applyKeyChange says when Bee supplies the change, and offers to restart
// the background service when that is the Bee running.
func (m *managementMenu) applyKeyChange(running bool) error {
	if !running {
		m.note("Bee supplies it from its next start.", "Bee 下次启动时开始生效。")
		return nil
	}
	if state, err := m.serviceState(); err == nil && state.ActiveState == "active" {
		m.note("The background service supplies the change after a restart.", "后台服务重启后生效。")
		return m.serviceAction("restart")
	}
	m.note("Bee is running with this configuration; restart it (bee run or the desktop app) to supply the change.", "Bee 正在使用这份配置运行；重启 Bee（bee run 或桌面 App）后生效。")
	return nil
}

// secret reads a line without echo from the terminal the menu runs in, or
// as a plain line when its input is not one.
func (m *managementMenu) secret(prompt string) (string, error) {
	if m.terminalIn != nil && m.in.Buffered() == 0 && term.IsTerminal(int(m.terminalIn.Fd())) {
		fmt.Fprint(m.out, prompt)
		value, err := readHidden(m.ctx, m.terminalIn)
		fmt.Fprintln(m.out)
		return value, inputError(err)
	}
	return m.line(prompt)
}
