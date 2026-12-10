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

// apiKeyPlatforms are the official keys the desktop app adds, by the egress
// field and Hive platform that name them.
var apiKeyPlatforms = map[string]*officialAPIPlatform{
	"openai_api":   &openaiAPI,
	"zhipu_api":    &zhipuAPI,
	"zhipu_coding": &zhipuCoding,
}

// apiKeyKinds lists apiKeyPlatforms in the order the app shows them.
var apiKeyKinds = []string{"openai_api", "zhipu_api", "zhipu_coding"}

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
	// Supply is what Hive says of the key, absent while it cannot be asked.
	Supply  *beewire.OfficialAPISupply `json:"supply,omitempty"`
	Problem *controlProblem            `json:"problem,omitempty"`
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
	checkAPIKey(ctx context.Context, kind, key string) (apiKeyCheck, error)
	addAPIKey(ctx context.Context, request apiKeyRequest) (apiKeyView, error)
	renameAPIKey(ctx context.Context, id, name string) (apiKeyView, error)
	replaceAPIKey(ctx context.Context, id, key string) (apiKeyView, error)
	selectAPIKeyModels(ctx context.Context, kind string, models []string) error
	pauseAPIKey(ctx context.Context, id string, paused bool) (beewire.OfficialAPISupply, error)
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
// each while the Bee is paired and connected.
func (r *desktopRunner) apiKeys(ctx context.Context) ([]apiKeyView, error) {
	views, err := r.keyViews(ctx)
	if err != nil {
		return nil, err
	}
	state, binding := r.status.device()
	if binding != bindingPaired || r.status.currentConnection() != connectionConnected {
		return views, nil
	}
	// Up to 18 keys: asked a few at a time, each answer kept in its view.
	var wait sync.WaitGroup
	slots := make(chan struct{}, 4)
	for i := range views {
		if views[i].KeyFingerprint == "" {
			continue
		}
		wait.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			var supply beewire.OfficialAPISupply
			path := apiKeyPlatforms[views[i].Kind].statusPath + "?key_fingerprint=" + views[i].KeyFingerprint
			if err := callState(ctx, r.client, state, path, http.MethodGet, nil, &supply); err == nil && supply.Platform == views[i].Kind {
				views[i].Supply = &supply
			}
		})
	}
	wait.Wait()
	return views, nil
}

// keyViews lists the keys without asking Hive.
func (r *desktopRunner) keyViews(ctx context.Context) ([]apiKeyView, error) {
	records, err := readAPIKeys(r.configPath)
	if err != nil {
		return nil, err
	}
	entries, err := keyEntries(defaultEgressPath(r.configPath))
	if err != nil {
		return nil, err
	}
	views := []apiKeyView{}
	for _, kind := range apiKeyKinds {
		entry, ok := entries[kind]
		if !ok {
			continue
		}
		for _, file := range entry.files() {
			view := apiKeyView{Kind: kind, Managed: apiKeyManagedEgress, Models: entry.Models, file: file}
			if view.Models == nil {
				view.Models = []string{}
			}
			if i := slices.IndexFunc(records, func(k apiKeyRecord) bool { return k.Kind == kind && apiKeyFile(r.configPath, k.ID) == file }); i >= 0 {
				record := records[i]
				view.ID, view.Name, view.Last4, view.KeyFingerprint, view.Managed = record.ID, record.Name, record.Last4, record.Fingerprint, apiKeyManagedDesktop
				view.ListedModels = record.Listed
				added := record.AddedAt
				view.AddedAt = &added
			}
			key, err := readStaticKeyFile(file, apiKeyPlatforms[kind].code+"-KEY")
			if err != nil {
				view.Problem = problemOf(err)
			} else {
				view.KeyFingerprint, view.Last4 = fingerprint(key), last4(key)
			}
			if view.ID == "" {
				// A key written by hand is named by its file, which stays put
				// while the key in it is replaced.
				view.ID = "egress_" + fingerprint(kind + "\x00" + file)[:16]
			}
			views = append(views, view)
		}
	}
	return views, nil
}

// keyTransport reaches the official services as the Bee's sources do,
// through the proxy it uses.
func (r *desktopRunner) keyTransport() http.RoundTripper {
	if r.egress.ConnectProxy == "" {
		return nil
	}
	address, err := localConnectProxy(r.egress.ConnectProxy)
	if err != nil {
		return nil
	}
	return officialTransport(address)
}

// checkAPIKey reads the key's model listing, which costs nothing, and says
// which models it reaches, or why it cannot be added. It keeps nothing.
func (r *desktopRunner) checkAPIKey(ctx context.Context, kind, key string) (apiKeyCheck, error) {
	return r.checkKeyReplacing(ctx, kind, key, "")
}

// checkKeyReplacing is checkAPIKey for a key to go in place of replacing's.
// A key Bee cannot read may be replaced by the same key, which is how its
// file is restored.
func (r *desktopRunner) checkKeyReplacing(ctx context.Context, kind, key, replacing string) (apiKeyCheck, error) {
	platform, ok := apiKeyPlatforms[kind]
	if !ok {
		return apiKeyCheck{}, refuse(http.StatusBadRequest, "invalid_request", "kind must be openai_api, zhipu_api or zhipu_coding")
	}
	key = strings.TrimSpace(key)
	if !singleKey(key) {
		return apiKeyCheck{}, refuse(http.StatusUnprocessableEntity, "api_key_malformed", "paste one key, with no spaces or line breaks in it")
	}
	views, err := r.keyViews(ctx)
	if err != nil {
		return apiKeyCheck{}, err
	}
	print := fingerprint(key)
	if i := slices.IndexFunc(views, func(v apiKeyView) bool {
		return v.KeyFingerprint == print && !(v.ID == replacing && v.Problem != nil)
	}); i >= 0 {
		return apiKeyCheck{}, refuse(http.StatusConflict, "api_key_exists", "this key is already added: "+keyLabel(views[i]))
	}
	source := &officialAPISource{platform: platform, transport: r.keyTransport(), everyModel: true, LocalURL: r.keyListing}
	models, failure := source.askModels(ctx, key)
	switch {
	case failure == "model listing answered HTTP 401" || failure == "model listing answered HTTP 403":
		return apiKeyCheck{}, refuse(http.StatusUnprocessableEntity, "api_key_rejected", platform.label+" refused the key")
	case strings.HasSuffix(failure, "unreachable") || strings.HasSuffix(failure, "timed out"):
		return apiKeyCheck{}, refuse(http.StatusBadGateway, "api_key_unreachable", strings.TrimSuffix(platform.target, ":443")+" could not be reached: "+failure)
	case failure != "":
		return apiKeyCheck{}, refuse(http.StatusBadGateway, "api_key_unchecked", platform.label+" did not list the key's models: "+failure)
	case len(models) == 0:
		return apiKeyCheck{}, refuse(http.StatusUnprocessableEntity, "api_key_no_models", platform.label+" lists no model for the key")
	}
	if len(models) > 512 {
		models = models[:512]
	}
	return apiKeyCheck{Kind: kind, Models: models, Last4: last4(key)}, nil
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
	request.Key = strings.TrimSpace(request.Key)
	request.Name = strings.TrimSpace(request.Name)
	if len([]rune(request.Name)) > 40 {
		return apiKeyView{}, refuse(http.StatusBadRequest, "invalid_request", "name must be at most 40 characters")
	}
	checked, err := r.checkAPIKey(ctx, request.Kind, request.Key)
	if err != nil {
		return apiKeyView{}, err
	}
	platform := apiKeyPlatforms[request.Kind]
	path := defaultEgressPath(r.configPath)
	entries, err := keyEntries(path)
	if err != nil {
		return apiKeyView{}, err
	}
	entry, exists := entries[request.Kind]
	if exists && request.Kind != "openai_api" {
		return apiKeyView{}, refuse(http.StatusConflict, "api_key_kind_taken", "a "+platform.label+" key is already added; remove it first")
	}
	if len(entry.files()) >= maxOpenAIAPIKeys {
		return apiKeyView{}, refuse(http.StatusConflict, "api_key_limit", "16 OpenAI API keys are added already")
	}
	records, err := readAPIKeys(r.configPath)
	if err != nil {
		return apiKeyView{}, err
	}
	record := apiKeyRecord{ID: newAccountID(), Kind: request.Kind, Name: request.Name, Last4: checked.Last4, Fingerprint: fingerprint(request.Key), AddedAt: time.Now().UTC(), Listed: checked.Models}
	file := apiKeyFile(r.configPath, record.ID)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return apiKeyView{}, err
	}
	undo := func() { os.RemoveAll(filepath.Dir(file)) }
	// The entry as it was, to put back if the key cannot be recorded.
	before := keyEntry{KeyFile: entry.KeyFile, KeyFiles: slices.Clone(entry.KeyFiles), Models: slices.Clone(entry.Models)}
	if err := writePrivateFile(file, []byte(request.Key+"\n"), ".key-*"); err != nil {
		undo()
		return apiKeyView{}, err
	}
	var unselected []string
	if request.Kind == "openai_api" && exists {
		// The keys share the person's selection, which may leave out a
		// model on purpose: the new key's other models are only named, for
		// the person to add through Choose models.
		entry.KeyFiles = append(slices.Clone(entry.files()), file)
		entry.KeyFile = ""
		for _, model := range checked.Models {
			if !slices.Contains(entry.Models, model) {
				unselected = append(unselected, model)
			}
		}
	} else if request.Kind == "openai_api" {
		entry = keyEntry{KeyFiles: []string{file}, Models: checked.Models}
	} else {
		entry = keyEntry{KeyFile: file, Models: checked.Models}
	}
	if err := writeKeyEntry(path, request.Kind, &entry); err != nil {
		undo()
		return apiKeyView{}, err
	}
	if err := recordAPIKeys(r.configPath, append(records, record)); err != nil {
		if exists {
			writeKeyEntry(path, request.Kind, &before)
		} else {
			writeKeyEntry(path, request.Kind, nil)
		}
		undo()
		return apiKeyView{}, err
	}
	r.reloadKeySource(request.Kind, false)
	slog.Info("API key added", "module", "accounts", "platform", request.Kind, "fingerprint", record.Fingerprint[:12])
	r.status.publish(controlEvent{Name: "api_keys", Data: map[string]string{"added": record.ID}})
	added := record.AddedAt
	return apiKeyView{ID: record.ID, Kind: record.Kind, Name: record.Name, Last4: record.Last4, KeyFingerprint: record.Fingerprint, Managed: apiKeyManagedDesktop, AddedAt: &added, Models: entry.Models, ListedModels: record.Listed, UnselectedModels: unselected}, nil
}

// writeKeyEntry sets kind's entry in the egress configuration, or with nil
// removes it, adding or dropping the key's upstream with it.
func writeKeyEntry(path, kind string, entry *keyEntry) error {
	target := apiKeyPlatforms[kind].target
	check := func() error { _, err := readEgressShape(path); return err }
	return editEgressChecked(path, check, func(fields map[string]json.RawMessage, targets []string) []string {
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
	}{{"openai_api", &cfg.OpenAIAPI}, {"claude_api", &cfg.ClaudeAPI}, {"gemini_api", &cfg.GeminiAPI}, {"vertex_api", &cfg.VertexAPI}, {"zhipu_api", &cfg.ZhipuAPI}, {"zhipu_coding", &cfg.ZhipuCoding}} {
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
func (r *desktopRunner) ownKey(ctx context.Context, id string) (apiKeyView, error) {
	views, err := r.keyViews(ctx)
	if err != nil {
		return apiKeyView{}, err
	}
	i := slices.IndexFunc(views, func(v apiKeyView) bool { return v.ID == id })
	if i < 0 {
		return apiKeyView{}, refuse(http.StatusNotFound, "not_found", "no API key with this id")
	}
	if views[i].Managed != apiKeyManagedDesktop {
		return apiKeyView{}, refuse(http.StatusConflict, "api_key_in_egress", "this key is written in the egress configuration; change it there")
	}
	return views[i], nil
}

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
	checked, err := r.checkKeyReplacing(ctx, view.Kind, key, id)
	if err != nil {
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
	if _, ok := apiKeyPlatforms[kind]; !ok {
		return refuse(http.StatusBadRequest, "invalid_request", "kind must be openai_api, zhipu_api or zhipu_coding")
	}
	if len(models) == 0 || !beewire.ValidModelIDs(models) {
		return refuse(http.StatusBadRequest, "invalid_request", "select 1 to 512 distinct model IDs")
	}
	views, err := r.keyViews(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(views, func(v apiKeyView) bool { return v.Kind == kind && v.Managed == apiKeyManagedDesktop }) {
		return refuse(http.StatusConflict, "api_key_in_egress", "these keys are written in the egress configuration; change their models there")
	}
	path := defaultEgressPath(r.configPath)
	entries, err := keyEntries(path)
	if err != nil {
		return err
	}
	entry := entries[kind]
	entry.Models = models
	if err := writeKeyEntry(path, kind, &entry); err != nil {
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
	views, err := r.keyViews(ctx)
	if err != nil {
		return beewire.OfficialAPISupply{}, err
	}
	i := slices.IndexFunc(views, func(v apiKeyView) bool { return v.ID == id })
	if i < 0 {
		return beewire.OfficialAPISupply{}, refuse(http.StatusNotFound, "not_found", "no API key with this id")
	}
	return r.pauseKey(ctx, views[i], paused)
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

// removeAPIKey stops supplying a key the app added and forgets it. Hive stops
// sending it work first and its streams are given time to finish; then the
// source stops carrying it, Hive forgets it and its file goes.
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
	path := defaultEgressPath(r.configPath)
	entries, err := keyEntries(path)
	if err != nil {
		return err
	}
	entry := entries[view.Kind]
	files := slices.DeleteFunc(slices.Clone(entry.files()), func(f string) bool { return f == view.file })
	var next *keyEntry
	if len(files) > 0 {
		entry.KeyFile, entry.KeyFiles = "", files
		next = &entry
	}
	if err := writeKeyEntry(path, view.Kind, next); err != nil {
		return err
	}
	r.reloadKeySource(view.Kind, true)
	if binding == bindingPaired && view.KeyFingerprint != "" {
		err := callState(ctx, r.client, state, strings.TrimSuffix(platform.statusPath, "/status")+"/keys/"+view.KeyFingerprint, http.MethodDelete, nil, nil)
		if err != nil {
			// The key takes no more work: no Bee carries it.
			slog.Warn("Hive keeps the removed API key until it goes offline", "module", "accounts", "platform", view.Kind, "error", err.Error())
		}
	}
	records, err := readAPIKeys(r.configPath)
	if err != nil {
		return err
	}
	if err := writeAPIKeys(r.configPath, slices.DeleteFunc(records, func(k apiKeyRecord) bool { return k.ID == id })); err != nil {
		return err
	}
	if err := os.RemoveAll(importDirectory(r.configPath, id)); err != nil {
		slog.Warn("API key file not removed", "module", "accounts", "error", err.Error())
	}
	slog.Info("API key removed", "module", "accounts", "platform", view.Kind)
	r.status.publish(controlEvent{Name: "api_keys", Data: map[string]string{"removed": id}})
	return nil
}
