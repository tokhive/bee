# Bee error codes

When something goes wrong, run `bee doctor` first. It checks every category below in order; see [README · Troubleshooting](../README.md#troubleshooting).

Errors that Bee shows to providers have three parts: an error code, a cause and a fix. A one-shot command prints two lines in the terminal:

```text
[BEE-CONFIG-TARGET-MISSING] a configured platform's upstream address is missing from targets: "claude" is configured but targets lacks api.anthropic.com:443
fix: add the reported address to targets; without it Bee registers the account but refuses every connection Hive sends it
```

When `bee run` exits because of an error, its log line carries three attributes: `code`, `error` and `fix`. Once an error code is published it does not change, so you can use it to look it up on this page or to report a problem to an administrator. The terminal wording may change.

The error catalog is defined in `agent/problems.go`, and a test keeps this page and the catalog in sync. Every code added to the catalog needs its own section here.

## Egress configuration

Errors from reading the egress configuration given to `bee run --egress-config <path>`. The format is described in [README · Egress configuration](../README.md#egress-configuration).

### BEE-CONFIG-NOT-FOUND

The egress configuration file does not exist. Check the path given to `--egress-config`.

### BEE-CONFIG-NOT-REGULAR

The path points to a directory or a symbolic link. Bee reads only regular files and does not follow symbolic links, so `--egress-config` must point to the file itself.

### BEE-CONFIG-PERMISSIONS

The egress configuration does not meet Bee's private-file protection requirements. The error includes the actual ownership or permission check that failed. On macOS/Linux, ensure the user running Bee owns the file, then run `chmod 600 <file>`. On Windows, open the file's **Properties → Security → Advanced**: set **Owner** to the account running Bee, disable inheritance, remove all permission entries except that account, and grant it **Full control**. Retry Bee after applying these changes; Bee does not automatically change an existing configuration's protection.

### BEE-CONFIG-UNREADABLE

The file exists but can't be read. Usually it belongs to a user other than the one running Bee.

### BEE-CONFIG-TOO-LARGE

The file is larger than 64 KiB. An egress configuration has only a few fields, so a file this large contains something unrelated.

### BEE-CONFIG-SYNTAX

The file is not valid JSON. The error gives the line and column of the problem. Common causes are a missing comma, a trailing comma, or unbalanced quotes.

### BEE-CONFIG-UNKNOWN-FIELD

The file contains a field that Bee doesn't recognize, and the error gives its name and position. Bee rejects unknown fields so that a misspelled field is never silently ignored. For example, writing `hom` instead of `home` would otherwise leave the Codex directory unset. The accepted fields are:

| Location | Fields |
| --- | --- |
| Top level | `targets`, `codex`, `claude`, `antigravity`, `reseller`, `capabilities`, `connect_proxy`, `inbox_key_id`, `credential` |
| `codex` | `home`, `store`, `keyring_backend` |
| `claude` | `store`, `config_dir`, `refresh`, `capabilities` |
| `antigravity` | `capabilities` |
| `capabilities` | `local_url` (only for local test fixtures) |
| `reseller` | `reseller`, `key_file` |

### BEE-CONFIG-FIELD-TYPE

A field has the wrong type. The error gives the field path, the expected type and the position. For example, `targets` must be a list, such as `["chatgpt.com:443"]`, not a string.

### BEE-CONFIG-TRAILING-DATA

There is more content after the JSON object ends. The file must contain exactly one JSON object.

### BEE-CONFIG-NO-TARGETS

`targets` is empty or missing. `targets` lists the upstream addresses this Bee may connect to on behalf of the TEE: `chatgpt.com:443` for OpenAI and `api.anthropic.com:443` for Claude.

### BEE-CONFIG-TOO-MANY-TARGETS

`targets` has more than 16 entries. Keep only the upstream addresses of the platforms you contribute.

### BEE-CONFIG-TARGET-FORMAT

A target is not an exact `host:port`; for example, the port is missing. The error shows the target.

### BEE-CONFIG-TARGET-MISSING

An account source is configured for a platform, but `targets` lacks that platform's upstream address. `codex` requires `chatgpt.com:443`, and `claude` requires `api.anthropic.com:443`. `antigravity` requires both `cloudcode-pa.googleapis.com:443` and `daily-cloudcode-pa.googleapis.com:443`: a Google account is served from one or the other depending on its plan.

If Bee didn't stop here, it would still report the platform's account to Hive, and Hive would still send work. Bee would then close every connection at the egress allowlist check, which shows up as executions failing with no visible cause. Add the reported address to `targets`.

A configuration where every target is a loopback IP is a local acceptance fixture: it uses a local upstream in place of the official address, and this check is skipped.

### BEE-CONFIG-NO-SOURCE

The configuration has no account source (`codex`, `claude` or `antigravity`) and no static `credential`. Add the source for each platform you want to contribute.

### BEE-CONFIG-STATIC-MIXED

The configuration has both an official account source and a static `credential`. The two can't be combined, so remove `credential`. `codex`, `claude` and `antigravity` can be configured together.

### BEE-CONFIG-STATIC-CREDENTIAL

The static `credential` is incomplete or malformed. It needs a token, a header and a scheme. Static credentials are only for synthetic acceptance tests; real supply uses an official account source.

### BEE-CONFIG-INBOX-KEY

`inbox_key_id` is not 64 hexadecimal characters. The field is optional: an empty value trusts the inbox key the TEE signs and this Bee verifies against the signed TEE release catalog (or, when that cannot be downloaded, its compiled-in pins). When present it must be well formed, and it pins one key directly for a deployment that has not moved to the attested endpoint.

### BEE-CONFIG-PROXY

`connect_proxy` is not an unauthenticated HTTP proxy on a loopback IP. Write it as `http://127.0.0.1:<port>`, or remove the field and use `HTTPS_PROXY` instead.

### BEE-CONFIG-CAPABILITIES-SOURCE

The top-level `capabilities` only enables model and quota reports for Codex, so it requires `codex` to be configured. For Claude, enable capability reports with `claude.capabilities: true`.

### BEE-CONFIG-CAPABILITIES-URL

`capabilities.local_url` is not an HTTP address on a loopback IP. The field is only for local test fixtures; remove it for real supply.

### BEE-CONFIG-EGRESS-PORT

`residential.ports` names a port other than 80 or 443. Residential egress is a web proxy, so only those two ports are reachable.

### BEE-CONFIG-EGRESS-PRIVATE

`residential.allow_private` is set. The field exists only for tests: a shipped Bee must not be turned into a LAN proxy.

### BEE-CONFIG-EGRESS-RULE

`residential.rules` has an empty or malformed `suffix`, or a negative `bps`. A rule needs a domain suffix such as `example.com` or `cn` and a rate in bits per second; `bps: 0` refuses that suffix and its subdomains. The longest matching suffix wins.

### BEE-CONFIG-RESELLER

`reseller.reseller` names an API reseller Bee does not know. The only supported reseller is `wokey`. An API reseller is the market's fallback supply and only a Bee signed in to the platform's administrator account may supply one; see [API resellers](../README.md#api-resellers).

### BEE-CONFIG-RESELLER-KEY

The reseller key file can't be used. `reseller.key_file` must be an absolute path to a regular file that holds only the key, readable by the user running Bee alone (`chmod 600`). Bee reads it on every synchronization, so replacing the key needs no restart. The key is never printed.

### BEE-CONFIG-CLAUDE-STORE

`claude.store` is neither `keychain` nor `file`. Use `"keychain"` on macOS, where Claude Code keeps its login in the Keychain, and `"file"` on Linux, where it keeps it in `.credentials.json` in its configuration directory. Running `bee setup` writes the right value.

### BEE-CONFIG-BUSY

Another Bee command, menu or the desktop app is changing the egress configuration, and did not finish within a few seconds. Nothing was changed; wait for it to finish, then try again. Changes take turns through `egress.json.lock` beside the egress configuration. That file is empty and stays there, and a process that ends releases it, so there is no need to delete it. A Bee that is only running does not hold it.

### BEE-CONFIG-CHANGED

The egress configuration changed after Bee read it and before Bee saved its own change, for example because another menu added an account while `bee setup` or the menu's full account selection was waiting for your answers, or because the file was saved in an editor. To keep that change, Bee did not overwrite the file. Run the command again to start from the configuration as it is now.

## Setup

Errors from `bee setup`, and from `bee run` when it has no egress configuration. For the steps, see [README · Getting started](../README.md#getting-started).

### BEE-SETUP-NEEDED

`bee run` was given no `--egress-config`, and there is no `egress.json` next to the device configuration. Bee stays online but contributes no accounts. This is a warning, and `bee run` keeps running. Run `bee setup` to choose the accounts to contribute, then restart `bee run`.

### BEE-SETUP-PLATFORM

`--platform` names a platform that Bee doesn't support. Use `openai`, `claude` or `google`, or several separated by commas.

### BEE-SETUP-CODEX-NOT-FOUND

Bee can't find the official Codex directory: none of `--codex-home`, `$CODEX_HOME` or `~/.codex` exists. Sign in with the official Codex client first. If the directory is somewhere else, pass it with `--codex-home`.

### BEE-SETUP-NO-ANSWER

`bee setup` needs you to confirm whether to contribute an account, but standard input is closed, for example because it is running in a script or a pipe. Run it in a terminal, or add `--yes` to contribute every account it finds.

### BEE-SETUP-NOTHING

No account was selected, so no egress configuration was written. Make sure the official clients are signed in, then run `bee setup` again and answer yes for the accounts you want to contribute.

### BEE-SETUP-WRITE

Bee could not write the egress configuration. Usually the configuration directory does not exist or belongs to a different user than the one running Bee.

### BEE-SETUP-MANUAL

The existing egress configuration uses settings that `bee setup` doesn't manage (a static `credential` or `capabilities.local_url`). To avoid overwriting them, `bee setup` leaves the file alone. Edit the file by hand, or use `--egress-config` to write to a different location.

## Device and Hive

Errors from `bee doctor` while it checks the device configuration and the connection to Hive.

### BEE-DEVICE-CONFIG

The device configuration (`bee.json`) can't be used. Its private-file protection check failed, it is not a regular file, its contents are corrupted, or its Hive address or device credential is malformed. Check the `--config` path and this run's error detail. For ownership or permission failures, follow [BEE-CONFIG-PERMISSIONS](#bee-config-permissions): macOS/Linux require current-user ownership and no group/other permissions; Windows requires current-user ownership and a protected DACL granting only that account access. Do not delete the configuration while troubleshooting: you would lose the only valid device credential. See [README · Configuration](../README.md#configuration).

### BEE-DEVICE-NOT-PAIRED

This configuration has not finished pairing. Run `bee login` and confirm the pairing code in the web console.

### BEE-DEVICE-REPLACED

Another Bee has replaced this device, and this device's credential has been revoked. Run the new Bee. To let this machine take work again, pair it again with `bee login`.

### BEE-HIVE-UNREACHABLE

Bee can't connect to Hive. Check this machine's network and the Hive address in the device configuration. Hive itself may also be temporarily unavailable.

### BEE-HIVE-CREDENTIAL

Hive rejected this device's credential with HTTP 401 or 403. Make sure this configuration belongs to the current Hive. If that doesn't help, pair again with `bee login`.

### BEE-HIVE-ERROR

Hive returned an unexpected error. Try again later. If it keeps happening, report the error code, the HTTP status and the time to the marketplace administrator.

### BEE-STATS-UNSUPPORTED

The desktop app's dashboard asked for earnings or shared-token statistics, and the Hive this Bee is paired with does not have the endpoints that provide them (`/api/bee/stats/earnings` and `/api/bee/stats/tokens` answered HTTP 404). The Hive is older than the dashboard. Nothing on this computer needs fixing: see earnings in the TokHive web console until the Hive is updated.

## Local authorization

Errors from `bee doctor` while it reads each platform's official login named in the egress configuration.

### BEE-CODEX-SOURCE

Bee can't read the official Codex login. The error gives the specific reason, for example `auth.json` is missing, the wrong store was chosen, or the login is not a ChatGPT login. Sign in with the official Codex client, and check `codex.home` and `codex.store` in the egress configuration. The rules are in [README · Egress configuration](../README.md#egress-configuration).

### BEE-CODEX-EXPIRED

The Codex access token has expired. This is a warning, not a failure: while `bee run` is online, Hive schedules a refresh. If supply doesn't recover, sign in again with the official Codex client.

### BEE-CLAUDE-UNSUPPORTED

The egress configuration says `"store": "keychain"`, but the Keychain exists only on macOS. On Linux, Claude Code keeps its login in `.credentials.json`: set `claude.store` to `"file"`, or run `bee setup` again.

### BEE-CLAUDE-SOURCE

Bee can't read the Claude Code login. Sign in with Claude Code as the user that runs Bee. On macOS, unlock the Keychain and allow Bee to read it. On Linux, the login is `~/.claude/.credentials.json` (or `.credentials.json` under `$CLAUDE_CONFIG_DIR`); it must be a regular file, not a symbolic link, readable by that user. If `claude.config_dir` is set, make sure it matches the directory Claude Code uses; see [README · Egress configuration](../README.md#egress-configuration).

### BEE-CLAUDE-EXPIRED

The Claude Code access token has expired. Open Claude Code so that it renews the login, or enable `claude.refresh` in the egress configuration; a running Bee picks up the change automatically. When automatic refresh is enabled, this is only a warning.

### BEE-CLAUDE-SCOPE

The Claude Code login lacks the `user:inference` scope, so it can't be used for inference. Sign in to Claude Code again with a subscription account.

## Google (Antigravity) sign-in

A Google account reaches Gemini models, and the Claude models Antigravity offers, through its Antigravity sign-in. No official client keeps that sign-in where Bee could read it, so Bee signs in itself: `bee antigravity-login` opens Google's sign-in page in a browser and stores the result in `accounts/antigravity/credentials.json` beside the device configuration, readable by the user running Bee alone. `bee account-status --platform google` shows what is stored without contacting anyone; `--verify` asks Google which account and tier it is, and `--capabilities` reads its Gemini and Claude models and the quota windows of each. The errors below come from `bee antigravity-login` and `bee account-status`, from `bee setup` and `bee doctor`, and from `bee run` while it supplies the account.

When Hive reports why a Google account takes no work, the account reasons are `antigravity_source_unavailable`, `antigravity_confirmation_required`, `antigravity_account_in_use`, `antigravity_account_released` and `antigravity_authorization_rejected`. They mean what the `codex_` and `claude_` reasons below mean, and the sign-in to renew is this one: run `bee antigravity-login`.

### BEE-ANTIGRAVITY-SOURCE

Bee has no Antigravity sign-in it can use: none is stored, or the stored file is unreadable, open to other users, a symbolic link, or incomplete. Run `bee antigravity-login` and sign in with the Google account to contribute. `bee setup` reports this for `google` on a machine where no one has signed in; it is only a failure if you asked for that platform.

### BEE-ANTIGRAVITY-SIGNIN

Google refused to renew the stored sign-in (`invalid_grant`, `invalid_client`, `unauthorized_client` or `access_denied`): the access was removed from the Google account, the password changed, or the sign-in went unused for too long. Bee records the refusal and stops offering the dead sign-in to Google. Run `bee antigravity-login`; a running Bee picks the new sign-in up by itself.

### BEE-ANTIGRAVITY-EXPIRED

The stored access token has run out. This is a warning while a refresh token is stored: Hive schedules the refresh while `bee run` is connected. If supply doesn't recover, or no refresh token is stored, run `bee antigravity-login`.

### BEE-ANTIGRAVITY-LOGIN

`bee antigravity-login` did not finish. The detail says where it stopped: the browser never came back, the reply carried a different `state` than the sign-in began with, Google answered with an error such as `access_denied`, or Google did not accept the authorization code. Run the command again. When the browser runs on another machine, with `--no-browser`, or when port 51121 is in use, paste the whole address the browser was sent to, not only part of it.

### BEE-ANTIGRAVITY-OTHER-ACCOUNT

The desktop app signed a Google account in again, and the browser signed in to a different account than the one being shared. Bee kept the earlier sign-in. Sign in with the account being shared; to share another account, remove this one first and add the new one.

### BEE-ANTIGRAVITY-STORE

The sign-in succeeded but could not be saved. The directory of the device configuration must belong to the user running Bee, and `accounts/antigravity` inside it must be a real directory, not a link. Fix that and sign in again.

### BEE-ANTIGRAVITY-TIER

Google reports a tier for this account that Bee does not supply; the error names it. Bee supplies the free tier, Google AI Pro and Google AI Ultra of a personal Google account.

### BEE-ANTIGRAVITY-INELIGIBLE

Google lists this account as not eligible for Antigravity, for example because of its region or account type; the error carries Google's reason. Such an account cannot supply.

### BEE-ANTIGRAVITY-PROJECT

Google gave the account no Antigravity project, and onboarding it did not produce one. Open the Antigravity app once with this account so that Google finishes setting it up, then run `bee antigravity-login` again.

### BEE-ANTIGRAVITY-VERIFY

Google answered an account query with 403 and asks for the account to be verified first. If the answer carried an address, the error shows it: open it in a browser signed in to this account and finish the verification. Bee queries again by itself.

### BEE-ANTIGRAVITY-DISABLED

Google answered an account query with 403 citing its terms of service: it has disabled Antigravity for this account. The account cannot supply while that lasts. If the answer carried an appeal address, the error shows it.

### BEE-ANTIGRAVITY-FORBIDDEN

Google answered an account query with 403 without saying why in a way Bee recognizes. Check that the account can use Antigravity in the official app. If it can, run `bee antigravity-login` to sign in again.

### BEE-ANTIGRAVITY-UPSTREAM

A request to Google failed or was not understood while Bee read the account behind a sign-in. Check the network. Bee's own requests to Google follow `HTTPS_PROXY`, and `connect_proxy` in the egress configuration when `HTTPS_PROXY` is unset.

## OpenAI and Claude browser sign-in

The desktop app can sign an OpenAI or Claude account in without the official client: Bee starts the same browser sign-in Codex or Claude Code starts, with their public client identities, and keeps the result in the account's own directory under `accounts/` beside the device configuration, written the way the official client writes it (`auth.json`, `.credentials.json`). Bee renews it itself; the official client's own sign-in is a separate one and is not touched.

### BEE-OAUTH-LOGIN

The browser sign-in did not finish. The detail says where it stopped: the browser never came back before the 10 minutes ran out, the reply carried a different `state` than the sign-in began with, the provider answered with an error such as `access_denied`, or the token endpoint did not accept the authorization code. Start the sign-in again. OpenAI returns only to `localhost:1455`; when that port is taken, for example by a `codex login` that is still waiting, the browser stops on an address that does not load: copy the whole address back into the app. For Claude, the app can instead open a page that shows a code to copy back.

### BEE-OAUTH-OTHER-ACCOUNT

An account was signed in again, and the browser signed in to a different OpenAI or Claude account than the one being shared (the account fingerprints differ). Bee kept the earlier sign-in. Sign in with the account being shared; to share another account, remove this one first and add the new one.

### BEE-OAUTH-ACCOUNT

The sign-in succeeded but cannot be shared. For OpenAI, the sign-in is not a ChatGPT subscription sign-in Bee understands (the detail names what is missing, such as an unknown plan). For Claude, the sign-in lacks `user:inference` or `user:profile`, usually because the consent page was changed before it was accepted. Sign in with a subscription account and accept every permission the page asks for.

### BEE-OAUTH-UPSTREAM

A request to OpenAI or Anthropic failed while Bee finished the sign-in: the token endpoint could not be reached or answered with a server error, or Anthropic's account profile could not be read. Check the network. These requests follow `HTTPS_PROXY`, and `connect_proxy` in the egress configuration when `HTTPS_PROXY` is unset.

### BEE-OAUTH-STORE

The sign-in succeeded but could not be saved. The directory of the device configuration must belong to the user running Bee, and `accounts` inside it must be a real directory, not a link. Fix that and sign in again.

## Egress connections

When `bee run` fails to open a connection to an upstream platform on behalf of the TEE, it logs a `WARN` line with an error code at the default log level, so `BEE_DEBUG` is not needed. The line carries `code`, `host` and `fix`. A network outage makes every connection fail, so the same code and address are logged at most once a minute; the next line reports how many were left out in its `repeated` attribute. These failures are not tied to a particular buyer request.

About every 10 seconds, the logged events are reported to Hive in batches (`POST /api/bee/events`, authenticated with the device credential, at most 20 per batch). An event contains only the time, the error code, the target address and the merged count; it never contains traffic or the proxy address. While Hive is unreachable, Bee keeps at most 100 events in memory and drops the oldest first. Administrators see every provider's events on the Supply Failures page (`/admin/supply-failures`) and can filter them by provider email. Next to a failed attempt in a call's details, they also see that provider's events from one minute before to one minute after the attempt. Providers read their own Bee's local log. Hive keeps the most recent 7 days of events, at most 200 per device.

### BEE-EGRESS-NOT-ALLOWED

Hive asked this Bee to connect to an address that is not in `targets`, and Bee refused. If the address belongs to a platform you contribute, add it to `targets`. Otherwise there is nothing to do: the egress allowlist is working as designed. A configured platform whose address is missing from `targets` is already caught at startup by `BEE-CONFIG-TARGET-MISSING`.

### BEE-EGRESS-DIAL

Bee can't connect to the upstream platform. The log includes the reason the operating system gave, such as a DNS failure (`no such host`), a timeout or a refused connection. Check this machine's network, DNS and firewall. If this machine needs a proxy to reach the platform, set `connect_proxy` in the egress configuration.

### BEE-EGRESS-PROXY

Bee could not open a tunnel through `connect_proxy`. For example, the proxy isn't running, the handshake failed, or the proxy refused the CONNECT. Make sure the proxy is running and allows CONNECT to the platform's address. The log does not include the proxy address.

### BEE-EGRESS-METADATA

Bee couldn't understand a connection request from Hive. This usually means the Bee version doesn't match the marketplace. Update Bee. If it keeps happening, report the error code and the time to the marketplace administrator.

## Supply reasons

These are the reasons Hive gives when a platform can't take new work. They appear in `bee supply-status` and in `reasons` on the devices page of the web console. Reason codes have no `BEE-` prefix; Hive defines them and their names don't change. Reasons marked **administrator** need the marketplace administrator. The provider handles all the others.

### `manually_paused`

Supply for this platform has been paused on this Bee. To take work again, run `bee resume --platform <platform>`.

### `banned`

An administrator has banned supply for this platform. Handled by the **administrator**.

### `device_draining`

This device is being replaced, so it only finishes the work it already has. Run the new Bee; it takes over automatically once the old device has drained.

### `offline`

Hive doesn't see this Bee online. Start `bee run` and make sure it can reach Hive.

### `not_configured`

The platform has no registered account, or the marketplace doesn't offer this platform. If the egress configuration has no account source for the platform, add one and restart `bee run`. If it is already configured, ask the administrator whether the marketplace offers this platform.

### `model_unavailable`

None of the models the marketplace offers is available to this account. Check the account's plan in the official client. If the plan should qualify, ask the administrator which models the marketplace offers.

### `authorization_unavailable`

Hive has no usable sealed authorization from this Bee. Keep `bee run` online. If it persists, sign in again with the official client.

### `capabilities_unknown`

Hive has no recent model and quota report for this account. Keep `bee run` online with capability reports enabled; a report usually arrives within a few minutes.

### `rate_limited`

The upstream platform is rate limiting this account. Supply resumes automatically when the cooldown ends.

### `quota_unknown`

The account's quota windows can't be read. Keep `bee run` online; Bee retries the quota query.

### `quota_exhausted`

The account's subscription quota is used up. Supply resumes automatically when the quota window resets.

### `plan_not_configured`

The marketplace has not set a concurrency limit for this account's plan. Handled by the **administrator**.

### `concurrency_full`

The account is already running as many requests as its plan allows. Nothing to do; it takes new work as requests in flight finish.

### `codex_source_unavailable`

Bee can't currently read the Codex login. Sign in again with the official Codex client; a running Bee picks it up automatically.

### `codex_confirmation_required`

The Codex login switched to a different account, and the change must be confirmed before it takes effect. Run `bee account-status --platform openai` to see the pending fingerprint, then confirm it with `bee confirm-account`.

### `codex_account_in_use`

This OpenAI subscription account is registered to another Provider. New work is paused. Hive names the holder with a masked email, when it registered the account and whether its Bee is online; `bee status`, `bee account-status` and the desktop app show them. Use a different account, or ask the original Provider to release it: with `bee remove-account --platform openai` on their Bee, by confirming a switch to a different account, or, while their Bee is offline, with **Release account** on the Devices page of the TokHive console. Disconnecting or pausing Bee does not release ownership; once it is released, a running Bee retries automatically. An existing account switch still needs explicit confirmation.

When a TokHive administrator released the account from you, the release bars you from registering it again, whether or not another Provider holds it now: use a different account, or email hello@tokhive.ai if you think the release was a mistake. Clients that ask Hive for detailed reasons see `codex_account_released` then; others see `codex_account_in_use`, and the account's state reads `account_in_use` with `released` set.

### `codex_authorization_rejected`

OpenAI rejected the account's authorization. Sign in again with the official Codex client.

### `claude_source_unavailable`

Bee can't currently read the Claude Code login. Sign in to Claude Code again; a running Bee picks it up automatically.

### `claude_confirmation_required`

The Claude Code login switched to a different account, and the change must be confirmed before it takes effect. Run `bee account-status --platform claude` to see the pending fingerprint, then confirm it with `bee confirm-account`.

### `claude_account_in_use`

This Claude subscription account is registered to another Provider. New work is paused. Hive names the holder with a masked email, when it registered the account and whether its Bee is online; `bee status`, `bee account-status` and the desktop app show them. Use a different account, or ask the original Provider to release it: with `bee remove-account --platform claude` on their Bee, by confirming a switch to a different account, or, while their Bee is offline, with **Release account** on the Devices page of the TokHive console. Disconnecting or pausing Bee does not release ownership; once it is released, a running Bee retries automatically. An existing account switch still needs explicit confirmation.

When a TokHive administrator released the account from you, the release bars you from registering it again, whether or not another Provider holds it now: use a different account, or email hello@tokhive.ai if you think the release was a mistake. Clients that ask Hive for detailed reasons see `claude_account_released` then; others see `claude_account_in_use`, and the account's state reads `account_in_use` with `released` set.

### `claude_authorization_rejected`

Anthropic rejected the account's authorization. Sign in to Claude Code again.

### BEE-CONFIG-OPENAI-API

官方 OpenAI API 供给配置无效。`openai_api.models` 必须选择 1–512 个不重复的模型 ID；Key 文件用 `key_file` 写一个，或用 `key_files` 列出 1–16 个不重复的文件（各放一个不同的 Key，共用 `models`），两者不能同时写；`local_url` 仅用于全部目标均为 loopback 的本地测试。

### BEE-CONFIG-OPENAI-API-KEY

官方 API Key 文件不可读取或内容无效。`openai_api.key_file`（或 `openai_api.key_files` 里的每个文件）必须是普通文件的绝对路径、仅当前用户可读写（`chmod 600`），内容为单个 Key。Key 不应写入配置文件、日志或命令参数。

### BEE-CONFIG-CLAUDE-API

官方 Claude API 供给配置无效。`claude_api.models` 必须选择 1–512 个不重复的模型 ID；`local_url` 仅用于全部目标均为 loopback 的本地测试。

### BEE-CONFIG-CLAUDE-API-KEY

官方 Claude API Key 文件不可读取或内容无效。`claude_api.key_file` 必须是普通文件的绝对路径、仅当前用户可读写（`chmod 600`），内容为单个 Key。Key 不应写入配置文件、日志或命令参数。

### BEE-CONFIG-GEMINI-API

Gemini API 供给配置无效。`gemini_api.models` 必须选择 1–512 个不重复的模型 ID；`local_url` 仅用于全部目标均为 loopback 的本地测试。

### BEE-CONFIG-GEMINI-API-KEY

Gemini API Key 文件不可读取或内容无效。`gemini_api.key_file` 必须是普通文件的绝对路径、仅当前用户可读写（`chmod 600`），内容为单个在 Google AI Studio 创建的 Key。Key 不应写入配置文件、日志或命令参数。

### BEE-CONFIG-VERTEX-API

Vertex AI API 供给配置无效。必须填写 `vertex_api.project`，值为 Key 所在的 Google Cloud 项目 ID（例如 `my-project-123456`，也可以填项目编号）；Bee 的请求都发往该项目的全局位置。`vertex_api.models` 必须选择 1–512 个不重复的模型 ID。其他官方 Key 不接受 `project`。`local_url` 仅用于全部目标均为 loopback 的本地测试。

### BEE-CONFIG-VERTEX-API-KEY

Vertex AI API Key 文件不可读取或内容无效。`vertex_api.key_file` 必须是普通文件的绝对路径、仅当前用户可读写（`chmod 600`），内容为单个 Vertex AI 的 API Key（express mode 的 Key，或绑定了服务账号的 Google Cloud API Key）。Key 不应写入配置文件、日志或命令参数。

### BEE-CONFIG-ZHIPU-API

智谱按量 Key 供给配置无效。`zhipu_api.models` 必须选择 1–512 个不重复的模型 ID；智谱 Key 不接受 `project`。`local_url` 仅用于全部目标均为 loopback 的本地测试。

### BEE-CONFIG-ZHIPU-API-KEY

智谱按量 Key 文件不可读取或内容无效。`zhipu_api.key_file` 必须是普通文件的绝对路径、仅当前用户可读写（`chmod 600`），内容为单个在智谱开放平台"标准 API Key"页面创建的 Key。智谱按 Key 计费，Coding Plan 的 Key 应放在 `zhipu_coding`。Key 不应写入配置文件、日志或命令参数。

### BEE-CONFIG-KIMI-API

Kimi 按量 Key 供给配置无效。`kimi_api.models` 必须选择 1–512 个不重复的模型 ID；Kimi Key 不接受 `project`。`local_url` 仅用于全部目标均为 loopback 的本地测试。

### BEE-CONFIG-KIMI-API-KEY

Kimi 按量 Key 文件不可读取或内容无效。`kimi_api.key_file` 必须是普通文件的绝对路径、仅当前用户可读写（`chmod 600`），内容为单个在 Kimi 开放平台（platform.kimi.com）创建的 Key。Kimi Code 会员的 Key 属于另一个站点，应放在 `kimi_coding`。Key 不应写入配置文件、日志或命令参数。

### BEE-CONFIG-DEEPSEEK-API

DeepSeek Key 供给配置无效。`deepseek_api.models` 必须选择 1–512 个不重复的模型 ID；DeepSeek Key 不接受 `project`。`local_url` 仅用于全部目标均为 loopback 的本地测试。

### BEE-CONFIG-DEEPSEEK-API-KEY

DeepSeek Key 文件不可读取或内容无效。`deepseek_api.key_file` 必须是普通文件的绝对路径、仅当前用户可读写（`chmod 600`），内容为单个在 DeepSeek 开放平台（platform.deepseek.com）创建的 Key。Key 不应写入配置文件、日志或命令参数。

### BEE-CONFIG-KIMI-CODING

Kimi Code 会员 Key 供给配置无效。`kimi_coding.models` 必须选择 1–512 个不重复的模型 ID，写 Kimi Code 自己的名称（如 `k3.1-pro`，不是 `kimi-k3.1-pro`）；Kimi Key 不接受 `project`。`local_url` 仅用于全部目标均为 loopback 的本地测试。

### BEE-CONFIG-KIMI-CODING-KEY

Kimi Code 会员 Key 文件不可读取或内容无效。`kimi_coding.key_file` 必须是普通文件的绝对路径、仅当前用户可读写（`chmod 600`），内容为单个在 Kimi Code 控制台创建的 Key。开放平台（platform.kimi.com）的按量 Key 应放在 `kimi_api`。Key 不应写入配置文件、日志或命令参数。

### BEE-CONFIG-ZHIPU-CODING

智谱 Coding Plan 供给配置无效。`zhipu_coding.models` 必须选择 1–512 个不重复的模型 ID；智谱 Key 不接受 `project`。`local_url` 仅用于全部目标均为 loopback 的本地测试。

### BEE-CONFIG-ZHIPU-CODING-KEY

智谱 Coding Plan Key 文件不可读取或内容无效。`zhipu_coding.key_file` 必须是普通文件的绝对路径、仅当前用户可读写（`chmod 600`），内容为单个 Coding Plan 的 Key。按量计费的 Key 应放在 `zhipu_api`。Key 不应写入配置文件、日志或命令参数。
