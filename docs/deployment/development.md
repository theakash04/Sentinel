# Development: set up and start

How to build, test and run the whole stack on your own machine, as a normal
user, with no root, Google account or Telegram needed. "Google Drive" is a
local folder, Telegram messages print to the terminal, and the watchdog runs
on localhost.

For deploying to real servers, see [production.md](production.md).

---

## 1. Prerequisites

| Tool | Version | Needed for |
|---|---|---|
| Go | 1.26+ (see `go.mod`) | Agent and Go watchdog |
| Node.js + npm | 22.19+ | TypeScript watchdog (Cloudflare, Netlify, Vercel) |
| Docker | optional | Container and Lambda tests |
| make, curl | any | Build and the end-to-end test |
| shellcheck | optional | `make lint` |
| fuse3 | optional | Trying `sentinel mount` |

Linux is required to run the agent (it's Linux-only). The Go code and its
unit tests also build on macOS.

## 2. Get the code and build

```sh
git clone https://github.com/<org>/<repo>.git sentinel
cd sentinel
make build            # → dist/sentinel, dist/sentinel-watchdog
dist/sentinel version
```

Builds are static (`CGO_ENABLED=0`). SQLite is the pure-Go `modernc.org/sqlite`,
so no C toolchain is needed.

## 3. Run the tests

```sh
make test-go          # go vet + go test ./...
make test-worker      # vitest + tsc for the TypeScript watchdog
make lint             # gofmt + shellcheck
```

| Test | How |
|---|---|
| Unit tests | `go test ./...` |
| Race detector | `go test -race ./...` |
| Real-restic integration test | `SENTINEL_TEST_RESTIC=$PWD/.dev/bin/restic go test ./agent/internal/engine/` (binaries from step 4.1) |
| 32-bit | `GOARCH=386 CGO_ENABLED=0 go test ./...` |
| Watchdog processes that are stopped and started (1 min) | `SENTINEL_TEST_SLOW=1 go test ./watchdog/cmd/...` |
| TypeScript watchdog | `make test-worker`. It runs the same checks on Cloudflare's local runtime and Netlify's local storage. Set `TEST_REDIS=127.0.0.1:6379` (a throwaway Redis) to include Vercel |
| Container images | `scripts/container-test.sh` |
| AWS Lambda and S3 | `scripts/lambda-test.sh` |
| Full end-to-end | `scripts/e2e.sh .dev/bin` (step 6) |

The Go and TypeScript watchdogs share the vectors in `watchdog/testdata/`. If
you change the protocol or a rule, update the vectors, and both test suites
must pass.

---

## 4. Start a local dev stack

Everything lives in `.dev/` inside the repo, which git ignores. Run these from
the repo root.

### 4.1 Fetch the pinned restic and rclone

The binary itself knows the pinned versions and checksums, and downloads,
verifies and unpacks them:

```sh
mkdir -p .dev/bin
cp dist/sentinel dist/sentinel-watchdog .dev/bin/
dist/sentinel engine install --dir .dev/bin    # add --arch arm64 or arm for another machine
```

### 4.2 Create the sandbox config

```sh
D="$PWD/.dev"
mkdir -p "$D"/{etc,data,drive,state,cache,dumps}
echo "hello" > "$D/data/index.html"
echo "SECRET=dev" > "$D/data/.env"

printf '[gdrive]\ntype = local\n' > "$D/etc/rclone.conf"     # "Google Drive" = a local folder
echo "dev-repo-password" > "$D/etc/repo.pass"
chmod 600 "$D/etc/rclone.conf" "$D/etc/repo.pass"

cat > "$D/etc/config.toml" <<EOF
[machine]
id = "dev"

[backup]
mode = "paths"
paths = ["$D/data"]
interval_hours = 0.25          # the minimum: every 15 minutes
jitter_minutes = 1
dump_dir = "$D/dumps"

[repo]
remote = "gdrive"
path = "$D/drive/backups/dev"
password_file = "$D/etc/repo.pass"

[engine]
restic = "$D/bin/restic"
rclone = "$D/bin/rclone"
rclone_config = "$D/etc/rclone.conf"
cache_dir = "$D/cache"

[verify]
drill_files = 5

[watchdog]
url = "http://127.0.0.1:18080"
secret = "dev-secret-0123456789abcdef"

[state]
dir = "$D/state"
lock_path = "$D/state/run.lock"
EOF
chmod 600 "$D/etc/config.toml"

cat > "$D/watchdog.toml" <<EOF
listen = "127.0.0.1:18080"
state_file = "$D/wd-state.json"
check_every_s = 10

[ui]
password = "dev-dashboard-password"   # dashboard at http://127.0.0.1:18080/ (user: admin)

[[machine]]
id = "dev"
secret = "dev-secret-0123456789abcdef"
interval_s = 900
EOF
```

Create the encrypted repository:

```sh
RESTIC_PASSWORD_FILE="$D/etc/repo.pass" RCLONE_CONFIG="$D/etc/rclone.conf" \
  "$D/bin/restic" -r "rclone:gdrive:$D/drive/backups/dev" \
  -o rclone.program="$D/bin/rclone" init
```

Because the config isn't at the default `/etc/sentinel/config.toml`, the agent
doesn't require root.

### 4.3 Start it

Use three terminals. In each one, first run:

```sh
D="$PWD/.dev"
export SENTINEL_CONFIG="$D/etc/config.toml"   # instead of --config on every command
export SENTINEL_NOTIFY=stdout                  # print Telegram messages instead of sending them
```

**Terminal 1: the watchdog**

```sh
.dev/bin/sentinel-watchdog --config "$D/watchdog.toml"
```

**Terminal 2: the agent daemon** (scheduler and housekeeping)

```sh
.dev/bin/sentinel daemon --debug
```

**Terminal 3: drive it by hand**

```sh
.dev/bin/sentinel run                  # back up now
.dev/bin/sentinel status
.dev/bin/sentinel snapshots
.dev/bin/sentinel restore latest --path "$D/data/.env" --to /tmp/dev-restore --yes
.dev/bin/sentinel verify
.dev/bin/sentinel drill
.dev/bin/sentinel doctor               # root/systemd/Telegram checks will warn; that's expected
.dev/bin/sentinel audit
curl -s http://127.0.0.1:18080/status  # the watchdog's view (JSON)
# or open http://127.0.0.1:18080/ in a browser: user admin, password dev-dashboard-password
```

To check that the "Drive" holds no plaintext, run
`grep -r SECRET=dev .dev/drive`. It should print nothing.

### 4.4 Optional: real Telegram

Create a throwaway bot with @BotFather, then add this to `.dev/etc/config.toml`
and restart the daemon **without** `SENTINEL_NOTIFY=stdout`:

```toml
[telegram]
token = "123456:ABC…"
allowed_chat_ids = [123456789]   # from https://api.telegram.org/bot<TOKEN>/getUpdates
```

The daemon then also runs the bot, so `/status`, `/run`, `/restore` and the
other commands work against your sandbox. Add the same `[telegram]` section
(`token`, `chat_ids`) to `watchdog.toml` to receive watchdog alerts.

### 4.5 Optional: run the Cloudflare Worker locally

```sh
cd watchdog/worker
npm ci
cat > .dev.vars <<'EOF'
MACHINE_DEV={"id":"dev","secret":"dev-secret-0123456789abcdef","interval_s":900}
UI_PASSWORD=dev-dashboard-password
EOF
npx wrangler dev                       # http://127.0.0.1:8787, with local storage
```

Point the agent at it with `[watchdog] url = "http://127.0.0.1:8787"` and run
`sentinel run`. Trigger the cron (dead-man check and digest) by hand with:

```sh
npx wrangler dev --test-scheduled
curl "http://127.0.0.1:8787/__scheduled?cron=*/15+*+*+*+*"
```

Add `TELEGRAM_TOKEN` and `TELEGRAM_CHAT_IDS` to `.dev.vars` to receive real
alerts. `.dev.vars` holds secrets; never commit it.

### 4.6 Things worth trying

| Scenario | How |
|---|---|
| Failure alert | Put a wrong password in `.dev/etc/repo.pass`, then `sentinel run` twice. The watchdog logs `kind=failures` |
| Dead-man alert | Stop the daemon and wait `2 × 900 s + 1800 s` (about 1 hour), or lower `grace_s` and `interval_s` in `watchdog.toml` |
| Pause | `sentinel pause 1h`, then check `/status` |
| Pre-hook | Add `[[hooks.pre]] name = "dump" command = "date > $D/data/dump.sql"` |
| Disaster recovery | `sentinel kit --print > .dev/kit.txt`, then `sentinel --config .dev/new/etc/config.toml recover --kit-file .dev/kit.txt --mode dir --target .dev/recovered --restic .dev/bin/restic --rclone .dev/bin/rclone` (copy `rclone.conf` into `.dev/new/etc/` first) |
| Browse a snapshot | `mkdir -p /tmp/past && sentinel mount latest /tmp/past` (needs fuse3) |

### 4.7 Reset

```sh
pkill -f '.dev/bin/sentinel' ; \rm -rf .dev/drive .dev/state .dev/cache .dev/wd-state.json
```

Then re-run the `restic init` from step 4.2.

---

## 5. Working on the code

| Area | Where |
|---|---|
| CLI commands | `agent/cmd/sentinel/` (`main.go` is the dispatch table, plus `init.go`, `recover.go`, `setup.go`) |
| One backup run | `agent/internal/runner/` |
| restic/rclone wrapper | `agent/internal/engine/` |
| Telegram bot | `agent/internal/bot/` |
| Daemon (scheduler, jobs, housekeeping) | `agent/internal/daemon/`, `agent/internal/scheduler/` |
| Heartbeat protocol (shared) | `internal/hb/` |
| Watchdog rules (Go) | `watchdog/internal/core/` |
| Watchdog storage (file, S3), service, HTTP | `watchdog/internal/{store,service,server}/`; AWS Lambda in `lambdahost/` |
| Watchdog in TypeScript | `watchdog/worker/src/`: `core.ts` (rules), `config.ts`, `app.ts`, and one file per host in `hosts/`. **Keep rules and settings in sync with Go** |
| Dashboard page | `watchdog/ui/index.html` (shared by both watchdogs). Run `make ui` after editing it |
| Installer, units, manifest | `install/`, `agent/internal/manifest/manifest.toml` |

Conventions and recurring tasks:

- **Formatting**: `gofmt -w .` (CI fails on unformatted code).
- **systemd unit**: edit `install/systemd/sentinel.service`, then run
  `make sync-unit`. A test checks that the copy embedded in the binary matches.
- **Bumping restic/rclone**: `install/update-manifest.sh <restic> <rclone>`, then
  `make test-go` and `scripts/e2e.sh`. Review the upstream changelogs, because
  JSON output formats can change.
- **Config keys**: unknown keys are rejected, so add new keys to
  `agent/internal/config/`, give them defaults, and update the `examples/`
  (`examples_test.go` validates them).
- **Never shell out to a system restic or rclone**; always go through `engine`,
  which strips ambient `RESTIC_*` variables and uses the pinned binaries.

## 6. End-to-end test and CI

```sh
make build && cp dist/sentinel dist/sentinel-watchdog .dev/bin/
scripts/e2e.sh .dev/bin
```

The script runs the full lifecycle in a temporary directory: backup, checking
for plaintext on the remote, heartbeat, restores, verify, drill, doctor, the
failure alert, recovery from the kit, and reading the repo with vanilla restic.

CI (`.github/workflows/ci.yml`) runs on every pull request, and on every push to `main` or
`master` before `publish.yml` publishes the `edge` images: the Go tests with the
race detector and as 32-bit, `e2e.sh`, every release file, the TypeScript watchdog on all
its hosts, the container and Lambda tests, the ARM images under emulation,
shellcheck and the Docker setup script.

Run `make lint test` and `scripts/e2e.sh` before opening a pull request.

## 7. Building a release locally

```sh
make release VERSION=v0.0.0-dev
SENTINEL_BINARY=dist/sentinel_linux_amd64 sudo -E sh install/install.sh   # test the installer on a VM
```

Publishing is described in [production.md § 1](production.md#1-publish-a-release-maintainers-only).
