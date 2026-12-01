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
	// empty for every other key and for a Vertex AI key that calls the
	// endpoint without a project. It is not secret: the key only works on
	// projects its own account may use.
	Project string `json:"project,omitempty"`
}

func (k OfficialAPIKey) Valid() bool {
	return validFingerprint(k.KeyFingerprint) && (k.Project == "" || ValidProjectID(k.Project))
}

// VertexModelPath is the path of a Gemini model on Vertex AI's global host,
// to which a method such as ":countTokens" is appended. Without a project it
// is express mode's path, which names none, and Google routes the call to a
// region it picks; with one it is the project's global location, which
// offers every model Vertex AI serves globally.
func VertexModelPath(project, model string) string {
	if project == "" {
		return "/v1/publishers/google/models/" + url.PathEscape(model)
	}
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
}

func (s OfficialAPIStatus) Valid() bool {
	return s.Lease != "" && validFingerprint(s.KeyFingerprint) && ValidModelIDs(s.Models)
}

// OfficialAPISupply is Hive's answer to a Bee asking about its Provider's
// official key (GET /api/bee/openai-api/status, /api/bee/claude-api/status,
// /api/bee/gemini-api/status or /api/bee/vertex-api/status): which key Hive
// holds, whether it takes new work, and why not.
type OfficialAPISupply struct {
	// Platform is openai_api, claude_api, gemini_api or vertex_api.
	Platform string `json:"platform"`
	// KeyFingerprint is the key Hive last registered for the Provider, empty
	// when none is registered. A Bee holding another key has not registered
	// it yet.
	KeyFingerprint string `json:"key_fingerprint"`
	Ready          bool   `json:"ready"`
	// Reasons say why the key takes no new work: ReasonManuallyPaused,
	// ReasonBanned, ReasonRateLimited, ReasonOffline or one of the
	// ReasonAPIKey reasons.
	Reasons []string `json:"reasons"`
	// Models are the selected models the key's listing shows that Hive sells
	// and the upstream has not refused. UnsoldModels are listed models Hive
	// does not sell; DeniedModels are models the upstream refused the key.
	Models        []string `json:"models"`
	UnsoldModels  []string `json:"unsold_models"`
	DeniedModels  []string `json:"denied_models"`
	MaxConcurrent int      `json:"max_concurrent"`
	// BlockedUntil is when an upstream rate limit on the key ends.
	BlockedUntil *time.Time `json:"blocked_until,omitempty"`
}

// OpenAIAPIKey and OpenAIAPIStatus are the names the OpenAI source was first
// introduced under.
type (
	OpenAIAPIKey    = OfficialAPIKey
	OpenAIAPIStatus = OfficialAPIStatus
)
