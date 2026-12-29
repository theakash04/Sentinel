#!/bin/sh
# Sentinel installer — https://github.com/sentinel-backup/sentinel
#
#   curl -fsSL https://get.sentinel.sh | sh
#
# Installs /usr/local/bin/sentinel plus the restic and rclone versions pinned
# in that sentinel release, each verified against a SHA-256 checksum, into
# /usr/local/lib/sentinel/. Re-run any time to upgrade or repair.
#
# Environment:
#   SENTINEL_VERSION   release tag to install (default: latest)
#   SENTINEL_BINARY    use this local sentinel binary instead of downloading
#   SENTINEL_REPO      GitHub repo (default: sentinel-backup/sentinel)
set -eu

REPO="${SENTINEL_REPO:-sentinel-backup/sentinel}"
VERSION="${SENTINEL_VERSION:-latest}"
LIB=/usr/local/lib/sentinel
BIN=/usr/local/bin

say() { printf '%s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }
need() { command -v "$1" >/dev/null 2>&1 || die "'$1' is required"; }

[ "$(id -u)" -eq 0 ] || die "run as root: curl -fsSL https://get.sentinel.sh | sudo sh"
[ "$(uname -s)" = "Linux" ] || die "Sentinel supports Linux only"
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

verify() { # file sha256
  [ "$(sha256sum "$1" | cut -d' ' -f1)" = "$2" ] ||
    die "checksum mismatch for $(basename "$1") — refusing to install"
}

# 1. sentinel itself ------------------------------------------------------------
if [ -n "${SENTINEL_BINARY:-}" ]; then
  say "→ using local binary $SENTINEL_BINARY"
  cp "$SENTINEL_BINARY" "$TMP/sentinel"
else
  if [ "$VERSION" = latest ]; then
    BASE="https://github.com/$REPO/releases/latest/download"
  else
    BASE="https://github.com/$REPO/releases/download/$VERSION"
  fi
  say "→ downloading sentinel ($VERSION, linux/$ARCH)"
  fetch "$BASE/sentinel_linux_$ARCH" "$TMP/sentinel"
  fetch "$BASE/SHA256SUMS" "$TMP/SHA256SUMS"
  SUM="$(grep " sentinel_linux_$ARCH\$" "$TMP/SHA256SUMS" | cut -d' ' -f1)"
  [ -n "$SUM" ] || die "sentinel_linux_$ARCH missing from SHA256SUMS"
  verify "$TMP/sentinel" "$SUM"
fi
chmod 0755 "$TMP/sentinel"

"$TMP/sentinel" version >/dev/null 2>&1 || die "the downloaded sentinel does not run on this machine (linux/$ARCH)"

# 2. pinned engines ----------------------------------------------------------------
# The versions and hashes are compiled into sentinel, which downloads, verifies
# and unpacks them, and records the hashes `sentinel doctor` re-checks.
"$TMP/sentinel" engine install --dir "$LIB"

# 3. install -------------------------------------------------------------------------
install -m 0755 "$TMP/sentinel" "$BIN/sentinel"

if ! command -v fusermount3 >/dev/null 2>&1 && ! command -v fusermount >/dev/null 2>&1; then
  say "  note: install 'fuse3' if you want to use \`sentinel mount\`"
fi

if systemctl is-active --quiet sentinel 2>/dev/null; then
  systemctl restart sentinel
  say "→ restarted running sentinel.service"
fi

say ""
say "✔ $("$BIN/sentinel" version)"
if [ -f /etc/sentinel/config.toml ]; then
  say "  Existing config found. Check everything with: sudo sentinel doctor"
else
  say "  Next: sudo sentinel init        (or: sudo sentinel recover   to rebuild a lost server)"
fi
