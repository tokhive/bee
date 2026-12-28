package bee

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type claudeIdentity struct {
	account      string
	organization string
	// email is shown to the provider only; it is not part of the fingerprint.
	email string
	// organizationType and rateLimitTier are the organization's plan as the
	// profile names it, which a sign-in of Bee's own stores the way Claude
	// Code does.
	organizationType, rateLimitTier string
}

// subscriptionType is the subscriptionType Claude Code stores for the
// organization type the profile names; nil for any it does not map.
func (identity claudeIdentity) subscriptionType() *string {
	var plan string
	switch identity.organizationType {
	case "claude_max":
		plan = "max"
	case "claude_pro":
		plan = "pro"
	case "claude_team":
		plan = "team"
	case "claude_enterprise":
		plan = "enterprise"
	default:
		return nil
	}
	return &plan
}

var errClaudeProfileRejected = errors.New("official Claude rejected the current access authorization; update the login in Claude Code")
var errClaudeProfileScope = errors.New("Claude authorization lacks the user:profile scope; account identity cannot be verified")
var errClaudeProfileForbidden = errors.New("official Claude does not allow the current authorization to query account identity")

// claudeProfileDenied reports whether an identity query failed for the sign-in
// itself, rather than for Claude not answering it now.
func claudeProfileDenied(err error) bool {
	return errors.Is(err, errClaudeExpired) || errors.Is(err, errClaudeProfileRejected) || errors.Is(err, errClaudeProfileScope) || errors.Is(err, errClaudeProfileForbidden)
}

func claudeUUID(value string) bool {
	if len(value) != 36 {
		return false
	}
	for i, c := range value {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
		} else if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return false
		}
	}
	return true
}

func (identity claudeIdentity) fingerprint() string {
	hash := sha256.Sum256([]byte("claude\x00" + identity.organization + "\x00" + identity.account))
	return hex.EncodeToString(hash[:])
}

// The endpoint is fixed; a transport is injectable only for synthetic tests.
func queryClaudeProfile(ctx context.Context, credential claudeCredential, transport http.RoundTripper) (identity claudeIdentity, failure error) {
	observed := observedOfficialTransport(transport)
	transport = observed
	defer func() { failure = finishOfficialFailure(observed, failure) }()

	var empty claudeIdentity
	if !credential.available(time.Now()) {
		return empty, errClaudeExpired
	}
	if !credential.hasProfileScope {
		return empty, errClaudeProfileScope
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.anthropic.com/api/oauth/profile", nil)
	if err != nil {
		return empty, errors.New("failed to create the Claude account verification request")
	}
	req.Header.Set("Authorization", "Bearer "+credential.secret.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cache-Control", "no-cache")
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return empty, errors.New("official Claude account verification failed or timed out")
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return empty, errClaudeProfileRejected
	case http.StatusForbidden:
		return empty, errClaudeProfileForbidden
	case http.StatusTooManyRequests:
		return empty, errors.New("official Claude account query is restricted; try again later")
	default:
		return empty, errors.New("official Claude account verification did not succeed; account identity was not confirmed")
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 65537))
	defer clear(raw)
	if err != nil || len(raw) > 65536 {
		return empty, errors.New("failed to read official Claude account profile or profile is too large")
	}
	var profile struct {
		Account struct {
			UUID  string `json:"uuid"`
			Email string `json:"email"`
		} `json:"account"`
		Organization struct {
			UUID          string  `json:"uuid"`
			Type          string  `json:"organization_type"`
			RateLimitTier *string `json:"rate_limit_tier"`
		} `json:"organization"`
	}
	if err := json.Unmarshal(raw, &profile); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			actual, _, _ := strings.Cut(typeErr.Value, " ")
			return empty, fmt.Errorf("official Claude profile field type rejected: field=%s actual_type=%s byte=%d", typeErr.Field, actual, typeErr.Offset)
		}
		return empty, fmt.Errorf("official Claude profile JSON rejected: bytes=%d", len(raw))
	}
	if !claudeUUID(profile.Account.UUID) {
		return empty, fmt.Errorf("official Claude profile account.uuid rejected: actual_type=string chars=%d; required=UUID", len(profile.Account.UUID))
	}
	if !claudeUUID(profile.Organization.UUID) {
		return empty, fmt.Errorf("official Claude profile organization.uuid rejected: actual_type=string chars=%d; required=UUID", len(profile.Organization.UUID))
	}
	if strings.TrimSpace(profile.Account.Email) == "" {
		return empty, errors.New("official Claude profile account.email rejected: actual=empty; required=nonempty email")
	}
	identity = claudeIdentity{account: strings.ToLower(profile.Account.UUID), organization: strings.ToLower(profile.Organization.UUID), email: strings.TrimSpace(profile.Account.Email), organizationType: profile.Organization.Type}
	if profile.Organization.RateLimitTier != nil {
		identity.rateLimitTier = *profile.Organization.RateLimitTier
	}
	return identity, nil
}
