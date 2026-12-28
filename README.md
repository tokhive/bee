# Bee

Bee is the provider agent of [TokHive](https://github.com/tokhive), an open marketplace for AI subscription capacity. If your ChatGPT or Claude subscription has quota you don't use, Bee lets you contribute it to the market. Buyers get first-party model access at a lower price, and you earn from capacity that would otherwise go to waste.

Bee runs on your own machine and connects to a **Hive**, the marketplace service that matches buyers with providers. Bee does three things:

- **Device identity.** You pair Bee once with your Hive account. After that it keeps an authenticated connection open and reports that it is online.
- **Authorization upkeep.** Bee reads the login of the official client you already use (Codex for OpenAI, Claude Code for Anthropic). It never sends your tokens to Hive in plaintext. Instead it seals your access token to a Trusted Execution Environment (TEE) and reports only the sealed envelope plus account metadata: account fingerprint, expiry, model list and quota windows. Your refresh token stays in the official client's local store. Before sealing, a release build checks the TEE's hardware attestation against the images that the signed release catalog of [`tokhive/tee`](https://github.com/tokhive/tee/releases) lists as running in production. It downloads that catalog from GitHub and verifies it with the release-signing key compiled into Bee, so a TEE upgrade needs no Bee update. If the catalog can't be downloaded, Bee falls back to the images pinned at build time.
- **Encrypted egress.** Buyer requests run inside the TEE, which opens its own TLS session to the upstream platform. Bee only relays that already-encrypted traffic to an allowlisted set of hosts. It cannot read buyer prompts or model responses.

## Requirements

- macOS, Linux or Windows, including Linux machines without a desktop or browser.
- OpenAI (Codex) and Claude (Claude Code) subscriptions are supported on all three. Sign in to the official client as the same user that runs Bee.
- To build from source only: Go 1.27.4 or newer, plus `git` and `bash`.
- An account on a Hive. You confirm pairing in that Hive's web console.

## Installation

Prebuilt binaries are published on the [releases page](https://github.com/tokhive/bee/releases) for macOS, Linux and Windows, on Intel/AMD (`amd64`) and ARM (`arm64`).

**Install script.** It picks the build for your machine, verifies it against the release's `checksums.txt` and installs `bee` to `~/.local/bin`:

```sh
curl -fsSL https://raw.githubusercontent.com/tokhive/bee/main/install.sh | sh
```

On Linux, the script also registers and enables the system-level `tokhive-bee` service. It runs as the installing user at boot, even before an SSH login. Run the installer as the user who will pair Bee, without putting the whole command under `sudo`; only service management requests administrator access. In an interactive terminal, the installer offers to pair Bee, choose which signed-in accounts to supply, and start the background service. Accept the prompt, press Enter to use the official Hive at `https://console.tokhive.ai` (or type another Hive address), and confirm pairing in its web console. Set `BEE_HIVE` to offer a different default address. Sign in to the official clients first so account setup can find them. See [Running as a service](#running-as-a-service) for the manual path.

If Hive has deleted or replaced this device and rejects its previous pairing, the interactive installer offers to pair again (default **no**). After you agree and confirm the Hive address (it defaults to the one the old configuration used), it stops the service, backs up only `bee.json` into a private, uniquely named directory beside it, and shows the backup path. It then opens the normal web pairing flow and reuses `egress.json`. Re-pairing requires the Linux `flock` tool (usually included in `util-linux`); a busy configuration lock or a changed configuration stops recovery. Declining or ending input keeps the existing configuration. A failed new pairing keeps both the backup and any newly saved pairing state so you can resume by running the installer again. Confirming a replacement in Hive may deactivate another Bee.

Installation continues in **English** without a language-selection prompt. Installation results appear separately from the three setup steps: **1/3 device pairing**, **2/3 supplied accounts**, and **3/3 background startup**. Existing configuration is reused while all three steps and the final service state remain visible. Terminal output uses separators, status icons and colors; redirected output or `TERM=dumb` uses plain text, and `NO_COLOR=1` disables colors.

The default language is English regardless of the system locale, with or without an interactive terminal. Set `BEE_LANG=zh` to use Chinese, or `BEE_LANG=en` to select English explicitly:

```sh
curl -fsSL https://raw.githubusercontent.com/tokhive/bee/main/install.sh | BEE_LANG=zh sh
```

`bee login`, `bee setup`, and the management menu also accept `BEE_LANG`. When it is unset, `bee login` and `bee setup` use English and do not follow the system locale; the menu uses the language last chosen in it, or the locale (see [Getting started](#getting-started)). Full bilingual pairing and account selection require a Bee release containing this support; an older release selected by the installer continues working with its original command output. The language choice applies to this run and is not saved in the service configuration.

Set `BEE_VERSION=v0.1.0` to install a specific release, or `BEE_INSTALL_DIR` to install somewhere else. Running the script again upgrades Bee in place. If the service is already running, the installer asks whether to restart it; the default is **no**, so current work can finish. Restart later with `sudo systemctl restart tokhive-bee`, or restart your foreground process if you use one.

Once Bee is installed, `bee update` does the same without the script: it asks GitHub for the newest release, downloads the archive for this machine, checks it against the release's `checksums.txt`, makes sure the new program runs and reports that release, and only then replaces the `bee` you ran. `bee update --check` only reports, exiting with status 10 when a newer release exists; `--version vX.Y.Z` installs that release instead, including an older one; `--yes` skips the confirmation. A running Bee keeps the previous release until it restarts: when the background service is active, `bee update` offers to restart it, defaulting to **no**. It does not replace the program inside the desktop app, which updates itself, or a program in a directory you cannot write to; run it with `sudo` there, or install again with the script. Source builds are not compared with releases.

Set `BEE_INSTALL_INTERACTIVE=0` to skip the wizard. Without an interactive terminal it also skips automatically and prints manual commands; boot startup is still enabled. For example:

```sh
curl -fsSL https://raw.githubusercontent.com/tokhive/bee/main/install.sh | BEE_INSTALL_INTERACTIVE=0 sh
```

For Linux without systemd or administrator access, or to keep an existing manually configured service, install only the binary:

```sh
curl -fsSL https://raw.githubusercontent.com/tokhive/bee/main/install.sh | BEE_INSTALL_SERVICE=0 sh
```

macOS installation remains binary-only.

**Manual download.** Download `bee_<os>_<arch>.tar.gz` and `checksums.txt` from the releases page, check the archive with `shasum -a 256 -c checksums.txt --ignore-missing`, then extract it and move `bee` onto your `PATH`. On macOS, a file downloaded through a browser is quarantined and Gatekeeper refuses to run the unsigned binary; clear the flag with `xattr -d com.apple.quarantine bee`. The install script downloads with `curl` and is not affected.

**Windows.** The install script does not run on Windows. Download `bee_windows_amd64.zip` (or `bee_windows_arm64.zip`) and `checksums.txt` from the releases page, check the archive in PowerShell with `Get-FileHash bee_windows_amd64.zip` against its line in `checksums.txt`, extract `bee.exe` into a folder on your `PATH`, and run `bee` from Windows Terminal or PowerShell. Bee runs in the foreground there, as on macOS: there is no background service yet, so keep the window open while you supply. `bee update` cannot replace `bee.exe` yet; to update, download the new archive and replace the file while Bee is stopped. The binary is not code-signed, so SmartScreen or your antivirus may ask before it first runs.

Check the installed version with `bee version`.

### Building from source

```sh
git clone https://github.com/tokhive/bee.git
cd bee
make build        # builds bin/bee
```

Bee depends on the TEE client library [`github.com/tokhive/tee`](https://github.com/tokhive/tee) as an ordinary Go module, pinned in `go.mod`. You can also build with plain `go build -o bin/bee ./cmd/bee`.

The examples below call `bee`; with a source build, put `bin/bee` on your `PATH` or call it as `./bin/bee`.

To run the tests:

```sh
make test
```

## Getting started

In a terminal, run `bee` with no arguments to open the numbered management menu:

```sh
bee
```

The main menu opens with three status lines read from local files and the service manager only, so it never waits on the network: whether the device is paired (and to which Hive), whether Bee is running (as the background service or in another terminal), and its supplied accounts (the platforms and API keys it supplies), each with a status mark. The configuration paths are under **Settings** and **Status**. Below it are **Start Bee**, **Status**, **Device pairing**, **Supplied accounts**, **Background service**, **Logs and diagnostics**, **Settings** and **Help and version**. Every page heading shows its full path from the main menu. Exiting the menu leaves the background Bee running.

In a terminal, a number acts at once without Enter (a menu of 10 or more items waits for a second digit or Enter); ↑/↓ or `j`/`k` move a highlight and Enter selects it. The same keys answer the questions inside a page, such as which platform to detect or which key to remove. `0`, `b`, Esc or ← go back or cancel (the main menu, with nowhere to go back to, ignores all but `0`), and `q` or Ctrl+C leaves the menu from any page. Confirmations take `1`/`y` to confirm and `0`/`n`/Esc to cancel; their highlight starts on Cancel, so Enter alone never confirms. Each page starts on a cleared screen. A result, or a message such as Cancelled, stays on screen under its menu: a number runs another item from there and Enter shows the menu again. With `BEE_MENU=lines`, `TERM=dumb` or input that is not a terminal, the menu takes a typed number and Enter instead, with the same `b` and `q`.

The menu's language is chosen under **Settings → Language** and remembered in `menu-language` beside the default device configuration. `BEE_LANG=zh` or `BEE_LANG=en` overrides it; with neither, the menu opens in Chinese when the locale (`LC_ALL`, `LC_MESSAGES` or `LANG`) is Chinese and in English otherwise.

**Start Bee** checks configuration automatically. Missing or unfinished pairing opens the pairing flow; a missing supply file opens account selection. Pairing and saving accounts still require confirmation; cancelling either step leaves Bee stopped. With complete, valid configuration, it starts directly without another question. It automatically starts the matching installer-managed systemd service on Linux, or runs in the foreground when no supported background service is available (including macOS). Start Bee names the configuration files only when the device file is not the default one. If the service is already active, Bee reports that instead of starting again. Likewise, when another Bee already runs with this device configuration (for example in another terminal), it says so instead of starting a second one, and the main menu's status shows it. Service inspection or configuration-matching errors stop the action with diagnostic details. Foreground operation occupies the terminal: **closing the terminal or pressing Ctrl+C stops this Bee**. Ctrl+C exits the program; enter `bee` again to reopen the menu. Background startup returns to the menu and keeps running after the terminal closes.

Unreadable, incorrectly permissioned or malformed configuration stops startup with the file path and recovery guidance; existing files are kept. A paired device is verified with Hive before starting. Only an explicit device-replaced or invalid-credential response opens re-pairing, with confirmation and a private backup before replacing the device configuration. Supply selections are kept. Network or other verification failures stop this attempt without resetting pairing. A valid supply file whose official Codex or Claude sign-in is temporarily unavailable is kept: Bee can connect and wait for sign-in recovery. To change existing choices, use **Device pairing** or **Supplied accounts** from the main menu.

**Background service → Run in this terminal** preserves explicit foreground operation with custom supply paths, whether or not a background service is available. Without a default supply file, this action keeps Bee online without supplying accounts. Ordinary **Start Bee** completes missing supply configuration before running.

**Supplied accounts** lists OpenAI (Codex), Claude Code and Google (Antigravity), each marked supplied or not supplied, then **API keys** with how many keys are added. Each platform's page holds everything for it, so no action asks for a platform. A platform not supplied yet offers **Start supplying**, which detects its official sign-in on this machine and adds it to the supply file after confirmation, leaving the other platforms and the API keys as they are. A supplied platform offers its account and supply status from Hive (the supply status is shown even when the account cannot be read), pause or resume new work (the page shows the current manual pause and offers the opposite), confirming a pending account change, its sign-in checks and **Stop supplying**, which removes it from the supply file after confirmation (Hive keeps the account registered to you). A running background service is offered a restart after either change. **Remove and release account**, on the page whether or not the platform is supplied, does what `bee remove-account` does after confirmation: Hive forgets the account, so another Provider can register it, and this machine stops supplying it. The background service is stopped for it and started again if anything is left to supply; any other running Bee has to be stopped first. Codex and Claude Code have separate local sign-in and online model/quota checks; Claude also offers online identity verification; their directory and credential-store options keep Claude's omitted directory, explicitly empty directory and literal directory value distinct, as the CLI does. Google has its sign-in (a browser here, or one elsewhere with the address pasted back) and stored sign-in and online checks. When Start Bee, pairing or the background service finds no supply file, it opens a full account selection instead, individually or all at once, whose final confirmation shows the complete selection. **Settings → Account detection options** hold platform filtering for that selection, the official-client directories and a local HTTP CONNECT proxy (keep, set or clear), used by both.

**API keys** lists each added key by kind, name and last four characters, then **Add a key**. A key's page shows whether it takes work and, when it does not, why and what to do next in plain words: for a key Hive has not registered or sees offline, it tells apart Bee not running here, Bee running but not connected to Hive, and a connected Bee that has not loaded the key (added after it started), and says how to start or restart Bee in each case. Hive reports what it sees of the asking device for this (`device` in the key's status); with an older Hive, Bee goes by how it runs on this machine. The page also shows the key's models and fingerprint, and offers **Pause or resume new work**, **Choose models** (the OpenAI API keys share one selection) and **Remove this key**. Adding a key whose listing has models the selection leaves out offers to choose them at once. **Status** lists the API keys after the platforms, each with whether it takes work and, when it does not, why and what to do next.

**Settings** changes the menu's language, the account detection options and the device and supply paths for this menu session without saving them or modifying the environment. Selecting a device file resets its associated supply path and service target. A custom supply path applies to account setup, running in this terminal and diagnostics. Start Bee and status always use `egress.json` beside the device file; the displayed paths identify the actual targets. Background controls still require an exact service match. **Logs and diagnostics** shows the supply file its diagnostics read and includes the complete diagnostic JSON report; **Help and version** works without pairing or network access, except **Check for updates**, and includes every command's original option reference. **Check for updates** installs a newer release after confirmation and reopens the menu with it; the main menu also names a newer release, from a check made at most once a day in the background, so opening the menu never waits on the network.

The menu uses compact pages, one-column status marks (✓ done, ✗ failed, ! warning, * in progress, i note) that line up with the text beside them, and colors. `NO_COLOR=1` disables colors; `TERM=dumb` uses plain text. Known errors and recovery steps follow the selected language. Error codes and HTTP statuses remain visible; unfamiliar external errors and service logs appear as clearly labeled original technical details.

Linux service controls require the installer-managed system service for the same user, executable and configuration. Custom units, drop-ins and other installation paths require manual management. **Start/stop** changes the current process; **enable/disable boot startup** changes what happens after reboot. Saving an account selection does not apply it to a running process until you confirm a restart. Service activity and account readiness are shown separately.

The other menu actions work on macOS, including automatic foreground operation under **Start Bee**; this version does not manage macOS background services. Existing subcommands remain available. Without both terminal input and output, bare `bee` prints help and exits.

The menu requires a binary built from this change or a release containing it. Updating `install.sh` alone cannot add it to an older release. To test before a release, build this branch with `make build` and run `./bin/bee`.

If the Linux installer has completed setup and started the service, use `bee status` to check it. The following steps are for macOS, binary-only installation, or running in the foreground.

First sign in to the official client on this machine, as the user that will run Bee: Codex (`codex login`) for an OpenAI subscription, Claude Code (`claude`) for a Claude subscription. Then run:

```sh
bee start
```

Bee pairs with the official Hive at `https://console.tokhive.ai`. To use another Hive, copy the command from its **Devices** page, which adds its address as `--hive https://hive.example.com`. A bare host such as `hive.example.com` is read as HTTPS.

`bee start` does three things and skips any that are already done, so you never edit a configuration file:

1. **Pairs this machine.** It prints a link such as `https://hive.example.com/devices/pair?code=ABCD-EFGH`. Open it in a browser where you are signed in to Hive (any device works), check the device name and confirm. The code is valid for 10 minutes and can be used once. `--name` sets the device name; it defaults to the host name.
2. **Chooses the subscriptions to supply.** It looks for the official sign-ins on this machine, only reading them, and asks for each one whether to supply it. `--yes` supplies every account found without asking.
3. **Runs.** Once each platform has synchronized, Bee prints `<platform> ready: taking new work`. If it can't take work yet, it prints one line per reason with an error code and a fix.

Keep it running; Ctrl-C stops Bee. To start it again later, run `bee start` with no options. `bee status` shows on one screen what Bee is connected to and whether each account is taking work. Being online on the Devices page doesn't by itself mean an account takes work: that also depends on its authorization, models, quota and the plan settings in Hive.

A remote Hive must be reached over HTTPS; plain HTTP is accepted only for `localhost` and loopback addresses.

### The steps one by one

`bee start` runs these commands for you; use them directly to redo one step.

- `bee login [--hive URL] [--name NAME]` pairs this machine (default Hive `https://console.tokhive.ai`), or resumes a pairing that was interrupted.
- `bee setup` detects the official sign-ins and writes `egress.json` next to the device configuration. Running it again is safe, and is how you add or remove a platform; it keeps official API keys (added with `bee api-key`, see below) and reseller supply (written by hand) and the targets they need as they are. Use `--platform openai,claude --yes` in scripts.
  - **OpenAI:** Bee reads the Codex login from `--codex-home`, `$CODEX_HOME` or `~/.codex`, in that order. On macOS it falls back to the Keychain.
  - **Claude:** Bee reads the Claude Code login where Claude Code keeps it: the Keychain on macOS, and `~/.claude/.credentials.json` on Linux (`$CLAUDE_CONFIG_DIR/.credentials.json` if you set that variable). `--claude-config-dir` selects a non-default Claude Code configuration. On a Linux server, run `claude` once and sign in, then run `bee setup`.
  - **Google (Antigravity):** no official client keeps this sign-in where Bee could read it, so Bee keeps its own. Run `bee antigravity-login` first: it opens Google's sign-in page in a browser, waits for it on `localhost:51121`, and stores the sign-in in `accounts/antigravity/credentials.json` beside the device configuration (mode `0600`). Over SSH or on a machine without a desktop Bee opens no browser: open the printed address in a browser on any machine, sign in, and paste the address it ends on (beginning `http://localhost:51121`, which does not load there) into the terminal. Bee takes that paste while it waits, and the browser's own return still works when it reaches this machine, as it does through `ssh -L 51121:localhost:51121`. `--no-browser` waits for the paste alone, and is used by itself when that port is taken. Bee keeps one Google account per device configuration: signing in to another account than the stored one asks before replacing it, and answering no keeps the stored one. Once signed in, Bee adds the account to `egress.json` and keeps every other setting there; restart a running Bee to start supplying it. With no `egress.json` yet, `bee start` (or `bee setup`) offers the account like the others.
- `bee run` stays connected and serves work.

## Commands

| Command | Purpose |
| --- | --- |
| `bee` | Open the bilingual management menu in an interactive terminal; exiting leaves the background service running. |
| `bee start [--hive URL] [--name NAME] [--yes]` | Pair, choose the subscriptions and run, skipping the steps already done. The way to start Bee. |
| `bee status` | Show the build, the Hive, the device and whether each supplied account and each official API key (`openai_api`, `claude_api`, `gemini_api`, `vertex_api`, `zhipu_api`, `zhipu_coding`, `kimi_coding`, `kimi_api`, `deepseek_api`) is taking work. |
| `bee version` | Print the version and platform of this build. `bee run` also logs it when it starts. |
| `bee login [--hive URL] [--name NAME]` | Pair this machine with a Hive account, or resume a pairing that was interrupted. |
| `bee setup [--platform openai,claude,google] [--yes]` | Detect local subscription logins and write the egress configuration. |
| `bee antigravity-login [--no-browser]` | Sign in to the Google account to supply through Antigravity and store the sign-in for Bee. Run it again to replace the account or renew a sign-in Google ended. Bee also turns off Google's "use my interactions to improve products" setting for the account, so the requests it serves are not used to train Google's products; this saves the account's Antigravity user settings as empty, replacing any others, and is retried on each token refresh until Google confirms it. |
| `bee run [--egress-config PATH] [--desktop] [--stop-with-parent]` | Stay connected and serve work in the foreground. Stops on SIGINT or SIGTERM. `--desktop` is the mode the desktop app uses; see [Local control interface](#local-control-interface). `--stop-with-parent` also stops when the standard input closes, so a parent that holds a pipe to it ends it by going away; the desktop app starts Bee this way. |
| `bee doctor [--egress-config PATH] [--json]` | Run every check in order and report `ok`, `WARN`, `FAIL` or `skip`, each with a fix. Read-only, so it is safe to run while `bee run` is running. |
| `bee supply-status --platform P` | Show whether Hive is currently sending work to the account on platform `P`, and why not. |
| `bee pause` / `bee resume --platform P` | Stop or restart new work for one platform. |
| `bee review on\|off\|status` | Take PR review tasks, and the security scans of pull requests that come with them, with this machine's Claude Code (Claude models) or Antigravity CLI (Gemini models) sign-in, or stop. Separate from supplying Claude. Reviews never use a third-party API key or endpoint: agy tasks are refused while one is configured, and claude reviews stop unless claude answers from Anthropic. Bee finds `claude` and `agy` on `PATH`, then where their installers and the usual package managers put them (`~/.local/bin`, `~/.claude/local`, Homebrew, npm, pnpm, Bun, Volta, nvm, fnm); `BEE_CLAUDE_BIN` and `BEE_AGY_BIN` name another, and one installed while Bee runs takes tasks within 30 seconds. |
| `bee account-status [--platform P] [--verify] [--capabilities] [--json]` | Show, for each platform in `egress.json` (or the one `--platform` names), the account signed in on this machine beside the one Hive has confirmed and any change waiting for confirmation, and say whether they match. The local sign-in is read where `bee run` reads it; `--codex-home`, `--codex-store`, `--claude-config-dir` and `--claude-store` point elsewhere. By default it reads the sign-in locally only; `--verify` also confirms the account with the upstream service (a Claude account's fingerprint needs it), and `--capabilities` reads its models and quota windows. The command fails when Hive cannot be asked, or when an online check you asked for fails; a local sign-in that cannot be read is reported, not a failure. |
| `bee confirm-account --platform P --account-fingerprint FP` | Accept a new account after you switched accounts in the official client. `bee account-status` prints this command with the fingerprint filled in. |
| `bee remove-account --platform P [--egress-config PATH] [--yes]` | Stop supplying the account on platform `P` and release it in Hive, so another Provider, or another Bee of yours, can register it. Pausing or disconnecting Bee does not release an account; this does, and so does **Release account** on the Devices page of the TokHive console while the Bee is offline. It asks first unless `--yes` is given. Hive forgets the account, and the platform's entry and its upstream hosts are removed from `egress.json` (hosts an official API key also uses stay), so the next `bee run` does not register it again. Stop Bee first: a running Bee would register the account again, so the command refuses while one uses the device configuration. It also removes the account from the desktop app's list, deleting any sign-in the desktop app imported or signed in for it; the official clients' sign-ins are left alone. Run `bee setup` to supply the account again. |
| `bee api-key list\|add\|models\|resume\|remove` | Manage the official API keys this device supplies (`openai_api`, `claude_api`, `gemini_api`, `vertex_api`, Zhipu `zhipu_api` and `zhipu_coding`, Kimi `kimi_coding` and `kimi_api`, and DeepSeek `deepseek_api`), in the same files as the desktop app; see [Official API keys](#official-api-keys). `add --kind K [--name N] [--key-file PATH]` checks the key with the provider and supplies every model it lists; the key is typed without echo, piped in or read from a file, never passed as an argument. Vertex AI lists no models to a key, so `add --kind vertex_api` also takes `--project ID`, the Google Cloud project the key belongs to, and checks each of `--models ID,...` (by default the Gemini models Hive offers) with a free token count, supplying those the key can call. `models --kind K [--models ID,...]` shows or sets the models a kind's keys supply. `resume --id ID` has Hive re-enable a key it stopped for the vendor's refusal, such as an empty balance, once it is fixed; a running Bee must be carrying the key. `remove --id ID [--yes]` stops supplying a key and has Hive forget it; a key written into `egress.json` by hand keeps its file. Adding a key and choosing models work while Bee runs and take effect when it starts again; removing refuses while a Bee uses the device configuration. `list [--json]` shows each key with what Hive says of it. The management menu offers the same under Supplied accounts → API keys, and restarts the background service when it is the Bee running. |

`bee codex-status`, `bee claude-status` and `bee antigravity-status` still work and print the local sign-in as JSON, for scripts written against them; `bee account-status --json` replaces them.

Device commands accept `--config PATH` to use a device configuration other than the default. `bee help` lists the commands and `bee <command> -h` shows a command's options.

## Configuration

The device configuration is stored by default in `tokhive/bee.json` under the user configuration directory:

- macOS: `~/Library/Application Support/tokhive/bee.json`
- Linux: `~/.config/tokhive/bee.json`, which respects `XDG_CONFIG_HOME`

The file holds the device secret and is the only proof of the pairing. Bee writes it with mode `0600` using atomic replacement, and refuses symbolic links and files that other users can read or write. **Do not delete it to retry a failed login.** Run `bee login` again with the same file and Bee resumes where it stopped. Keep the file out of version control, logs and screenshots. A configuration file is tied to one Hive; to connect to a different Hive, use a separate file.

While running, `login` and `run` hold a lock file next to the configuration, so the same configuration can't be used by two processes at once.

### Egress configuration

`bee setup` writes the egress configuration for you. To write it by hand, the file must have mode `0600`:

```json
{
  "targets": ["chatgpt.com:443", "api.anthropic.com:443"],
  "codex": {"home": "/absolute/path/to/codex-home", "store": "file"},
  "capabilities": {},
  "claude": {"store": "keychain", "capabilities": true, "refresh": false}
}
```

- `targets` is the allowlist of upstream hosts Bee will open connections to for the TEE.
- `codex` selects the Codex login. `store` is `file`, `keyring` or `auto`. The top-level `capabilities` enables model and quota reports for OpenAI.
- Model and quota reports go to Hive every five minutes, and sooner when Hive asks: after an upstream quota refusal's cooldown, or while a request waits on the account, Hive opens a control stream on the connection and Bee reports within a few seconds, at most once every ten. Bee announces this in its `X-Bee-Controls` connection header, and Hive asks no Bee that did not.
- `claude` selects the Claude Code login. `store` is `keychain` (macOS) or `file`, which reads `.credentials.json` in the Claude Code configuration directory; `bee setup` picks the one Claude Code uses on your system, and Bee never falls back from one to the other. `capabilities` enables model and quota reports, which are required for taking work. With `refresh: true`, Hive may also schedule token refreshes, and Bee writes the refreshed token back to the official store. The default `false` only re-seals tokens that the official client has refreshed. `config_dir` selects a non-default Claude Code configuration.
- `antigravity` (for example `"antigravity": {"capabilities": true}`) supplies the Google account signed in with `bee antigravity-login`. It needs both `cloudcode-pa.googleapis.com:443` and `daily-cloudcode-pa.googleapis.com:443` in `targets`: Google serves an account with a paid plan from the second and every other account from the first. Hive schedules each token refresh, and Bee makes it with the refresh token it keeps, which is sent to Google only. `capabilities` enables model and quota reports, which are required for taking work. A report covers the account's Gemini models, the image generation models Google lists for it (such as `gemini-nano-banana-3` and `gemini-3.1-flash-image`) and the Claude models Antigravity offers. The Gemini and Claude groups each have their own quota windows; Google shows none for image generation. Hive gives a Google account a Claude request only when no Claude account can take it. The report also names the Antigravity CLI release on this machine and its build, read from the `agy` Bee finds as `bee review` does (`BEE_AGY_BIN` names another): Bee's own calls for the account and Hive's requests for it are sent as that release, and with no `agy` here, or one Bee cannot read, as the release Bee and Hive were built with. Bee looks again at most once a minute: it reads the build out of `agy` again only after the file changed, and asks `agy` for its release again until it gets one. A new release goes to Hive with the account's next report, with the models listed again as that release.
- `connect_proxy` (optional, for example `http://127.0.0.1:7890`) sends Bee's outbound connections through a local HTTP proxy. PR reviews use it too: `claude` and `agy` run with it as `HTTPS_PROXY` and the repository is downloaded through it, unless Bee's environment names a proxy of its own.
- `residential` (optional) sells this Bee as a residential exit through Hive, instead of supplying a model account: `{"enabled": true, "ports": [80, 443], "max_bps": 20000000, "max_streams": 8, "rules": [{"suffix": "example.com", "bps": 2000000}, {"suffix": "cn", "bps": 0}]}`. Every stream must carry a lease Hive signed with an Ed25519 key only Hive holds; Hive sends the key that verifies it each time the Bee connects, so there is no key to configure (a `hive_key` left from an earlier release is ignored with a warning) and the Bee refuses every lease on a connection where Hive sent none; the Bee resolves the target itself, refuses private addresses and IP literals, and applies `rules` by longest matching domain suffix, where `bps: 0` refuses that suffix and its subdomains. A residential-only Bee has no `targets` or model source.

To contribute only one platform, remove the other platform's entry and its target. Pass the file with `bee run --egress-config PATH`. Without the flag, Bee uses the `egress.json` that `setup` wrote. If neither exists, Bee stays online but serves nothing and prints `BEE-SETUP-NEEDED`.

### API resellers

The market falls back to a third-party API reseller, such as wokey, when no subscription account can serve a request ([Hive ADR 0030](https://github.com/tokhive/hive/blob/main/docs/adr/0030-api-relay-fallback-supply.md)). This is the platform's own supply: Hive accepts a reseller key only from a Bee signed in to the platform's administrator account. To supply one, put the key alone in a file with mode `0600` and add:

```json
{
  "targets": ["api.wokey.ai:443"],
  "reseller": {"reseller": "wokey", "key_file": "/absolute/path/to/wokey.key"}
}
```

Bee reads the key file on every synchronization, seals the key for the TEE and registers its SHA-256 fingerprint with Hive; the key itself never leaves the envelope. Every five minutes it reads the reseller's model list and balance with the key and reports whether the key is accepted (`ready`, `invalid_key` or `insufficient_balance`), the models it lists and the balance left. While the key is ready it also reads the reseller's per-request billing records made since its last report and sends them to Hive, which reconciles what it settled against what the reseller charged. After a restart it asks Hive for the newest charge it already holds and resumes a few minutes before it, so records missed while Bee or Hive was down are still reported; up to 10,000 records are read back in one cycle. Replacing the key in the file takes effect on the next synchronization.

### Official API keys

Up to 16 OpenAI API keys (`openai_api`) and one key of each other kind: a Claude API key (`claude_api`), a Gemini API key from Google AI Studio (`gemini_api`), a Vertex AI key (`vertex_api`), Zhipu's two kinds, Kimi's two and a DeepSeek key, all three below. The simplest way to add one is `bee api-key add --kind KIND`, or Supplied accounts → API keys in the `bee` menu: Bee checks the key with its provider, keeps it in a private file and writes the entry in `egress.json`, with the target it needs. A Vertex AI key is an express-mode key or a Google Cloud API key bound to a service account allowed to call Vertex AI; it also needs the project it belongs to (`--project`), and the menu asks for it. To write an entry by hand instead, put the key alone in a file with mode `0600` and add, for example, `"claude_api": {"key_file": "/absolute/path/to/claude.key", "models": ["claude-opus-5-5"]}` with `api.anthropic.com:443` in `targets`; a `vertex_api` entry also has `"project"`.

### Zhipu keys

A Provider can contribute Zhipu GLM keys from the mainland site, `open.bigmodel.cn` ([Hive ADR 0059](https://github.com/tokhive/hive/blob/main/docs/adr/0059-zhipu-glm-supply.md)). Zhipu bills by the key, not by the endpoint called, so the two kinds go in separate entries: a standard (pay-as-you-go) key in `zhipu_api`, a Coding Plan key in `zhipu_coding`. The simplest way to add one is `bee api-key add --kind zhipu_api` (or `--kind zhipu_coding`), or Supplied accounts → API keys in the `bee` menu: Bee checks the key, keeps it in a private file and writes the entry below for you. To write it by hand instead, put each key alone in a file with mode `0600`, select the models to share, and add:

```json
{
  "targets": ["open.bigmodel.cn:443"],
  "zhipu_api": {"key_file": "/absolute/path/to/zhipu.key", "models": ["glm-5.4", "glm-5.3"]},
  "zhipu_coding": {"key_file": "/absolute/path/to/zhipu-coding.key", "models": ["glm-5.4", "glm-5.3", "glm-5.3-flash"]}
}
```

As with the other official keys, Bee seals each key for the TEE, registers its fingerprint with Hive and reports the selected models that Zhipu's model listing shows for the key. Hive sends a request to a Provider's Coding Plan key before their pay-as-you-go key, and sends a Coding Plan key only Claude Code's and Codex's requests, the coding tools Zhipu's terms allow the plan in.

The desktop app also shows what each Zhipu key has left: a Coding Plan's five-hour and weekly quota and its tier, and a pay-as-you-go account's available balance. Bee reads them with the key, as Zhipu's own usage tools do, from `GET /api/monitor/usage/quota/limit` and `GET /api/biz/account/query-customer-account-report` on `open.bigmodel.cn`, at most every five minutes, and keeps the last reading when Zhipu cannot be reached. Neither endpoint is in Zhipu's API documentation, and both answer for the account rather than the key, so each kind reads only what it draws on. Hive does not use either reading: it still learns from Zhipu's error codes when a quota or balance runs out.

### Kimi keys

A Provider can contribute a pay-as-you-go key of Kimi's mainland open platform, created at `platform.kimi.com` ([Hive ADR 0063](https://github.com/tokhive/hive/blob/main/docs/adr/0063-kimi-supply.md)). Add it with `bee api-key add --kind kimi_api`, or by hand as `"kimi_api": {"key_file": "/absolute/path/to/kimi.key", "models": ["kimi-k3.1-pro", "kimi-k3"]}` with `api.moonshot.cn:443` in `targets`.

A Kimi Code membership key, created in the Kimi Code console, goes in `kimi_coding` instead: `bee api-key add --kind kimi_coding`, or `"kimi_coding": {"key_file": "/absolute/path/to/kimi-code.key", "models": ["k3.1-pro", "k3"]}` with `api.kimi.com:443` in `targets`. The two belong to separate sites, which refuse each other's keys and name the models differently: write the names Kimi Code lists (`k3.1-pro`), which Hive matches to its own. Hive sends a request to a pay-as-you-go key only when no membership key can take it, whichever client the request comes from.

**Turn Extra Usage off in the Kimi Code console, or cap it.** While it is on, Kimi charges the member's balance once a quota window is spent, and refuses nothing. So Hive stops a membership key when any of its windows is spent, until that window resets, and also when it has no recent reading. Bee reads the windows every minute from `GET /coding/v1/usages`, and the membership's tier from `GET /coding/v1/me`, of whose answer it keeps only the tier. Neither is in Kimi's API documentation. Until Hive receives a reading that shows the window spent, requests may still draw on Extra Usage; a failed read makes that longer. The same answer of `/usages` carries the Extra Usage setting for some accounts; the desktop app then shows in the key's details whether it is on, its monthly cap and what it charged this month, from a reading at most every five minutes, and otherwise keeps the general reminder. The setting is not sent to Hive and does not change when a key stops.

Kimi limits a pay-as-you-go key by how much its account has topped up in total: below ¥50 it allows one request at a time and 3 a minute, which is too little to supply with; from ¥50, 15 at a time and 100 a minute. Vouchers do not count. The desktop app shows the account's available balance, which Bee reads from `GET /v1/users/me/balance` at most every five minutes.

### DeepSeek keys

A Provider can contribute a DeepSeek key, created at `platform.deepseek.com` ([Hive ADR 0066](https://github.com/tokhive/hive/blob/main/docs/adr/0066-deepseek-supply.md)). Add it with `bee api-key add --kind deepseek_api`, or by hand as `"deepseek_api": {"key_file": "/absolute/path/to/deepseek.key", "models": ["deepseek-flash", "deepseek-v4-pro"]}` with `api.deepseek.com:443` in `targets`. Every key is billed to its account's balance; DeepSeek sells no plan.

DeepSeek's terms forbid sharing a key with others and hold its owner to what is sent through it, so adding one is the Provider's risk to take. The desktop app shows the account's balance in yuan, dollars or both, which Bee reads from `GET /user/balance` at most every five minutes.

### Environment variables

| Variable | Effect |
| --- | --- |
| `HIVE_LOG_LEVEL` | `debug`, `info` (default), `warn` or `error`. |
| `HIVE_LOG_MODULES` | Comma-separated list of log modules to keep, for example `sync,connect`. |
| `HIVE_TIMING_LOG` | Set to `1` to write asynchronous JSON timing logs to stderr. |
| `HIVE_LOG_FORMAT` | `logfmt` keeps the structured `time=… level=…` lines in a terminal too. In a terminal, `bee start` and `bee run` otherwise print short readable lines and hide routine process logs; under a service manager, in a pipe or with any log variable set, output is always structured. |
| `BEE_DEBUG` | Any value turns on debug logging. |
| `BEE_METRICS_ADDR` | Serve Prometheus metrics on this address, for example `127.0.0.1:9464`. |
| `HTTPS_PROXY` | Standard proxy setting. It takes precedence over `connect_proxy`. |

When upgrading, rename the old `TOKHIVE_` logging and timing variables to
`HIVE_`; old names are no longer read. Bee-specific `BEE_` variables are unchanged.

### Local control interface

`bee run` serves a local control interface for the desktop app at `control/bee.sock` next to the device configuration, for example `~/Library/Application Support/tokhive/control/bee.sock`. It is HTTP + JSON on a Unix socket in a directory only the user running Bee can enter, and Bee refuses connections from any other user. It never returns a credential. On Windows it is served instead on the named pipe `\\.\pipe\tokhive-bee-<id>`, where `<id>` is the first 32 hex digits of the SHA-256 of the configuration's absolute path with ASCII letters lowercased; only the user running Bee may open it, clients on other computers are refused, and Bee does not take a pipe that someone else created first.

| Request | Purpose |
| --- | --- |
| `GET /v1/overview` | Version, mode (`cli` or `desktop`), Hive, binding (`unpaired`, `paired`, `replaced` or `invalid`), paired device, any pairing in progress, connection state (`connecting`, `connected` or `disconnected`), the problem keeping it from connecting, and configured account sources. |
| `GET /v1/platforms/{openai,claude,google}` | Hive's supply state with its detailed reasons, the one conclusion to show (`sharing`: `sharing`, `syncing`, `paused`, `waiting`, `action`, `restricted` or `offline`, and the reason that decided it), and the account's plan and quota windows. `status` is the one status to show, as `bee status` gives it, or `unsubmitted` when Hive only lacks a credential this Bee read but could not hand over; `submission_problem` then has the `code` and `message` of what stopped it. |
| `PUT /v1/platforms/{openai,claude,google}/supply` | Pause or resume new work with `{"paused": true}` or `{"paused": false}`; returns what Hive confirmed. |
| `POST /v1/pairing` | Desktop mode only: start pairing a new device credential, optionally with `{"hive": "...", "name": "..."}`; returns the code and the link to confirm it. The current device keeps running until the new one is confirmed. |
| `GET /v1/pairing`, `DELETE /v1/pairing` | Desktop mode only: read or cancel the pairing (`pending`, `completed`, `expired`, `cancelled` or `failed`). |
| `GET /v1/platforms/{openai,claude,google}/login` | Desktop mode only: the official client's sign-in on this machine (for `google`, the one `bee antigravity-login` stored) — whether it can be shared, its email, plan and account fingerprint, or why not (the problem may carry a bilingual `reason`, for example that the stored sign-in has an empty access token). |
| `GET /v1/accounts` | Desktop mode only: the accounts the desktop app added. |
| `POST /v1/accounts` | Desktop mode only: add an account with `{"platform": "openai"\|"claude", "source": "local"}` to share the official client's sign-in, or `"source": "import", "file": "/path"` to import Codex's `auth.json` or Claude Code's `.credentials.json`. `"google"` is added from the sign-in Bee keeps (`"source": "oauth"`), and an import is refused with `import_unsupported`; an OpenAI or Claude account with `"source": "oauth"` is added only by a browser sign-in below. It starts sharing at once, and a switch from the account Hive last knew is confirmed. |
| `POST /v1/platforms/{openai,claude,google}/authorize` | Desktop mode only: start a browser sign-in to a new account, or with `{"account_id": "…"}` sign that account in again. Returns `{id, status, url, expires_at, manual, code_url}`: open `url` in a browser. Bee signs OpenAI and Claude accounts in with the public sign-in of Codex and Claude Code, and keeps the result in the account's own directory, written as the official client writes it, renewing it itself. Bee listens for the browser for 10 minutes: Google on `localhost:51121`, OpenAI on `localhost:1455` (the only address Codex registered), Claude on a free port. `manual` is true when the port is taken, and the address the browser ends on must be pasted back. For Claude, `code_url` is the same sign-in ending on Anthropic's page that shows a code to paste. Starting again ends a pending sign-in. |
| `GET /v1/platforms/{openai,claude,google}/authorize/{id}` | Desktop mode only: `pending`, `completed` (with the account id, email, plan and fingerprint; a new account is added with `"source": "oauth"` and starts sharing, and an account signed in again keeps its id and becomes `"oauth"`), `failed` (with a `problem`, for example `BEE-OAUTH-OTHER-ACCOUNT` or `BEE-ANTIGRAVITY-OTHER-ACCOUNT` when signing in again reached another account, which leaves the account unchanged), `expired` or `cancelled`. |
| `POST /v1/platforms/{openai,claude,google}/authorize/{id}/code` | Desktop mode only: `{"code": "…"}`, the address the browser ended on, Claude's `code#state`, or the code alone, when the browser does not come back by itself. A paste that is not this sign-in's is refused with `BEE-OAUTH-LOGIN` (Google: `BEE-ANTIGRAVITY-LOGIN`) and the sign-in keeps waiting. |
| `DELETE /v1/platforms/{openai,claude,google}/authorize/{id}` | Desktop mode only: cancel the sign-in and stop listening. |
| `DELETE /v1/accounts/{id}` | Desktop mode only: pause the platform in Hive, wait up to a minute for its open streams, stop the account and forget it. |
| `POST /v1/accounts/{id}/confirm` | Desktop mode only: accept the account the official client switched to. |
| `GET /v1/api-keys` | Desktop mode only: the official API keys this Bee supplies, each with its `kind` (`openai_api`, `claude_api`, `gemini_api`, `vertex_api`, `zhipu_api`, `zhipu_coding`, `kimi_coding`, `kimi_api` or `deepseek_api`), name, last four characters, fingerprint, the models selected for it, a Vertex AI key's `project`, `managed` (`desktop` for a key the app added, `egress` for one written into the egress configuration by hand, which the app only shows) and, while the Bee is paired and connected, what Hive says of it (`supply`). A Zhipu, Kimi or DeepSeek key also has what its vendor last said it has left (`usage`): a Coding Plan's or Kimi Code membership's `plan` and quota `windows`, or a pay-as-you-go account's `balance` in yuan (for DeepSeek also `balance_usd` in dollars, either of them when the account holds only one); absent until Bee could read it. `submission_problem` says what kept Bee from handing Hive the key the last time it tried. The key itself is never returned. |
| `POST /v1/api-keys/check` | Desktop mode only: `{"kind": "…", "key": "…"}` reads the key's model listing, which costs nothing, and returns the models it reaches, or why it cannot be added (`api_key_malformed`, `api_key_exists`, `api_key_rejected`, `api_key_unreachable`, `api_key_unchecked` or `api_key_no_models`). A Vertex AI key, which has no listing, also names its `project`, and optionally the `models` to check it with; by default the Gemini models Hive sells, each counted once with `countTokens`, which is free (`api_key_models_unknown` when Hive cannot be asked). Nothing is kept. |
| `POST /v1/api-keys` | Desktop mode only: `{"kind": "…", "key": "…", "name": "…"}` checks the key, keeps it in a private file in `accounts/<id>/`, names the file in the egress configuration and starts supplying it, selecting every model it lists. A Vertex AI key also takes `project` (and optionally `models`), as for the check, and selects the models it could call. OpenAI API keys share one model selection, up to 16 keys (`api_key_limit`); every other kind takes one key (`api_key_kind_taken`). |
| `PATCH /v1/api-keys/{id}` | Desktop mode only: `{"name": "…"}` renames the key, `{"key": "…"}` checks another key and puts it in the same file; the old key is withdrawn as for a key replaced by hand. A key in the egress configuration is refused with `api_key_in_egress`. |
| `PUT /v1/api-keys/models` | Desktop mode only: `{"kind": "…", "models": […]}` selects the models a kind's keys supply. |
| `PUT /v1/api-keys/{id}/supply` | Desktop mode only: `{"paused": true}` or `{"paused": false}` turns the key's switch in Hive, the one the console turns; returns what Hive says of the key. |
| `POST /v1/api-keys/{id}/resume` | Desktop mode only: after the vendor's balance is topped up or the account fixed, has Hive re-enable a key it stopped for an upstream refusal, as the console's Retry does; returns what Hive says of the key. |
| `DELETE /v1/api-keys/{id}` | Desktop mode only: pause the key in Hive, wait up to a minute for its upstream's streams, stop supplying it, have Hive forget it and delete its file. |
| `GET /v1/network` | The local proxy for Bee's connections to the official services, and optionally to Hive: `connect_proxy` is what Bee uses after its next start, `hive_via_proxy` whether its connections to Hive also go through it after its next start (true unless turned off; a Hive on this machine is always reached directly), `active_proxy` what it uses now, `source` is `desktop` (kept by the desktop app in `network.json` beside the device configuration), `egress` (`connect_proxy` in the egress configuration, which wins and is changed with `bee setup`) or empty, `editable`, `env_override` (the process has `HTTPS_PROXY`, which takes precedence) and `restart_required`. |
| `PUT /v1/network` | Desktop mode only: save `{"connect_proxy": "http://127.0.0.1:7890", "hive_via_proxy": true}`, or an empty string for none; without `hive_via_proxy` the saved choice is kept. Only an unauthenticated HTTP proxy at a loopback IP address and port is accepted (`invalid_proxy`). It applies after Bee restarts. Refused with `proxy_in_egress` when the egress configuration has its own. |
| `POST /v1/network/check` | Open one tunnel to an official host (the first egress target, `chatgpt.com:443` when there is none) through `{"connect_proxy": "…"}`, or directly when it is empty, without saving anything. `{"ok": true, "target": …}`, or `ok: false` with a `problem` of `proxy_unreachable`, `proxy_refused` or `target_unreachable`. With `"hive_via_proxy": true` and a proxy it then opens one to Hive through the same proxy and reports it as `hive` (`ok`, `target` and a `problem` of `hive_refused` or `proxy_unreachable`), unless the proxy did not answer or Hive is on this machine. |
| `GET /v1/stats/earnings?range=today\|7d\|30d`, `GET /v1/stats/tokens?range=24h\|7d\|30d` | The dashboard's figures for the TokHive account this Bee is paired with, every Bee of the account together: earnings in all, this month, per hour or day and per kind of supply; tokens served per hour or day as input, output, cache writes and cache reads. Optional `tz` (an IANA name; this computer's zone by default) sets the hours and days. Returns `{stats, fetched_at, stale}` with `stats` as Hive answered. Bee asks Hive at most once every 30 seconds per range; when Hive cannot answer it returns the last figures with `stale: true` and the `problem`, or the problem itself when it has none. A Hive without these figures answers `BEE-STATS-UNSUPPORTED`. |
| `GET /v1/review` | PR review tasks: the Provider's switch in Hive (`enabled`, for every Bee of the account; absent with a `problem` when Hive cannot be asked), each review CLI with its `state` (`ready`, `missing`, `blocked`, `not_ready` or `unchecked` until review tasks are on), path, version, reason, fix and the third-party settings reviews ignore, the reviews running now with their cost so far, `concurrency` and, while claude's usage limit keeps claude out of claims (agy still takes tasks), `paused_until`. `available` is false for a Bee that cannot take review tasks. |
| `PUT /v1/review` | `{"enabled": true}` or `{"enabled": false}`: set the switch in Hive. This Bee follows it at once; others within five minutes. |
| `GET /v1/explanations` | Every reason and error code with an English and Chinese title, cause and fix, its category and the action that fixes it, for the desktop app to show. |
| `GET /v1/diagnostics` | A diagnostic report to attach to a support request: the overview and every `bee doctor` check, with the home directory and email addresses masked. It holds no credential. |
| `GET /v1/events` | Server-sent events: `overview` first, then `connection`, `binding`, `pairing`, `problem`, `supply`, `accounts`, `api_keys`, `authorize` and `review` changes. |

Accounts the desktop app adds are recorded in `accounts.json` beside the device configuration (no credential, only the id, platform, source, email, plan and fingerprint) and written to `egress.json`, so `bee run` and `bee status` see them too. An imported credential file is copied into a private `accounts/<id>/` directory; Bee renews an imported Claude sign-in itself (`claude.refresh`), since no official client does.

`bee run --desktop` is how the desktop app runs Bee. It starts without a device configuration and pairs through the control interface, keeps the tunnel open with no account configured, and when Hive revokes the device it keeps running and reports it instead of exiting. A confirmed pairing saves the new device configuration, keeps a private copy of the previous one in a `bee.json.backup.*` directory beside it, and reconnects as the new device.

Errors are `{"error": {"code": "...", "message": "..."}}`. If the socket cannot be opened, for example because its path is longer than 103 bytes, Bee keeps running without it and logs why.

## Running as a service

`bee start` and `bee run` run in the foreground. The Linux installer enables `/etc/systemd/system/tokhive-bee.service`, which runs `bee run` as the installing user. This is a **system-level** service: no `--user` commands or lingering are needed. It requires systemd 243 or newer for the configuration checks.

The installer offers to set up and start an inactive service (default **yes**). It runs `bee login` to pair or validate your saved identity, runs `bee setup` only when account configuration is missing, then starts the service. It keeps existing account choices. A failed step stops the wizard and keeps the installed binary and any configuration already written.

If a manually started Bee holds the same configuration lock, the installer shows its PID, UID and configuration path, then asks whether to stop it and switch to systemd background operation (default **no**). Accepting interrupts current work: Bee sends SIGTERM only to a verified process owned by the current user, waits up to ten seconds for it to exit and release the lock, then retries pairing validation once. Declining or ending input keeps the existing process and leaves the service stopped. Unknown process identities, custom systemd services, timeouts and another process taking the lock stop the wizard with diagnostics; it never escalates to SIGKILL. Automatic handoff requires a Bee release containing `install-handoff`, readable Linux `/proc` and kernel support for pidfd (Linux 5.3+). Older releases or unsupported environments require stopping the old process manually and rerunning the installer.

If you decline, disable the wizard, or install without a terminal, sign in to the official clients and run the printed commands as the installing user. With the default configuration paths:

```sh
bee login                              # official Hive; another Hive: --hive URL
bee setup                              # only if egress.json is missing
sudo systemctl start tokhive-bee
sudo systemctl status tokhive-bee
sudo journalctl -u tokhive-bee -f
```

Bee then runs in the background and starts automatically after a reboot. The wizard reports success only after systemd reports the service as active; use `bee status` to check Hive connectivity and whether accounts can take work. The service skips startup until both `bee.json` and `egress.json` exist. It restarts after failures, waiting ten seconds between attempts; a normal exit, including replacement by a new device, does not restart it. Upgrades ask before restarting an active service, defaulting to no; a service in a transitional state is left in place.

The service records the installation's absolute binary path, `HOME`, `XDG_CONFIG_HOME`, `PATH`, and any explicitly set `CODEX_HOME`, `CLAUDE_CONFIG_DIR` or `CLAUDE_SECURESTORAGE_CONFIG_DIR`. Use the same environment when installing and pairing. Non-default device or egress configuration paths, proxy settings and other required environment variables can be set with `sudo systemctl edit tokhive-bee`. Credentials must be readable without an interactive login; a login-locked keyring is not unlocked by starting the service.

If you previously enabled the README's user-level service, stop and disable it before rerunning the installer:

```sh
systemctl --user disable --now tokhive-bee
```

The installer updates units marked as managed by Bee and refuses to overwrite a hand-written or linked system unit. Keep those units with `BEE_INSTALL_SERVICE=0`, or migrate them explicitly.

To remove the installed service:

```sh
sudo systemctl disable --now tokhive-bee
sudo rm /etc/systemd/system/tokhive-bee.service
sudo systemctl daemon-reload
```

This keeps the binary and pairing configuration. On macOS, use a LaunchAgent with the `bee run` arguments, `RunAtLoad` and `KeepAlive`; it depends on the user's login session.

If the network drops, Bee reconnects with exponential backoff from 1 to 30 seconds, so it can be started before Hive is reachable. When you pair a new machine to replace this one, the old Bee finishes the work it already has and then exits.

## Troubleshooting

Start with `bee status`, which shows in a few lines whether each account is taking work and, if not, why. For the full picture, run:

```sh
bee doctor
```

It reads the same configuration `bee run` uses, and checks the device configuration, the egress configuration, each platform's local login, the connection to Hive and the device identity, and finally each platform's account and supply state on the Hive side. Checks that need administrator action are marked `fix (administrator)`.

Errors that Bee reports have stable codes such as `BEE-CONFIG-TARGET-MISSING`. [docs/errors.md](docs/errors.md) explains every code and every reason Hive gives for not sending work, and how to fix each one.

## Releasing

Push a tag such as `v0.1.0` to `main`. The [release workflow](.github/workflows/release.yml) runs the tests, then [GoReleaser](https://goreleaser.com) builds the four binaries, archives them with the README, license and error reference, and publishes a GitHub release with `checksums.txt`; the macOS desktop app is built, signed and notarised alongside and uploaded to the same release (see [desktop/README.md](desktop/README.md#release)). Tags with a suffix such as `v0.2.0-rc.1` are marked as pre-releases. To try the build locally without publishing, run `goreleaser release --snapshot --clean`; the output goes to `dist/`.

## Repository layout

```text
cmd/bee/     command-line entry point
agent/       pairing, authorization sync, egress relay, setup and doctor
beewire/     wire types shared by Bee and Hive
relay/       multiplexed tunnel sessions over WebSocket
localpipe/   the Windows named pipe of the local control interface
logx/        structured logging
telemetry/   metrics and diagnostic timing logs
docs/        error code reference
desktop/     desktop app: Tauri shell, React window and a mock Bee (see desktop/README.md)
```

## License

[MIT](LICENSE)
