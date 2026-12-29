# Sentinel — Complete Product & Architecture Document

**Version 0.1 — Design Doc**

> This is the original design document. Where the implementation made a
> deliberate, documented choice that differs, see "Implementation notes" at
> the end.

---

## 1. Product Overview

> **Sentinel is a free, open-source backup guardian for Linux servers.** A single-binary agent on your server takes encrypted, deduplicated snapshots of **everything** — every folder, every dotfile, every `.env`, every database — and pushes them to **your own Google Drive** every few hours. A tiny external watchdog notices when backups go silent and tells you. Everything talks to you through **Telegram**: alerts, reports, and full remote control.

| | |
|---|---|
| **One-liner** | "Backups that tell you when they stop happening." |
| **Price** | Free. Open source. No subscription, no accounts, no license keys. |
| **Storage** | Yours — any Google Drive you already own |
| **Notifications & control** | Telegram bot (free via BotFather) |
| **Lock-in** | None — the backup on Drive is a **standard restic repository** |

---

## 2. The Dependency Question — Answered Honestly

*"Wouldn't building this make us dependent on rclone and restic?"*

**Yes — and that's the dependable choice, not the risky one.**

### The alternative is worse

The engine parts — chunking, deduplication, client-side encryption, snapshot format, Google Drive OAuth, upload pacing, retry logic — are **~20,000+ lines of security-critical code**. If you build your own, your product depends on *your* engine: one maintainer, zero auditors, every bug is a data-loss bug. If you use restic + rclone, you depend on the two most battle-tested tools in this exact space, each with a decade of production use and large contributor communities.

**Rule: depend on the oldest, most boring tools for the hard parts; own the parts that differentiate you.**

### Dependency audit

| Dependency | What it does | Blast radius if it dies | Escape hatch |
|---|---|---|---|
| **restic** | Dedup, encryption, snapshot format | Low — repo format is stable & documented; `rustic` (Rust) reads the same format; it's BSD-licensed Go, forkable | Users can always use vanilla restic on the same repo |
| **rclone** | Google Drive transport + OAuth | Low — Drive API is public and stable; worst case we swap the transport layer, repo format unaffected | rclone config is standard; any rclone install works |
| **Google Drive** | Storage | Medium — account bans are the real risk | Repo is encrypted + restic can copy repos to any other backend (`restic copy`) |
| **Telegram API** | Notifications | Low — bot API is trivially replaceable; fallback channel (email) in config | — |
| **Cloudflare Workers** (watchdog host) | Dead-man switch | None — watchdog is stateless, redeployable to any VPS in minutes | Same logic runs on a Pi |

### How the product shields users from dependencies

- Users **never run restic or rclone directly** — the agent wraps them.
- Versions are **pinned and checksummed** by the install script; `sentinel doctor` verifies compatibility.
- Onboarding sets up **your own Google OAuth client** (free) — so we don't depend on rclone's shared client ID quota.
- Every layer is swappable without touching the layer above. The repo format is the contract, and it's an open standard.

---

## 3. System Architecture — End to End

```mermaid
graph TB
    subgraph L4["Layer 4 - Experience"]
        TG[Telegram bot - alerts commands digest restore approval]
        CLI[CLI - init run restore status doctor recover]
    end
    subgraph L3["Layer 3 - Orchestration - Sentinel own code"]
        AG[Agent - scheduler hooks retention verifier]
        WD[Watchdog - dead-man switch anomaly rules digest]
    end
    subgraph L2["Layer 2 - Engine - pinned external binaries"]
        RS[restic - dedup encryption snapshots]
        RC[rclone - Drive transport OAuth pacing]
    end
    subgraph L1["Layer 1 - Storage"]
        GD[(Google Drive - encrypted restic repo)]
    end
    CLI --> AG
    TG --> AG
    AG --> RS
    RS --> RC
    RC --> GD
    AG -->|signed heartbeat| WD
    WD -->|dead-man alert digest| TG
```

### 3.2 Agent (on the server — Go, single static binary, runs as root)

| Module | Responsibility |
|---|---|
| **Config** | One TOML file. No YAML, no web UI required |
| **Scheduler** | Interval + random jitter (e.g., 4h ± 15min) so Drive API calls stay smooth |
| **Hook runner** | Pre-backup commands: DB dumps, app freeze/thaw. A failed hook = failed run, loudly |
| **Executor** | Runs `restic backup --json` with a pack size that fits the memory (16–128 MiB), captures structured stats |
| **Retention** | `restic forget` per policy after every run, `prune` once a day (`prune_every`) |
| **Verifier** | Weekly `restic check --read-data-subset=5%`; monthly automated restore drill |
| **Notifier** | Telegram messages: success / failure / no-changes |
| **Heartbeat** | HMAC-signed POST to watchdog after every run |
| **Bot command server** | Long-polls Telegram for owner commands |
| **State** | Local SQLite: run history, stats, audit log |
| **Recovery kit** | Generated at `init`, delivered to Telegram + password manager prompt |

### 3.3 Watchdog (off the server — stateless, ~500 LOC)

- `POST /hb/:machineId` — validates HMAC, stores `{ts, status, stats}`
- Cron every 15 min: last heartbeat older than `2 × interval + grace` → **Telegram alert**, escalating reminders
- Anomaly rules: data-growth spike (ransomware signature), snapshot count shrinking (tampering)
- Weekly digest job; `GET /status` for uptime monitors
- Deployable to Cloudflare Workers (free) **or any VPS/Pi**

### 3.4 One backup run, step by step

1. Scheduler fires (with jitter)
2. Hooks run → fresh DB dumps land in `/var/backups/`
3. `restic backup` scans all paths → **only new/changed chunks upload**
4. Retention prune runs
5. Telegram message: result + bytes uploaded + duration + snapshot ID
6. Signed heartbeat → watchdog resets its dead-man timer

### 3.5 Heartbeat protocol

```
POST /hb/hetzner-01
X-Sentinel-Sig: HMAC-SHA256(body, shared_secret)
{"ts":1732032000,"status":"ok","bytes_added":1048576,
 "snapshot_id":"a1b2c3","duration_s":42,"repo_size":41000000000}
```

HMAC prevents spoofed heartbeats from masking a dead server.

---

## 4. What Gets Backed Up — Full Coverage

Default mode is **full-system**: the entire filesystem minus `/proc /sys /dev /run /tmp /mnt /var/cache`. All dotfiles (`.env`, `.git`, `.ssh`, `.config`), `/etc`, `/home`, `/root`, `/opt`, `/srv`, `/var/www`, database dumps from pre-hooks, the package list, and Sentinel's own config — all encrypted client-side. The recovery kit (repo password) is deliberately **not only** on the server.

## 5. Encryption

See [encryption.md](../security/encryption.md).

## 6. Getting Your Data Back

See [recovery-runbook.md](../guides/recovery-runbook.md). Every snapshot is a restore point; the repo on Drive is a **standard restic repository** — vanilla restic can always read it.

## 7. Telegram

See [telegram.md](../guides/telegram.md).

## 8. Open Source Model

Apache-2.0. Everything self-hosted; no accounts, no license keys, no telemetry. The agent runs as **root** and holds encryption keys — open code is the only way it earns trust.

## 9. Deployment

| Component | Where | How |
|---|---|---|
| **Agent** | The server being backed up | `curl -fsSL get.sentinel.sh \| sh` → `sentinel init` → systemd service |
| **Watchdog** | **Different failure domain** | `wrangler deploy` to Cloudflare Workers — or the Go binary on any VPS/Pi |
| **Telegram bot** | Runs inside the agent | Token from BotFather during `init` |
| **Meta-monitoring** | UptimeRobot → watchdog `/status` | Free; answers "who watches the watchman" |

## 11. Roadmap

| Phase | Scope |
|---|---|
| **MVP** | Agent: schedule, hooks, backup, retention, Telegram push, heartbeat · Watchdog: dead-man · CLI: init/run/status/restore/doctor |
| **v1** | Bot commands, restore drills, weekly digest, recovery kit flow, anomaly rules, `recover` command |
| **v2** | Multi-server dashboard, restore-to-fresh-server one-liner, Docker/Proxmox variants, optional hosted watchdog |

MVP and v1 are implemented. v2 is not started.

---

## Implementation notes (deviations from v0.1)

1. **Two watchdog implementations, one contract.** Go does not run natively on Cloudflare Workers, so "same binary" became *same protocol and same rules*: Go (`watchdog/`) for servers, containers and AWS Lambda, TypeScript (`watchdog/worker/`) for Cloudflare, Netlify and Vercel. Both are tested against the vectors in `watchdog/testdata/`.
2. **The watchdog keeps a small state** (last heartbeat, short history for the anomaly rules). It is still disposable: losing it only means the rules re-learn a baseline.
3. **Recovery kit to Telegram:** bots cannot post into a user's *Saved Messages*. The kit is sent to the owner chat with a "Stored ✅" button and instructions to forward it.
4. **`recover` has modes.** Restoring a full system image onto a freshly installed OS is dangerous (fstab UUIDs, bootloader, network names). The default `data` mode restores configs, homes, apps, `/usr/local` and dumps while leaving OS binaries to the fresh install; `full` and `dir` are available.
5. **Heartbeats carry `snapshot_count`, `interval_s`, `paused_until`, `drill_ok`, `check_ok`** so the watchdog can run the tampering rules and respect pauses.
6. **"No changes" means no file changes.** restic may still write a tiny snapshot when only directory metadata changed; it is reported as 🟢.
7. **Pinned binaries** live in `agent/internal/manifest/manifest.toml`, embedded in the agent. The installer asks the downloaded (checksum-verified) `sentinel` binary for the pinned URLs and hashes, so there is one source of truth.
8. **Google Drive scope is `drive.file`**: Sentinel can only see files it created.

- **Watchdog dashboard (added after v0.1):** an optional read-only page at `/` with `/api/dashboard`, shared by both watchdogs (`watchdog/ui/index.html`; the Worker copy is generated by `make ui`). It is off unless a password is set, then behind HTTP Basic auth. `/status` stays public for uptime monitors.
- **Watchdog CLI and registration tokens:** `install-watchdog.sh` (shipped with every release) installs the Go watchdog and runs `sentinel-watchdog setup` (Caddy HTTPS, Telegram, dashboard, systemd). `sentinel-watchdog machine add <id>` prints a `swd1_` token (URL + machine ID + secret) that `sentinel watchdog connect` or `sentinel init` consumes. The systemd unit passes the root-only config through `LoadCredential=`.
- **Hosting anywhere:** the watchdog is split into rules (`core`), a store, a service and thin hosts. Its state is one JSON document behind a compare-and-swap store (file, S3, Durable Object, Netlify Blobs, Redis), so instances can come and go or run side by side. Alerts wait in an outbox inside that document until Telegram has accepted them: a crash can repeat an alert, but not lose it. The checks run on a timer, on `/tick`, and on any request when the last check is over a minute old, so no process has to stay alive. See [where-to-run.md](../deployment/where-to-run.md).
- **Small machines:** 32-bit ARM builds (`GOARM=6`), upload sizes chosen by available memory, `running` heartbeats during long uploads, and a restart of interrupted backups after a power cut (at most 3 in a row).
