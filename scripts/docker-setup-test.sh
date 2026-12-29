#!/bin/sh
# Checks that install/docker-setup.sh still turns the compose files of this
# checkout into valid ones. Starts nothing.
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT INT TERM
mkdir "$tmp/data" "$tmp/more data"

setup() { # directory arguments...
  dir=$1
  shift
  SENTINEL_FILES="$root" SENTINEL_START=0 SENTINEL_REPO=Some-Owner/repo \
    SENTINEL_DIR="$tmp/$dir" sh "$root/install/docker-setup.sh" "$@" >/dev/null
}
fail() { echo "FAIL: $*" >&2; exit 1; }

setup wd watchdog
setup wd watchdog # again: an update
grep -qx '    image: ghcr.io/some-owner/sentinel-watchdog:edge' "$tmp/wd/compose.yaml" || fail "watchdog image"
[ "$(stat -c %a "$tmp/wd/.env")" = 600 ] || fail ".env is readable by others"
(cd "$tmp/wd" && docker compose config -q) || fail "watchdog compose.yaml"

setup ag agent "$tmp/data" "$tmp/more data/"
grep -qxF "      - \"$tmp/more data:/backup$tmp/more data:ro\"" "$tmp/ag/compose.yaml" || fail "folders"
! grep -q '^      - /srv:' "$tmp/ag/compose.yaml" || fail "example folder left in"
(cd "$tmp/ag" && docker compose config -q) || fail "agent compose.yaml"
SENTINEL_VERSION=v1.2.3 setup ag agent
grep -qx '    image: ghcr.io/some-owner/sentinel:v1.2.3' "$tmp/ag/compose.yaml" || fail "update"

! setup none agent 2>/dev/null || fail "agent without folders"
! setup bad agent relative/path 2>/dev/null || fail "relative folder"
[ ! -e "$tmp/bad/compose.yaml" ] || fail "half set up after an error"
echo "docker-setup ok"
