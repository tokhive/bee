#!/bin/sh
# Builds Bee's Windows installer (NSIS) for one architecture.
#
#   sh scripts/package-windows.sh [x64|arm64]    (default: x64)
#
# Run it on Windows from Git Bash. Elsewhere it cross-compiles with
# cargo-xwin, which Tauri supports for NSIS only, and needs cargo-xwin,
# makensis (NSIS) and LLVM (llvm-rc, lld) on PATH; cargo-xwin downloads the
# Windows SDK on first use.
#
# The release files go to out/windows-<arch>/:
#   Bee_<version>_<arch>-setup.exe(.sig)   the installer, which is also what the
#                                          app's updater installs, and its signature
#   windows-<x86_64|aarch64>.json          this architecture's entry of the
#                                          update manifest (scripts/updater-manifest.mjs)
#
# BEE_VERSION is the version of the app and of the bee it bundles, as
# major.minor.patch. Without it the app is 0.0.0 and the bee stays "dev", the
# build that talks to a software TEE such as hive-local: a bee with a release
# version only trusts a real TEE's attestation.
#
# Code signing. BEE_WINDOWS_SIGN_COMMAND is a command Tauri runs on every
# binary it bundles and on the installer, with %1 standing for the file, e.g.
#   signtool sign /fd sha256 /tr http://timestamp.digicert.com /td sha256 /a %1
# Without it nothing is signed, and Windows SmartScreen warns about an unknown
# publisher when the installer is opened.
#
# Updates. The installer is signed for the updater with the key Tauri reads
# from TAURI_SIGNING_PRIVATE_KEY_PATH (or TAURI_SIGNING_PRIVATE_KEY) and
# TAURI_SIGNING_PRIVATE_KEY_PASSWORD; without a key there is no signature or
# manifest entry. BEE_UPDATER_PUBKEY and BEE_UPDATER_ENDPOINT are for a local
# test of updating only, as in package-macos.sh.
set -eu
cd "$(dirname "$0")/.."

# Only the signer at the end gets the update key, not the builds before it.
update_key=${TAURI_SIGNING_PRIVATE_KEY:-}
update_key_path=${TAURI_SIGNING_PRIVATE_KEY_PATH:-}
update_key_password=${TAURI_SIGNING_PRIVATE_KEY_PASSWORD-unset}
unset TAURI_SIGNING_PRIVATE_KEY TAURI_SIGNING_PRIVATE_KEY_PATH TAURI_SIGNING_PRIVATE_KEY_PASSWORD

case "${1:-x64}" in
  x64) triple=x86_64-pc-windows-msvc arch=x64 platform=windows-x86_64 ;;
  arm64) triple=aarch64-pc-windows-msvc arch=arm64 platform=windows-aarch64 ;;
  *) echo "usage: $0 [x64|arm64]" >&2; exit 2 ;;
esac
version=${BEE_VERSION:-0.0.0}
case "$version" in
  [0-9]*.[0-9]*.[0-9]*) ;;
  *) echo "BEE_VERSION must be major.minor.patch, got $version" >&2; exit 2 ;;
esac
export BEE_VERSION="${BEE_VERSION:-dev}"

case "$(uname -s)" in
  MINGW* | MSYS* | CYGWIN*) runner= ;;
  *)
    for tool in cargo-xwin makensis; do
      command -v "$tool" >/dev/null || { echo "cross-compiling for Windows needs $tool on PATH" >&2; exit 2; }
    done
    runner=cargo-xwin
    ;;
esac

# The overrides go in a file: on Windows npm runs scripts through cmd.exe,
# which mangles quotes in an argument.
mkdir -p src-tauri/target
config=$(pwd -W 2>/dev/null || pwd)/src-tauri/target/package-windows.json
node -e '
  const [version, signCommand, pubkey, endpoint] = process.argv.slice(1);
  const config = { version };
  if (signCommand) config.bundle = { windows: { signCommand } };
  if (pubkey || endpoint) {
    const updater = {};
    if (pubkey) updater.pubkey = pubkey;
    if (endpoint) {
      updater.endpoints = [endpoint];
      updater.dangerousInsecureTransportProtocol = endpoint.startsWith("http:");
    }
    config.plugins = { updater };
  }
  process.stdout.write(JSON.stringify(config));
' "$version" "${BEE_WINDOWS_SIGN_COMMAND:-}" "${BEE_UPDATER_PUBKEY:-}" "${BEE_UPDATER_ENDPOINT:-}" >"$config"
if [ -n "${BEE_UPDATER_PUBKEY:-}${BEE_UPDATER_ENDPOINT:-}" ]; then
  echo "warning: test build with another update key or address; do not publish it" >&2
fi
[ -n "${BEE_WINDOWS_SIGN_COMMAND:-}" ] || echo "no BEE_WINDOWS_SIGN_COMMAND: the installer is not code-signed" >&2

rustup target add "$triple" >/dev/null
BEE_TARGET_TRIPLE=$triple sh scripts/build-bee.sh
set -- build --target "$triple" --bundles nsis --config "$config"
[ -n "$runner" ] && set -- "$@" --runner "$runner"
npm run tauri -- "$@"

bundle=src-tauri/target/$triple/release/bundle/nsis
installer=Bee_${version}_$arch-setup.exe
[ -f "$bundle/$installer" ] || { echo "no $bundle/$installer" >&2; ls -l "$bundle" >&2; exit 1; }
out=out/windows-$arch
rm -rf "$out"
mkdir -p "$out"
cp "$bundle/$installer" "$out/"

# Signed here rather than by the bundler, so the signature names the version
# it was signed for, which the app's updater requires (requireSignedVersion).
if [ -n "$update_key$update_key_path" ]; then
  (
    if [ -n "$update_key" ]; then export TAURI_SIGNING_PRIVATE_KEY="$update_key"; fi
    if [ -n "$update_key_path" ]; then export TAURI_SIGNING_PRIVATE_KEY_PATH="$update_key_path"; fi
    if [ "$update_key_password" != unset ]; then export TAURI_SIGNING_PRIVATE_KEY_PASSWORD="$update_key_password"; fi
    npm run --silent tauri -- signer sign --app-version "$version" "$out/$installer" >/dev/null
  )
  node -e '
    const fs = require("fs");
    const [installer, entry] = process.argv.slice(1);
    const signature = fs.readFileSync(installer + ".sig", "utf8").trim();
    fs.writeFileSync(entry, JSON.stringify({ signature, file: require("path").basename(installer) }, null, 2) + "\n");
  ' "$out/$installer" "$out/$platform.json"
else
  echo "no updater key (TAURI_SIGNING_PRIVATE_KEY_PATH): no update signature" >&2
fi

echo
ls -l "$out"
