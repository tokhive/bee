package bee

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"

	"golang.org/x/term"
)

// apiKeyCommand is bee api-key: it lists, adds, reselects the models of and
// removes the official API keys this device supplies (OpenAI, Claude, Gemini
// and Vertex AI API keys, and Zhipu's two kinds), in the files the desktop
// app uses. A key is
// never taken as a command-line argument: it is typed without echo, piped
// in, or read from a file.
//
// A running Bee keeps the key sources it started with. Adding a key or
// choosing models works while it runs and takes effect when it starts
// again, as bee antigravity-login does; removing one refuses while it runs,
// since that Bee would keep supplying the key.
func apiKeyCommand(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(out, apiKeyUsage)
		if len(args) == 0 {
			return errors.New("bee api-key needs a subcommand: list, add, models, resume or remove")
		}
		return nil
	}
	sub, rest := args[0], args[1:]
	flags := flag.NewFlagSet("bee api-key "+sub, flag.ContinueOnError)
	flags.SetOutput(out)
	configPath := flags.String("config", "", "device configuration file")
	var kind, name, keyFile, models, project, id string
	var asJSON, yes bool
	switch sub {
	case "list":
		flags.BoolVar(&asJSON, "json", false, "print the keys as JSON")
	case "add":
		flags.StringVar(&kind, "kind", "", "key kind: "+kindChoices(apiKeyKinds))
		flags.StringVar(&name, "name", "", "a name to tell the key apart, at most 40 characters")
		flags.StringVar(&keyFile, "key-file", "", "read the key from this file instead of the terminal or standard input")
		flags.StringVar(&project, "project", "", "vertex_api only: the ID of the Google Cloud project the key belongs to")
		flags.StringVar(&models, "models", "", "vertex_api only: comma-separated models to check the key with; without it, the Gemini models Hive offers")
	case "models":
		flags.StringVar(&kind, "kind", "", "key kind: "+kindChoices(apiKeyKinds))
		flags.StringVar(&models, "models", "", "comma-separated model IDs to supply; without it, show the selection and the models the keys list")
	case "resume":
		flags.StringVar(&id, "id", "", "the key's id, as bee api-key list shows it")
	case "remove":
		flags.StringVar(&id, "id", "", "the key's id, as bee api-key list shows it")
		flags.BoolVar(&yes, "yes", false, "remove without asking")
	default:
		return fmt.Errorf("unknown bee api-key subcommand %q; use list, add, models, resume or remove", sub)
	}
	if err := flags.Parse(rest); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("bee api-key %s takes no arguments, got %q", sub, flags.Arg(0))
	}
	if *configPath == "" {
		*configPath = defaultConfigPath()
		if *configPath == "" {
			return errors.New("failed to locate user configuration directory; use --config")
		}
	}
	files := cliKeyFiles(*configPath)
	switch sub {
	case "list":
		return listAPIKeys(ctx, files, asJSON, out)
	case "add":
		return addAPIKeyCommand(ctx, files, apiKeyRequest{Kind: kind, Name: name, Project: project, Models: modelList(models)}, keyFile, out)
	case "models":
		return apiKeyModelsCommand(files, kind, models, out)
	case "resume":
		return resumeAPIKeyCommand(ctx, files, id, out)
	default:
		return removeAPIKeyCommand(ctx, files, id, yes, out)
	}
}

const apiKeyUsage = `bee api-key manages the official API keys this device supplies.

  bee api-key list [--json]
  bee api-key add --kind KIND [--name NAME] [--key-file PATH]
  bee api-key add --kind vertex_api --project ID [--models ID,ID,...] ...
  bee api-key models --kind KIND [--models ID,ID,...]
  bee api-key resume --id ID
  bee api-key remove --id ID [--yes]

KIND is openai_api, claude_api, gemini_api (a Google AI Studio key),
vertex_api (a Vertex AI key), zhipu_api (Zhipu pay-as-you-go key) or
zhipu_coding (Zhipu Coding Plan key). Up to 16 OpenAI API keys share one
model selection; every other kind takes one key. add checks the key with
its provider and supplies every model it lists. Vertex AI lists none to a
key, so a vertex_api key needs --project, the Google Cloud project it
belongs to, and is checked with each of --models, by default the Gemini
models Hive offers; it supplies those it can call. add asks for the key
without echoing it, or reads it from standard input or --key-file; it is
never an argument.
resume re-enables a key Hive stopped for the vendor's refusal, such as an
empty balance, once it is fixed; a running Bee must be carrying the key.
Each command takes --config PATH to use another device configuration.
`

// apiKeyCommandListing, set by tests, stands in for the providers' model
// listings.
var apiKeyCommandListing string

// cliKeyFiles reaches the providers through the proxy the egress
// configuration or the desktop app names, as bee run would.
func cliKeyFiles(configPath string) apiKeyFiles {
	files := apiKeyFiles{configPath: configPath, listing: apiKeyCommandListing, everyKind: true}
	shape := &egressConfig{}
	if _, err := os.Lstat(files.egressPath()); err == nil {
		if shape, err = readEgressShape(files.egressPath()); err != nil {
			return files
		}
	}
	// The desktop app's proxy applies before there is any egress.json.
	if shape.useDesktopProxy(configPath) == nil {
		files.transport = proxyTransport(shape.ConnectProxy)
	}
	return files
}

// apiKeyKindLabels name each kind for a person.
var apiKeyKindLabels = map[string]struct{ en, zh string }{
	"openai_api":   {"OpenAI API", "OpenAI API"},
	"claude_api":   {"Claude API", "Claude API"},
	"gemini_api":   {"Gemini API", "Gemini API"},
	"vertex_api":   {"Vertex AI API", "Vertex AI API"},
	"zhipu_api":    {"Zhipu pay-as-you-go", "智谱按量"},
	"zhipu_coding": {"Zhipu Coding Plan", "智谱 Coding Plan"},
}

func validKeyKind(kind string) error {
	if !slices.Contains(apiKeyKinds, kind) {
		return errors.New("--kind must be " + kindChoices(apiKeyKinds))
	}
	return nil
}

// modelList splits comma-separated model IDs, leaving out blanks.
func modelList(models string) []string {
	var list []string
	for _, model := range strings.Split(models, ",") {
		if model = strings.TrimSpace(model); model != "" && !slices.Contains(list, model) {
			list = append(list, model)
		}
	}
	return list
}

// vertexModels are the models a Vertex AI key is checked with: those the
// request names, or else the Gemini models Hive offers.
func vertexModels(ctx context.Context, configPath string, request *apiKeyRequest) error {
	if request.Kind != "vertex_api" || len(request.Models) > 0 {
		return nil
	}
	models, err := hiveGeminiModels(ctx, configPath)
	if err != nil {
		return fmt.Errorf("could not read the Gemini models Hive offers to check the key with (%v); name them with --models", err)
	}
	request.Models = models
	return nil
}

func listAPIKeys(ctx context.Context, files apiKeyFiles, asJSON bool, out io.Writer) error {
	views, err := files.views()
	if err != nil {
		return err
	}
	state, err := pairedState(files.configPath)
	paired := err == nil
	if paired {
		keySupplies(ctx, httpClient(), state, views)
	}
	if asJSON {
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		return encoder.Encode(views)
	}
	if len(views) == 0 {
		fmt.Fprintln(out, "No API key is added. Add one with bee api-key add --kind KIND, KIND being "+kindChoices(apiKeyKinds)+".")
		return nil
	}
	for _, view := range views {
		for _, line := range keyLines(view, paired, englishText) {
			fmt.Fprintln(out, line)
		}
	}
	return nil
}

func englishText(en, _ string) string { return en }

// keyLines describe one key: what it is, the models it supplies and what
// Hive says of it.
func keyLines(view apiKeyView, paired bool, text func(en, zh string) string) []string {
	label := apiKeyKindLabels[view.Kind]
	head := text(label.en, label.zh)
	if view.Name != "" {
		head += " · " + view.Name
	}
	if view.Last4 != "" {
		head += " · …" + view.Last4
	}
	by := text("added by Bee", "由 Bee 添加")
	if view.Managed != apiKeyManagedDesktop {
		by = text("written in the egress configuration", "手写在供给配置中")
	}
	lines := []string{head, "  id: " + view.ID + " (" + by + ")"}
	if view.KeyFingerprint != "" {
		lines = append(lines, text("  fingerprint: ", "  指纹：")+view.KeyFingerprint[:12]+"…")
	}
	lines = append(lines, text("  models: ", "  模型：")+strings.Join(view.Models, ", "))
	if view.Problem != nil {
		lines = append(lines, text("  problem: ", "  问题：")+view.Problem.Message+" ["+view.Problem.Code+"]")
	}
	switch {
	case view.Supply != nil && view.Supply.Ready && len(view.Supply.Reasons) == 0:
		lines = append(lines, text("  Hive: taking new work: ", "  Hive：正在接单：")+strings.Join(view.Supply.Models, ", "))
	case view.Supply != nil:
		var reasons []string
		for _, reason := range view.Supply.Reasons {
			if label, ok := officialReasonLabels[reason]; ok {
				reason = label
			}
			reasons = append(reasons, reason)
		}
		lines = append(lines, text("  Hive: not taking work: ", "  Hive：未接单：")+strings.Join(reasons, "; "))
	case paired:
		lines = append(lines, text("  Hive: state unknown", "  Hive：状态未知"))
	default:
		lines = append(lines, text("  Hive: not asked; this device is not paired", "  Hive：设备未配对，未查询"))
	}
	return lines
}

func addAPIKeyCommand(ctx context.Context, files apiKeyFiles, request apiKeyRequest, keyFile string, out io.Writer) error {
	kind := request.Kind
	if err := validKeyKind(kind); err != nil {
		return err
	}
	if kind == "vertex_api" && strings.TrimSpace(request.Project) == "" {
		return errors.New("--project is required for a vertex_api key: the ID of the Google Cloud project it belongs to")
	}
	if kind != "vertex_api" && (request.Project != "" || len(request.Models) > 0) {
		return errors.New("--project and --models are for a vertex_api key only")
	}
	if err := vertexModels(ctx, files.configPath, &request); err != nil {
		return err
	}
	key, err := keyInput(ctx, keyFile, out)
	if err != nil {
		return err
	}
	unlock, running, err := holdUnlessRunning(files.configPath)
	if err != nil {
		return err
	}
	defer unlock()
	request.Key = key
	if kind == "vertex_api" {
		fmt.Fprintf(out, "Checking the key in project %s with %s...\n", strings.TrimSpace(request.Project), strings.Join(request.Models, ", "))
	}
	view, err := files.add(ctx, request)
	if err != nil {
		return err
	}
	label := apiKeyKindLabels[kind].en
	fmt.Fprintf(out, "Added the %s key …%s (id %s).\n", label, view.Last4, view.ID)
	fmt.Fprintf(out, "Models supplied: %s\n", strings.Join(view.Models, ", "))
	if len(view.UnselectedModels) > 0 {
		fmt.Fprintf(out, "It also lists %s, which the OpenAI API keys' selection leaves out; add them with bee api-key models.\n", strings.Join(view.UnselectedModels, ", "))
	}
	fmt.Fprintln(out, restartLine(running))
	return nil
}

func apiKeyModelsCommand(files apiKeyFiles, kind, models string, out io.Writer) error {
	if err := validKeyKind(kind); err != nil {
		return err
	}
	if strings.TrimSpace(models) == "" {
		views, err := files.views()
		if err != nil {
			return err
		}
		selected, listed := kindModels(views, kind)
		if selected == nil {
			return fmt.Errorf("no %s key is added", apiKeyKindLabels[kind].en)
		}
		fmt.Fprintf(out, "Selected: %s\n", strings.Join(selected, ", "))
		if len(listed) > 0 {
			fmt.Fprintf(out, "Listed for the keys when they were added: %s\n", strings.Join(listed, ", "))
		}
		fmt.Fprintf(out, "Change it with bee api-key models --kind %s --models ID,ID,...\n", kind)
		return nil
	}
	chosen := modelList(models)
	unlock, running, err := holdUnlessRunning(files.configPath)
	if err != nil {
		return err
	}
	defer unlock()
	if err := files.selectModels(kind, chosen, false); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s keys now supply: %s\n", apiKeyKindLabels[kind].en, strings.Join(chosen, ", "))
	fmt.Fprintln(out, restartLine(running))
	return nil
}

// kindModels are the models a kind's keys supply, nil without a key of the
// kind, and the other models their listings showed when they were added.
func kindModels(views []apiKeyView, kind string) (selected, listed []string) {
	for _, view := range views {
		if view.Kind != kind {
			continue
		}
		if selected == nil {
			selected = slices.Clone(view.Models)
		}
		for _, model := range view.ListedModels {
			if !slices.Contains(selected, model) && !slices.Contains(listed, model) {
				listed = append(listed, model)
			}
		}
	}
	return selected, listed
}

func removeAPIKeyCommand(ctx context.Context, files apiKeyFiles, id string, yes bool, out io.Writer) error {
	if id == "" {
		return errors.New("--id is required; bee api-key list shows each key's id")
	}
	unlock, err := lockDevice(files.configPath)
	if err != nil {
		return err
	}
	defer unlock()
	view, err := files.find(id)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "%s key …%s (id %s).\n", apiKeyKindLabels[view.Kind].en, view.Last4, view.ID)
	if view.Managed == apiKeyManagedDesktop {
		fmt.Fprintln(out, "Removing it stops supplying it, has Hive forget it and deletes the copy Bee keeps.")
	} else {
		fmt.Fprintf(out, "Removing it stops supplying it and has Hive forget it; the key file %s is left where it is.\n", view.file)
	}
	if !yes {
		ok, err := confirmAnswer(out, "Remove it? [y/N]: ", "pass --yes to remove the key")
		if err != nil {
			return err
		}
		if !ok {
			fmt.Fprintln(out, "Nothing was changed.")
			return nil
		}
	}
	warning, err := removeKeyHere(ctx, files, view)
	if err != nil {
		return err
	}
	if warning != "" {
		fmt.Fprintln(out, warning)
	}
	fmt.Fprintln(out, "Removed the key. Start Bee again to keep supplying the rest.")
	return nil
}

// resumeAPIKeyCommand has Hive re-enable a key it stopped sending work for
// an upstream refusal, such as the vendor's balance running out, after the
// Provider fixed it. It changes no file, so it runs beside a running Bee,
// which must be carrying the key.
func resumeAPIKeyCommand(ctx context.Context, files apiKeyFiles, id string, out io.Writer) error {
	if id == "" {
		return errors.New("--id is required; bee api-key list shows each key's id")
	}
	view, err := files.find(id)
	if err != nil {
		return err
	}
	state, err := pairedState(files.configPath)
	if err != nil {
		return err
	}
	supply, err := resumeKey(ctx, httpClient(), state, view)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Hive re-enabled the %s key …%s (id %s).\n", apiKeyKindLabels[view.Kind].en, view.Last4, view.ID)
	if supply.Ready {
		fmt.Fprintln(out, "It is taking new work.")
	} else if len(supply.Reasons) > 0 {
		fmt.Fprintf(out, "It is not taking new work yet: %s.\n", strings.Join(supply.Reasons, ", "))
	}
	return nil
}

// removeKeyHere removes a key while no Bee runs with the configuration: it
// leaves the egress configuration, Hive forgets it, and a key Bee added is
// deleted. A Hive that cannot be asked keeps the key until it goes offline,
// which the warning says.
func removeKeyHere(ctx context.Context, files apiKeyFiles, view apiKeyView) (warning string, err error) {
	if err := files.unlist(view); err != nil {
		return "", err
	}
	if state, err := pairedState(files.configPath); err == nil && view.KeyFingerprint != "" {
		if err := releaseKey(ctx, httpClient(), state, view); err != nil {
			var failure *apiFailure
			if !errors.As(err, &failure) || failure.Status != http.StatusNotFound {
				warning = "Hive did not confirm forgetting the key (" + err.Error() + "); it takes no work, since no Bee carries it, and Hive drops it once it is offline."
			}
		}
	}
	return warning, files.discard(view)
}

// holdUnlessRunning takes the device configuration's lock for a change a
// running Bee picks up when it starts again; running says that one holds it.
func holdUnlessRunning(configPath string) (unlock func(), running bool, err error) {
	unlock, err = lockState(configPath)
	if errors.Is(err, errLockHeld) {
		return func() {}, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	return unlock, false, nil
}

func restartLine(running bool) string {
	if running {
		return "Bee is running with this configuration: restart it (the background service, bee run or the desktop app) to start supplying the change."
	}
	return "Bee supplies it from its next start (bee start)."
}

// keyInput reads the key from keyFile, or else from the terminal without
// echo, or from standard input when it is not a terminal.
func keyInput(ctx context.Context, keyFile string, out io.Writer) (string, error) {
	if keyFile != "" {
		file, err := os.Open(keyFile)
		if err != nil {
			return "", err
		}
		defer file.Close()
		raw, err := io.ReadAll(io.LimitReader(file, 4096))
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(raw)), nil
	}
	if file, ok := setupInput.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		fmt.Fprint(out, "Paste the key (it is not shown): ")
		key, err := readHidden(ctx, file)
		fmt.Fprintln(out)
		return key, err
	}
	line, err := bufio.NewReader(io.LimitReader(setupInput, 4096)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if strings.TrimSpace(line) == "" {
		return "", errors.New("no key given; type it at the prompt, pipe it in or pass --key-file")
	}
	return strings.TrimSpace(line), nil
}

// readHidden reads a line from the terminal without echoing it. Stopped by
// ctx, as by Ctrl-C, it gives the terminal its echo back before returning.
func readHidden(ctx context.Context, file *os.File) (string, error) {
	fd := int(file.Fd())
	saved, err := term.GetState(fd)
	if err != nil {
		return "", err
	}
	type answer struct {
		raw []byte
		err error
	}
	done := make(chan answer, 1)
	go func() {
		raw, err := term.ReadPassword(fd)
		done <- answer{raw, err}
	}()
	select {
	case <-ctx.Done():
		term.Restore(fd, saved)
		return "", ctx.Err()
	case a := <-done:
		return strings.TrimSpace(string(a.raw)), a.err
	}
}

// confirmAnswer asks a yes-or-no question on setupInput; without a terminal
// or an answer it refuses, naming the flag that skips the question.
func confirmAnswer(out io.Writer, prompt, skip string) (bool, error) {
	if file, ok := setupInput.(*os.File); ok {
		if info, err := file.Stat(); err != nil || info.Mode()&os.ModeCharDevice == 0 {
			return false, errors.New("no terminal to confirm in; " + skip)
		}
	}
	fmt.Fprint(out, prompt)
	answer, err := bufio.NewReader(io.LimitReader(setupInput, 256)).ReadString('\n')
	if errors.Is(err, io.EOF) && strings.TrimSpace(answer) == "" {
		// /dev/null and closed pipes pass as terminals but never answer.
		return false, errors.New("no answer to confirm with; " + skip)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes", nil
}
