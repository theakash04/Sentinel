#!/usr/bin/env bash
# End-to-end test of both container images with the Compose files in deploy/:
# first start, setup, backup, heartbeat, drill, restore, update, recovery.
#   scripts/container-test.sh [agent-image watchdog-image]     (default: build them)
# Needs Docker with Compose. Everything it creates has a unique name and is
# removed again at the end.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
RUN="sentinel-ctest-$$"
W="$(mktemp -d "/tmp/$RUN.XXXXXX")"
pass() { printf '\033[32m✔ %s\033[0m\n' "$*"; }
fail() { printf '\033[31m✘ %s\033[0m\n' "$*"; A logs --tail 30 2>&1 || true; D logs --tail 30 2>&1 || true; exit 1; }

AGENT_IMAGE="${1:-}" WATCHDOG_IMAGE="${2:-}"
if [ -z "$AGENT_IMAGE" ]; then
  AGENT_IMAGE=sentinel-test-agent WATCHDOG_IMAGE=sentinel-test-watchdog
  docker build -q --target agent -t "$AGENT_IMAGE" "$ROOT" >/dev/null
  docker build -q --target watchdog -t "$WATCHDOG_IMAGE" "$ROOT" >/dev/null
  pass "images built"
fi

mkdir -p "$W"/{agent,watchdog,data}
cp "$ROOT/deploy/agent/compose.yaml" "$W/agent/"
cp "$ROOT/deploy/watchdog/compose.yaml" "$W/watchdog/"
cp "$ROOT/deploy/watchdog/.env.example" "$W/watchdog/.env"
printf 'hello\n' > "$W/data/a.txt"
head -c 300000 /dev/urandom > "$W/data/blob.bin"

# Only what a test needs to differ: names, a shared network, throwaway volumes.
cat > "$W/agent/test.yaml" <<YAML
services:
  agent:
    image: $AGENT_IMAGE
    environment: {SENTINEL_NOTIFY: stdout}
    volumes: ["$W/data:/backup/srv:ro", "restore:/restore", "config:/etc/sentinel", "repo:/repo"]
    networks: [test]
volumes: {restore: , config: , repo: }
networks: {test: {external: true, name: $RUN}}
YAML
cat > "$W/watchdog/test.yaml" <<YAML
services:
  watchdog:
    image: $WATCHDOG_IMAGE
    ports: !override ["127.0.0.1:0:8080"]
    networks: [test]
networks: {test: {external: true, name: $RUN}}
YAML
A() { docker compose -p "$RUN-agent" -f "$W/agent/compose.yaml" -f "$W/agent/test.yaml" "$@"; }
D() { docker compose -p "$RUN-watchdog" -f "$W/watchdog/compose.yaml" -f "$W/watchdog/test.yaml" "$@"; }
in_agent() { A exec -T agent "$@"; }
# has TEXT COMMAND...: the command prints TEXT
has() { local text="$1" out; shift; out="$("$@" 2>&1)" || return 1; [[ "$out" == *"$text"* ]]; }
wait_for() { for _ in $(seq 50); do has "$@" && return; sleep 0.2; done; return 1; }
status() { curl -fsS "http://$(D port watchdog 8080)/status"; }
healthy() {
  wait_for "" D exec -T watchdog sentinel-watchdog healthcheck || fail "the watchdog does not get healthy"
}
cleanup() {
  A down -v -t 5 >/dev/null 2>&1 || true
  D down -v -t 5 >/dev/null 2>&1 || true
  docker network rm "$RUN" >/dev/null 2>&1 || true
}
trap cleanup EXIT
docker network create "$RUN" >/dev/null

# --- first start -----------------------------------------------------------------
D up -d --no-build --quiet-pull 2>/dev/null
healthy
A up -d --no-build 2>/dev/null
wait_for "not set up yet" A logs agent || fail "a new agent container should wait for init"
pass "both containers start before anything is configured"

# --- setup: machine name, interval, no Telegram, watchdog URL, Enter ---------------
printf 'ctest\n1\n\nhttp://watchdog:8080\n\n' | in_agent sentinel init --repository /repo > "$W/init.txt"
grep -q "Generated a 32-character" "$W/init.txt" || fail "init did not finish"
REGISTRATION="$(grep -o 'MACHINE_CTEST=swd1_[A-Za-z0-9_-]*' "$W/init.txt")" || fail "init printed no registration"
echo "$REGISTRATION" >> "$W/watchdog/.env"
D up -d --no-build 2>/dev/null
healthy
has 'reports ctest as "ok"' in_agent sentinel watchdog test || fail "registration not accepted"
wait_for "daemon starting" A logs agent || fail "the agent did not notice its new config"
pass "set up inside the running container, registered with one variable"

# --- backup, drill, restore --------------------------------------------------------
in_agent sentinel run > "$W/run.txt" || fail "backup failed"
grep -q "backup OK" "$W/run.txt" || fail "backup not OK"
has '"state":"ok"' status || fail "the watchdog has no heartbeat"
pass "backup and heartbeat"
in_agent sentinel drill > "$W/drill.txt" || fail "drill failed: $(cat "$W/drill.txt")"
in_agent sentinel doctor > "$W/doctor.txt" || fail "doctor: $(cat "$W/doctor.txt")"
pass "restore drill and doctor"
in_agent sentinel restore latest --path /backup/srv --to /restore/srv --yes > /dev/null || fail "restore failed"
in_agent cat /restore/srv/blob.bin | cmp - "$W/data/blob.bin" || fail "restored file differs"
if in_agent sh -c 'echo x > /backup/srv/new' 2>/dev/null; then fail "the backed-up files must be read-only"; fi
pass "restored byte-identical; the originals are mounted read-only"

# --- a running watchdog accepts new machines; an update keeps the state --------------
has swd1_ D exec -T watchdog sentinel-watchdog machine add other --url http://watchdog:8080 || fail "machine add printed no token"
has '"other"' status || fail "the new machine is not known without a restart"
D up -d --no-build --force-recreate 2>/dev/null
healthy
has '"id":"ctest","state":"ok"' status || fail "state lost: $(status)"
has '"other"' status || fail "machine lost: $(status)"
pass "machine added while running; state survives a new container"

# --- recovery on a machine that has nothing but the kit -------------------------------
in_agent sentinel kit --print > "$W/kit.txt"
A run --rm --no-deps -T -v "$W/kit.txt:/kit.txt:ro" -v "$RUN-fresh:/etc/sentinel" agent \
  recover --kit-file /kit.txt --target /restore/all --yes < /dev/null > "$W/recover.txt" 2>&1 || fail "recover: $(cat "$W/recover.txt")"
docker volume rm "$RUN-fresh" >/dev/null
has hello in_agent cat /restore/all/backup/srv/a.txt || fail "recovered file missing"
has 'id = "ctest"' in_agent cat /restore/all/etc/sentinel/config.toml || fail "recovered settings missing"
pass "recovered files and settings from the Recovery Kit"
printf '\n\033[32mALL CONTAINER CHECKS PASSED\033[0m  (logs in %s)\n' "$W"
