#!/bin/sh
# Maintainer tool: pin restic/rclone versions and record their official
# SHA-256 checksums in agent/internal/manifest/manifest.toml.
#
#   install/update-manifest.sh 0.19.1 1.76.0
#
# Checksums are taken from the upstream SHA256SUMS files over HTTPS. Review
# the diff (and upstream release notes) before committing.
set -eu
[ $# -eq 2 ] || { echo "usage: $0 <restic-version> <rclone-version>" >&2; exit 2; }
R="$1"
C="$2"
OUT="$(dirname "$0")/../agent/internal/manifest/manifest.toml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

curl -fsSL "https://github.com/restic/restic/releases/download/v$R/SHA256SUMS" -o "$TMP/restic"
curl -fsSL "https://downloads.rclone.org/v$C/SHA256SUMS" -o "$TMP/rclone"

# "arm" is one 32-bit build for every Raspberry Pi: restic's "arm" is compiled
# for ARMv6, and rclone calls its ARMv6 (hardware float) build "arm-v6".
rclone_arch() { case "$1" in arm) echo arm-v6 ;; *) echo "$1" ;; esac; }

rsum() { grep " restic_${R}_linux_$1.bz2\$" "$TMP/restic" | cut -d' ' -f1; }
csum() { grep " rclone-v${C}-linux-$(rclone_arch "$1").zip\$" "$TMP/rclone" | cut -d' ' -f1; }

for a in amd64 arm64 arm; do
  [ -n "$(rsum $a)" ] || { echo "restic $R linux/$a not found" >&2; exit 1; }
  [ -n "$(csum $a)" ] || { echo "rclone $C linux/$a not found" >&2; exit 1; }
done

cat >"$OUT" <<TOML
# Pinned engine binaries. Single source of truth for \`sentinel engine install\`
# (used by the installer, the container image and CI) and \`sentinel doctor\`.
# Regenerate with install/update-manifest.sh — never edit hashes by hand.

[restic]
version = "$R"
url = "https://github.com/restic/restic/releases/download/v{version}/restic_{version}_linux_{arch}.bz2"
[restic.sha256]
amd64 = "$(rsum amd64)"
arm64 = "$(rsum arm64)"
arm = "$(rsum arm)"

[rclone]
version = "$C"
url = "https://downloads.rclone.org/v{version}/rclone-v{version}-linux-{arch}.zip"
[rclone.arch] # upstream's name where it differs from ours
arm = "$(rclone_arch arm)"
[rclone.sha256]
amd64 = "$(csum amd64)"
arm64 = "$(csum arm64)"
arm = "$(csum arm)"
TOML
echo "updated $OUT — review with git diff"
