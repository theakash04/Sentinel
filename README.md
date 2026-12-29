# Sentinel

**Backups that tell you when they stop happening.**

Sentinel is a free, open-source backup guardian for Linux servers. A single
static binary takes encrypted, deduplicated snapshots of **everything** on
your server (every folder, every dotfile, every `.env`, every database dump)
and pushes them to **your own Google Drive** every few hours. A tiny external
**watchdog** notices when backups go silent and tells you. Everything talks to
you through **Telegram**: alerts, reports, and remote control.

- **Dead-man switch:** you get an alert when backups *stop*, not only when they fail.
- **Your storage:** your Google Drive, not a new storage bill.
- **Zero-knowledge:** encrypted on the server before upload. Google can't read it, and neither can we.
- **No lock-in:** the backup is a standard [restic](https://restic.net) repository. Vanilla restic can always read it.
- **Proven restores:** automatic integrity checks and restore drills.
- **Free:** Apache-2.0. No accounts, no license keys, no telemetry.

## Install

```sh
curl -fsSL https://get.sentinel.sh | sudo sh   # sentinel + pinned restic/rclone, all checksum-verified
sudo sentinel init                              # Drive, encryption, Telegram, watchdog, systemd (~5 min)
sudo sentinel doctor                            # verify everything
```

Then deploy the watchdog **somewhere else**. It runs on a server, a Raspberry Pi, in
containers or serverless ([where to run it](docs/deployment/where-to-run.md)):

```sh
# on a small VPS at another provider:
curl -fsSL https://github.com/sentinel-backup/sentinel/releases/latest/download/install-watchdog.sh | sudo sh
sudo sentinel-watchdog machine add hetzner-01     # → token; on the server: sudo sentinel watchdog connect <token>

# or on Cloudflare Workers (free), after filling in deploy/watchdog/.env:
cd watchdog/worker && npm ci && npx wrangler deploy --secrets-file ../../deploy/watchdog/.env
```

With Docker, from the images your repository publishes
([details](docs/deployment/docker.md#quick-setup-from-published-images)):

```sh
curl -fsSL https://github.com/OWNER/REPO/releases/latest/download/docker-setup.sh | sudo sh -s -- watchdog
curl -fsSL https://github.com/OWNER/REPO/releases/latest/download/docker-setup.sh | sudo sh -s -- agent /home /etc
```

## Everyday use

```sh
sentinel status                     # last run, next run, repo size
sentinel run                        # back up now
sentinel snapshots                  # restore points
sentinel restore                    # interactive wizard
sentinel restore latest --path /home/app/.env                 # one file, in place
sentinel restore a1b2c3d4 --path /etc --to /tmp/etc-check     # specific point, safe target
sentinel mount a1b2c3d4 /mnt/past   # browse a snapshot like a disk
sentinel verify | drill             # integrity check / restore drill now
sentinel pause 6h | resume
sentinel kit                        # re-send the Recovery Kit
sentinel watchdog connect <token>   # link to a self-hosted watchdog
sentinel recover                    # rebuild a dead server from its Recovery Kit
```

From Telegram: `/status /snapshots /run /verify /drill /restore /pause 6h /resume /report /mute 12h /audit`.
See [docs/guides/telegram.md](docs/guides/telegram.md).

## If Sentinel disappeared tomorrow

```sh
restic -r rclone:gdrive:backups/hetzner-01 snapshots
restic -r rclone:gdrive:backups/hetzner-01 restore latest --target /restored
```

Use plain restic and rclone with the password from your Recovery Kit. Your data is never held hostage.

## Docs

**Deploying?** Start with [docs/deployment/where-to-run.md](docs/deployment/where-to-run.md).
**Hacking on Sentinel?** Start with [docs/deployment/development.md](docs/deployment/development.md).

| | |
|---|---|
| [deployment/where-to-run.md](docs/deployment/where-to-run.md) | Every place the agent and the watchdog can run, and all settings |
| [deployment/raspberry-pi.md](docs/deployment/raspberry-pi.md) | Every Raspberry Pi, 32-bit ones included |
| [deployment/docker.md](docs/deployment/docker.md) | Containers: Docker, NAS, Kubernetes, Fly.io, Cloud Run |
| [deployment/serverless.md](docs/deployment/serverless.md) | The watchdog on Cloudflare, AWS Lambda, Netlify or Vercel |
| [deployment/production.md](docs/deployment/production.md) | Release, watchdog, agent install, go-live checklist, operations |
| [deployment/watchdog-vps.md](docs/deployment/watchdog-vps.md) | The watchdog on a VPS, step by step |
| [deployment/development.md](docs/deployment/development.md) | Build, test, and run the full stack locally without root |
| [guides/telegram.md](docs/guides/telegram.md) | Bot setup, commands, security model |
| [guides/watchdog.md](docs/guides/watchdog.md) | The dead-man switch: rules, dashboard and protocol |
| [guides/recovery-runbook.md](docs/guides/recovery-runbook.md) | Every restore path, including total server loss |
| [security/encryption.md](docs/security/encryption.md) | What Google sees, how encryption works, why the password matters |
| [security/threat-model.md](docs/security/threat-model.md) | Who can do what, and what Sentinel does about it |
| [architecture/design.md](docs/architecture/design.md) | Product and architecture design (plus implementation notes) |
| [examples/](examples/) | Configs: full-system, web server, database server, watchdog |

## Repository layout

```
agent/      Go agent + CLI (cmd/sentinel, internal/*)
watchdog/   Go watchdog (servers, containers, AWS Lambda) + worker/ (TypeScript: Cloudflare, Netlify, Vercel)
internal/   Heartbeat protocol and Telegram client, shared by agent and watchdog
deploy/     Compose, Kubernetes, Fly.io, Cloud Run and Lambda files
install/    install.sh, update-manifest.sh, systemd units
examples/   Example configs
scripts/    End-to-end tests: e2e.sh (binaries), container-test.sh, lambda-test.sh
docs/       deployment/ (prod + dev), guides/, security/, architecture/
```

## Development

Full guide: [docs/deployment/development.md](docs/deployment/development.md).

```sh
make test          # go vet + go test (+ worker tests)
make lint          # gofmt + shellcheck
make release       # static binaries for amd64, arm64 and 32-bit ARM, Lambda zip, SHA256SUMS
scripts/e2e.sh <dir with sentinel, sentinel-watchdog, restic, rclone>
```

Set `SENTINEL_TEST_RESTIC=/path/to/restic` to run the restic integration test.
The pinned engine versions live in `agent/internal/manifest/manifest.toml`;
bump them with `install/update-manifest.sh <restic> <rclone>`.

## License

Apache-2.0
