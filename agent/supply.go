package bee

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/tokhive/bee/beewire"
)

func platformControl(ctx context.Context, client *http.Client, state localState, platform, command string, out io.Writer) error {
	method := "GET"
	var input any
	if command != "supply-status" {
		method = "PUT"
		input = map[string]bool{"paused": command == "pause"}
	}
	var result beewire.PlatformSupply
	var err error
	if method == "PUT" {
		result, err = updatePlatformSupply(ctx, client, state, platform, command == "pause")
	} else {
		err = callState(ctx, client, state, "/api/bee/platforms/"+platform, method, input, &result)
		if err == nil && result.Platform != platform {
			err = fmt.Errorf("Hive returned platform %q; expected %q", result.Platform, platform)
		}
	}
	if err != nil {
		return err
	}

	if method == "PUT" {
		action := "manual pause cleared"
		if result.Paused {
			action = "manually paused"
		}
		fmt.Fprintf(out, "Hive confirmed %s %s\n", platform, action)
	}
	paused := "no"
	if result.Paused {
		paused = "yes"
	}
	fmt.Fprintf(out, "Platform: %s\nManually paused: %s\n", platform, paused)
	if result.Ready {
		fmt.Fprintln(out, "supply requirements satisfied")
	}
	for _, reason := range result.Reasons {
		label, ok := supplyReasonLabels[reason]
		if !ok {
			label = "supply requirements awaiting verification"
		}
		fmt.Fprintln(out, label)
	}
	return nil
}

// supplyNoticeText says what the upstream asked of the account's owner, with
// where to do it when it said.
func supplyNoticeText(notice beewire.SupplyNotice) string {
	text := "the upstream asked: " + notice.Reason
	switch notice.Reason {
	case "validation_required":
		text = "Google asks you to verify this account before it serves again"
	case "terms_of_service":
		text = "Google has suspended Antigravity for this account; you can appeal"
	}
	if notice.URL != "" {
		text += ": " + notice.URL
	}
	return text
}

// supplyReasonLabels says each reason Hive gives for not sending work in a
// few words, for bee supply-status and bee status.
var supplyReasonLabels = map[string]string{
	"codex_account_in_use":  "OpenAI account registered to another Provider",
	"claude_account_in_use": "Claude account registered to another Provider",
	"capabilities_unknown":  "account capabilities unknown or expired", "quota_unknown": "quota awaiting a new query", "quota_exhausted": "account quota exhausted", "rate_limited": "upstream rate limit cooldown active", "concurrency_full": "account concurrency limit reached",
	"manually_paused": "manually paused", "banned": "banned by administrator", "device_draining": "device being replaced; finishing in-flight execution and settlement", "plan_not_configured": "no concurrency limit configured for this plan", "offline": "Bee offline", "not_configured": "supply not configured",
	"model_unavailable": "model not tradable", "codex_authorization_rejected": "Codex authorization rejected by upstream",
	"authorization_unavailable":     "no valid online authorization envelope",
	"codex_source_unavailable":      "waiting for official Codex authorization recovery",
	"codex_confirmation_required":   "OpenAI account changed; awaiting explicit confirmation",
	"claude_authorization_rejected": "Claude authorization rejected by upstream",
	"claude_source_unavailable":     "waiting for official Claude Code authorization recovery",
	"claude_confirmation_required":  "Claude account changed; awaiting explicit confirmation",

	"antigravity_account_in_use":         "Google account registered to another Provider",
	"codex_account_released":             "OpenAI account released from you by an administrator",
	"claude_account_released":            "Claude account released from you by an administrator",
	"antigravity_account_released":       "Google account released from you by an administrator",
	"antigravity_authorization_rejected": "Antigravity authorization rejected by Google",
	"antigravity_source_unavailable":     "waiting for the Antigravity sign-in; run bee antigravity-login",
	"antigravity_confirmation_required":  "Google account changed; awaiting explicit confirmation",
}

func updatePlatformSupply(ctx context.Context, client *http.Client, state localState, platform string, paused bool) (beewire.PlatformSupply, error) {
	var result beewire.PlatformSupply
	err := callState(ctx, client, state, "/api/bee/platforms/"+platform, "PUT", map[string]bool{"paused": paused}, &result)
	if err != nil {
		return result, fmt.Errorf("operation result unconfirmed: %w; query bee supply-status --platform %s before retrying", err, platform)
	}
	if result.Platform != platform || result.Paused != paused {
		return result, fmt.Errorf("Hive returned platform=%q paused=%t; expected %q paused=%t; query supply status again", result.Platform, result.Paused, platform, paused)
	}
	return result, nil
}
