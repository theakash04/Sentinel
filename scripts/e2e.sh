#!/usr/bin/env bash
# End-to-end test with real restic + rclone, unprivileged.
#   scripts/e2e.sh <dir-with-sentinel,sentinel-watchdog,restic,rclone>
# "Google Drive" is an rclone local remote; Telegram is replaced by the
# stdout notifier (SENTINEL_NOTIFY=stdout); the Go watchdog runs on localhost,
# once with a config file and once with environment variables only.
set -euo pipefail
BIN="$(cd "${1:?usage: e2e.sh <bin-dir>}" && pwd)"
W="$(mktemp -d /tmp/sentinel-e2e-run.XXXXXX)"
PORT="${E2E_PORT:-18555}"
export SENTINEL_NOTIFY=stdout
pass() { printf '\033[32m✔ %s\033[0m\n' "$*"; }
fail() { printf '\033[31m✘ %s\033[0m\n' "$*"; exit 1; }
S() { "$BIN/sentinel" --config "$W/etc/config.toml" "$@"; }
WD_PIDS=()
cleanup() { [ "${#WD_PIDS[@]}" -eq 0 ] || kill "${WD_PIDS[@]}" 2>/dev/null || true; }
trap cleanup EXIT

mkdir -p "$W"/{etc,data/app,drive,state,cache,dumps}
SECRET="e2e-secret-0123456789abcdef"

# --- fixture data -----------------------------------------------------------------
echo "DB_PASSWORD=hunter2" > "$W/data/app/.env"
echo "hello" > "$W/data/app/index.html"
mkdir -p "$W/data/app/.git" && echo "ref: refs/heads/main" > "$W/data/app/.git/HEAD"
head -c 2000000 /dev/urandom > "$W/data/app/blob.bin"

# --- configs ------------------------------------------------------------------------
printf '[gdrive]\ntype = local\n' > "$W/etc/rclone.conf"
echo "e2e-repo-password-XYZ" > "$W/etc/repo.pass"
chmod 600 "$W/etc/rclone.conf" "$W/etc/repo.pass"
cat > "$W/etc/config.toml" <<EOF
[machine]
id = "e2e"
[backup]
mode = "paths"
paths = ["$W/data"]
interval_hours = 1
jitter_minutes = 5
dump_dir = "$W/dumps"
[[hooks.pre]]
name = "fake-db-dump"
command = "date > $W/data/app/db-dump.sql"
[repo]
remote = "gdrive"
path = "$W/drive/backups/e2e"
password_file = "$W/etc/repo.pass"
[engine]
restic = "$BIN/restic"
rclone = "$BIN/rclone"
rclone_config = "$W/etc/rclone.conf"
cache_dir = "$W/cache"
[verify]
drill_files = 5
[watchdog]
url = "http://127.0.0.1:$PORT"
secret = "$SECRET"
[state]
dir = "$W/state"
lock_path = "$W/state/run.lock"
EOF
chmod 600 "$W/etc/config.toml"
cat > "$W/watchdog.toml" <<EOF
listen = "127.0.0.1:$PORT"
state_file = "$W/wd-state.json"
check_every_s = 1
[[machine]]
id = "e2e"
secret = "$SECRET"
interval_s = 3600
EOF

wait_up() { # port
  for _ in $(seq 50); do curl -fs "http://127.0.0.1:$1/healthz" >/dev/null 2>&1 && return; sleep 0.1; done
  fail "watchdog on port $1 did not start"
}
"$BIN/sentinel-watchdog" --config "$W/watchdog.toml" > "$W/watchdog.log" 2>&1 &
WD_PIDS+=($!)
wait_up "$PORT"
pass "watchdog up"

# --- init repo (non-interactive path: restic init via engine) ------------------------
RESTIC_PASSWORD_FILE="$W/etc/repo.pass" RCLONE_CONFIG="$W/etc/rclone.conf" \
  "$BIN/restic" -r "rclone:gdrive:$W/drive/backups/e2e" -o rclone.program="$BIN/rclone" init -q
pass "repository created on the rclone remote"

# --- backup ---------------------------------------------------------------------------
S run | tee "$W/run1.txt"
grep -q "backup OK" "$W/run1.txt" || fail "first run not OK"
pass "first backup"
curl -fs "http://127.0.0.1:$PORT/status" -o "$W/status1.json"
grep -q '"state":"ok"' "$W/status1.json" || fail "watchdog did not record heartbeat"
pass "heartbeat accepted, /status ok"

# what Google would see: no plaintext anywhere in the remote
if grep -rqa "hunter2" "$W/drive"; then fail "PLAINTEXT .env found on remote"; fi
if grep -rqa "index.html" "$W/drive"; then fail "plaintext file NAME found on remote"; fi
pass "remote holds only encrypted blobs (no contents, no file names)"

sleep 1
S run --quiet > "$W/run2.txt"
grep -q "backup OK\|no changes" "$W/run2.txt" || fail "second run failed"
pass "second run (only the dump changed): $(head -1 "$W/run2.txt")"

S snapshots | tee "$W/snaps.txt"
[ "$(grep -c '^[0-9a-f]\{8\} ' "$W/snaps.txt")" -ge 1 ] || fail "no snapshots listed"
pass "snapshots listed"

# --- restore ------------------------------------------------------------------------
echo "DB_PASSWORD=CORRUPTED" > "$W/data/app/.env"
S restore latest --path "$W/data/app/.env" --yes
grep -q hunter2 "$W/data/app/.env" || fail "single-file restore did not bring .env back"
pass "single file restored in place (.env)"
S restore latest --path "$W/data/app" --to "$W/restored-app" --yes
cmp "$W/data/app/blob.bin" "$W/restored-app/blob.bin" || fail "folder restore differs"
[ -f "$W/restored-app/.git/HEAD" ] || fail "dotfolder missing from restore"
pass "folder restored to a safe target (byte-identical, dotfiles included)"

# --- verification -------------------------------------------------------------------
S verify && pass "integrity check"
S drill && pass "restore drill"

# --- doctor -------------------------------------------------------------------------
S doctor || true
S status && pass "status"

# --- failure path → watchdog consecutive-failure alert -----------------------------
mv "$W/etc/repo.pass" "$W/etc/repo.pass.bak"
echo wrong > "$W/etc/repo.pass"; chmod 600 "$W/etc/repo.pass"
S run > "$W/fail1.txt" 2>&1 || true
S run > "$W/fail2.txt" 2>&1 || true
grep -q "BACKUP FAILED" "$W/fail1.txt" || fail "failure not reported"
sleep 1
grep -q 'kind=failures' "$W/watchdog.log" || fail "watchdog did not alert on consecutive failures"
pass "failed runs reported locally and watchdog alerted (2 in a row)"
mv "$W/etc/repo.pass.bak" "$W/etc/repo.pass"

# --- a watchdog without a config file, as on container and serverless hosts ----------
PORT2=$((PORT + 1))
cp "$W/etc/config.toml" "$W/etc/config.toml.bak"
S watchdog connect "http://127.0.0.1:$PORT2" > "$W/connect.txt" < /dev/null
REGISTRATION="$(grep -o 'MACHINE_E2E=swd1_[A-Za-z0-9_-]*' "$W/connect.txt")" || fail "connect printed no registration"
env "$REGISTRATION" PORT="$PORT2" STATE_URL="$W/wd2-state.json" SENTINEL_WD_CONFIG="$W/none.toml" \
  "$BIN/sentinel-watchdog" > "$W/watchdog2.log" 2>&1 &
WD_PIDS+=($!)
wait_up "$PORT2"
S watchdog test | tee "$W/connect-test.txt"
grep -q 'reports e2e as "ok"' "$W/connect-test.txt" || fail "machine registered by environment variable not accepted"
mv "$W/etc/config.toml.bak" "$W/etc/config.toml"
pass "machine registered with one environment variable"

# --- disaster recovery from the kit -------------------------------------------------
S kit --print > "$W/kit.txt"
grep -q "PASSWORD:  e2e-repo-password-XYZ" "$W/kit.txt" || fail "kit missing password"
mkdir -p "$W/new/etc"
cp "$W/etc/rclone.conf" "$W/new/etc/rclone.conf"
printf 'y\n\n' | "$BIN/sentinel" --config "$W/new/etc/config.toml" recover \
  --kit-file "$W/kit.txt" --mode dir --target "$W/recovered" --yes \
  --restic "$BIN/restic" --rclone "$BIN/rclone" | tail -5
cmp "$W/data/app/blob.bin" "$W/recovered$W/data/app/blob.bin" || fail "recovered blob differs"
grep -q hunter2 "$W/recovered$W/data/app/.env" || fail "recovered .env wrong"
pass "recover from Recovery Kit on a 'fresh' machine (mode dir)"

# --- escape hatch: vanilla restic, no Sentinel --------------------------------------
RESTIC_PASSWORD="e2e-repo-password-XYZ" RCLONE_CONFIG="$W/etc/rclone.conf" \
  "$BIN/restic" -r "rclone:gdrive:$W/drive/backups/e2e" -o rclone.program="$BIN/rclone" snapshots --compact | tail -3
pass "vanilla restic reads the repo (no lock-in)"

S audit | tail -8
printf '\n\033[32mALL E2E CHECKS PASSED\033[0m  (workdir %s)\n' "$W"
