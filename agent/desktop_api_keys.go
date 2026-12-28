package bee

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tokhive/bee/beewire"
	"github.com/tokhive/tee/tee"
)

// The desktop app adds official API keys as it adds accounts: the key goes
// into a private file in the key's own directory under accounts/, the egress
// configuration names that file, and api_keys.json records what to show for
// it. Neither file holds the key, and the control interface never returns it.
// Keys an operator wrote into the egress configuration by hand are listed
// too, but only the desktop app's own keys may be changed here.

// apiKeyPlatforms are the official keys Bee adds, by the egress field and
// Hive platform that name them.
var apiKeyPlatforms = map[string]*officialAPIPlatform{
	"openai_api":   &openaiAPI,
	"claude_api":   &claudeAPI,
	"gemini_api":   &geminiAPI,
	"vertex_api":   &vertexAPI,
	"zhipu_api":    &zhipuAPI,
	"zhipu_coding": &zhipuCoding,
	"kimi_coding":  &kimiCoding,
	"kimi_api":     &kimiAPI,
	"deepseek_api": &deepseekAPI,
}

// apiKeyKinds lists apiKeyPlatforms in the order the app, bee api-key and
// the menu show them.
var apiKeyKinds = []string{"openai_api", "claude_api", "gemini_api", "vertex_api", "zhipu_api", "zhipu_coding", "kimi_coding", "kimi_api", "deepseek_api"}

type apiKeyRecord struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Name string `json:"name,omitempty"`
	// Last4 is the key's last four characters, for telling keys apart.
	Last4       string    `json:"last4"`
	Fingerprint string    `json:"fingerprint"`
	AddedAt     time.Time `json:"added_at"`
	// Listed are the models the key's listing showed when it was checked,
	// which Choose models offers even when the selection leaves them out.
	Listed []string `json:"listed,omitempty"`
}

type apiKeysFile struct {
	Keys []apiKeyRecord `json:"keys"`
}

const (
	apiKeyManagedDesktop = "desktop"
	apiKeyManagedEgress  = "egress"
)

// apiKeyView is one key as the control interface shows it.
type apiKeyView struct {
	ID             string `json:"id"`
	Kind           string `json:"kind"`
	Name           string `json:"name,omitempty"`
	Last4          string `json:"last4,omitempty"`
	KeyFingerprint string `json:"key_fingerprint,omitempty"`
	// Managed is "desktop" for a key the app added, which it may change,
	// and "egress" for one written into the egress configuration by hand.
	Managed string     `json:"managed"`
	AddedAt *time.Time `json:"added_at,omitempty"`
	// Models are the models the egress configuration selects for the key;
	// the OpenAI API keys share one selection.
	Models []string `json:"models"`
	// Project is a Vertex AI key's Google Cloud project.
	Project string `json:"project,omitempty"`
	// Supply is what Hive says of the key, absent while it cannot be asked.
	Supply  *beewire.OfficialAPISupply `json:"supply,omitempty"`
	Problem *controlProblem            `json:"problem,omitempty"`
	// SubmissionProblem is what kept Bee from handing Hive the key the last
	// time it tried.
	SubmissionProblem *controlProblem `json:"submission_problem,omitempty"`
	// Usage, for a Zhipu, Kimi or DeepSeek key, is what its vendor last said it has
	// left: a plan's quota windows, a pay-as-you-go account's balance.
	Usage *keyUsage `json:"usage,omitempty"`
	// ListedModels are the models the key's listing showed when the app
	// added or replaced it; a key written by hand has none.
	ListedModels []string `json:"listed_models,omitempty"`
	// UnselectedModels, in the answer to adding an OpenAI API key, are
	// the models it reaches that the selection the keys share leaves out.
	UnselectedModels []string `json:"unselected_models,omitempty"`
	file             string
}

type apiKeyRequest struct {
	Kind string `json:"kind"`
	Key  string `json:"key"`
	Name string `json:"name,omitempty"`
	// Project and Models are a Vertex AI key's: the Google Cloud project
	// its calls name, and the models to check it with, since Vertex AI
	// lists no models to an API key.
	Project string   `json:"project,omitempty"`
	Models  []string `json:"models,omitempty"`
}

// apiKeyCheck is what a key's model listing showed.
type apiKeyCheck struct {
	Kind   string   `json:"kind"`
	Models []string `json:"models"`
	Last4  string   `json:"last4"`
}

// apiKeyManager is what the control interface needs to manage API keys.
type apiKeyManager interface {
	apiKeys(ctx context.Context) ([]apiKeyView, error)
	checkAPIKey(ctx context.Context, request apiKeyRequest) (apiKeyCheck, error)
	addAPIKey(ctx context.Context, request apiKeyRequest) (apiKeyView, error)
	renameAPIKey(ctx context.Context, id, name string) (apiKeyView, error)
	replaceAPIKey(ctx context.Context, id, key string) (apiKeyView, error)
	selectAPIKeyModels(ctx context.Context, kind string, models []string) error
	pauseAPIKey(ctx context.Context, id string, paused bool) (beewire.OfficialAPISupply, error)
	resumeAPIKey(ctx context.Context, id string) (beewire.OfficialAPISupply, error)
	removeAPIKey(ctx context.Context, id string) error
}

func apiKeysPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "api_keys.json")
}

// apiKeyFile is where the app keeps the key with id.
func apiKeyFile(configPath, id string) string {
	return filepath.Join(importDirectory(configPath, id), "key")
}

func readAPIKeys(configPath string) ([]apiKeyRecord, error) {
	path := apiKeysPath(configPath)
	file, err := openRegularNoFollow(path)
	if errors.Is(err, os.ErrNotExist) {
		return []apiKeyRecord{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if err := validatePrivateFile(file); err != nil {
		return nil, err
	}
	var stored apiKeysFile
	if err := json.NewDecoder(io.LimitReader(file, 1<<20)).Decode(&stored); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	if stored.Keys == nil {
		stored.Keys = []apiKeyRecord{}
	}
	return stored.Keys, nil
}

// recordAPIKeys is how adding a key records it; a test fails it.
var recordAPIKeys = writeAPIKeys

func writeAPIKeys(configPath string, records []apiKeyRecord) error {
	raw, err := json.MarshalIndent(apiKeysFile{Keys: records}, "", "  ")
	if err != nil {
		return err
	}
	return writePrivateFile(apiKeysPath(configPath), append(raw, '\n'), ".api-keys-*")
}

// singleKey reports a pasted key Bee can keep: one token with no space, of a
// form the TEE takes as a secret.
func singleKey(key string) bool {
	return key != "" && len(key) <= 1024 && strings.IndexFunc(key, unicode.IsSpace) < 0 &&
		(tee.Secret{Header: "authorization", Scheme: "Bearer", Token: key}).Validate() == nil
}

func last4(key string) string {
	if len(key) < 4 {
		return key
	}
	return key[len(key)-4:]
}

// keyEntry is one kind's entry of the egress configuration.
type keyEntry struct {
	KeyFile  string   `json:"key_file,omitempty"`
	KeyFiles []string `json:"key_files,omitempty"`
	Project  string   `json:"project,omitempty"`
	Models   []string `json:"models"`
}

func (e keyEntry) files() []string {
	if e.KeyFile != "" {
		return []string{e.KeyFile}
	}
	return e.KeyFiles
}

// keyEntries reads each kind's entry from the egress configuration, none
// when there is no configuration. A key file that cannot be read does not
// stop it: that key is shown with its problem, and can be replaced or
// removed.
func keyEntries(path string) (map[string]keyEntry, error) {
	entries := map[string]keyEntry{}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return entries, nil
	}
	if _, err := readEgressShape(path); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	for _, kind := range apiKeyKinds {
		if value, ok := fields[kind]; ok {
			var entry keyEntry
			if err := json.Unmarshal(value, &entry); err != nil {
				return nil, err
			}
			entries[kind] = entry
		}
	}
	return entries, nil
}

// apiKeys lists every key of the kinds the app adds, with what Hive says of
// each while the Bee is paired and connected, and what Zhipu says its keys
// have left. Hive and Zhipu are asked at once; each fills its own field.
func (r *desktopRunner) apiKeys(ctx context.Context) ([]apiKeyView, error) {
	views, err := r.keyViews(ctx)
	if err != nil {
		return nil, err
	}
	submissions := make([]func() (*controlProblem, bool), len(views))
	for i, view := range views {
		submissions[i] = r.status.watchSubmission(submissionKey(view.Kind, view.file), view.KeyFingerprint)
	}
	var wait sync.WaitGroup
	wait.Go(func() { r.keyUsage.fill(ctx, r.keyTransport(), r.keyListing, views) })
	state, binding := r.status.device()
	if binding == bindingPaired && r.status.currentConnection() == connectionConnected {
		keySupplies(ctx, r.client, state, views)
	}
	wait.Wait()
	for i := range views {
		views[i].SubmissionProblem, _ = submissions[i]()
	}
	return views, nil
}

// keyViews lists the keys without asking Hive.
func (r *desktopRunner) keyViews(context.Context) ([]apiKeyView, error) {
	return r.keyFiles().views()
}

// keyFiles are the files of this Bee's keys, reached as its sources reach
// the providers.
func (r *desktopRunner) keyFiles() apiKeyFiles {
	state, _ := r.status.device()
	return apiKeyFiles{configPath: r.configPath, transport: r.keyTransport(), listing: r.keyListing, hive: state.Hive}
}

// keyTransport reaches the official services as the Bee's sources do,
// through the proxy it uses.
func (r *desktopRunner) keyTransport() http.RoundTripper {
	return proxyTransport(r.egress.ConnectProxy)
}

// checkAPIKey reads the key's model listing, which costs nothing, and says
// which models it reaches, or why it cannot be added. It keeps nothing.
func (r *desktopRunner) checkAPIKey(ctx context.Context, request apiKeyRequest) (apiKeyCheck, error) {
	files := r.keyFiles()
	if err := files.vertexModels(ctx, &request, nil); err != nil {
		return apiKeyCheck{}, err
	}
	return files.check(ctx, request, "")
}

func keyLabel(view apiKeyView) string {
	name := view.Name
	if name == "" {
		name = apiKeyPlatforms[view.Kind].label
	}
	return name + " ·" + view.Last4
}

// addAPIKey checks the key, keeps it and starts supplying it. An OpenAI API
// key joins the others, up to 16, and the models they share grow by what it
// lists; Zhipu takes one key of each kind.
func (r *desktopRunner) addAPIKey(ctx context.Context, request apiKeyRequest) (apiKeyView, error) {
	r.accountsMu.Lock()
	defer r.accountsMu.Unlock()
	files := r.keyFiles()
	if err := files.vertexModels(ctx, &request, nil); err != nil {
		return apiKeyView{}, err
	}
	view, err := files.add(ctx, request)
	if err != nil {
		return apiKeyView{}, err
	}
	r.reloadKeySource(view.Kind, false)
	slog.Info("API key added", "module", "accounts", "platform", view.Kind, "fingerprint", view.KeyFingerprint[:12])
	r.status.publish(controlEvent{Name: "api_keys", Data: map[string]string{"added": view.ID}})
	return view, nil
}

// writeKeyEntry sets kind's entry in the egress configuration, or with nil
// removes it, adding or dropping the key's upstream with it. The caller holds
// lockEgress since it read the entry that this one replaces.
func writeKeyEntry(path, kind string, entry *keyEntry) error {
	target := apiKeyPlatforms[kind].target
	check := func() error { _, err := readEgressShape(path); return err }
	return editEgressLocked(path, check, func(map[string]json.RawMessage) error { return nil }, func(fields map[string]json.RawMessage, targets []string) []string {
		if entry == nil {
			delete(fields, kind)
			if slices.Contains(keyUpstreamsOf(fields), target) || slices.Contains(subscriptionUpstreamsOf(fields), target) {
				return targets
			}
			return slices.DeleteFunc(targets, func(t string) bool { return t == target })
		}
		encoded, _ := json.Marshal(entry)
		fields[kind] = encoded
		if !slices.Contains(targets, target) {
			targets = append(targets, target)
		}
		return targets
	})
}

// subscriptionUpstreamsOf are the upstreams of the subscription sources an
// egress file still in raw fields configures.
func subscriptionUpstreamsOf(fields map[string]json.RawMessage) []string {
	var targets []string
	for _, entry := range platformTargets {
		if _, ok := fields[entry.field]; ok {
			targets = append(targets, entry.target)
		}
	}
	return targets
}

// reloadKeySource restarts kind's source from its entry in the egress
// configuration. The running source keeps supplying until its replacement
// is ready; with stop, as when a key left the entry, it stops either way,
// so a removed key is never supplied again.
func (r *desktopRunner) reloadKeySource(kind string, stop bool) {
	next, err := r.keySource(kind)
	if err != nil {
		if stop {
			r.egress.sources().remove(kind)
		}
		slog.Warn("API key source not restarted", "module", "accounts", "platform", kind, "error", err.Error())
		return
	}
	r.egress.sources().remove(kind)
	if next == nil {
		return
	}
	if err := r.egress.sources().add(*next); err != nil {
		slog.Warn("API key source not restarted", "module", "accounts", "platform", kind, "error", err.Error())
	}
}

// keySource builds kind's source from its own entry, none when it has
// none. A problem elsewhere in the configuration, such as another kind's
// lost key file or the reseller's key, does not stop it.
func (r *desktopRunner) keySource(kind string) (*syncSource, error) {
	path := defaultEgressPath(r.configPath)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	sub, err := readEgressShape(path)
	if err != nil {
		return nil, err
	}
	// A key of this kind that cannot be read is reported under that key
	// when the source synchronizes; the others are supplied.
	sub.keysLater = true
	if !sub.keepOnlyKeySource(kind) {
		return nil, nil
	}
	if err := sub.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	sub.useStateDirectory(filepath.Dir(r.configPath))
	if err := sub.useDesktopProxy(r.configPath); err != nil {
		return nil, err
	}
	for _, source := range sub.fileSources() {
		if source.name == kind {
			source.targets = sub.Targets
			return &source, nil
		}
	}
	return nil, nil
}

// keepOnlyKeySource drops every key source but kind's, and the reseller's,
// and says whether kind has one.
func (cfg *egressConfig) keepOnlyKeySource(kind string) bool {
	found := false
	for _, source := range []struct {
		name  string
		field **officialAPISource
	}{{"openai_api", &cfg.OpenAIAPI}, {"claude_api", &cfg.ClaudeAPI}, {"gemini_api", &cfg.GeminiAPI}, {"vertex_api", &cfg.VertexAPI}, {"zhipu_api", &cfg.ZhipuAPI}, {"zhipu_coding", &cfg.ZhipuCoding}, {"kimi_coding", &cfg.KimiCoding}, {"kimi_api", &cfg.KimiAPI}, {"deepseek_api", &cfg.DeepSeekAPI}} {
		if source.name == kind {
			found = *source.field != nil
		} else {
			*source.field = nil
		}
	}
	cfg.Reseller = nil
	return found
}

// ownKey is the app's own key with id; the caller holds accountsMu.
func (r *desktopRunner) ownKey(_ context.Context, id string) (apiKeyView, error) {
	return r.keyFiles().own(id)
}

// updateKeyRecord changes the record of the key with id. The caller holds
// lockEgress, which keeps api_keys.json from other processes too: bee api-key
// add writes both files while this Bee runs.
func (r *desktopRunner) updateKeyRecord(id string, change func(*apiKeyRecord)) error {
	records, err := readAPIKeys(r.configPath)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(records, func(k apiKeyRecord) bool { return k.ID == id })
	if i < 0 {
		return refuse(http.StatusNotFound, "not_found", "no API key with this id")
	}
	change(&records[i])
	return writeAPIKeys(r.configPath, records)
}

func (r *desktopRunner) renameAPIKey(ctx context.Context, id, name string) (apiKeyView, error) {
	r.accountsMu.Lock()
	defer r.accountsMu.Unlock()
	name = strings.TrimSpace(name)
	if len([]rune(name)) > 40 {
		return apiKeyView{}, refuse(http.StatusBadRequest, "invalid_request", "name must be at most 40 characters")
	}
	unlock, err := lockEgress(defaultEgressPath(r.configPath))
	if err != nil {
		return apiKeyView{}, err
	}
	defer unlock()
	view, err := r.ownKey(ctx, id)
	if err != nil {
		return apiKeyView{}, err
	}
	if err := r.updateKeyRecord(id, func(k *apiKeyRecord) { k.Name = name }); err != nil {
		return apiKeyView{}, err
	}
	view.Name = name
	r.status.publish(controlEvent{Name: "api_keys", Data: map[string]string{"renamed": id}})
	return view, nil
}

// replaceAPIKey puts another key in the file of one the app added. The
// source reads the file on its next cycle, supplies the new key and
// withdraws the old one, as for a key an operator replaces by hand.
func (r *desktopRunner) replaceAPIKey(ctx context.Context, id, key string) (apiKeyView, error) {
	r.accountsMu.Lock()
	defer r.accountsMu.Unlock()
	view, err := r.ownKey(ctx, id)
	if err != nil {
		return apiKeyView{}, err
	}
	key = strings.TrimSpace(key)
	// A Vertex AI key goes in with its project, checked with the models Hive
	// offers, or the ones selected when Hive cannot be asked.
	files := r.keyFiles()
	request := apiKeyRequest{Kind: view.Kind, Key: key, Project: view.Project}
	if err := files.vertexModels(ctx, &request, view.Models); err != nil {
		return apiKeyView{}, err
	}
	checked, err := files.check(ctx, request, id)
	if err != nil {
		return apiKeyView{}, err
	}
	// The provider has answered; from here on only files are read and written.
	unlock, err := lockEgress(files.egressPath())
	if err != nil {
		return apiKeyView{}, err
	}
	defer unlock()
	// The same key may have been added while the provider was asked.
	if err := files.refuseAdded(key, id); err != nil {
		return apiKeyView{}, err
	}
	if err := writePrivateFile(view.file, []byte(key+"\n"), ".key-*"); err != nil {
		return apiKeyView{}, err
	}
	print := fingerprint(key)
	if err := r.updateKeyRecord(id, func(k *apiKeyRecord) { k.Last4, k.Fingerprint, k.Listed = checked.Last4, print, checked.Models }); err != nil {
		return apiKeyView{}, err
	}
	// Its source reads the file again on its next cycle.
	view.Last4, view.KeyFingerprint, view.Supply, view.Problem, view.ListedModels = checked.Last4, print, nil, nil, checked.Models
	slog.Info("API key replaced", "module", "accounts", "platform", view.Kind, "fingerprint", print[:12])
	r.status.publish(controlEvent{Name: "api_keys", Data: map[string]string{"replaced": id}})
	return view, nil
}

// selectAPIKeyModels sets the models a kind's keys supply; the OpenAI API
// keys share theirs.
func (r *desktopRunner) selectAPIKeyModels(ctx context.Context, kind string, models []string) error {
	r.accountsMu.Lock()
	defer r.accountsMu.Unlock()
	if err := r.keyFiles().selectModels(kind, models, true); err != nil {
		return err
	}
	r.reloadKeySource(kind, false)
	r.status.publish(controlEvent{Name: "api_keys", Data: map[string]string{"models": kind}})
	return nil
}

// keySupplyPath is where a Bee turns one of its Provider's keys of platform
// on and off in Hive.
func keySupplyPath(platform *officialAPIPlatform) string {
	return strings.TrimSuffix(platform.statusPath, "/status") + "/supply"
}

// pauseAPIKey turns the key's pause switch in Hive, the one the Provider's
// console turns. It changes no file, so a key in the egress configuration
// may be paused too.
func (r *desktopRunner) pauseAPIKey(ctx context.Context, id string, paused bool) (beewire.OfficialAPISupply, error) {
	view, err := r.keyFiles().find(id)
	if err != nil {
		return beewire.OfficialAPISupply{}, err
	}
	return r.pauseKey(ctx, view, paused)
}

func (r *desktopRunner) pauseKey(ctx context.Context, view apiKeyView, paused bool) (beewire.OfficialAPISupply, error) {
	var supply beewire.OfficialAPISupply
	state, binding := r.status.device()
	if binding != bindingPaired {
		return supply, refuse(http.StatusConflict, "not_paired", "this Bee is not paired with Hive")
	}
	input := map[string]any{"key_fingerprint": view.KeyFingerprint, "paused": paused}
	if err := callState(ctx, r.client, state, keySupplyPath(apiKeyPlatforms[view.Kind]), http.MethodPut, input, &supply); err != nil {
		if failure, ok := errors.AsType[*apiFailure](err); ok && failure.Status == http.StatusNotFound {
			if failure.Code == "official_api_key_not_registered" {
				return supply, refuse(http.StatusConflict, "api_key_not_registered", "Hive does not hold this key yet; try again once it is syncing")
			}
			// A Hive from before a Bee could pause its keys.
			return supply, refuse(http.StatusConflict, "api_key_pause_unsupported", "this Hive cannot pause one key from a Bee; pause it in the TokHive console")
		}
		return supply, refuse(http.StatusBadGateway, "pause_unconfirmed", err.Error())
	}
	r.status.publish(controlEvent{Name: "api_keys", Data: map[string]string{"paused": view.ID}})
	return supply, nil
}

// resumeAPIKey has Hive re-enable a key it stopped for an upstream refusal,
// such as an empty vendor balance, after the Provider fixed it.
func (r *desktopRunner) resumeAPIKey(ctx context.Context, id string) (beewire.OfficialAPISupply, error) {
	view, err := r.keyFiles().find(id)
	if err != nil {
		return beewire.OfficialAPISupply{}, err
	}
	state, binding := r.status.device()
	if binding != bindingPaired {
		return beewire.OfficialAPISupply{}, refuse(http.StatusConflict, "not_paired", "this Bee is not paired with Hive")
	}
	supply, err := resumeKey(ctx, r.client, state, view)
	if err != nil {
		return supply, err
	}
	slog.Info("API key re-enabled", "module", "accounts", "platform", view.Kind, "fingerprint", view.KeyFingerprint[:12])
	r.status.publish(controlEvent{Name: "api_keys", Data: map[string]string{"resumed": view.ID}})
	return supply, nil
}

// removeAPIKey stops supplying a key the app added and forgets it. Hive stops
// sending it work first and its streams are given time to finish; then its
// file goes, the source stops carrying it and Hive forgets it.
func (r *desktopRunner) removeAPIKey(ctx context.Context, id string) error {
	r.accountsMu.Lock()
	defer r.accountsMu.Unlock()
	view, err := r.ownKey(ctx, id)
	if err != nil {
		return err
	}
	platform := apiKeyPlatforms[view.Kind]
	state, binding := r.status.device()
	live := binding == bindingPaired && r.status.currentConnection() == connectionConnected
	if live && view.KeyFingerprint != "" {
		if _, err := r.pauseKey(ctx, view, true); err == nil {
			deadline := time.Now().Add(r.drainTimeout)
			for r.egress.activeStreams(platform.target) > 0 && time.Now().Before(deadline) {
				if pause(ctx, 200*time.Millisecond) != nil {
					return ctx.Err()
				}
			}
		}
	}
	files := r.keyFiles()
	unlisted, err := files.remove(view)
	if !unlisted {
		return err
	}
	// Not supplied any more, so its source stops and Hive forgets it even if
	// a file of it could not be deleted, which err then says.
	r.reloadKeySource(view.Kind, true)
	// The source no longer reads this file, so nothing else would clear what
	// kept its key from Hive.
	r.status.setSubmission(submissionKey(view.Kind, view.file), "", nil, controlEvent{Name: "api_keys", Data: map[string]string{"removed": id}})
	if binding == bindingPaired && view.KeyFingerprint != "" {
		if err := releaseKey(ctx, r.client, state, view); err != nil {
			// The key takes no more work: no Bee carries it.
			slog.Warn("Hive keeps the removed API key until it goes offline", "module", "accounts", "platform", view.Kind, "error", err.Error())
		}
	}
	if err != nil {
		return err
	}
	slog.Info("API key removed", "module", "accounts", "platform", view.Kind)
	r.status.publish(controlEvent{Name: "api_keys", Data: map[string]string{"removed": id}})
	return nil
}
