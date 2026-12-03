#!/bin/sh
# Regenerates the app and tray icons from the SVG sources in
# src-tauri/icons/src. Needs rsvg-convert (librsvg) and the Tauri CLI.
#   sh scripts/build-icons.sh
set -eu
cd "$(dirname "$0")/.."
icons=src-tauri/icons
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# Tray: 44 px, which macOS shows at 22 pt on a Retina display; other trays
# scale it. Each state comes in two: a dark mark for a light menu bar or
# taskbar, and a white mark for a dark one. The badge colours stay the same.
for state in good attention paused off; do
  rsvg-convert -w 44 -h 44 "$icons/src/tray-$state.svg" -o "$icons/tray-$state-light.png"
  sed 's/#1C1C1E/#FFFFFF/' "$icons/src/tray-$state.svg" > "$work/tray-$state-dark.svg"
  rsvg-convert -w 44 -h 44 "$work/tray-$state-dark.svg" -o "$icons/tray-$state-dark.png"
done

# App icon: every size the bundle lists, from one 1024 px rendering.
rsvg-convert -w 1024 -h 1024 "$icons/src/app.svg" -o "$icons/source.png"
npx tauri icon "$icons/source.png" -o "$work" >/dev/null 2>&1
for name in 32x32.png 64x64.png 128x128.png 128x128@2x.png icon.png icon.icns icon.ico; do
  cp "$work/$name" "$icons/$name"
done
echo "icons written to $icons"
