#!/bin/sh
# Installs one Windows installer, starts the app and installs a second one over
# it while it and its bee run, the way an update or a person would. Then it
# removes the app, again while it runs. Used by the Windows workflow.
#
#   sh scripts/test-windows-installer.sh <first-setup.exe> <second-setup.exe> <second version>
#
# It installs for the current user and removes that again: run it only on a
# machine where Bee is not installed.
set -eu
first=$1 second=$2 version=$3
app=$(cygpath "$LOCALAPPDATA")/Bee

fail() {
  echo "$1" >&2
  tasklist.exe | grep -i bee >&2 || true
  exit 1
}
running() { tasklist.exe //FI "IMAGENAME eq $1" //NH | grep -qi "$1"; }
wait_until_running() {
  tries=0
  until running "$1"; do
    tries=$((tries + 1))
    [ $tries -lt 60 ] || fail "$1 did not start"
    sleep 1
  done
}
# The working directory must not be the one being installed or removed.
start_app() {
  (cd / && "$app/bee-desktop.exe" >/dev/null 2>&1 &)
  wait_until_running bee-desktop.exe
  wait_until_running bee.exe
}

[ ! -e "$app" ] || fail "$app already exists"

echo "== install"
"$first" //S
[ -f "$app/bee-desktop.exe" ] || fail "the app was not installed in $app"
start_app

echo "== install over the running app"
started=$(date +%s)
"$second" //S //UPDATE || fail "the second installer failed with $?"
echo "took $(($(date +%s) - started))s"
"$app/bee.exe" version
"$app/bee.exe" version | grep -qF "bee $version " || fail "bee.exe was not replaced"
start_app

echo "== uninstall the running app"
# Run in place, an uninstaller copies itself elsewhere and returns at once;
# _?= makes it stay, and so leaves its own file behind.
"$app/uninstall.exe" //S "_?=$(cygpath -w "$app")" || fail "the uninstaller failed with $?"
[ ! -e "$app/bee.exe" ] || fail "bee.exe was left behind"
[ ! -e "$app/bee-desktop.exe" ] || fail "bee-desktop.exe was left behind"
! running bee.exe || fail "bee.exe still runs"
rm -f "$app/uninstall.exe"
rmdir "$app" || fail "the uninstaller left files behind: $(ls -A "$app")"
echo "ok"
