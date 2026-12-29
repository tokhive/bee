#!/bin/sh
# Publishes a built Windows release of the desktop app on GitHub.
#
#   BEE_VERSION=1.2.3 sh scripts/publish-windows.sh
#
# It expects both architectures built by scripts/package-windows.sh with that
# version and the updater key: out/windows-x64/ and out/windows-arm64/. Then,
# as scripts/publish-macos.sh does for macOS, it:
#
# 1. checks that the release v<version> exists;
# 2. uploads the installers and their update signatures to it, replacing any
#    of the same name, and adds a section on the app to its notes once;
# 3. only then points the app's updater at it, replacing latest-windows.json
#    in the release desktop-latest, whose address is built into the app.
#
# Windows has a manifest of its own, so neither system's release waits for the
# other's or takes its update away.
#
# Running it again after a failure is safe.
# BEE_WINDOWS_SIGN_COMMAND is what the installers were built with: without it
# the notes say that they are not code-signed.
# BEE_RELEASE_NOTES names a file of notes the app shows with the update.
# Needs gh signed in with write access to the repository.
set -eu
cd "$(dirname "$0")/.."

version=${BEE_VERSION:?set BEE_VERSION=major.minor.patch}
repo=${BEE_REPOSITORY:-tokhive/bee}
tag=v$version
manifest_tag="desktop-latest"

commit=$(git rev-parse --verify --quiet "refs/tags/$tag^{commit}") || { echo "no tag $tag" >&2; exit 1; }
gh release view "$tag" --repo "$repo" >/dev/null 2>&1 || { echo "no release $tag; pushing the tag publishes it" >&2; exit 1; }

files=
for arch in x64 arm64; do
  installer=out/windows-$arch/Bee_${version}_$arch-setup.exe
  for file in "$installer" "$installer.sig"; do
    [ -f "$file" ] || { echo "missing $file; build it with scripts/package-windows.sh and the updater key" >&2; exit 1; }
    files="$files $file"
  done
done

notes=${BEE_RELEASE_NOTES:-}
set --
[ -n "$notes" ] && set -- --notes "$notes"
node scripts/updater-manifest.mjs --version "$version" --base-url "https://github.com/$repo/releases/download/$tag" "$@" out/windows-x64/windows-x86_64.json out/windows-arm64/windows-aarch64.json >out/latest-windows.json

# shellcheck disable=SC2086 # the file list is split on purpose
gh release upload "$tag" --repo "$repo" --clobber $files

heading="## Desktop app for Windows"
body=out/release-notes-windows.md
gh release view "$tag" --repo "$repo" --json body --jq .body >"$body"
if ! grep -qxF "$heading" "$body"; then
  {
    echo
    echo "$heading"
    echo
    echo "For Windows 10 or later, with this Bee inside; it updates itself from here on."
    echo
    echo "- Most PCs (x64): \`Bee_${version}_x64-setup.exe\`"
    echo "- Windows on ARM: \`Bee_${version}_arm64-setup.exe\`"
    if [ -z "${BEE_WINDOWS_SIGN_COMMAND:-}" ]; then
      echo
      echo "The installer is not code-signed yet, so Windows SmartScreen warns about an unknown publisher. Download it only from this page; to go on, choose **More info**, then **Run anyway**."
    fi
    if [ -n "$notes" ]; then
      echo
      cat "$notes"
    fi
  } >>"$body"
  gh release edit "$tag" --repo "$repo" --notes-file "$body"
fi

if ! gh release view "$manifest_tag" --repo "$repo" >/dev/null 2>&1; then
  gh release create "$manifest_tag" --repo "$repo" --prerelease --latest=false --target "$commit" \
    --title "Bee desktop: update manifest" \
    --notes "Holds the manifests installed Bee desktop apps read to find updates. Download the app from the Bee releases."
fi
gh release upload "$manifest_tag" --repo "$repo" --clobber out/latest-windows.json
echo "published the Windows app in $tag; the updater now offers $version"
