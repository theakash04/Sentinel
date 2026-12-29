#!/bin/sh
# Sentinel watchdog installer — https://github.com/sentinel-backup/sentinel
#
#   curl -fsSL https://github.com/sentinel-backup/sentinel/releases/latest/download/install-watchdog.sh | sudo sh
#
# Installs /usr/local/bin/sentinel-watchdog (checksum-verified), then starts the
# interactive setup: HTTPS via Caddy, Telegram alerts, dashboard, systemd
# service. Re-run any time to upgrade; an existing setup is kept and restarted.
#
# Run it on a machine that does NOT host the servers it watches.
#
# Environment:
#   SENTINEL_VERSION           release tag to install (default: latest)
#   SENTINEL_WATCHDOG_BINARY   use this local binary instead of downloading
#   SENTINEL_REPO              GitHub repo (default: sentinel-backup/sentinel)
#   SENTINEL_NO_SETUP=1        install only; run `sentinel-watchdog setup` yourself
set -eu

REPO="${SENTINEL_REPO:-sentinel-backup/sentinel}"
VERSION="${SENTINEL_VERSION:-latest}"
BIN=/usr/local/bin
CONFIG=/etc/sentinel-watchdog/watchdog.toml

say() { printf '%s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }
need() { command -v "$1" >/dev/null 2>&1 || die "'$1' is required"; }

[ "$(id -u)" -eq 0 ] || die "run as root: curl -fsSL …/install-watchdog.sh | sudo sh"
[ "$(uname -s)" = "Linux" ] || die "the watchdog binary supports Linux only (or use the Cloudflare Worker)"
need curl
need sha256sum

case "$(uname -m)" in
  x86_64 | amd64) ARCH=amd64 ;;
  aarch64 | arm64) ARCH=arm64 ;;
  armv6l | armv7l | armv8l) ARCH=arm ;;
  *) die "unsupported architecture $(uname -m) (amd64, arm64 and 32-bit ARMv6 or newer are supported)" ;;
esac
# uname reports the kernel. Raspberry Pi OS often pairs a 64-bit kernel with a
# 32-bit system; install the build that matches the system.
if [ "$ARCH" = arm64 ] && [ "$(getconf LONG_BIT 2>/dev/null || echo 64)" = 32 ]; then ARCH=arm; fi

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT INT TERM

fetch() { curl -fsSL --proto '=https' --tlsv1.2 --retry 3 -o "$2" "$1"; }

if [ -n "${SENTINEL_WATCHDOG_BINARY:-}" ]; then
  say "→ using local binary $SENTINEL_WATCHDOG_BINARY"
  cp "$SENTINEL_WATCHDOG_BINARY" "$TMP/sentinel-watchdog"
else
  if [ "$VERSION" = latest ]; then
    BASE="https://github.com/$REPO/releases/latest/download"
  else
    BASE="https://github.com/$REPO/releases/download/$VERSION"
  fi
  say "→ downloading sentinel-watchdog ($VERSION, linux/$ARCH)"
  fetch "$BASE/sentinel-watchdog_linux_$ARCH" "$TMP/sentinel-watchdog"
  fetch "$BASE/SHA256SUMS" "$TMP/SHA256SUMS"
  SUM="$(grep " sentinel-watchdog_linux_$ARCH\$" "$TMP/SHA256SUMS" | cut -d' ' -f1)"
  [ -n "$SUM" ] || die "sentinel-watchdog_linux_$ARCH missing from SHA256SUMS"
  [ "$(sha256sum "$TMP/sentinel-watchdog" | cut -d' ' -f1)" = "$SUM" ] ||
    die "checksum mismatch for sentinel-watchdog — refusing to install"
fi
chmod 0755 "$TMP/sentinel-watchdog"
"$TMP/sentinel-watchdog" version >/dev/null 2>&1 || die "downloaded binary does not run on this machine"
install -m 0755 "$TMP/sentinel-watchdog" "$BIN/sentinel-watchdog"
say "✔ $("$BIN/sentinel-watchdog" version)"

if [ -f "$CONFIG" ]; then
  # Upgrade: refresh the unit (it may have changed) and restart.
  "$BIN/sentinel-watchdog" check || die "existing config is invalid; fix it, then: systemctl restart sentinel-watchdog"
  if systemctl is-enabled --quiet sentinel-watchdog 2>/dev/null; then
    "$BIN/sentinel-watchdog" install-service
    say "→ refreshed and restarted sentinel-watchdog.service"
  fi
  say "  Existing setup kept. Manage machines with: sudo sentinel-watchdog machine add|list|remove"
  exit 0
fi

if [ "${SENTINEL_NO_SETUP:-0}" = 1 ]; then
  say "  Next: sudo sentinel-watchdog setup"
  exit 0
fi

# `curl | sh` feeds the script on stdin, so the setup reads from the terminal.
if [ -r /dev/tty ] && [ -w /dev/tty ] && (: </dev/tty) 2>/dev/null; then
  say ""
  exec "$BIN/sentinel-watchdog" setup </dev/tty >/dev/tty 2>&1
fi
say "  No terminal available. Next: sudo sentinel-watchdog setup"
