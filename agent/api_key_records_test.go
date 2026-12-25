package bee

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
)

// whileAddRecords has another process add a key, and runs change once that
// add has read api_keys.json but not written it yet. It returns when both are
// done.
func whileAddRecords(t *testing.T, r *desktopRunner, key string, change func() error) {
	t.Helper()
	changed := make(chan error, 1)
	recordAPIKeys = func(configPath string, records []apiKeyRecord) error {
		go func() { changed <- change() }()
		// Long enough for a change that does not wait to be written.
		select {
		case err := <-changed:
			changed <- err
		case <-time.After(300 * time.Millisecond):
		}
		return writeAPIKeys(configPath, records)
	}
	t.Cleanup(func() { recordAPIKeys = writeAPIKeys })
	if _, err := r.keyFiles().add(context.Background(), apiKeyRequest{Kind: "openai_api", Key: key}); err != nil {
		t.Fatal(err)
	}
	if err := <-changed; err != nil {
		t.Fatal(err)
	}
}

// bee api-key add works while the desktop app's Bee runs, so the app can
// rename, replace or remove a key at the same moment. Neither may write its
// older reading of api_keys.json over what the other wrote.
func TestKeyRecordsKeepAChangeMadeWhileAKeyIsAdded(t *testing.T) {
	for name, test := range map[string]struct {
		change func(r *desktopRunner, key apiKeyView) error
		want   []string // name and last characters of each key
	}{
		"rename": {func(r *desktopRunner, key apiKeyView) error {
			_, err := r.renameAPIKey(context.Background(), key.ID, "Home")
			return err
		}, []string{"Home AAAA", " BBBB"}},
		"replace": {func(r *desktopRunner, key apiKeyView) error {
			_, err := r.replaceAPIKey(context.Background(), key.ID, "good-key-CCCC")
			return err
		}, []string{"Work CCCC", " BBBB"}},
		"remove": {func(r *desktopRunner, key apiKeyView) error {
			return r.removeAPIKey(context.Background(), key.ID)
		}, []string{" BBBB"}},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := newKeysRunner(t)
			first, err := r.addAPIKey(context.Background(), apiKeyRequest{Kind: "openai_api", Key: "good-key-AAAA", Name: "Work"})
			if err != nil {
				t.Fatal(err)
			}
			whileAddRecords(t, r, "good-key-BBBB", func() error { return test.change(r, first) })
			records, err := readAPIKeys(r.configPath)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, record := range records {
				got = append(got, record.Name+" "+record.Last4)
			}
			if !slices.Equal(got, test.want) {
				t.Errorf("records = %q; required=%q", got, test.want)
			}
			// Every key supplied is one the app can manage, and no other is.
			views, err := r.keyFiles().views()
			if err != nil || len(views) != len(test.want) || slices.ContainsFunc(views, func(v apiKeyView) bool { return v.Managed != apiKeyManagedDesktop }) {
				t.Errorf("keys = %+v, %v", views, err)
			}
		})
	}
}

// The key that replaces another can be added elsewhere while its provider is
// asked. It is still one key, so the replacement is refused.
func TestReplacingWithAKeyAddedMeanwhileIsRefused(t *testing.T) {
	r, _ := newKeysRunner(t)
	added, err := r.addAPIKey(context.Background(), apiKeyRequest{Kind: "openai_api", Key: "good-key-AAAA"})
	if err != nil {
		t.Fatal(err)
	}
	elsewhere := r.keyFiles()
	var once sync.Once
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() {
			if _, err := elsewhere.add(context.Background(), apiKeyRequest{Kind: "openai_api", Key: "good-key-BBBB"}); err != nil {
				t.Error(err)
			}
		})
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-6"}]}`))
	}))
	t.Cleanup(provider.Close)
	r.keyListing = provider.URL
	if _, err := r.replaceAPIKey(context.Background(), added.ID, "good-key-BBBB"); refusalCode(err) != "api_key_exists" {
		t.Errorf("err = %v", err)
	}
	if raw, _ := os.ReadFile(added.file); strings.TrimSpace(string(raw)) != "good-key-AAAA" {
		t.Error("the refused replacement was written")
	}
	views, err := elsewhere.views()
	if err != nil || len(views) != 2 || views[0].KeyFingerprint == views[1].KeyFingerprint {
		t.Errorf("keys = %+v, %v", views, err)
	}
}

// What a removal changes on this machine is done before Hive is asked, so
// another change that then holds the lock cannot leave the key's file and
// record behind, where no command would find them again. The lock is free
// while Hive answers.
func TestRemovingAKeyLeavesNothingWhenTheLockIsTakenMeanwhile(t *testing.T) {
	for name, remove := range map[string]func(r *desktopRunner, key apiKeyView) error{
		"desktop app": func(r *desktopRunner, key apiKeyView) error {
			return r.removeAPIKey(context.Background(), key.ID)
		},
		"command": func(r *desktopRunner, key apiKeyView) error {
			warning, err := removeKeyHere(context.Background(), r.keyFiles(), key)
			if warning != "" {
				t.Errorf("warning = %q", warning)
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, hive := newKeysRunner(t)
			key, err := r.addAPIKey(context.Background(), apiKeyRequest{Kind: "openai_api", Key: "good-key-AAAA"})
			if err != nil {
				t.Fatal(err)
			}
			// The command reads the pairing from its file.
			if err := saveState(r.configPath, localState{Hive: hive.URL, Name: "laptop", Credential: "bee_" + strings.Repeat("d", 43), Identity: &beewire.Identity{ID: "dev_1"}}); err != nil {
				t.Fatal(err)
			}
			wait := egressLockWait
			t.Cleanup(func() { egressLockWait = wait })
			egressLockWait = 50 * time.Millisecond
			unlock := func() {}
			hive.mu.Lock()
			hive.releasing = func() {
				held, err := lockEgress(defaultEgressPath(r.configPath))
				if err != nil {
					t.Errorf("the lock is held while Hive is asked: %v", err)
					return
				}
				unlock = held
			}
			hive.mu.Unlock()
			err = remove(r, key)
			unlock()
			if err != nil {
				t.Errorf("err = %v", err)
			}
			if calls := hive.recorded(); len(calls) == 0 || !strings.HasPrefix(calls[len(calls)-1], "RELEASE") {
				t.Errorf("Hive calls = %v", calls)
			}
			if _, err := os.Stat(key.file); !os.IsNotExist(err) {
				t.Errorf("the key's file stays: %v", err)
			}
			if records, err := readAPIKeys(r.configPath); err != nil || len(records) != 0 {
				t.Errorf("records = %+v, %v", records, err)
			}
		})
	}
}
