#!/bin/sh
# Publishes a built Windows release of the desktop app on GitHub.
#
#   BEE_VERSION=1.2.3 sh scripts/publish-windows.sh [upload|offer]
#
# It expects both architectures built by scripts/package-windows.sh with that
# version and the updater key: out/windows-x64/ and out/windows-arm64/. Then,
# as scripts/publish-macos.sh does for macOS, it checks that the release
# v<version> exists and goes on in two steps, or in the one named:
#
# upload  adds the installers and their update signatures to the release, and a
#         section on the app to its notes once.
# offer   points the app's updater at them, replacing latest-windows.json in the
#         release desktop-latest, whose address is built into the app. A newer
#         version already offered there stays.
#
# Windows has a manifest of its own, so neither system's release waits for the
# other's or takes its update away.
#
# Running it again after a failure is safe. Files of the version that is being
# offered are never replaced: apps check them against the signatures in the
# manifest. Rebuilt ones are refused; release a new version instead.
# BEE_WINDOWS_SIGN_COMMAND is what the installers were built with: without it
# the notes say that they are not code-signed.
# BEE_RELEASE_NOTES names a file of notes the app shows with the update.
# Needs gh signed in with write access to the repository.
set -eu
cd "$(dirname "$0")/.."

case "${1:-all}" in
  all) upload=1 offer=1 ;;
  upload) upload=1 offer= ;;
  offer) upload= offer=1 ;;
  *) echo "usage: $0 [upload|offer]" >&2; exit 2 ;;
esac
version=${BEE_VERSION:?set BEE_VERSION=major.minor.patch}
repo=${BEE_REPOSITORY:-tokhive/bee}
tag=v$version
manifest_tag="desktop-latest"
manifest=latest-windows.json
notes=${BEE_RELEASE_NOTES:-}

commit=$(git rev-parse --verify --quiet "refs/tags/$tag^{commit}") || { echo "no tag $tag" >&2; exit 1; }
gh release view "$tag" --repo "$repo" >/dev/null 2>&1 || { echo "no release $tag; pushing the tag publishes it" >&2; exit 1; }

for arch in x64 arm64; do
  installer=out/windows-$arch/Bee_${version}_$arch-setup.exe
  for file in "$installer" "$installer.sig"; do
    [ -f "$file" ] || { echo "missing $file; build it with scripts/package-windows.sh and the updater key" >&2; exit 1; }
  done
done

# The names and SHA-256 digests of a release's files, one per line.
assets() {
  gh release view "$1" --repo "$repo" --json assets --jq '.assets[] | .name + " " + (.digest // "")'
}

digest() {
  echo "sha256:$(shasum -a 256 "$1" | cut -d ' ' -f 1)"
}

# The version the updater offers now; nothing before the first. Only a missing
# release counts as that, not GitHub failing to answer.
offered_version() {
  if ! answer=$(gh release view "$manifest_tag" --repo "$repo" 2>&1); then
    case "$answer" in
      *"release not found"*) return 0 ;;
      *) echo "$answer" >&2; return 1 ;;
    esac
  fi
  listed=$(assets "$manifest_tag") || return 1
  echo "$listed" | grep -q "^$manifest " || return 0
  rm -f "out/offered-$manifest"
  gh release download "$manifest_tag" --repo "$repo" --pattern "$manifest" --output "out/offered-$manifest" || return 1
  node -p 'JSON.parse(require("fs").readFileSync(process.argv[1], "utf8")).version' "out/offered-$manifest"
}

offered=$(offered_version) || { echo "cannot read which version the updater offers" >&2; exit 1; }

if [ -n "$upload" ]; then
  published=$(assets "$tag")
  set --
  for arch in x64 arm64; do
    installer=out/windows-$arch/Bee_${version}_$arch-setup.exe
    for file in "$installer" "$installer.sig"; do
      name=$(basename "$file")
      if echo "$published" | grep -qxF "$name $(digest "$file")"; then
        echo "$name is already in $tag"
      elif [ "$offered" = "$version" ]; then
        echo "$name differs from the one in $tag, which the updater offers; release a new version instead" >&2
        exit 1
      else
        set -- "$@" "$file"
      fi
    done
  done
  [ $# -eq 0 ] || gh release upload "$tag" --repo "$repo" --clobber "$@"

  heading="## Desktop app for Windows"
  # The macOS and Windows scripts share the notes: whichever comes first adds them.
  notes_marker="<!-- desktop app notes -->"
  body=out/release-notes-windows.md
  gh release view "$tag" --repo "$repo" --json body --jq .body >"$body"
  if ! grep -qxF "$heading" "$body"; then
    cp "$body" "$body.old"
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
      if [ -n "$notes" ] && ! grep -qxF "$notes_marker" "$body.old"; then
        echo
        echo "$notes_marker"
        cat "$notes"
      fi
    } >>"$body"
    gh release edit "$tag" --repo "$repo" --notes-file "$body"
  fi
  echo "published the Windows app in $tag"
fi

if [ -n "$offer" ]; then
  # Two tags can finish out of order, and an older one can be run again.
  if [ -n "$offered" ] && node -e '
    const [a, b] = process.argv.slice(1).map((v) => v.split(".").map(Number));
    const i = a.findIndex((n, k) => n !== b[k]);
    process.exit(i >= 0 && a[i] > b[i] ? 0 : 1);
  ' "$offered" "$version"; then
    echo "the updater already offers $offered, newer than $version; left as it is"
    exit 0
  fi
  published=$(assets "$tag")
  for arch in x64 arm64; do
    installer=out/windows-$arch/Bee_${version}_$arch-setup.exe
    echo "$published" | grep -qxF "$(basename "$installer") $(digest "$installer")" || { echo "$tag does not have this $(basename "$installer"); upload it first" >&2; exit 1; }
  done
  set --
  [ -n "$notes" ] && set -- --notes "$notes"
  node scripts/updater-manifest.mjs --version "$version" --base-url "https://github.com/$repo/releases/download/$tag" "$@" out/windows-x64/windows-x86_64.json out/windows-arm64/windows-aarch64.json >"out/$manifest"
  if ! gh release view "$manifest_tag" --repo "$repo" >/dev/null 2>&1; then
    gh release create "$manifest_tag" --repo "$repo" --prerelease --latest=false --target "$commit" \
      --title "Bee desktop: update manifest" \
      --notes "Holds the manifests installed Bee desktop apps read to find updates. Download the app from the Bee releases."
  fi
  gh release upload "$manifest_tag" --repo "$repo" --clobber "out/$manifest"
  echo "the updater now offers $version"
fi
