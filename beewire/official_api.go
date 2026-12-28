package beewire

import (
	"net/url"
	"time"
)

// OfficialAPIKey identifies a Provider's official Platform key, independent of
// their subscription: an OpenAI Platform key, a Claude Platform key, a Gemini
// API key from Google AI Studio or a Vertex AI API key. Only the TEE envelope
// contains the key itself.
type OfficialAPIKey struct {
	KeyFingerprint string `json:"key_fingerprint"`
	// Project is the Google Cloud project a Vertex AI key's requests name,
	// required for a Vertex AI key and empty for every other key. It is not
	// secret: the key only works on projects its own account may use.
	Project string `json:"project,omitempty"`
}

func (k OfficialAPIKey) Valid() bool {
	return validFingerprint(k.KeyFingerprint) && (k.Project == "" || ValidProjectID(k.Project))
}

// VertexModelPath is the path of a Gemini model at a project's global
// location on Vertex AI's global host, to which a method such as
// ":countTokens" is appended. The global location offers every model Vertex
// AI serves globally. Express mode's path, which names no project, is not
// used: Google routes it to a region of its choosing, which may offer only
// some models (one project's went to asia-southeast1, with one of the four
// Gemini 4 models).
func VertexModelPath(project, model string) string {
	return "/v1/projects/" + url.PathEscape(project) + "/locations/global/publishers/google/models/" + url.PathEscape(model)
}

// OfficialAPIStatus renews a short source lease. Models are the intersection of
// the Provider's selection and the upstream listing, or for a Vertex AI key the
// selected models that answered a probe, never an empty wildcard.
type OfficialAPIStatus struct {
	Lease          string   `json:"lease"`
	KeyFingerprint string   `json:"key_fingerprint"`
	Ready          bool     `json:"ready"`
	Models         []string `json:"models"`
	// Quota is what a Zhipu Coding Plan or Kimi Code membership key's account
	// has left, as Bee last read it from the vendor, sent only to a Hive whose
	// registration answer says it takes one (key_quota). Hive shows Zhipu's to
	// the Provider and does not dispatch by it: Zhipu's own refusals stop the
	// key (Hive ADR 0059). It does dispatch by Kimi's: a member with Extra
	// Usage on is charged past the quota with no refusal, so a spent window, or
	// no recent reading, holds the key back (Hive ADR 0063).
	Quota *KeyQuota `json:"quota,omitempty"`
}

func (s OfficialAPIStatus) Valid() bool {
	return s.Lease != "" && validFingerprint(s.KeyFingerprint) && ValidModelIDs(s.Models) && (s.Quota == nil || s.Quota.Valid())
}

// KeyQuota is a plan key's quota: its tier, as the vendor names it in lower
// case (lite, plus, pro, max), and its windows: five hours, a week, a month,
// as the plan has them.
type KeyQuota struct {
	ObservedAt time.Time     `json:"observed_at"`
	Plan       string        `json:"plan,omitempty"`
	Windows    []QuotaWindow `json:"windows"`
}

func (q KeyQuota) Valid() bool {
	if q.ObservedAt.IsZero() || len(q.Plan) > 32 || len(q.Windows) == 0 || len(q.Windows) > 4 {
		return false
	}
	for _, r := range q.Plan {
		if r < 0x21 || r > 0x7e {
			return false
		}
	}
	for _, w := range q.Windows {
		if w.Seconds <= 0 || len(w.Scope) > 32 || w.UsedPercent != nil && (*w.UsedPercent < 0 || *w.UsedPercent > 100) {
			return false
		}
	}
	return true
}

// OfficialAPISupply is Hive's answer to a Bee asking about its Provider's
// official key (GET /api/bee/openai-api/status, /api/bee/claude-api/status,
// /api/bee/gemini-api/status or /api/bee/vertex-api/status) or compatible
// vendor key (/api/bee/zhipu-api/status, /api/bee/zhipu-coding/status,
// /api/bee/kimi-api/status, /api/bee/kimi-coding/status,
// /api/bee/deepseek-api/status):
// which key Hive holds, whether it takes new work, and why not.
type OfficialAPISupply struct {
	// Platform is openai_api, claude_api, gemini_api, vertex_api, zhipu_api,
	// zhipu_coding, kimi_api, kimi_coding or deepseek_api.
	Platform string `json:"platform"`
	// KeyFingerprint is the key Hive last registered for the Provider, empty
	// when none is registered. A Bee holding another key has not registered
	// it yet.
	KeyFingerprint string `json:"key_fingerprint"`
	Ready          bool   `json:"ready"`
	// Reasons say why the key takes no new work: ReasonManuallyPaused,
	// ReasonBanned, ReasonRateLimited, ReasonOffline, one of the
	// ReasonAPIKey reasons or, for a plan's key, ReasonPlanNotConfigured,
	// ReasonQuotaUnknown or ReasonQuotaExhausted.
	Reasons []string `json:"reasons"`
	// Models are the selected models the key's listing shows that Hive sells
	// and the upstream has not refused. UnsoldModels are listed models Hive
	// does not sell; DeniedModels are models the upstream refused the key.
	Models        []string `json:"models"`
	UnsoldModels  []string `json:"unsold_models"`
	DeniedModels  []string `json:"denied_models"`
	MaxConcurrent int      `json:"max_concurrent"`
	// BlockedUntil is when an upstream rate limit on the key ends, or when
	// its spent quota window resets.
	BlockedUntil *time.Time `json:"blocked_until,omitempty"`
	// Device is what Hive sees of the asking Bee's own device, so it can
	// tell its Provider why the key is not registered or is offline. A
	// Hive older than this field leaves it out.
	Device *OfficialAPIDevice `json:"device,omitempty"`
}

// OfficialAPIDevice is what Hive sees of the device that asks about a key.
type OfficialAPIDevice struct {
	// Connected says a Bee is connected to Hive with this device's
	// credential.
	Connected bool `json:"connected"`
	// CarriesKey says that Bee carries the key asked about.
	CarriesKey bool `json:"carries_key"`
}

// OpenAIAPIKey and OpenAIAPIStatus are the names the OpenAI source was first
// introduced under.
type (
	OpenAIAPIKey    = OfficialAPIKey
	OpenAIAPIStatus = OfficialAPIStatus
)
