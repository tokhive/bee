#!/bin/sh
# Publishes a built macOS release of the desktop app on GitHub.
#
#   BEE_VERSION=1.2.3 sh scripts/publish-macos.sh
#
# It expects both architectures built by scripts/package-macos.sh with that
# version, the updater key and, for a real release, the Developer ID
# certificate and notary profile: out/macos-aarch64/ and out/macos-x64/. Then:
#
# 1. checks that the release v<version> exists: the release workflow publishes
#    it from the tag with the command-line archives, and the app bundles that
#    bee;
# 2. uploads the dmgs and the update archives to it, replacing any of the same
#    name, and adds a section on the app to its notes once;
# 3. only then points the app's updater at it, replacing latest.json in the
#    release desktop-latest, whose address is built into the app.
#
# Running it again after a failure is safe.
# BEE_RELEASE_NOTES names a file of notes the app shows with the update.
# BEE_PUBLISH_UNNOTARISED=1 skips the notarisation check, for trying the
# script out; never for a release.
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
for arch in aarch64 x64; do
  dir=out/macos-$arch
  for file in "$dir/Bee_${version}_$arch.dmg" "$dir/Bee_${version}_$arch.app.tar.gz" "$dir/Bee_${version}_$arch.app.tar.gz.sig"; do
    [ -f "$file" ] || { echo "missing $file; build it with scripts/package-macos.sh" >&2; exit 1; }
    files="$files $file"
  done
  # Built here, the dmg must carry its notarisation ticket. (The release
  # workflow publishes from Linux after its macOS builds checked it.)
  if command -v xcrun >/dev/null && [ -z "${BEE_PUBLISH_UNNOTARISED:-}" ]; then
    xcrun stapler validate -q "$dir/Bee_${version}_$arch.dmg" || { echo "$dir/Bee_${version}_$arch.dmg is not notarised" >&2; exit 1; }
  fi
done

notes=${BEE_RELEASE_NOTES:-}
set --
[ -n "$notes" ] && set -- --notes "$notes"
node scripts/updater-manifest.mjs --version "$version" --base-url "https://github.com/$repo/releases/download/$tag" "$@" out/macos-aarch64/darwin-aarch64.json out/macos-x64/darwin-x86_64.json >out/latest.json

# shellcheck disable=SC2086 # the file list is split on purpose
gh release upload "$tag" --repo "$repo" --clobber $files

heading="## Desktop app for macOS"
# The macOS and Windows scripts share the notes: whichever comes first adds them.
notes_marker="<!-- desktop app notes -->"
body=out/release-notes.md
gh release view "$tag" --repo "$repo" --json body --jq .body >"$body"
if ! grep -qxF "$heading" "$body"; then
  cp "$body" "$body.old"
  {
    echo
    echo "$heading"
    echo
    echo "For macOS 12 or later, with this Bee inside; it updates itself from here on."
    echo
    echo "- Apple silicon: \`Bee_${version}_aarch64.dmg\`"
    echo "- Intel: \`Bee_${version}_x64.dmg\`"
    if [ -n "$notes" ] && ! grep -qxF "$notes_marker" "$body.old"; then
      echo
      echo "$notes_marker"
      cat "$notes"
    fi
  } >>"$body"
  gh release edit "$tag" --repo "$repo" --notes-file "$body"
fi

if ! gh release view "$manifest_tag" --repo "$repo" >/dev/null 2>&1; then
  gh release create "$manifest_tag" --repo "$repo" --prerelease --latest=false --target "$commit" \
    --title "Bee desktop: update manifest" \
    --notes "Holds the manifests installed Bee desktop apps read to find updates. Download the app from the Bee releases." ||
    gh release view "$manifest_tag" --repo "$repo" >/dev/null # the Windows script may have just created it
fi
gh release upload "$manifest_tag" --repo "$repo" --clobber out/latest.json
echo "published the app in $tag; the updater now offers $version"
