package beewire

import (
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/tokhive/tee/tee"
)

// ProviderID maps a bound device to the reference protocol's lowercase identifier.
func ProviderID(deviceID string) string {
	hash := sha256.Sum256([]byte(deviceID))
	return hex.EncodeToString(hash[:])
}

type StartPairing struct {
	Name           string `json:"name"`
	CredentialHash string `json:"credential_hash"`
}

type Pairing struct {
	PairingToken    string    `json:"pairing_token,omitempty"`
	UserCode        string    `json:"user_code,omitempty"`
	VerificationURI string    `json:"verification_uri,omitempty"`
	ExpiresAt       time.Time `json:"expires_at"`
	PollInterval    int       `json:"poll_interval_seconds"`
	Status          string    `json:"status"`
}

type Identity struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	OwnerID    string `json:"owner_id"`
	OwnerEmail string `json:"owner_email"`
}

type PlatformSupply struct {
	Platform string   `json:"platform"`
	Paused   bool     `json:"paused"`
	Ready    bool     `json:"ready"`
	Reasons  []string `json:"reasons"`
	// Notice is what the upstream last asked of the account's owner while
	// refusing its requests, such as verifying the account or appealing a
	// suspension. Only Hive sees those refusals.
	Notice *SupplyNotice `json:"notice,omitempty"`
	// Holder is the Provider that holds the account this one's Bee tried to
	// register, when another Provider holds it (an account_in_use reason).
	Holder *AccountHolder `json:"holder,omitempty"`
}

// AccountHolder describes the Provider that holds a subscription account
// another Provider's Bee is signed in to: enough for whoever is blocked to
// recognize another TokHive account of their own, or someone they share the
// subscription with, and to know whether its Bee could still release it. Hive
// masks the email, as the person asking only proved they can sign in to the
// subscription, not who they are to its holder.
type AccountHolder struct {
	// Email is the holder's TokHive email, masked, such as w***@g***.com.
	Email string `json:"email"`
	// Since is when the holder registered the account; zero when Hive did
	// not record it.
	Since time.Time `json:"since,omitzero"`
	// BeeOnline is whether the holder's Bee is connected now.
	BeeOnline bool `json:"bee_online"`
	// BeeLastSeenAt is when the holder's Bee was last connected; zero when
	// it never was or the holder has no Bee bound.
	BeeLastSeenAt time.Time `json:"bee_last_seen_at,omitzero"`
}

// Describe says in one sentence who holds the account and whether their Bee
// is connected, in English, with times in UTC.
func (h AccountHolder) Describe() string {
	text := "It is held by the TokHive account " + h.Email
	if !h.Since.IsZero() {
		text += " since " + h.Since.UTC().Format("2006-01-02 15:04 UTC")
	}
	switch {
	case h.BeeOnline:
		text += "; its Bee is online."
	case !h.BeeLastSeenAt.IsZero():
		text += "; its Bee was last online " + h.BeeLastSeenAt.UTC().Format("2006-01-02 15:04 UTC") + "."
	default:
		text += "; it has no Bee online."
	}
	return text
}

// SupplyNotice is an upstream's request to an account's owner: Reason is
// validation_required or terms_of_service, URL where to act on it, when Google
// gave one.
type SupplyNotice struct {
	Reason string    `json:"reason"`
	URL    string    `json:"url,omitempty"`
	At     time.Time `json:"at"`
}

// Notice reasons an upstream gives while refusing an account.
const (
	NoticeValidationRequired = "validation_required"
	NoticeTermsOfService     = "terms_of_service"
)

// Valid reports whether n names a reason Hive knows and, when it gives an
// address, one a person can open: an https address of no more than 2048
// characters, without spaces or control characters.
func (n SupplyNotice) Valid() bool {
	if n.Reason != NoticeValidationRequired && n.Reason != NoticeTermsOfService {
		return false
	}
	if n.URL == "" {
		return true
	}
	u, err := url.Parse(n.URL)
	return err == nil && u.Scheme == "https" && u.Host != "" && len(n.URL) <= 2048 &&
		strings.IndexFunc(n.URL, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) < 0
}

// Authorization is Bee-reported control metadata, never proof of model access or quota.
type Authorization struct {
	AccountID          string    `json:"account_id"`
	AccountFingerprint string    `json:"account_fingerprint"`
	ExpiresAt          time.Time `json:"expires_at"`
	CredentialRevision string    `json:"credential_revision"`
	// ProjectID is the Google Cloud project an Antigravity request names in
	// its body. Only a Google authorization carries one: Hive writes the
	// request, so it has to know the project, which is no secret.
	ProjectID string `json:"project_id,omitempty"`
}

type CodexAuthorization = Authorization

func (a Authorization) Available(now time.Time) bool {
	return now.Add(30 * time.Second).Before(a.ExpiresAt)
}

func (a Authorization) Valid(now time.Time) bool {
	return a.ValidMetadata() && a.Available(now)
}

func (a Authorization) ValidMetadata() bool {
	revision, err := hex.DecodeString(a.CredentialRevision)
	return a.ValidIdentity() && !a.ExpiresAt.IsZero() && err == nil && len(revision) == 32
}

type PlatformAccount struct {
	Platform           string `json:"platform"`
	Status             string `json:"status"`
	AccountFingerprint string `json:"account_fingerprint"`
	Generation         int64  `json:"generation"`
	PendingFingerprint string `json:"pending_fingerprint"`
	ConfirmationID     string `json:"confirmation_id"`
	CredentialRevision string `json:"credential_revision"`
	// SourceValidUntil is when Hive stops dispatching and settling for this
	// account unless the agent observes its source again. Without it on the
	// wire an agent cannot tell how much of its window is left, and the only
	// safe cadence is one short enough to be wrong about any deadline — which
	// is what a fixed two second loop was. Zero from a Hive that predates the
	// field, and an agent must keep its old cadence when it reads zero.
	SourceValidUntil time.Time `json:"source_valid_until,omitzero"`
	// Holder is the Provider that holds the account this one tried to
	// register, for an account_in_use status.
	Holder *AccountHolder `json:"holder,omitempty"`
	// Released marks an account_in_use status that an administrator's
	// release of the account from this Provider causes, rather than another
	// Provider holding it: the release bars this Provider from registering
	// it again. Status stays account_in_use, so a Bee that predates the field
	// still stops supplying the account.
	Released bool `json:"released,omitempty"`
}

type MaintenanceTask struct {
	ID                 string          `json:"id"`
	Kind               string          `json:"kind"`
	DeviceID           string          `json:"device_id"`
	Platform           string          `json:"platform"`
	AccountFingerprint string          `json:"account_fingerprint"`
	AccountGeneration  int64           `json:"account_generation"`
	CredentialRevision string          `json:"credential_revision"`
	KeyVersion         int64           `json:"key_version"`
	Key                tee.InboxPublic `json:"key"`
}

// MaintenanceRequest is a Bee's observation of its authorization source.
// RefreshRequired asks Hive to refresh now: Claude's profile rejected the
// token, or OpenAI rejected the token with 401 or its usage report names a
// plan the token does not.
type MaintenanceRequest struct {
	RefreshSupported   bool               `json:"refresh_supported,omitempty"`
	RefreshRequired    bool               `json:"refresh_required,omitempty"`
	Lease              string             `json:"lease"`
	Codex              CodexAuthorization `json:"codex,omitzero"`
	Claude             *Authorization     `json:"claude,omitempty"`
	Antigravity        *Authorization     `json:"antigravity,omitempty"`
	ExpectedGeneration int64              `json:"expected_generation"`
	ExpectedRevision   string             `json:"expected_revision"`
}

// Authorization names the platform a request maintains and its authorization.
// A request maintains one platform, and only Google's names a project.
func (r MaintenanceRequest) Authorization() (string, Authorization, bool) {
	if r.Antigravity != nil {
		return GooglePlatform, *r.Antigravity, r.Claude == nil && r.Codex == (Authorization{}) && r.Antigravity.ValidMetadata() && ValidProjectID(r.Antigravity.ProjectID)
	}
	if r.Claude != nil {
		return "claude", *r.Claude, r.Codex == (Authorization{}) && r.Claude.ValidMetadata() && r.Claude.ProjectID == ""
	}
	return "openai", r.Codex, r.Codex.ValidMetadata() && r.Codex.ProjectID == ""
}

type CredentialRegistration struct {
	Lease       string         `json:"lease"`
	Envelope    tee.Envelope   `json:"envelope"`
	Codex       *Authorization `json:"codex,omitempty"`
	Claude      *Authorization `json:"claude,omitempty"`
	Antigravity *Authorization `json:"antigravity,omitempty"`
	// Reseller registers an API reseller key instead of a subscription
	// account; it carries no authorization and no maintenance task.
	// OpenAIAPI, ClaudeAPI, GeminiAPI and VertexAPI register a Provider's
	// official Platform key, each separately from every other credential.
	OpenAIAPI *OfficialAPIKey `json:"openai_api,omitempty"`
	ClaudeAPI *OfficialAPIKey `json:"claude_api,omitempty"`
	GeminiAPI *OfficialAPIKey `json:"gemini_api,omitempty"`
	VertexAPI *OfficialAPIKey `json:"vertex_api,omitempty"`
	// VendorAPI registers a compatible vendor's key (Hive ADR 0059), also
	// separately from every other credential.
	VendorAPI *VendorAPIKey `json:"vendor_api,omitempty"`
	Reseller  *ResellerKey  `json:"reseller,omitempty"`
	TaskID    string        `json:"task_id,omitempty"`
}

type MaintenanceResponse struct {
	Account PlatformAccount  `json:"account"`
	Task    *MaintenanceTask `json:"task"`
}

func (a Authorization) ValidIdentity() bool {
	fingerprint, err := hex.DecodeString(a.AccountFingerprint)
	return ValidCodexIdentity(a.AccountID) && err == nil && len(fingerprint) == 32
}

func ValidCodexIdentity(value string) bool {
	if len(value) == 0 || len(value) > 256 {
		return false
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}
