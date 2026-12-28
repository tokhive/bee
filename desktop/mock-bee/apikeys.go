package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/tokhive/bee/beewire"
)

// apiKey is one official API key as GET /v1/api-keys shows it. The mock
// keeps no key, only what a real Bee would show of one.
type apiKey struct {
	ID             string                     `json:"id"`
	Kind           string                     `json:"kind"`
	Name           string                     `json:"name,omitempty"`
	Last4          string                     `json:"last4,omitempty"`
	KeyFingerprint string                     `json:"key_fingerprint,omitempty"`
	Managed        string                     `json:"managed"`
	AddedAt        *time.Time                 `json:"added_at,omitempty"`
	Models         []string                   `json:"models"`
	Project        string                     `json:"project,omitempty"`
	Supply         *beewire.OfficialAPISupply `json:"supply,omitempty"`
	Problem        *problem                   `json:"problem,omitempty"`
	// SubmissionProblem is what kept Bee from handing Hive the key.
	SubmissionProblem *problem `json:"submission_problem,omitempty"`
	ListedModels      []string `json:"listed_models,omitempty"`
	// Usage is what the vendor says a Zhipu, Kimi or DeepSeek key has left.
	Usage *keyUsage `json:"usage,omitempty"`
	// UnselectedModels is only in the answer to adding an OpenAI API key.
	UnselectedModels []string `json:"unselected_models,omitempty"`
}

// keyListings are the models each kind's listing shows in the mock.
var keyListings = map[string][]string{
	"openai_api":   {"gpt-6", "gpt-6-mini", "gpt-5.5", "o5", "gpt-image-2", "text-embedding-4"},
	"claude_api":   {"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"},
	"gemini_api":   {"gemini-4-neon", "gemini-4-carbon", "gemini-3.8-flash", "gemini-embedding-2"},
	"vertex_api":   {"gemini-4-neon", "gemini-4-carbon", "gemini-3.8-flash"},
	"zhipu_api":    {"glm-5.4", "glm-5.3", "glm-5.3-air", "glm-5v"},
	"zhipu_coding": {"glm-5.4", "glm-5.3", "glm-5.3-air"},
	"kimi_coding":  {"kimi-for-coding", "k3.1-pro", "k3"},
	"kimi_api":     {"kimi-k3.1-pro", "kimi-k3"},
	"deepseek_api": {"deepseek-flash", "deepseek-v4-pro"},
}

// Hive sells some of what the listings show.
var soldModels = []string{"gpt-6", "gpt-6-mini", "gpt-5.5", "o5", "claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5", "gemini-4-neon", "gemini-4-carbon", "gemini-3.8-flash", "glm-5.4", "glm-5.3", "glm-5.3-air", "kimi-k3.1-pro", "kimi-k3", "k3.1-pro", "k3", "deepseek-flash", "deepseek-v4-pro"}

var kindLabels = map[string]string{"openai_api": "OpenAI API", "claude_api": "Claude API", "gemini_api": "Gemini API", "vertex_api": "Vertex AI API", "zhipu_api": "Zhipu GLM", "zhipu_coding": "Zhipu GLM Coding Plan", "kimi_coding": "Kimi Code", "kimi_api": "Kimi API", "deepseek_api": "DeepSeek API"}

func keyPrint(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

func supplyOf(kind, print string, models []string, reasons ...string) *beewire.OfficialAPISupply {
	s := &beewire.OfficialAPISupply{Platform: kind, KeyFingerprint: print, Ready: len(reasons) == 0, Reasons: append([]string{}, reasons...), Models: []string{}, UnsoldModels: []string{}, DeniedModels: []string{}, MaxConcurrent: 4}
	for _, m := range models {
		if slices.Contains(soldModels, m) {
			s.Models = append(s.Models, m)
		} else {
			s.UnsoldModels = append(s.UnsoldModels, m)
		}
	}
	return s
}

// keyUsage is a plan's windows or a pay-as-you-go account's balance.
type keyUsage struct {
	ObservedAt time.Time             `json:"observed_at"`
	Plan       string                `json:"plan,omitempty"`
	Windows    []beewire.QuotaWindow `json:"windows,omitempty"`
	Balance    string                `json:"balance,omitempty"`
	BalanceUSD string                `json:"balance_usd,omitempty"`
	ExtraUsage *extraUsage           `json:"extra_usage,omitempty"`
}

// extraUsage is how a Kimi membership's Extra Usage is set.
type extraUsage struct {
	Enabled      bool   `json:"enabled"`
	MonthlyLimit string `json:"monthly_limit,omitempty"`
	MonthlyUsed  string `json:"monthly_used,omitempty"`
	Currency     string `json:"currency,omitempty"`
}

// extraUsageOf is the setting a Kimi Code key given to the mock shows, by its
// first characters: "off", "on" (no cap) or "cap"; Kimi says nothing of any
// other's.
func extraUsageOf(key string) *extraUsage {
	switch {
	case strings.HasPrefix(key, "off"):
		return &extraUsage{}
	case strings.HasPrefix(key, "on"):
		return &extraUsage{Enabled: true}
	case strings.HasPrefix(key, "cap"):
		return &extraUsage{Enabled: true, MonthlyLimit: "200.00", MonthlyUsed: "96.05", Currency: "CNY"}
	}
	return nil
}

// usageOf is what the mock's vendor says a key of kind has left: a Lite plan
// part used, or a balance, empty for a key that starts with "low".
func usageOf(kind string, low bool) *keyUsage {
	now := time.Now().UTC()
	switch kind {
	case "zhipu_coding":
		five, week := 62, 30
		return &keyUsage{ObservedAt: now, Plan: "lite", Windows: []beewire.QuotaWindow{
			{Seconds: 18000, UsedPercent: &five, ResetAt: now.Add(2*time.Hour + 14*time.Minute)},
			{Seconds: 604800, UsedPercent: &week, ResetAt: now.Add(4*24*time.Hour + 3*time.Hour)},
		}}
	case "kimi_coding":
		five, month := 6, 1
		if low {
			five = 100
		}
		return &keyUsage{ObservedAt: now, Plan: "plus", Windows: []beewire.QuotaWindow{
			{Seconds: 18000, UsedPercent: &five, ResetAt: now.Add(3*time.Hour + 40*time.Minute)},
			{Seconds: 2592000, UsedPercent: &month, ResetAt: now.Add(21 * 24 * time.Hour)},
		}}
	case "zhipu_api", "kimi_api":
		if low {
			return &keyUsage{ObservedAt: now, Balance: "0.00"}
		}
		return &keyUsage{ObservedAt: now, Balance: "14.68"}
	case "deepseek_api":
		if low {
			return &keyUsage{ObservedAt: now, Balance: "0.00"}
		}
		return &keyUsage{ObservedAt: now, Balance: "19.83", BalanceUSD: "4.50"}
	}
	return nil
}

// read gives k what the mock's vendor and Hive say of key, the one it holds.
// What kept Bee from submitting the key before it goes with that key.
func (k *apiKey) read(key string) {
	k.SubmissionProblem = nil
	low := strings.HasPrefix(key, "low")
	k.Usage = usageOf(k.Kind, low)
	k.Supply = supplyOf(k.Kind, k.KeyFingerprint, k.Models)
	if k.Kind == "kimi_coding" {
		k.Usage.ExtraUsage = extraUsageOf(key)
	}
	if low && k.Kind == "kimi_coding" {
		// A spent plan waits for its quota, not for a top-up.
		k.Supply = supplyOf(k.Kind, k.KeyFingerprint, k.Models, beewire.ReasonQuotaExhausted)
		k.Supply.BlockedUntil = &k.Usage.Windows[0].ResetAt
	} else if low {
		k.Supply = supplyOf(k.Kind, k.KeyFingerprint, k.Models, beewire.ReasonAPIKeyOutOfCredit)
	}
}

func baseKeys() []apiKey {
	added := time.Now().Add(-30 * time.Hour).UTC()
	openai := []string{"gpt-6", "gpt-6-mini", "gpt-5.5", "o5", "gpt-image-2"}
	coding := []string{"glm-5.4", "glm-5.3", "glm-5.3-air"}
	company, spare, plan, hand := keyPrint("company"), keyPrint("spare"), keyPrint("plan"), keyPrint("hand")
	held := time.Now().Add(2*time.Hour + 14*time.Minute).UTC()
	planSupply := supplyOf("zhipu_coding", plan, coding, beewire.ReasonRateLimited)
	planSupply.BlockedUntil = &held
	spareSupply := supplyOf("openai_api", spare, openai, beewire.ReasonAPIKeyOutOfCredit)
	companySupply := supplyOf("openai_api", company, openai)
	companySupply.DeniedModels = []string{"o5"}
	companySupply.Models = slices.DeleteFunc(companySupply.Models, func(m string) bool { return m == "o5" })
	return []apiKey{
		{ID: "acc_key0001", Kind: "openai_api", Name: "公司账户", Last4: "x7Qa", KeyFingerprint: company, Managed: "desktop", AddedAt: &added, Models: openai, ListedModels: keyListings["openai_api"], Supply: companySupply},
		{ID: "acc_key0002", Kind: "openai_api", Last4: "9fK2", KeyFingerprint: spare, Managed: "desktop", AddedAt: &added, Models: openai, Supply: spareSupply},
		{ID: "acc_key0003", Kind: "zhipu_coding", Last4: "mT3e", KeyFingerprint: plan, Managed: "desktop", AddedAt: &added, Models: coding, Supply: planSupply, Usage: usageOf("zhipu_coding", false)},
		{ID: "egress_7d1c0a99e2b4f310", Kind: "openai_api", Last4: "Q0zd", KeyFingerprint: hand, Managed: "egress", Models: openai, Supply: supplyOf("openai_api", hand, openai)},
	}
}

// keyCheck answers a pasted key as the provider's listing would, by its
// first characters: "bad" is refused, "net" cannot be reached, "none" lists
// no model, anything else lists the kind's models.
//
// A Vertex AI key needs its project; "bad-project" is one the key cannot call.
func (m *mock) keyCheck(kind, key, project string) (int, string, string, []string) {
	key, project = strings.TrimSpace(key), strings.TrimSpace(project)
	if _, ok := keyListings[kind]; !ok {
		return 400, "invalid_request", "kind must be openai_api, claude_api, gemini_api, vertex_api, zhipu_api, zhipu_coding, kimi_coding, kimi_api or deepseek_api", nil
	}
	if kind == "vertex_api" && project == "" {
		return 400, "invalid_request", "a Vertex AI API key needs the ID of the Google Cloud project it belongs to", nil
	}
	if kind == "vertex_api" && strings.HasPrefix(project, "bad") {
		return 422, "api_key_rejected", "Vertex AI API took none of the models in project " + project + " (HTTP 403)", nil
	}
	if key == "" || strings.ContainsAny(key, " \t\r\n") {
		return 422, "api_key_malformed", "paste one key, with no spaces or line breaks in it", nil
	}
	print := keyPrint(key)
	for _, k := range m.w.apiKeys {
		if k.KeyFingerprint == print {
			name := k.Name
			if name == "" {
				name = kindLabels[k.Kind]
			}
			return 409, "api_key_exists", "this key is already added: " + name + " ·" + k.Last4, nil
		}
	}
	switch {
	case strings.HasPrefix(key, "bad"):
		return 422, "api_key_rejected", kindLabels[kind] + " refused the key", nil
	case strings.HasPrefix(key, "net"):
		return 502, "api_key_unreachable", "mock: the model listing timed out", nil
	case strings.HasPrefix(key, "none"):
		return 422, "api_key_no_models", kindLabels[kind] + " lists no model for the key", nil
	}
	return 200, "", "", keyListings[kind]
}

func last4(key string) string {
	if len(key) < 4 {
		return key
	}
	return key[len(key)-4:]
}

func decodeBody(w http.ResponseWriter, r *http.Request, into any) bool {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		refuse(w, 400, "invalid_request", "the body is not the JSON this request takes")
		return false
	}
	return true
}

// ownKey finds the app's own key with id; the caller holds m.mu.
func (m *mock) ownKey(w http.ResponseWriter, id string) int {
	i := slices.IndexFunc(m.w.apiKeys, func(k apiKey) bool { return k.ID == id })
	if i < 0 {
		refuse(w, 404, "not_found", "no API key with this id")
		return -1
	}
	if m.w.apiKeys[i].Managed != "desktop" {
		refuse(w, 409, "api_key_in_egress", "this key is written in the egress configuration; change it there")
		return -1
	}
	return i
}

func (m *mock) apiKeyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/api-keys", func(w http.ResponseWriter, r *http.Request) {
		if !m.desktop(w, "accounts_unavailable", "this Bee does not manage API keys") {
			return
		}
		m.mu.Lock()
		keys := slices.Clone(m.w.apiKeys)
		live := m.w.binding == "paired" && m.w.connection == "connected"
		m.mu.Unlock()
		if keys == nil {
			keys = []apiKey{}
		}
		if !live {
			for i := range keys {
				keys[i].Supply = nil
			}
		}
		writeJSON(w, 200, map[string]any{"keys": keys})
	})
	mux.HandleFunc("POST /v1/api-keys/check", func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Kind, Key, Name, Project string }
		if !m.desktop(w, "accounts_unavailable", "this Bee does not manage API keys") || !decodeBody(w, r, &input) {
			return
		}
		time.Sleep(900 * time.Millisecond)
		m.mu.Lock()
		status, code, message, models := m.keyCheck(input.Kind, input.Key, input.Project)
		m.mu.Unlock()
		if status != 200 {
			refuse(w, status, code, message)
			return
		}
		writeJSON(w, 200, map[string]any{"kind": input.Kind, "models": models, "last4": last4(strings.TrimSpace(input.Key))})
	})
	mux.HandleFunc("POST /v1/api-keys", func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Kind, Key, Name, Project string }
		if !m.desktop(w, "accounts_unavailable", "this Bee does not manage API keys") || !decodeBody(w, r, &input) {
			return
		}
		time.Sleep(1200 * time.Millisecond)
		m.mu.Lock()
		status, code, message, models := m.keyCheck(input.Kind, input.Key, input.Project)
		if status == 200 && input.Kind != "openai_api" && slices.ContainsFunc(m.w.apiKeys, func(k apiKey) bool { return k.Kind == input.Kind }) {
			status, code, message = 409, "api_key_kind_taken", "a "+kindLabels[input.Kind]+" key is already added; remove it first"
		}
		if status != 200 {
			m.mu.Unlock()
			refuse(w, status, code, message)
			return
		}
		key := strings.TrimSpace(input.Key)
		added := time.Now().UTC()
		record := apiKey{ID: fmt.Sprintf("acc_key%d", time.Now().UnixNano()), Kind: input.Kind, Name: strings.TrimSpace(input.Name), Last4: last4(key), KeyFingerprint: keyPrint(key), Managed: "desktop", AddedAt: &added, Models: models, ListedModels: models, Project: strings.TrimSpace(input.Project)}
		var unselected []string
		if i := slices.IndexFunc(m.w.apiKeys, func(k apiKey) bool { return k.Kind == "openai_api" }); input.Kind == "openai_api" && i >= 0 {
			// The OpenAI API keys share the person's selection, which a
			// new key does not change: its other models are only named.
			record.Models = m.w.apiKeys[i].Models
			for _, model := range models {
				if !slices.Contains(record.Models, model) {
					unselected = append(unselected, model)
				}
			}
		}
		// Hive has not registered the key yet.
		record.Supply = &beewire.OfficialAPISupply{Platform: input.Kind, Reasons: []string{beewire.ReasonAPIKeyNotRegistered}, Models: []string{}, UnsoldModels: []string{}, DeniedModels: []string{}}
		m.w.apiKeys = append(m.w.apiKeys, record)
		id, print := record.ID, record.KeyFingerprint
		m.mu.Unlock()
		go func() {
			time.Sleep(3 * time.Second)
			m.mu.Lock()
			// A key replaced meanwhile has its own reading.
			if i := slices.IndexFunc(m.w.apiKeys, func(k apiKey) bool { return k.ID == id && k.KeyFingerprint == print }); i >= 0 {
				m.w.apiKeys[i].read(key)
			}
			m.mu.Unlock()
			m.publish("api_keys")
		}()
		m.publish("api_keys")
		record.UnselectedModels = unselected
		writeJSON(w, 201, record)
	})
	mux.HandleFunc("PATCH /v1/api-keys/{id}", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Name *string `json:"name"`
			Key  *string `json:"key"`
		}
		if !m.desktop(w, "accounts_unavailable", "this Bee does not manage API keys") || !decodeBody(w, r, &input) {
			return
		}
		if (input.Name == nil) == (input.Key == nil) {
			refuse(w, 400, "invalid_request", `body must be {"name": "..."} or {"key": "..."}`)
			return
		}
		if input.Key != nil {
			time.Sleep(900 * time.Millisecond)
		}
		m.mu.Lock()
		i := m.ownKey(w, r.PathValue("id"))
		if i < 0 {
			m.mu.Unlock()
			return
		}
		k := &m.w.apiKeys[i]
		if input.Name != nil {
			k.Name = strings.TrimSpace(*input.Name)
		} else {
			status, code, message, listed := m.keyCheck(k.Kind, *input.Key, k.Project)
			if status != 200 {
				m.mu.Unlock()
				refuse(w, status, code, message)
				return
			}
			key := strings.TrimSpace(*input.Key)
			k.Last4, k.KeyFingerprint, k.ListedModels = last4(key), keyPrint(key), listed
			k.read(key)
		}
		view := *k
		m.mu.Unlock()
		m.publish("api_keys")
		writeJSON(w, 200, view)
	})
	mux.HandleFunc("PUT /v1/api-keys/models", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Kind   string   `json:"kind"`
			Models []string `json:"models"`
		}
		if !m.desktop(w, "accounts_unavailable", "this Bee does not manage API keys") || !decodeBody(w, r, &input) {
			return
		}
		if len(input.Models) == 0 {
			refuse(w, 400, "invalid_request", "select 1 to 512 distinct model IDs")
			return
		}
		m.mu.Lock()
		if !slices.ContainsFunc(m.w.apiKeys, func(k apiKey) bool { return k.Kind == input.Kind && k.Managed == "desktop" }) {
			m.mu.Unlock()
			refuse(w, 409, "api_key_in_egress", "these keys are written in the egress configuration; change their models there")
			return
		}
		for i := range m.w.apiKeys {
			k := &m.w.apiKeys[i]
			if k.Kind == input.Kind {
				k.Models = slices.Clone(input.Models)
				if k.Supply != nil && k.Supply.KeyFingerprint != "" {
					reasons := k.Supply.Reasons
					until := k.Supply.BlockedUntil
					k.Supply = supplyOf(k.Kind, k.KeyFingerprint, k.Models, reasons...)
					k.Supply.BlockedUntil = until
				}
			}
		}
		m.mu.Unlock()
		m.publish("api_keys")
		writeJSON(w, 200, input)
	})
	mux.HandleFunc("PUT /v1/api-keys/{id}/supply", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Paused *bool `json:"paused"`
		}
		if !m.desktop(w, "accounts_unavailable", "this Bee does not manage API keys") || !decodeBody(w, r, &input) {
			return
		}
		if input.Paused == nil {
			refuse(w, 400, "invalid_request", `body must be {"paused": true} or {"paused": false}`)
			return
		}
		time.Sleep(400 * time.Millisecond)
		m.mu.Lock()
		if m.w.failOps {
			m.mu.Unlock()
			refuse(w, 502, "pause_unconfirmed", "mock: Hive did not confirm the pause")
			return
		}
		i := slices.IndexFunc(m.w.apiKeys, func(k apiKey) bool { return k.ID == r.PathValue("id") })
		if i < 0 {
			m.mu.Unlock()
			refuse(w, 404, "not_found", "no API key with this id")
			return
		}
		k := &m.w.apiKeys[i]
		if k.Supply == nil || k.Supply.KeyFingerprint == "" {
			m.mu.Unlock()
			refuse(w, 409, "api_key_not_registered", "Hive does not hold this key yet; try again once it is syncing")
			return
		}
		reasons := slices.DeleteFunc(slices.Clone(k.Supply.Reasons), func(r string) bool { return r == beewire.ReasonManuallyPaused })
		if *input.Paused {
			reasons = append([]string{beewire.ReasonManuallyPaused}, reasons...)
		}
		k.Supply.Reasons, k.Supply.Ready = reasons, len(reasons) == 0
		supply := *k.Supply
		m.mu.Unlock()
		m.publish("api_keys")
		writeJSON(w, 200, supply)
	})
	mux.HandleFunc("DELETE /v1/api-keys/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !m.desktop(w, "accounts_unavailable", "this Bee does not manage API keys") {
			return
		}
		time.Sleep(900 * time.Millisecond)
		m.mu.Lock()
		if m.w.failOps {
			m.mu.Unlock()
			refuse(w, 502, "pause_unconfirmed", "mock: Hive did not confirm the pause")
			return
		}
		i := m.ownKey(w, r.PathValue("id"))
		if i < 0 {
			m.mu.Unlock()
			return
		}
		m.w.apiKeys = slices.Delete(m.w.apiKeys, i, i+1)
		m.mu.Unlock()
		m.publish("api_keys")
		writeJSON(w, 200, map[string]string{"removed": r.PathValue("id")})
	})
}
