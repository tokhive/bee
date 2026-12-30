package beewire

import (
	"regexp"
	"strings"
)

// GooglePlatform is the platform of a Google account that reaches Gemini
// models, and the Claude models Antigravity offers it, through its
// Antigravity sign-in. The account source is called
// antigravity where OpenAI's is codex: in the egress configuration, on the
// wire and in supply reasons.
const GooglePlatform = "google"

// The two hosts Antigravity's requests go to. An account with a paid plan is
// served from the daily host and every other account from the production one;
// Google counts their quota apart, so an account stays on its own.
const (
	AntigravityHost      = "cloudcode-pa.googleapis.com:443"
	AntigravityDailyHost = "daily-cloudcode-pa.googleapis.com:443"
)

// AntigravityClientVersion is the Antigravity CLI (agy) release requests are
// sent as when the account reports none: no agy on the Provider's machine, or
// one Bee could not read. The upstream lists newer models only to a recent
// enough client, so this follows the releases rather than staying put. agy
// 1.5.24 was listed the Gemini 4 and Claude 5.5 models.
const AntigravityClientVersion = "1.5.27"

// antigravityChangelists are the builds of agy releases: its User-Agent names
// the build (cl=...) beside the release. agy 1.5.24 sent, on 2026-12-04,
//
//	antigravity/cli/1.5.24 (aidev_client; os_type=darwin; arch=arm64; cl=1035940972; auth_method=consumer)
//
// and agy 1.5.26 and 1.5.27, on 2026-12-08 and 2026-12-09, the same with
// their own release and build. The build is the changelist in the binary's
// build stamp ("changelist 1039158183 with baseline 1039158183"), which is
// how Bee reads it off an installed agy; it is not the Go toolchain's cl/
// elsewhere in the binary. Add the release's entry when
// AntigravityClientVersion moves.
var antigravityChangelists = map[string]string{
	"1.5.24": "1035940972",
	"1.5.26": "1038183979",
	"1.5.27": "1039158183",
}

var clientBuild = regexp.MustCompile(`^[0-9]{6,12}$`)

// ValidClientBuild reports whether build is an agy build number, the
// changelist its User-Agent names, fit to send as a header.
func ValidClientBuild(build string) bool { return clientBuild.MatchString(build) }

// AntigravityUserAgent is the User-Agent of the Antigravity CLI at a release
// and build, signed in with a personal Google account as a Bee's accounts
// are. A Bee's account calls and Hive's generation requests both send the
// release and build the account reports (Capabilities.ClientVersion and
// ClientBuild, read off the agy on the Provider's machine), so the upstream
// sees one client for an account, the one installed beside it. Without a
// build, a release whose build is recorded here is sent with it; anything
// else is sent as AntigravityClientVersion, so the User-Agent never pairs a
// release with another release's build.
func AntigravityUserAgent(version, build string) string {
	if !ValidClientVersion(version) || !ValidClientBuild(build) {
		known, ok := antigravityChangelists[version]
		if !ok || !ValidClientVersion(version) {
			version, known = AntigravityClientVersion, antigravityChangelists[AntigravityClientVersion]
		}
		build = known
	}
	return "antigravity/cli/" + version + " (aidev_client; os_type=darwin; arch=arm64; cl=" + build + "; auth_method=consumer)"
}

// AntigravityHostFor is the host that serves an account on plan.
func AntigravityHostFor(plan string) string {
	if plan == "pro" || plan == "ultra" {
		return AntigravityDailyHost
	}
	return AntigravityHost
}

// GoogleClaudeScope is the scope of a Google account's quota windows for the
// Claude models Antigravity offers it. They share one group of limits, apart
// from the Gemini models', whose windows are unscoped.
const GoogleClaudeScope = "claude"

// GoogleClaudeModel reports whether a model a Google account serves is one of
// Anthropic's, metered in the Claude group rather than with Gemini.
func GoogleClaudeModel(model string) bool { return strings.HasPrefix(model, "claude-") }

// ValidProjectID reports whether id can be the project of a Google
// authorization: one bounded token, safe to write into a request body.
func ValidProjectID(id string) bool { return capabilityModelID.MatchString(id) }

// AntigravityModel returns the upstream model that serves a catalog model at
// a thinking level, out of the ones an account lists, or "" when none does.
//
// Antigravity lists some models under their published name and others only as
// one name per thinking level (gemini-4-argon-low, -medium, -high), where the
// published name alone is not found. So the level a request asks for is tried
// first, then the published name, then the levels from the documented default
// outwards. level is empty for a request that names none. A Claude model the
// upstream lists only as its thinking variant (claude-opus-4-6-thinking) is
// reached by that name last. levels are the thinking levels the account's
// listing declares for each model (Capabilities.ThinkingLevels): any it
// declares beyond the names above are tried after them.
func AntigravityModel(listed []string, levels map[string][]string, model, level string) string {
	has := make(map[string]bool, len(listed))
	for _, id := range listed {
		has[id] = true
	}
	candidates := make([]string, 0, 8)
	if level != "" {
		candidates = append(candidates, model+"-"+level)
	}
	candidates = append(candidates, model)
	if level == "xhigh" {
		candidates = append(candidates, model+"-high")
	}
	candidates = append(candidates, model+"-medium", model+"-high", model+"-low", model+"-tiered", model+"-thinking")
	for _, suffix := range levels[model] {
		candidates = append(candidates, model+"-"+suffix)
	}
	for _, id := range candidates {
		if has[id] {
			return id
		}
	}
	return ""
}

// AntigravityBase is the catalog model an upstream name serves: the model
// whose declared thinking level it is, or for a report that declares none,
// the name less a level suffix Hive knows.
func AntigravityBase(levels map[string][]string, known []string, id string) string {
	for model, suffixes := range levels {
		for _, suffix := range suffixes {
			if id == model+"-"+suffix {
				return model
			}
		}
	}
	for _, suffix := range known {
		if base, ok := strings.CutSuffix(id, suffix); ok {
			return base
		}
	}
	return id
}
