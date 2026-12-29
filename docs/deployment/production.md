# Production: deploy and start

> Not sure where to run things? See [where-to-run.md](where-to-run.md). For
> containers see [docker.md](docker.md), for a Raspberry Pi [raspberry-pi.md](raspberry-pi.md).

This guide takes you from nothing to a protected server, in order. A
production deployment has three parts:

| Part | Runs on | What it does |
|---|---|---|
| **Agent** (`sentinel`) | Every server you back up, as root | Backs up to your Google Drive, sends Telegram alerts, takes bot commands, sends heartbeats |
| **Watchdog** | **Somewhere else**: Cloudflare Workers (free), another serverless host, or a small VPS/Pi | Alerts you when heartbeats stop or look suspicious |
| **Release** | GitHub Releases | The binaries and checksums that `install.sh` downloads |

Do the steps in this order: **release → watchdog → agent**. The agent's setup
asks for the watchdog URL, and the watchdog needs the secret the agent setup
prints, so you will come back to the watchdog once (step 3.4).

> If you are only installing Sentinel from an existing release, skip
> section 1.

---

## 0. Before you start

You need:

- [ ] A **Linux machine** (amd64, arm64 or 32-bit ARM, so every Raspberry Pi), root access, systemd, outbound HTTPS.
  It needs only `curl` and `sha256sum` (`apt install curl`).
- [ ] A **Google account** whose Drive will hold the backups (15 GB free, or a Google One plan).
- [ ] **Telegram** on your phone.
- [ ] A **laptop** with a web browser and [rclone](https://rclone.org/install/),
  used once for the Google sign-in. The server never needs a browser.
- [ ] For the watchdog: a **Cloudflare account** (free) *or* a VPS/Pi at a
  **different provider** from your servers.
- [ ] A **password manager** for the Recovery Kit.

Decide two names now:

- **Machine ID**: for example `hetzner-01`. It appears in alerts, in the Drive
  folder (`backups/<id>`) and on the watchdog's public `/status` page, so keep
  it non-sensitive. Letters, digits, `.`, `_` and `-` only.
- **Backup interval**: 4 hours by default, 15 minutes at minimum.

---

## 1. Publish a release (maintainers only)

Skip this if you install from an existing release.

1. Replace the placeholders:
   - `<org>/<repo>` and `get.sentinel.sh` in the README, the docs and the `install.sh` messages
   - the `Documentation=` URLs in `install/systemd/` (then `make sync-unit`)
   - optionally the Go module path `github.com/sentinel-backup/sentinel` (`go.mod`, imports,
     `Makefile`, `Dockerfile`). Nothing breaks if it stays.

   The installers get the right repository when the release is built.
2. Optionally bump the pinned engines. Review the diff and the upstream release notes:
   ```sh
   install/update-manifest.sh <restic-version> <rclone-version>
   ```
3. Make sure everything is green:
   ```sh
   make lint test
   ```
4. Push a tag:
   ```sh
   git tag v0.1.0 && git push origin v0.1.0
   ```
   `.github/workflows/release.yml` runs all tests, then publishes a GitHub release with
   the binaries, checksums, installers and the Lambda zip, and both images on `ghcr.io`.
   A tag like `v0.2.0-rc1` becomes a prerelease. The first time, make the two images
   public in GitHub's package settings if others should be able to pull them.
5. Without GitHub Actions: `make release VERSION=v0.1.0 REPO=<org>/<repo>`, then create a
   release with **every file in `dist/`** (not the `lambda` folder). The names must not change.
6. Serve `install.sh` at your install domain (for example `get.sentinel.sh`),
   as a redirect to `https://github.com/<org>/<repo>/releases/latest/download/install.sh`.

---

## 2. Deploy the watchdog

**Placement rule:** different provider > different region > same company.
Never on a server it watches. Pick **one** option.

First, create the watchdog's own Telegram bot with **@BotFather** →
`/newbot`. A separate bot is better: if a server is compromised, its bot
token leaks, but the watchdog's doesn't. To get your chat ID, send the new
bot a message, then open
`https://api.telegram.org/bot<TOKEN>/getUpdates` and copy `message.chat.id`.

### Option A: Cloudflare Workers (free, recommended)

On your laptop, from a checkout of the repo:

```sh
cp deploy/watchdog/.env.example deploy/watchdog/.env && chmod 600 deploy/watchdog/.env
# fill in TELEGRAM_TOKEN, TELEGRAM_CHAT_IDS and, for the dashboard, UI_PASSWORD
cd watchdog/worker
npm ci
npx wrangler login
npx wrangler deploy --secrets-file ../../deploy/watchdog/.env
```

Other serverless hosts and more details: [serverless.md](serverless.md).

Note the URL it prints, for example
`https://sentinel-watchdog.<you>.workers.dev`. Check it:

```sh
curl -s https://sentinel-watchdog.<you>.workers.dev/healthz
```

Machines are added in step 3.4.

### Option B: your own VPS or Raspberry Pi (Go)

> **Step-by-step guide with every setup prompt:** [watchdog-vps.md](watchdog-vps.md).
> The summary follows.

Before you start:

- **Pick the host.** Use a small VPS at a **different provider** from your
  servers, or a Pi at home
  (only for servers that are not in the same home). amd64, arm64 or 32-bit ARM, Debian 12, Ubuntu 22.04 or
  newer (systemd 250+).
- **Point a domain at it.** Create a DNS A/AAAA record, for example
  `watchdog.example.com`, pointing at its IP. Caddy uses it to get a free HTTPS
  certificate.
- **Open the firewall ports.** Open 80 and 443, for example with
  `sudo ufw allow OpenSSH && sudo ufw allow 80,443/tcp && sudo ufw enable`.

Then, on that machine, run one command:

```sh
curl -fsSL https://github.com/<org>/<repo>/releases/latest/download/install-watchdog.sh | sudo sh
```

The installer downloads `sentinel-watchdog` and checks its SHA-256 checksum.
Then it starts **`sentinel-watchdog setup`**, which asks for:

1. **Domain**: it installs Caddy if needed (on Debian/Ubuntu, with `apt-get`),
   adds the site to `/etc/caddy/Caddyfile`, and waits until HTTPS works.
2. **Telegram**: paste the watchdog bot's token, then send `/start` to the
   bot. It detects your chat and sends a test message.
3. **Dashboard**: generates a password and shows it **once**. Save it.
4. **Service**: writes `/etc/sentinel-watchdog/watchdog.toml` (0600),
   installs the systemd unit, and starts it.
5. **First server**: offers to register one now (see step 3.4).

Installer options (environment variables):

| Variable | Use |
|---|---|
| `SENTINEL_VERSION=v0.1.0` | Install a specific release |
| `SENTINEL_WATCHDOG_BINARY=/path` | Use a binary you built (`make release`) and copied over |
| `SENTINEL_NO_SETUP=1` | Install only; run `sudo sentinel-watchdog setup` later |

Re-running the installer upgrades the watchdog in place. It keeps the
config, refreshes the systemd unit and restarts the service. Run
`sudo sentinel-watchdog setup` again at any time to change the domain,
the bot or the dashboard; registered machines are kept.

The service runs as an unprivileged throwaway user (`DynamicUser=yes`) with
almost no access to the system. The config stays root-only; systemd's
`LoadCredential=` passes the service a private copy at start.

<details>
<summary>Manual install (no script)</summary>

```sh
ARCH=amd64   # or arm64, or arm (32-bit)
curl -fsSLO https://github.com/<org>/<repo>/releases/latest/download/sentinel-watchdog_linux_$ARCH
curl -fsSLO https://github.com/<org>/<repo>/releases/latest/download/SHA256SUMS
sha256sum -c --ignore-missing SHA256SUMS
sudo install -m 0755 sentinel-watchdog_linux_$ARCH /usr/local/bin/sentinel-watchdog
sudo sentinel-watchdog setup
```

To skip setup and write the config yourself, start from
`examples/watchdog.toml` and install the unit with
`sudo sentinel-watchdog install-service`. Put TLS in front, for example with
this Caddy site block:

```
watchdog.example.com {
    reverse_proxy 127.0.0.1:8080
}
```

</details>

---

## 3. Install the agent on each server

### 3.1 Install the binaries

```sh
curl -fsSL https://get.sentinel.sh | sudo sh
```

This installs `/usr/local/bin/sentinel`, plus the pinned restic and rclone in
`/usr/local/lib/sentinel/`, each checked against its SHA-256 checksum. The
systemd unit is installed later, by `init`. Installer options (as environment
variables):

| Variable | Use |
|---|---|
| `SENTINEL_VERSION=v0.1.0` | Install a specific release instead of the latest |
| `SENTINEL_BINARY=/path/to/sentinel` | Use a binary you built or copied yourself |
| `SENTINEL_REPO=org/repo` | Install from a fork |

Use `sudo -E` (or `curl … | sudo SENTINEL_VERSION=v0.1.0 sh`) so the variables
reach the script.

### 3.2 Run the setup wizard

```sh
sudo sentinel init
```

It takes about 5 minutes and walks you through:

1. **Machine**: the ID and the backup interval. The scope is the **full
   system** (`/`, minus `/proc`, `/sys`, `/dev`, `/run`, `/tmp`, caches and so on).
2. **Google Drive**: you create your own free OAuth client:
   1. <https://console.cloud.google.com/> → new project → *APIs & Services* → *Library* → enable **Google Drive API**.
   2. *OAuth consent screen* → **External** → add your Gmail as a test user → **Publish app** ("In production").
      Unpublished apps get tokens that expire after 7 days. The `drive.file`
      scope needs no Google review.
   3. *Credentials* → *Create credentials* → *OAuth client ID* → **Desktop app** → copy the ID and secret.
   4. Paste them into the wizard. It prints a `rclone authorize "drive" "…"`
      command. Run it **on your laptop**, sign in, and paste the result back.
3. **Encryption**: generates a 32-character password in `/etc/sentinel/repo.pass`
   (0600) and creates the encrypted repository at `rclone:gdrive:backups/<id>`.
4. **Telegram**: create the agent's bot with @BotFather, paste its token, then
   send `/start` to the bot. That chat becomes the only one allowed to control the server.
5. **Watchdog**: paste the registration token from
   `sentinel-watchdog machine add <id>` (self-hosted), or the Worker URL. For a
   URL, the wizard generates a secret and prints how to register it (step 3.4).
6. **Save**: writes `/etc/sentinel/config.toml` (0600).
7. **Recovery Kit**: printed and sent to Telegram. **Store it in your password
   manager now**, then tap **Stored ✅**. Without the password, the backups
   can't be recovered.
8. **Service**: enables and starts `sentinel.service`. The first backup
   starts within about a minute.

Useful `init` flags:

| Flag | Use |
|---|---|
| `--force` | Redo setup over an existing config. The existing `repo.pass` is kept |
| `--repository <restic-repo>` | Use another restic backend (`/srv/repo`, `sftp:host:/path`, …) instead of Drive |
| `--no-service` | Don't install the systemd unit; you'll be asked to run a backup in the foreground instead |

To customize the scope (paths mode, excludes, database dump hooks,
retention), edit `/etc/sentinel/config.toml`. Use `examples/web-server.toml`
and `examples/db-server.toml` as models, then run
`sudo systemctl restart sentinel`.

### 3.3 Optional: a PIN for destructive commands

```sh
sudo sentinel pin set
sudo systemctl restart sentinel
```

With a PIN set, `/restore` and `/pause` from Telegram need it.

### 3.4 Register the machine on the watchdog

**Self-hosted watchdog (recommended flow).** On the **watchdog**, run:

```sh
sudo sentinel-watchdog machine add hetzner-01      # optional: --interval 2h (default 4h)
```

It prints a one-line **registration token** (`swd1_…`). The token contains
the machine's secret, so treat it like a password. On the **server**, run:

```sh
sudo sentinel watchdog connect swd1_…
```

`connect` checks that the token is for this machine, saves the URL and
secret, restarts the agent, sends a test heartbeat, and shows how the
watchdog sees the machine. You can also paste the token straight into
`sudo sentinel init` when it asks for the watchdog.

If you gave `init` a plain URL instead, it generated a secret and printed a
`sudo sentinel-watchdog machine add hetzner-01 --secret … --interval …` line.
Run that on the watchdog instead.

Other watchdog commands:

| Command | Does |
|---|---|
| `sudo sentinel-watchdog machine list` | Every machine with its state and last-seen time |
| `sudo sentinel-watchdog machine token <id>` | Print a machine's token again |
| `sudo sentinel-watchdog machine remove <id>` | Stop watching a machine |
| `sudo sentinel watchdog test` | (on the server) Send a test heartbeat |
| `sudo sentinel watchdog disconnect` | (on the server) Stop reporting |

Changes take effect immediately; the CLI restarts the service.

**Cloudflare Worker.** Use the line `init` printed (from `watchdog/worker/`).
The secret name is `MACHINE_` plus the machine ID in upper case, with `-` and
`.` replaced by `_`:

```sh
npx wrangler secret put MACHINE_HETZNER_01     # paste the swd1_… part
# or add the whole line to deploy/watchdog/.env and deploy with --secrets-file again
```

Secrets take effect at once; no redeploy is needed.

## 4. Verify the deployment

On the server:

```sh
sudo sentinel doctor          # every line should be ✔
sudo sentinel run             # one backup now, in the foreground
sudo sentinel status
journalctl -fu sentinel       # follow the agent
```

From anywhere:

```sh
curl -s https://<watchdog>/status   # your machine with "state":"ok"; HTTP 200
```

In Telegram, send `/status` to the agent's bot.

Before you rely on it, do one real restore:

```sh
sudo sentinel restore latest --path /etc/hostname --to /tmp/restore-test
sudo sentinel drill
```

Finally, point a free uptime monitor (for example UptimeRobot) at
`https://<watchdog>/status`. It returns **HTTP 503** when any machine is
overdue or failing, so the monitor watches the watchman.

### Go-live checklist

- [ ] `sentinel doctor` all ✔
- [ ] Recovery Kit in the password manager and **Stored ✅** tapped
- [ ] Google OAuth app **published** (otherwise Drive access stops after 7 days)
- [ ] Watchdog `/status` shows the machine as `ok`
- [ ] Watchdog runs at a **different provider** from the server
- [ ] A test restore worked
- [ ] Uptime monitor on `/status`
- [ ] Optional: dashboard opens at `https://<watchdog>/` and asks for the password

---

## 5. Day-to-day operations

### Starting and stopping

| Task | Command |
|---|---|
| Start / stop / restart the agent | `sudo systemctl start\|stop\|restart sentinel` |
| Agent logs | `journalctl -u sentinel -f` |
| Pause backups (tells the watchdog) | `sudo sentinel pause 6h`, or `/pause 6h` in Telegram |
| Resume | `sudo sentinel resume`, or `/resume` |
| Watchdog (Go) | `sudo systemctl restart sentinel-watchdog`, `journalctl -u sentinel-watchdog -f`, `sudo sentinel-watchdog machine list` |
| Watchdog (Worker) logs | `npx wrangler tail` |

> Stopping `sentinel.service` without `pause` makes the watchdog raise a
> dead-man alert after `2 × interval + 30 min`. That's intended, so use
> `pause` for planned maintenance.

### Upgrading

- **Agent**: re-run the installer. It restarts a running `sentinel.service`
  by itself; then run `sudo sentinel doctor`. The config, password and state are kept.
- **Worker**: `git pull && cd watchdog/worker && npm ci && npx wrangler deploy`. If it still used a
  KV namespace, read [this](serverless.md#cloudflare-workers) first.
- **Containers and other hosts**: [docker.md](docker.md), [serverless.md](serverless.md).
- **Go watchdog**: re-run `install-watchdog.sh`. It keeps the config and restarts the service.

### Files on the server

| Path | Contents |
|---|---|
| `/etc/sentinel/config.toml` | Config, including the Telegram token and watchdog secret (0600) |
| `/etc/sentinel/repo.pass` | Repository password (0600). **Losing it means losing the backups** |
| `/etc/sentinel/rclone.conf` | Drive OAuth token (0600) |
| `/var/lib/sentinel/` | SQLite state: run history and audit log |
| `/var/cache/sentinel/` | restic cache (safe to delete) |
| `/var/backups/sentinel/` | Package list and OS info, written before each backup |
| `/usr/local/lib/sentinel/` | Pinned restic, rclone and `SHA256SUMS` |

### Removing Sentinel from a server

```sh
sudo systemctl disable --now sentinel
sudo rm /etc/systemd/system/sentinel.service /usr/local/bin/sentinel
sudo rm -r /usr/local/lib/sentinel /var/lib/sentinel /var/cache/sentinel
# Keep /etc/sentinel/repo.pass (or the Recovery Kit) for as long as you want
# to read the backups on Drive.
```

Then remove the machine from the watchdog: `sudo sentinel-watchdog machine remove <id>`,
or `npx wrangler secret delete MACHINE_…` for the Worker.

---

## 6. Troubleshooting

| Symptom | Fix |
|---|---|
| `doctor`: Drive token expired / `invalid_grant` | The OAuth app was left in *Testing*. Publish it, then `sudo sentinel init --force` and redo the Drive step |
| `doctor`: secret file group/world-readable | `sudo chmod 600 /etc/sentinel/*` |
| Watchdog returns 401 | The machine isn't registered or the secret differs. On the watchdog: `sentinel-watchdog machine token <id>`, then on the server: `sentinel watchdog connect <token>` |
| Watchdog returns 400 (skew) | The server clock is more than 10 minutes off. Enable NTP: `timedatectl set-ntp true` |
| Bot doesn't answer | The chat isn't in `telegram.allowed_chat_ids`, or a command is older than 5 minutes. Check `sudo sentinel audit` |
| Run fails with "repository is already locked" | Sentinel removes stale locks before each run. If it persists, another restic process is running |
| `mount` fails | `sudo apt install fuse3` |

To recover from a lost server, see the
[recovery runbook](../guides/recovery-runbook.md).
