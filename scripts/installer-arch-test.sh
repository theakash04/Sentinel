#!/bin/sh
# Checks the architecture detection in both installers against every kernel and
# system combination we support, without needing the hardware.
#
# The snippet under test is cut out of each installer and run with stand-ins
# for uname and getconf, so shellcheck cannot see that these are used.
# shellcheck disable=SC2329,SC2034
set -eu
cd "$(dirname "$0")/.."
fail=0

check() { # script kernel(uname -m) bits(getconf LONG_BIT) expected
  script="$1" kernel="$2" bits="$3" want="$4"
  got="$(
    uname() { echo "$kernel"; }
    getconf() { [ "$bits" != none ] && echo "$bits"; }
    die() { echo unsupported; exit 0; }
    # shellcheck disable=SC2016
    eval "$(sed -n '/^case "$(uname -m)" in/,/LONG_BIT/p' "$script")"
    echo "$ARCH"
  )"
  if [ "$got" = "$want" ]; then
    echo "✔ $(basename "$script"): $kernel kernel, $bits-bit system → $want"
  else
    echo "✘ $(basename "$script"): $kernel kernel, $bits-bit system → $got, want $want"
    fail=1
  fi
}

for s in install/install.sh install/install-watchdog.sh; do
  check $s x86_64 64 amd64
  check $s aarch64 64 arm64
  check $s aarch64 32 arm     # Raspberry Pi OS: 64-bit kernel, 32-bit system
  check $s aarch64 none arm64 # no getconf (some minimal images)
  check $s armv7l 32 arm
  check $s armv6l 32 arm      # Pi 1, Pi Zero
  check $s armv8l 32 arm
  check $s riscv64 64 unsupported
  check $s armv5tel 32 unsupported
done
exit $fail
