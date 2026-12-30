package bee

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tokhive/bee/beewire"
)

// apiKeyFiles changes the official API keys a device configuration
// supplies, in the files that hold them: the egress configuration beside it,
// each key's private file under accounts/ and api_keys.json. The desktop app
// (through its running Bee) and bee api-key both go through it, so a key one
// adds is the other's to change.
type apiKeyFiles struct {
	configPath string
	// transport reaches the providers as Bee does, through its proxy; nil
	// is a direct connection.
	transport http.RoundTripper
	// listing, set by tests, stands in for the providers' model listings.
	listing string
	// hive is the Hive the device is paired with, asked for the models a
	// Vertex AI key is checked with; empty, the device configuration's.
	hive string
}

func (f apiKeyFiles) egressPath() string { return defaultEgressPath(f.configPath) }

// kindRefusal refuses a kind Bee does not add.
func kindRefusal() error {
	return refuse(http.StatusBadRequest, "invalid_request", "kind must be "+kindChoices(apiKeyKinds))
}

// kindChoices names kinds as "a, b or c".
func kindChoices(kinds []string) string {
	if len(kinds) < 2 {
		return strings.Join(kinds, "")
	}
	return strings.Join(kinds[:len(kinds)-1], ", ") + " or " + kinds[len(kinds)-1]
}

// views lists every key of the kinds Bee adds, without asking Hive.
func (f apiKeyFiles) views() ([]apiKeyView, error) {
	records, err := readAPIKeys(f.configPath)
	if err != nil {
		return nil, err
	}
	entries, err := keyEntries(f.egressPath())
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
			view := apiKeyView{Kind: kind, Managed: apiKeyManagedEgress, Models: entry.Models, Project: entry.Project, file: file}
			if view.Models == nil {
				view.Models = []string{}
			}
			if i := slices.IndexFunc(records, func(k apiKeyRecord) bool { return k.Kind == kind && apiKeyFile(f.configPath, k.ID) == file }); i >= 0 {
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

// find is the key with id, whoever added it.
func (f apiKeyFiles) find(id string) (apiKeyView, error) {
	views, err := f.views()
	if err != nil {
		return apiKeyView{}, err
	}
	i := slices.IndexFunc(views, func(v apiKeyView) bool { return v.ID == id })
	if i < 0 {
		return apiKeyView{}, refuse(http.StatusNotFound, "not_found", "no API key with this id")
	}
	return views[i], nil
}

// own is the key with id that Bee added, not one written in the egress
// configuration by hand.
func (f apiKeyFiles) own(id string) (apiKeyView, error) {
	view, err := f.find(id)
	if err != nil {
		return apiKeyView{}, err
	}
	if view.Managed != apiKeyManagedDesktop {
		return apiKeyView{}, refuse(http.StatusConflict, "api_key_in_egress", "this key is written in the egress configuration; change it there")
	}
	return view, nil
}

// check reads the key's model listing, which costs nothing, and says which
// models it reaches, or why it cannot be added. It keeps nothing. A key Bee
// cannot read may be replaced by the same key, which is how its file is
// restored: replacing names that key's id.
//
// A Vertex AI key's request names its project and the models to check it
// with: Vertex AI lists no models to an API key, so each is asked to count
// a short request's tokens, which is free.
func (f apiKeyFiles) check(ctx context.Context, request apiKeyRequest, replacing string) (apiKeyCheck, error) {
	kind, key := request.Kind, request.Key
	platform, ok := apiKeyPlatforms[kind]
	if !ok {
		return apiKeyCheck{}, kindRefusal()
	}
	project := strings.TrimSpace(request.Project)
	probed := platform.probe != nil
	switch {
	case probed && !beewire.ValidProjectID(project):
		return apiKeyCheck{}, refuse(http.StatusBadRequest, "invalid_request", "a "+platform.label+" key needs the ID of the Google Cloud project it belongs to")
	case probed && (len(request.Models) == 0 || !beewire.ValidModelIDs(request.Models)):
		return apiKeyCheck{}, refuse(http.StatusBadRequest, "invalid_request", "name 1 to 512 distinct models to check the "+platform.label+" key with")
	case !probed && (project != "" || len(request.Models) > 0):
		return apiKeyCheck{}, refuse(http.StatusBadRequest, "invalid_request", "only a Vertex AI API key takes a project and models to check")
	}
	key = strings.TrimSpace(key)
	if !singleKey(key) {
		return apiKeyCheck{}, refuse(http.StatusUnprocessableEntity, "api_key_malformed", "paste one key, with no spaces or line breaks in it")
	}
	if err := f.refuseAdded(key, replacing); err != nil {
		return apiKeyCheck{}, err
	}
	source := &officialAPISource{platform: platform, transport: f.transport, everyModel: true, LocalURL: f.listing, Project: project, Models: request.Models}
	models, failure := source.askModels(ctx, key)
	switch {
	case probed && strings.HasPrefix(failure, "model check answered HTTP"):
		return apiKeyCheck{}, refuse(http.StatusUnprocessableEntity, "api_key_rejected", platform.label+" took none of the models in project "+project+" ("+strings.TrimPrefix(failure, "model check answered ")+"): check the key, the project ID, that the project has the Vertex AI API enabled with billing, and that the models exist")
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

// refuseAdded refuses a key that is added already, except to restore the
// unreadable one with id replacing.
func (f apiKeyFiles) refuseAdded(key, replacing string) error {
	views, err := f.views()
	if err != nil {
		return err
	}
	print := fingerprint(key)
	if i := slices.IndexFunc(views, func(v apiKeyView) bool {
		return v.KeyFingerprint == print && !(v.ID == replacing && v.Problem != nil)
	}); i >= 0 {
		return refuse(http.StatusConflict, "api_key_exists", "this key is already added: "+keyLabel(views[i]))
	}
	return nil
}

// add checks the key and keeps it: in a private file of its own, named in
// the egress configuration and recorded in api_keys.json. An OpenAI API key
// joins the others, up to 16, and keeps the models they share; every other
// kind takes one key, supplying every model it lists (a Vertex AI key, every
// model it was checked with that it took). Starting to supply
// it is the caller's.
func (f apiKeyFiles) add(ctx context.Context, request apiKeyRequest) (apiKeyView, error) {
	request.Key = strings.TrimSpace(request.Key)
	request.Name = strings.TrimSpace(request.Name)
	if len([]rune(request.Name)) > 40 {
		return apiKeyView{}, refuse(http.StatusBadRequest, "invalid_request", "name must be at most 40 characters")
	}
	checked, err := f.check(ctx, request, "")
	if err != nil {
		return apiKeyView{}, err
	}
	platform := apiKeyPlatforms[request.Kind]
	path := f.egressPath()
	// The provider has answered; from here on only files are read and written.
	unlock, err := lockEgress(path)
	if err != nil {
		return apiKeyView{}, err
	}
	defer unlock()
	// The same key may have been added while the provider was asked.
	if err := f.refuseAdded(request.Key, ""); err != nil {
		return apiKeyView{}, err
	}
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
	records, err := readAPIKeys(f.configPath)
	if err != nil {
		return apiKeyView{}, err
	}
	record := apiKeyRecord{ID: newAccountID(), Kind: request.Kind, Name: request.Name, Last4: checked.Last4, Fingerprint: fingerprint(request.Key), AddedAt: time.Now().UTC(), Listed: checked.Models}
	file := apiKeyFile(f.configPath, record.ID)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return apiKeyView{}, err
	}
	undo := func() { os.RemoveAll(filepath.Dir(file)) }
	// The entry as it was, to put back if the key cannot be recorded.
	before := keyEntry{KeyFile: entry.KeyFile, KeyFiles: slices.Clone(entry.KeyFiles), Project: entry.Project, Models: slices.Clone(entry.Models)}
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
		entry = keyEntry{KeyFile: file, Project: strings.TrimSpace(request.Project), Models: checked.Models}
	}
	if err := writeKeyEntry(path, request.Kind, &entry); err != nil {
		undo()
		return apiKeyView{}, err
	}
	if err := recordAPIKeys(f.configPath, append(records, record)); err != nil {
		if exists {
			writeKeyEntry(path, request.Kind, &before)
		} else {
			writeKeyEntry(path, request.Kind, nil)
		}
		undo()
		return apiKeyView{}, err
	}
	added := record.AddedAt
	return apiKeyView{ID: record.ID, Kind: record.Kind, Name: record.Name, Last4: record.Last4, KeyFingerprint: record.Fingerprint, Managed: apiKeyManagedDesktop, AddedAt: &added, Models: entry.Models, Project: entry.Project, ListedModels: record.Listed, UnselectedModels: unselected, file: file}, nil
}

// selectModels sets the models a kind's keys supply; the OpenAI API keys
// share theirs. With ownOnly, as in the desktop app, it changes only a
// selection Bee made, not one written in the egress configuration by hand.
func (f apiKeyFiles) selectModels(kind string, models []string, ownOnly bool) error {
	if _, ok := apiKeyPlatforms[kind]; !ok {
		return kindRefusal()
	}
	if len(models) == 0 || !beewire.ValidModelIDs(models) {
		return refuse(http.StatusBadRequest, "invalid_request", "select 1 to 512 distinct model IDs")
	}
	path := f.egressPath()
	unlock, err := lockEgress(path)
	if err != nil {
		return err
	}
	defer unlock()
	views, err := f.views()
	if err != nil {
		return err
	}
	if ownOnly && !slices.ContainsFunc(views, func(v apiKeyView) bool { return v.Kind == kind && v.Managed == apiKeyManagedDesktop }) {
		return refuse(http.StatusConflict, "api_key_in_egress", "these keys are written in the egress configuration; change their models there")
	}
	if !slices.ContainsFunc(views, func(v apiKeyView) bool { return v.Kind == kind }) {
		return refuse(http.StatusNotFound, "not_found", "no "+apiKeyPlatforms[kind].label+" key is added")
	}
	entries, err := keyEntries(path)
	if err != nil {
		return err
	}
	entry := entries[kind]
	entry.Models = models
	return writeKeyEntry(path, kind, &entry)
}

// remove takes the key out of everything this machine keeps of it, under one
// lock: were the lock let go in between, a wait for it could then fail and
// leave the key's file and record behind, where nothing lists the key any
// more. With unlisted, the key is no longer supplied even if err says that
// not all of it is gone. Having Hive forget it is the caller's, afterwards.
func (f apiKeyFiles) remove(view apiKeyView) (unlisted bool, err error) {
	unlock, err := lockEgress(f.egressPath())
	if err != nil {
		return false, err
	}
	defer unlock()
	if err := f.unlist(view); err != nil {
		return false, err
	}
	return true, f.discard(view)
}

// unlist takes the key's file out of its kind's entry in the egress
// configuration, and the entry with its upstream out when it was the last.
// The caller holds lockEgress.
func (f apiKeyFiles) unlist(view apiKeyView) error {
	path := f.egressPath()
	entries, err := keyEntries(path)
	if err != nil {
		return err
	}
	entry := entries[view.Kind]
	files := slices.DeleteFunc(slices.Clone(entry.files()), func(file string) bool { return file == view.file })
	var next *keyEntry
	if len(files) > 0 {
		entry.KeyFile, entry.KeyFiles = "", files
		next = &entry
	}
	return writeKeyEntry(path, view.Kind, next)
}

// discard forgets a key Bee added: its record and its file. A key written in
// the egress configuration by hand has neither, and its file is left alone.
// The caller holds lockEgress.
func (f apiKeyFiles) discard(view apiKeyView) error {
	if view.Managed != apiKeyManagedDesktop {
		return nil
	}
	records, err := readAPIKeys(f.configPath)
	if err != nil {
		return err
	}
	if err := writeAPIKeys(f.configPath, slices.DeleteFunc(records, func(k apiKeyRecord) bool { return k.ID == view.ID })); err != nil {
		return err
	}
	return os.RemoveAll(importDirectory(f.configPath, view.ID))
}

// releaseKey has Hive forget a key this device registered, so it is no
// longer shown or sent work.
func releaseKey(ctx context.Context, client *http.Client, state localState, view apiKeyView) error {
	platform := apiKeyPlatforms[view.Kind]
	return callState(ctx, client, state, strings.TrimSuffix(platform.statusPath, "/status")+"/keys/"+view.KeyFingerprint, http.MethodDelete, nil, nil)
}

// resumeKey has Hive re-enable a key it stopped sending work for an upstream
// refusal, such as the vendor's balance running out, once the Provider has
// fixed it: what the console's Retry does. Hive takes it only from the Bee
// that carries the key, so a Bee must be running with it.
func resumeKey(ctx context.Context, client *http.Client, state localState, view apiKeyView) (beewire.OfficialAPISupply, error) {
	var supply beewire.OfficialAPISupply
	if view.KeyFingerprint == "" {
		return supply, refuse(http.StatusConflict, "api_key_not_registered", "Hive does not hold this key yet; start Bee and try again once it is syncing")
	}
	platform := apiKeyPlatforms[view.Kind]
	path := strings.TrimSuffix(platform.statusPath, "/status") + "/keys/" + view.KeyFingerprint + "/resume"
	if err := callState(ctx, client, state, path, http.MethodPost, nil, &supply); err != nil {
		if failure, ok := errors.AsType[*apiFailure](err); ok && failure.Status == http.StatusNotFound {
			if failure.Code == "official_api_key_not_registered" {
				return supply, refuse(http.StatusConflict, "api_key_not_registered", "this Bee is not carrying the key in Hive; start Bee with it and try again once it is syncing")
			}
			// A Hive from before a Bee could re-enable its keys.
			return supply, refuse(http.StatusConflict, "api_key_resume_unsupported", "this Hive cannot re-enable a key from a Bee; use Retry in the TokHive console")
		}
		return supply, refuse(http.StatusBadGateway, "resume_unconfirmed", err.Error())
	}
	return supply, nil
}

// keySupplies fills in what Hive says of each key, asking a few at a time;
// a key Hive cannot be asked about keeps none.
func keySupplies(ctx context.Context, client *http.Client, state localState, views []apiKeyView) {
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
			if err := callState(ctx, client, state, path, http.MethodGet, nil, &supply); err == nil && supply.Platform == views[i].Kind {
				views[i].Supply = &supply
			}
		})
	}
	wait.Wait()
}

// proxyTransport reaches the official services through connectProxy, as
// Bee's sources do; nil, a direct connection, without one.
func proxyTransport(connectProxy string) http.RoundTripper {
	if connectProxy == "" {
		return nil
	}
	address, err := localConnectProxy(connectProxy)
	if err != nil {
		return nil
	}
	return officialTransport(address)
}

// vertexModels fills in the models a Vertex AI key is checked with when the
// request names none: the Gemini models Hive offers, or else fallback.
func (f apiKeyFiles) vertexModels(ctx context.Context, request *apiKeyRequest, fallback []string) error {
	// A key with no valid project is refused before Hive is asked.
	if request.Kind != "vertex_api" || len(request.Models) > 0 || !beewire.ValidProjectID(strings.TrimSpace(request.Project)) {
		return nil
	}
	hive := f.hive
	if hive == "" {
		state, err := readState(f.configPath)
		if err != nil {
			return err
		}
		hive = state.Hive
	}
	models, err := hiveGeminiModels(ctx, hive)
	switch {
	case err == nil:
		request.Models = models
	case len(fallback) > 0:
		request.Models = fallback
	default:
		return refuse(http.StatusBadGateway, "api_key_models_unknown", "could not read the Gemini models Hive offers to check the key with: "+err.Error())
	}
	return nil
}

// hiveGeminiModels are the Gemini text models Hive's public price list
// offers, which a Vertex AI key is checked with when the person names none.
func hiveGeminiModels(ctx context.Context, hive string) ([]string, error) {
	origin, err := hiveOrigin(hive)
	if err != nil {
		return nil, errors.New("this device names no Hive to ask; pair it first")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/api/public/models", nil)
	if err != nil {
		return nil, err
	}
	res, err := httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Hive's model list answered HTTP %d", res.StatusCode)
	}
	var listed struct {
		Models []struct {
			ID       string `json:"id"`
			Platform string `json:"platform"`
			Kind     string `json:"kind"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&listed); err != nil {
		return nil, errors.New("Hive's model list was not understood")
	}
	var models []string
	for _, model := range listed.Models {
		if model.Platform == "google" && model.Kind == "text" && beewire.ValidModelIDs([]string{model.ID}) && !slices.Contains(models, model.ID) {
			models = append(models, model.ID)
		}
	}
	if len(models) == 0 {
		return nil, errors.New("Hive lists no Gemini model")
	}
	return models, nil
}
