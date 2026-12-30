#!/bin/sh
# Publishes a built Windows release of the desktop app on GitHub.
#
#   BEE_VERSION=1.2.3 sh scripts/publish-windows.sh [upload]
#   sh scripts/publish-windows.sh offer
#
# upload  adds the installers and their update signatures to the release
#         v<version>, which must exist, and a section on the app to its notes
#         once. It expects both architectures built by
#         scripts/package-windows.sh with that version and the updater key:
#         out/windows-x64/ and out/windows-arm64/.
# offer   points the app's updater at the newest release that has all of these
#         files, through latest-windows.json in the release desktop-latest, whose
#         address is built into the app. It reads everything from GitHub, so it
#         does not matter which tag it runs for, and it repairs a manifest that
#         is missing.
#
# Without either word it does both. Windows has a manifest of its own, so neither
# system's release waits for the other's or takes its update away.
#
# Running it again after a failure is safe. Once a release has all its files
# they are never replaced: apps check them against the signatures in the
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
version=${BEE_VERSION:-}
repo=${BEE_REPOSITORY:-tokhive/bee}
manifest_tag="desktop-latest"
notes=${BEE_RELEASE_NOTES:-}
mkdir -p out

digest() {
  echo "sha256:$(shasum -a 256 "$1" | cut -d ' ' -f 1)"
}

# A release's files, one per line: name, state and SHA-256 digest. The state is
# "uploaded" unless the upload broke off.
assets() {
  gh api "repos/$repo/releases/tags/$1" --jq '.assets[] | "\(.name) \(.state) \(.digest // "")"'
}

# The digest of the uploaded file $2 of the release $1, whose digest GitHub gave
# as $3. It may give none, for old files; then the file itself is read.
published_digest() {
  if [ -n "$3" ]; then echo "$3"; return; fi
  gh release download "$1" --repo "$repo" --pattern "$2" --output out/published-file --clobber || return 1
  digest out/published-file
}

upload() {
  [ -n "$version" ] || { echo "set BEE_VERSION=major.minor.patch" >&2; exit 2; }
  tag=v$version
  git rev-parse --verify --quiet "refs/tags/$tag^{commit}" >/dev/null || { echo "no tag $tag" >&2; exit 1; }
  gh release view "$tag" --repo "$repo" >/dev/null 2>&1 || { echo "no release $tag; pushing the tag publishes it" >&2; exit 1; }
  for arch in x64 arm64; do
    installer=out/windows-$arch/Bee_${version}_$arch-setup.exe
    for file in "$installer" "$installer.sig"; do
      [ -f "$file" ] || { echo "missing $file; build it with scripts/package-windows.sh and the updater key" >&2; exit 1; }
    done
  done
  # Installed apps would refuse files signed with another key, and published ones
  # are not replaced.
  node scripts/verify-update.mjs --version "$version" "out/windows-x64/Bee_${version}_x64-setup.exe" "out/windows-arm64/Bee_${version}_arm64-setup.exe"

  published=$(assets "$tag")
  present=0
  different=
  set --
  for arch in x64 arm64; do
    installer=out/windows-$arch/Bee_${version}_$arch-setup.exe
    for file in "$installer" "$installer.sig"; do
      name=$(basename "$file")
      state=$(echo "$published" | awk -v name="$name" '$1 == name { print $2 }')
      if [ "$state" = uploaded ]; then
        present=$((present + 1))
        there=$(published_digest "$tag" "$name" "$(echo "$published" | awk -v name="$name" '$1 == name { print $3 }')") || { echo "cannot read $name in $tag" >&2; exit 1; }
        if [ "$there" = "$(digest "$file")" ]; then
          echo "$name is already in $tag"
          continue
        fi
      fi
      [ -z "$state" ] || different="$different $name"
      set -- "$@" "$file"
    done
  done
  if [ -n "$different" ]; then
    if [ $present -eq 4 ]; then
      echo "$tag already has all its Windows files, and these differ:$different; release a new version instead" >&2
      exit 1
    fi
    # Left by an upload that failed. They go first, so that the release never
    # looks complete with files of two builds.
    for name in $different; do
      gh release delete-asset "$tag" "$name" --repo "$repo" --yes
    done
  fi
  [ $# -eq 0 ] || gh release upload "$tag" --repo "$repo" "$@"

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
}

# The newest release that has both installers and their signatures.
newest_release() {
  gh api "repos/$repo/releases?per_page=100" --jq '
    [ .[]
      | select((.draft or .prerelease) | not)
      | select(.tag_name | test("^v[0-9]+\\.[0-9]+\\.[0-9]+$"))
      | .tag_name[1:] as $v
      | [.assets[] | select(.state == "uploaded") | .name] as $names
      | select(["x64-setup.exe", "x64-setup.exe.sig", "arm64-setup.exe", "arm64-setup.exe.sig"] | all("Bee_\($v)_\(.)" as $name | $names | index([$name]) != null))
      | $v ]
    | max_by(split(".") | map(tonumber)) // empty'
}

rename_asset() {
  gh api --method PATCH "repos/$repo/releases/assets/$1" -f name="$2" >/dev/null
}

asset_id() {
  gh api "repos/$repo/releases/tags/$manifest_tag" --jq ".assets[] | select(.name == \"$1\") | .id"
}

offer() {
  newest=$(newest_release)
  [ -n "$newest" ] || { echo "no release has the Windows installers yet" >&2; exit 1; }
  # The macOS script creates it too, perhaps at the same moment: what counts is
  # that it exists afterwards.
  if ! gh release view "$manifest_tag" --repo "$repo" >/dev/null 2>&1; then
    gh release create "$manifest_tag" --repo "$repo" --prerelease --latest=false \
      --title "Bee desktop: update manifest" \
      --notes "Holds the manifests installed Bee desktop apps read to find updates. Download the app from the Bee releases." ||
      gh release view "$manifest_tag" --repo "$repo" >/dev/null
  fi

  current=$(asset_id latest-windows.json)
  previous=$(asset_id latest-windows.previous.json)
  if [ -z "$current" ] && [ -n "$previous" ]; then
    echo "an earlier run broke off; putting the manifest before it back first"
    rename_asset "$previous" latest-windows.json
    current=$previous previous=
  fi
  if [ -n "$current" ]; then
    gh release download "$manifest_tag" --repo "$repo" --pattern latest-windows.json --output out/offered-windows.json --clobber
    # Never backwards, even if the newest release was withdrawn.
    if node -e '
      const parse = (v) => v.split(".").map(Number);
      const a = parse(JSON.parse(require("fs").readFileSync(process.argv[1], "utf8")).version), b = parse(process.argv[2]);
      const i = a.findIndex((n, k) => n !== b[k]);
      process.exit(i < 0 || a[i] > b[i] ? 0 : 1);
    ' out/offered-windows.json "$newest"; then
      echo "the updater already offers $newest or a newer version"
      return
    fi
  fi

  # From the published signatures, not from a build at hand.
  set --
  [ -n "$notes" ] && [ "$newest" = "$version" ] && set -- --notes "$notes"
  for pair in x64:windows-x86_64 arm64:windows-aarch64; do
    file=Bee_${newest}_${pair%%:*}-setup.exe
    gh release download "v$newest" --repo "$repo" --pattern "$file.sig" --output "out/offered.sig" --clobber
    node -e '
      const fs = require("fs");
      const [signature, file, entry] = process.argv.slice(1);
      fs.writeFileSync(entry, JSON.stringify({ signature: fs.readFileSync(signature, "utf8").trim(), file }));
    ' out/offered.sig "$file" "out/${pair##*:}.json"
    set -- "$@" "out/${pair##*:}.json"
  done
  node scripts/updater-manifest.mjs --version "$newest" --base-url "https://github.com/$repo/releases/download/v$newest" "$@" >out/latest-windows.next.json

  # Uploaded under another name and renamed into place: replacing a file by
  # uploading deletes it first, and an upload that then failed would leave
  # installed apps without a manifest. The one before stays as a copy, which the
  # app reads when it finds no latest-windows.json (tauri.windows.conf.json).
  gh release upload "$manifest_tag" --repo "$repo" --clobber out/latest-windows.next.json
  there=$(assets "$manifest_tag" | awk '$1 == "latest-windows.next.json" && $2 == "uploaded" { print $3 }')
  [ "$(published_digest "$manifest_tag" latest-windows.next.json "$there")" = "$(digest out/latest-windows.next.json)" ] || { echo "the uploaded manifest is not the one written here" >&2; exit 1; }
  next=$(asset_id latest-windows.next.json)
  if [ -n "$current" ]; then
    if [ -n "$previous" ]; then
      gh release delete-asset "$manifest_tag" latest-windows.previous.json --repo "$repo" --yes
    fi
    rename_asset "$current" latest-windows.previous.json || true
  fi
  rename_asset "$next" latest-windows.json || true
  # What counts is what GitHub has now: a rename can work although its answer
  # is lost.
  there=$(asset_id latest-windows.json)
  if [ "$there" != "$next" ]; then
    if [ -z "$there" ] && [ -n "$current" ]; then rename_asset "$current" latest-windows.json; fi
    echo "could not put the new manifest in place; run this again" >&2
    exit 1
  fi
  echo "the updater now offers $newest"
}

if [ -n "$upload" ]; then upload; fi
if [ -n "$offer" ]; then offer; fi
