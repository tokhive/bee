# Bee desktop app

The desktop app is a Tauri 2 shell around Bee. It keeps a Bee background
service running, mirrors its state in the tray and serves it to a React window
through Bee's local control interface (see the main README's *Local control
interface*).

```text
desktop/
├── src/            React + TypeScript window (Tailwind, shadcn/ui-style Radix components)
├── src-tauri/      Rust shell: background service, tray, single instance
├── mock-bee/       a stand-in for bee run --desktop with canned scenarios
└── scripts/        build helpers
```

## Requirements

- Node.js 20+ and npm
- Rust (the version in `rust-toolchain.toml` is installed by rustup on first use)
- Go, to build the bundled `bee`

## The background service

On start the shell looks for a Bee answering the control socket of the device
configuration (`tokhive/bee.json` in the user configuration directory, or
`BEE_DESKTOP_CONFIG`):

- If one answers, for example a Bee started from the command line or a system
  service, the app uses it and never stops it.
- Otherwise it starts its bundled `bee run --desktop`, restarts it with backoff
  from 1 to 30 seconds when it exits, and on quit asks it to stop (SIGTERM; on
  Windows by closing the pipe on its standard input) so it can tell Hive and
  finish its requests, killing it only after 15 seconds.

An app opened from the Finder or Dock gets only `/usr/bin:/bin:/usr/sbin:/sbin`
as `PATH`, so before the first start the shell asks the login shell once
(`$SHELL -ilc`, three seconds at most, zsh, bash and other POSIX shells only)
for its `PATH` and adds the directories missing from its own to the `bee` it
starts. Bee needs them to find `claude` and `agy` for PR review; it also looks
in their usual install directories itself.

On Windows the control interface is a named pipe instead of a socket (see the
main README); the shell uses a pipe only when the process serving it runs as
the same user.

Closing the window keeps the app in the tray; the first time, a notification
says Bee is still sharing. On a Linux desktop that shows no tray icons (GNOME
without an extension) closing minimises instead, and with *keep in tray* turned
off closing quits. Quitting from the tray, the Dock or the app menu stops the
app's own Bee; the tray's Quit first asks in the window, since that stops
sharing, unless the Bee was started elsewhere. Opening the app again shows
the running one.

## Settings, start at login and notifications

The app keeps its preferences in `settings.json` in its config directory
(`~/Library/Application Support/ai.tokhive.bee` on macOS): start at login, keep
in tray, notifications, language (`system`, `zh` or `en`), colour mode
(`system`, `light` or `dark`), keeping the computer awake, whether the
sidebar is collapsed and the Claude Code and Antigravity CLI paths chosen for
PR review. The window reads and changes them with the
`get_settings` and `set_settings` commands.

- **Start at login** is on by default: a release enables the login item the
  first time it runs, which starts the app with `--background`, tray only.
  Development builds never touch login items unless the setting is changed.
- **Notifications** are raised only for what the person must handle (a sign-in
  to renew, an account switch to confirm, an account used elsewhere, a TokHive
  restriction, a revoked device, a background service stopped for over a
  minute, or, while PR review is on, a review CLI refused by a setting or not
  ready), never for what clears by itself, and the same problem at most once a
  day, also across restarts (`notifications.json`). Their words come from Bee's
  `/v1/explanations`.
- **Keep the computer awake** is off by default. On, the app holds a macOS
  `PreventUserIdleSystemSleep` assertion named "Bee is sharing AI accounts"
  while at least one account shares, and lets it go when none does or the app
  quits (`pmset -g assertions` lists it). The display may still sleep, and
  closing a laptop's lid still sleeps it. Other systems do nothing yet.
- **Colour mode** is applied by the window; the last choice is also kept in
  the window's local storage so the next start paints in it at once.

## Window and menus

The window has a sidebar with five pages: the dashboard, shared accounts, PR
review, logs and settings. On macOS the title bar is drawn over the window (the traffic
lights sit on the sidebar), and the app's menu bar has the pages as View items
(⌘1 to ⌘5), Refresh (⌘R, reads Bee again), Settings (⌘,), the usual Edit and
Window items and Quit (⌘Q, which stops the app's own Bee as quitting from the
Dock does). Other systems have no menu bar.

The shared accounts page lists one row per account: provider, masked email and
how it was added, plan, the quota window closest to running out, state, and
pause or resume. Opening a row shows why it is in that state and what fixes
it, every quota window (a Google account's in a Gemini and a Claude group),
the account number and when it was added. Rows that need the person come
first and open by themselves. Each provider takes one account.

Adding an account is a dialog in two steps: the provider, then how. Bee can
sign any of the three in itself in the browser
(`/v1/platforms/{platform}/authorize`), with no official client installed;
OpenAI and Claude can also share the official client's sign-in on this
computer (chosen first when one is found), or import its credential file,
folded away under other ways. During the first-run setup the same steps fill
the window. While the browser is awaited the window asks for the address it
ended on when it cannot come back to Bee, or for Claude the code Anthropic's
page shows. The browser also renews a sign-in: a row's Sign in again keeps the
account and refuses another one, offering to replace the shared account with
it; an account read from the official client can move to a browser sign-in.

The tray menu starts with how sharing goes, then a line per account with its
state and one action: pause sharing, resume it, or open Bee when the account
needs the person. Pausing and resuming go to Bee as the window's buttons do; a
failure is told in a notification. With no account it offers to add one, and
without TokHive the lines only say the account is not connected. Then come
Open Bee, Settings… and Quit Bee. The words change in place, so an open menu
follows the states.

## PR review

The PR review page is Agent mode PR review (`GET` and `PUT /v1/review`). Its
switch is kept by TokHive for the whole TokHive account, so it turns reviews
on or off for every Bee linked to it; turning it on first asks, saying that a
review downloads the buyer's repository, uses the quota of the account the
CLI is signed in to here, and applies to every Bee of the account. The page
lists Claude Code and the Antigravity CLI as Bee found them (path, version,
ready, not found, refused by a setting or not ready, with the reason and the
fix), says when the shared Claude account is the one Claude Code reviews with,
and lists the reviews in progress, read again every 10 seconds while the page
is shown. *Choose path…* keeps a CLI's path in the app's settings and restarts
the app's Bee with `BEE_CLAUDE_BIN` or `BEE_AGY_BIN`; *Find automatically*
clears it. A Bee started elsewhere takes those variables from its own
starter. The sidebar marks the page while reviews are on and a CLI needs the
person, and counts the reviews in progress; quitting says how many it stops,
which TokHive takes back once their heartbeat lapses. The desktop proxy
(`connect_proxy`) is passed to the review CLIs as `HTTPS_PROXY` unless Bee's
own environment already sets one.

## Logs

The app keeps the output of the `bee` it starts in `bee.log` (rotated at 5 MB
to `bee.log.1`) in `~/Library/Logs/ai.tokhive.bee` on macOS, the user's state
directory elsewhere, or `logs/` under `BEE_DESKTOP_DATA` when that is set.
The Logs page shows its last 2,000 lines (reaching back into `bee.log.1`),
read again every 1.5 seconds and followed while the view stays at the end,
with a level filter (from INFO, WARN or ERROR up) and a search (⌘F). The page
and Settings have buttons that open the folder and export a diagnostic report,
and the technical information in Settings names the folder. A `bee` the app
did not start writes where its own starter sends it, so the page says so
instead of showing an old log.

## Icons

The app icon and the four menu bar icons (sharing, needs attention, all
paused, background service stopped) are drawn from the TokHive mark in
`src-tauri/icons/src/*.svg`. In the tray the mark stays the same and a corner
badge carries the state: a green check, a red exclamation, an amber pause, or a
hollow grey ring with the mark faded. The badges are in colour, so these are
not macOS template images: each state is built twice, a dark mark for a light
menu bar or taskbar (`tray-*-light.png`) and a white one for a dark bar
(`tray-*-dark.png`). The app checks the bar every two seconds (`src/bar.rs`):
on macOS the appearance of the tray's own button, which follows the menu bar
even when the wallpaper darkens it; on Windows `SystemUsesLightTheme`; on Linux
it assumes a dark panel. After changing a source, regenerate the PNG, ICNS and
ICO files (needs `rsvg-convert` from librsvg):

```sh
sh scripts/build-icons.sh
```

## Develop against the mock

The mock serves the control interface with scenarios, so the window and tray
can be worked on without a Hive or real accounts. Keep the configuration path
short: Unix socket paths are limited to about 100 bytes.

```sh
go run ./desktop/mock-bee -config /tmp/beedev/bee.json -scenario sharing
```

```sh
cd desktop && npm install && npm run bee:build
BEE_DESKTOP_CONFIG=/tmp/beedev/bee.json BEE_DESKTOP_ATTACH_ONLY=1 npm run tauri dev
```

Switch the running mock to another scenario (`-list` prints them, `-v` logs
every request):

```sh
go run ./desktop/mock-bee -config /tmp/beedev/bee.json -switch paused
```

The scenarios cover what the window shows: `unpaired` (first run; the code is
confirmed five seconds after pairing starts), `pairexpired` and `pairoffline`
(pairing that expires or cannot reach TokHive), `sharing`, `empty`, `syncing`,
`paused`, `quota`, `auth` and `authimport` (a sign-in to renew, here or
imported), `switched` (the official client changed accounts), `inuse`,
`restricted`, `opfail` (pause, resume, remove and switch fail; switching
TokHive account cannot release the accounts), `orphan` (TokHive holds an
OpenAI account this computer has no sign-in for), `reconnect`,
`replaced`, `invalid` and `cli` (a Bee run from the command line). Each
account shows the status `bee status` and docs.tokhive.ai/provider/account-status
give it; besides the ones above, `busy`, `throttled`, `unsupported`, `pending`,
`replacing`, `blocked` (a reason this Bee does not know), `unverified` and
`appeal` (Google asks to verify the account, or has suspended it) show the
rest. `unsubmitted` has credentials Bee read but could not hand to TokHive. PR review
is off with Claude Code ready in every scenario; `review` turns it on with a
review in progress, `reviewblocked` with Claude Code refused by a setting and
`reviewpaused` held back by Claude's usage limit (`opfail` also makes the
switch fail). A Google
account signs in in the browser, and so can an OpenAI or Claude one: the
sign-in finishes six seconds after it starts. `nogoogle` has no Google account
yet, and `noclients` no account and no official client signed in here, so the
browser comes first; `authmanual` waits for the address to be pasted (any text
with `code=` in it, or for Claude `code#state`); `googleauth` and `authoauth`
have a browser sign-in to renew (Google, OpenAI), `auth` a Claude Code sign-in
that can move to the browser, and `authother` renews with another account,
which is refused. The dashboard's earnings and tokens are made up
for any range and time zone: `empty` has earned nothing yet, `reconnect`
shows the last figures marked stale, `statsdown` has none to show while Hive
cannot be reached, and `statsold` is a Hive too old to give them
(`BEE-STATS-UNSUPPORTED`). The mock
answers `/v1/explanations` with Bee's own catalog. An import is judged by the
file's name: `auth.json` or `.credentials.json` imports, a name containing
`expired` or `scope` fails as such, and any other name is not a credential
file. A Kimi Code key added or replaced in the mock shows Extra Usage off, on or
capped when it starts with `off`, `on` or `cap`, and a spent quota with `low`. Stop the
mock to see the background service stopped.

The window also runs in an ordinary browser against the mock, which is quicker
for working on pages: the dev server forwards `/__bee/v1/...` to the control
socket of `BEE_DEV_CONFIG`, and a stand-in for the shell keeps settings in
local storage (file choice asks for a path).

```sh
cd desktop && BEE_DEV_CONFIG=/tmp/beedev/bee.json npm run dev   # http://localhost:1420
```

| Variable | Effect |
| --- | --- |
| `BEE_DESKTOP_CONFIG` | Device configuration whose control socket the app uses. |
| `BEE_DESKTOP_ATTACH_ONLY` | Never start the bundled Bee; only use one already running. |
| `BEE_DESKTOP_DATA` | Directory for the app's own settings and notification history, so a development run leaves the installed app's alone. |
| `BEE_DESKTOP_EXIT_AFTER` | Debug builds only: quit through the normal path after this many seconds. |

`npm run bee:build` builds `src-tauri/binaries/bee-<target triple>`, which
Tauri bundles next to the app; a build needs it even when developing against
the mock.

## Package for macOS

From the repository root, one command installs the dependencies and builds:

```sh
make desktop-macos                                   # development package
make desktop-macos BEE_VERSION=0.1.0 ARCH=x64        # release version, other architecture
```

Or run the script directly from `desktop/`:

```sh
BEE_VERSION=0.1.0 sh scripts/package-macos.sh        # this machine's architecture
BEE_VERSION=0.1.0 sh scripts/package-macos.sh x64    # or arm64
```

This builds the window, the `bee` it bundles (reporting `BEE_VERSION`) and the
app, signs and checks it, and leaves the release files in `out/macos-<arch>/`
(`aarch64` or `x64`): `Bee_<version>_<arch>.dmg` and, with the updater key,
the update archive `Bee_<version>_<arch>.app.tar.gz`, its `.sig` and this
architecture's manifest entry `darwin-<aarch64|x86_64>.json`. `BEE_VERSION` is
major.minor.patch and is the version of both the app and its `bee`; leave it
out for a development package, whose `bee` stays `dev` and so works against a
software TEE such as the Hive repository's `hive-local`. A `bee` with a release
version trusts only a real TEE's attestation. The app runs on macOS 12 and
later.

### Signing and notarisation

The script signs; Tauri's own `APPLE_*` variables are ignored. Credentials are
referred to by name only, never passed in the environment:

| Variable | Meaning |
| --- | --- |
| `BEE_SIGN_IDENTITY` | A Developer ID Application certificate in the keychain, `Developer ID Application: Name (TEAMID)`. Without it everything is signed ad hoc. |
| `BEE_NOTARY_PROFILE` | A `notarytool` keychain profile, for example `bee-notary`. With it the app and the dmg are notarised, stapled and assessed with `spctl`; the script fails unless Apple accepts them. |
| `BEE_NOTARY_KEYCHAIN` | The keychain holding that profile, when it is not the default one. |

Create the profile once, entering the app-specific password at the prompt:

```sh
xcrun notarytool store-credentials bee-notary --apple-id <Apple ID> --team-id <TEAMID>
```

```sh
BEE_VERSION=0.1.0 BEE_SIGN_IDENTITY="Developer ID Application: Name (TEAMID)" BEE_NOTARY_PROFILE=bee-notary sh scripts/package-macos.sh arm64
```

The background service inside the app (`Contents/MacOS/bee`) is always signed
with the identifier `ai.tokhive.bee.service` and the app with
`ai.tokhive.bee`, so the keychain's *Always Allow* for reading a Claude login,
which macOS ties to identifier and team, survives updates. Without a
certificate the bundle is signed ad hoc: it runs on the machine that built it,
and on another Mac Gatekeeper refuses it until the person opens it from the
context menu (Open).

Quitting the app from its menu, the Dock or the tray stops the `bee` it
started, whichever way macOS ends the process. A `bee` that was already
running, from the command line or a service, is left alone.

## Package for Windows

On Windows, from Git Bash (with the Visual Studio C++ build tools, Rust, Go
and Node.js installed):

```sh
make desktop-windows                                 # development installer
make desktop-windows BEE_VERSION=0.1.0               # release version; ARCH=arm64 for ARM
```

Or run `sh scripts/package-windows.sh [x64|arm64]` from `desktop/`. It builds
the window, the `bee` it bundles and the app, and leaves an NSIS installer in
`out/windows-<arch>/`: `Bee_<version>_<arch>-setup.exe`, which installs for
the current user, and, with the updater key, its update signature `.sig` and
this architecture's manifest entry `windows-<x86_64|aarch64>.json` (the
updater installs the same installer). `BEE_VERSION` works as for macOS.

On macOS or Linux the script cross-compiles with
[cargo-xwin](https://github.com/rust-cross/cargo-xwin), which Tauri supports
for NSIS only: it needs `cargo-xwin`, `makensis` (NSIS) and LLVM on `PATH`,
and cargo-xwin downloads the Windows SDK on first use.

The installer is code-signed only when `BEE_WINDOWS_SIGN_COMMAND` names a
signing command, with `%1` for the file, for example
`signtool sign /fd sha256 /tr http://timestamp.digicert.com /td sha256 /a %1`;
Tauri runs it on the binaries it bundles and on the installer. Unsigned,
SmartScreen warns about an unknown publisher when the installer is opened.

The [Windows workflow](../.github/workflows/desktop-windows.yml) runs on every
change to Bee or the app: it tests the control pipe and the shell on
Windows, including a test that starts the bundled `bee`, reaches it over its
pipe and asks it to stop, and keeps an unsigned development installer as the
`windows-x64` artifact. It then installs that build, starts it, installs a
newer one over it and uninstalls it (`scripts/test-windows-installer.sh`), and
cross-compiles the ARM installer.

An installer cannot replace `bee.exe` while it runs. For an update the app stops
its own Bee before it hands over to the installer. For an installer or
uninstaller someone opens while the app runs,
[`installer-hooks.nsh`](src-tauri/windows/installer-hooks.nsh) closes the app and
waits for its Bee to finish.

## Updates

The app updates itself with the Tauri updater. It checks 30 seconds after it
starts and then daily, and Settings → About checks on request; a found update
marks the settings button and is installed from About, which downloads it,
replaces the app and restarts it (stopping and restarting the app's own `bee`,
and showing the window even when the app had started at login). On Windows the
download is the installer, which shows its progress and starts the new version.

Installed apps read the manifest at
`https://github.com/tokhive/bee/releases/download/desktop-latest/latest.json`
(`plugins.updater` in `src-tauri/tauri.conf.json`), and on Windows
`latest-windows.json` in the same place (`src-tauri/tauri.windows.conf.json`), so
that a release of one system never depends on the other's. The updater accepts an
archive only with a valid signature by the update key for the very version the
manifest announces (`requireSignedVersion`), so neither a tampered archive nor
an older release under a newer number installs. A build without a public key
in `tauri.conf.json` cannot check, and says so in About.

**The update key.** Generate it once, on a trusted machine, with a password:

```sh
cd desktop && npx tauri signer generate -w ~/.tauri/bee-updater.key
```

Commit the public key (`~/.tauri/bee-updater.key.pub`, one base64 line) as
`plugins.updater.pubkey`. Keep the private key and its password out of the
repository: in a password manager with an offline backup, and as the
`TAURI_SIGNING_PRIVATE_KEY` and `TAURI_SIGNING_PRIVATE_KEY_PASSWORD` secrets of
the release workflow. Losing it means installed apps can no longer be updated;
they would have to download a new app by hand. To sign locally, point the
script at it:

```sh
TAURI_SIGNING_PRIVATE_KEY_PATH=~/.tauri/bee-updater.key TAURI_SIGNING_PRIVATE_KEY_PASSWORD=... BEE_VERSION=0.1.0 sh scripts/package-macos.sh
```

**Trying an update locally.** Build two versions against a temporary key and a
local manifest, install the older one and check for updates in About:

```sh
npx tauri signer generate --ci -w /tmp/bee-test.key
for v in 0.1.0 0.1.1; do
  BEE_VERSION=$v TAURI_SIGNING_PRIVATE_KEY_PATH=/tmp/bee-test.key BEE_UPDATER_PUBKEY="$(cat /tmp/bee-test.key.pub)" \
    BEE_UPDATER_ENDPOINT=http://127.0.0.1:8765/latest.json sh scripts/package-macos.sh && cp -R out/macos-aarch64 /tmp/bee-$v
done
mkdir -p /tmp/bee-updates && cp /tmp/bee-0.1.1/*.app.tar.gz /tmp/bee-updates/
node scripts/updater-manifest.mjs --version 0.1.1 --base-url http://127.0.0.1:8765 /tmp/bee-0.1.1/darwin-aarch64.json >/tmp/bee-updates/latest.json
python3 -m http.server 8765 --bind 127.0.0.1 --directory /tmp/bee-updates
```

`BEE_UPDATER_PUBKEY` and `BEE_UPDATER_ENDPOINT` exist only for this; never
publish such a build.

## Release

The app is released with the command line, in the same release and with the
same version: one tag `vX.Y.Z`. When only the app needs a fix, both get a new
version. A pre-release tag such as `v0.2.0-rc.1` releases the command line only.

Pushing the tag runs the [release workflow](../.github/workflows/release.yml).
Alongside GoReleaser it builds, signs and notarises both macOS architectures;
once the release exists, `scripts/publish-macos.sh` uploads the dmgs and update
archives to it, adds a section on the app to its notes, and only then replaces
`latest.json` in the release `desktop-latest`. In the same way it builds both
Windows installers, and `scripts/publish-windows.sh` uploads them, adds their
section and points `latest-windows.json` at the newest release that has them.
Neither system waits for the other. If
an app's jobs fail, the release is already out without that app: fix the cause
(a secret, say) and re-run the failed jobs, or publish by hand, for macOS on a
Mac with the certificate, notary profile and update key:

```sh
for arch in arm64 x64; do BEE_VERSION=0.1.0 BEE_SIGN_IDENTITY=... BEE_NOTARY_PROFILE=bee-notary TAURI_SIGNING_PRIVATE_KEY_PATH=... sh scripts/package-macos.sh $arch; done
BEE_VERSION=0.1.0 sh scripts/publish-macos.sh
```

and for Windows with the update key (see [Package for Windows](#package-for-windows)
for building elsewhere than on Windows):

```sh
for arch in x64 arm64; do BEE_VERSION=0.1.0 TAURI_SIGNING_PRIVATE_KEY_PATH=... sh scripts/package-windows.sh $arch; done
BEE_VERSION=0.1.0 sh scripts/publish-windows.sh
```

Once a release has all its Windows files the script never replaces them, since
installed apps check them against the published signatures: re-running only the
failed jobs is fine, and a rebuild needs a new version. If the manifest itself is
missing or old, `sh scripts/publish-windows.sh offer` writes it again from the
releases; `latest-windows.previous.json` beside it is the one before, which the app
falls back to. The script also refuses installers that are not signed with the app's
update key.

The Windows installers are not code-signed yet, and the release notes say so.
Once there is a certificate, set the repository variable
`BEE_WINDOWS_SIGN_COMMAND` to the signing command and add a step to the release
workflow that makes the certificate or signing service available to it.

The macOS publish script refuses dmgs without a notarisation ticket. Notes in a file
named by `BEE_RELEASE_NOTES` go into the release and are shown in About with
the update.

## Tests

```sh
cd desktop && npm test                 # the window: Vitest + Testing Library
cd desktop/src-tauri && cargo test     # the shell
```

With `BEE_TEST_BEE` naming a `bee` binary, `cargo test` also starts it as the
app does, reaches its control interface and asks it to stop:

```sh
cd desktop && npm run bee:build && cd src-tauri && BEE_TEST_BEE=$PWD/binaries/bee-$(rustc -vV | sed -n 's/^host: //p') cargo test live
```

The window's tests run against a fake shell; `src/test/explanations.json` is
Bee's catalog as `/v1/explanations` returns it, to refresh when it changes.
