# Watchdog on a VPS: step by step

This guide covers everything you do **on the watchdog VPS**, from an empty
server to a watchdog that knows your servers and alerts you on Telegram.

The watchdog is the part of Sentinel that notices when backups **stop**. It
must therefore run **somewhere other than the servers it watches**: if they
share a provider and that provider has an outage, nobody is left to raise
the alarm.

> Prefer free and serverless? Use the Cloudflare Worker instead, as described in
> [production.md § 2, option A](production.md#option-a-cloudflare-workers-free-recommended).
> Then you don't need this page.

**Time:** about 15 minutes.

---

## 0. What you need

| | |
|---|---|
| **A VPS** | At a **different provider** from your servers (for example Hetzner servers → DigitalOcean, Vultr or OVH watchdog). The smallest plan is plenty: the watchdog uses about 10 MB of RAM. amd64, arm64 or 32-bit ARM |
| **OS** | Debian 12, Ubuntu 22.04 / 24.04 or newer, or another distro with **systemd 250+** |
| **A domain** | A subdomain such as `watchdog.example.com`, used for free HTTPS |
| **Telegram** | On your phone, to create the watchdog's bot |
| **SSH access** | As root, or a user with `sudo` |

---

## 1. Prepare the VPS

### 1.1 Point the domain at the VPS

At your DNS provider, create an **A record** (and an AAAA record if the VPS has
IPv6):

```
watchdog.example.com.   A   203.0.113.10     ← your VPS IP
```

Check it from your laptop. It should print the VPS IP:

```sh
dig +short watchdog.example.com
```

### 1.2 Open the firewall

The watchdog needs only **80** (for issuing the certificate) and **443**
(HTTPS). The watchdog itself listens on `127.0.0.1:8080`, which isn't
reachable from outside.

```sh
sudo apt update && sudo apt install -y ufw curl
sudo ufw allow OpenSSH
sudo ufw allow 80,443/tcp
sudo ufw enable
```

If your provider also has a **cloud firewall** (Hetzner, AWS, GCP, Oracle and so
on), open 80 and 443 there too.

### 1.3 Create the watchdog's Telegram bot

In Telegram, open **@BotFather**, send `/newbot`, pick a name, and **copy the
token**.

Use a **new bot**, not your servers' bot:
- If a server is hacked, that server's bot token leaks, but this one doesn't.
- Two programs can't read updates from the same bot.

---

## 2. Install and run the setup

### 2.1 Run the installer

```sh
curl -fsSL https://github.com/<org>/<repo>/releases/latest/download/install-watchdog.sh | sudo sh
```

It downloads `sentinel-watchdog` for your CPU, **verifies its SHA-256
checksum** against the release, installs it to `/usr/local/bin/`, and then
starts the setup wizard in your terminal.

<details>
<summary>No GitHub release published yet? Use a binary you built.</summary>

On your laptop:

```sh
make release
scp dist/sentinel-watchdog_linux_amd64 install/install-watchdog.sh root@YOUR_VPS_IP:/root/
```

On the VPS:

```sh
sudo SENTINEL_WATCHDOG_BINARY=/root/sentinel-watchdog_linux_amd64 sh /root/install-watchdog.sh
```

Use `sentinel-watchdog_linux_arm64` on ARM VPSes (Hetzner CAX, Oracle Ampere) and
`sentinel-watchdog_linux_arm` on 32-bit Raspberry Pi systems.

</details>

Installer options:

| Variable | Use |
|---|---|
| `SENTINEL_VERSION=v0.1.0` | Install a specific release instead of the latest |
| `SENTINEL_WATCHDOG_BINARY=/path` | Use a local binary instead of downloading |
| `SENTINEL_NO_SETUP=1` | Install only; run `sudo sentinel-watchdog setup` yourself later |

### 2.2 Answer the setup questions

The wizard asks the following (your answers are on the right of the `:`):

```
🛡  Sentinel watchdog v0.1.0 setup

── Address ─────────────────────────────────────────────────────
Domain: watchdog.example.com
```
Enter the domain from step 1.1. Leaving it empty serves plain HTTP on port
8080 and turns the dashboard off. That's for testing only.

```
── Telegram ────────────────────────────────────────────────────
Bot token (empty to skip): ••••••••          ← paste the token (hidden)
✔ bot @my_watchdog_bot
Open Telegram and send /start to @my_watchdog_bot (waiting up to 3 minutes)…
Got a message from yourname (chat id 123456789). Send alerts there? [Y/n] y
✔ test message sent
```
Send `/start` to the bot from your phone **while it waits**. You should get a
"🛡 Sentinel watchdog is linked to this chat" message.

```
── Dashboard ───────────────────────────────────────────────────
Enable the read-only web dashboard at https://watchdog.example.com/ ? [Y/n] y
```
The dashboard is a status page behind a password (see
[the watchdog guide](../guides/watchdog.md#dashboard)).

```
── Saving ──────────────────────────────────────────────────────
✔ config written to /etc/sentinel-watchdog/watchdog.toml (0600)

── Service ─────────────────────────────────────────────────────
✔ sentinel-watchdog.service running

── HTTPS (Caddy) ───────────────────────────────────────────────
Caddy (free automatic HTTPS) is not installed. Install it with apt-get? [Y/n] y
Add watchdog.example.com to /etc/caddy/Caddyfile? [Y/n] y
Waiting for the HTTPS certificate (needs DNS pointing here and ports 80/443 open)…
✔ https://watchdog.example.com is live
```
Caddy fetches a Let's Encrypt certificate and renews it automatically. If
this step fails, see [troubleshooting](#7-troubleshooting). The rest of the
setup is already done, so you can fix the problem and re-run
`sudo sentinel-watchdog setup`.

```
── Done ────────────────────────────────────────────────────────
Watchdog URL: https://watchdog.example.com
Dashboard:    https://watchdog.example.com/   user admin   password Xk7mP2…
              ⚠️  Save this password now. It is only shown once.
Uptime monitor (optional): point UptimeRobot at https://watchdog.example.com/status

Register your first server now? [Y/n]
```

**Save the dashboard password in your password manager now.** Then answer
`y` to register your first server (step 3).

---

## 3. Register your servers

Do this **once per server you back up**. The machine ID must match the server's
`[machine] id` (the name you gave in `sentinel init`, also shown by
`sentinel status`).

**On the watchdog VPS:**

```sh
sudo sentinel-watchdog machine add hetzner-01
```

```
✔ hetzner-01 registered (expects a heartbeat every 4h).
✔ watchdog restarted with the new config

On hetzner-01, run:

    sudo sentinel watchdog connect swd1_eyJ1IjoiaHR0cHM6Ly93YXRjaGRvZy5leGFtcGxl…

(or paste the token when `sudo sentinel init` asks for the watchdog)
The token contains the machine's secret: treat it like a password.
```

**On the server being backed up** (`hetzner-01`):

```sh
sudo sentinel watchdog connect swd1_eyJ1IjoiaHR0cHM6Ly93YXRjaGRvZy5leGFtcGxl…
```

```
✔ watchdog set to https://watchdog.example.com
✔ sentinel.service restarted
Sending a test heartbeat… ✔ accepted
✔ watchdog reports hetzner-01 as "ok"
```

That's it: the server now reports after every backup. If the server isn't
set up yet, paste the token into `sudo sentinel init` when it asks for the
watchdog instead.

Notes:
- **Different interval:** use `--interval 2h` (or `90m`, `1d`). The agent
  also reports its real interval with every heartbeat, and that value wins.
- **The token is for one machine.** Pasting it on a different server is
  refused with the right command to run.
- **Lost the token?** `sudo sentinel-watchdog machine token hetzner-01` prints it again.

---

## 4. Check that everything works

On the **VPS**:

```sh
sudo sentinel-watchdog machine list
```
```
ID          STATE  LAST SEEN  INTERVAL
hetzner-01  ok     2m ago     4h
```

```sh
systemctl status sentinel-watchdog          # active (running)
journalctl -u sentinel-watchdog -f          # live log: one "heartbeat" line per backup
```

From your **laptop**:

```sh
curl -s https://watchdog.example.com/healthz   # ok
curl -s https://watchdog.example.com/status    # {"ok":true,"machines":[{"id":"hetzner-01","state":"ok",…}]}
```

In a **browser**, open `https://watchdog.example.com/`, log in as `admin`
with the dashboard password, and you should see your server's card.

**Test the alarm itself** (recommended once): on the server, run
`sudo systemctl stop sentinel`. After `2 × interval + 30 min` you get a
🔴 dead-man alert in Telegram from the watchdog bot. Start it again with
`sudo systemctl start sentinel`, and you get a 🟢 "back" message after its
next backup. To make the test faster, register a test machine with
`--interval 15m`.

**Watch the watchman (optional):** add a free UptimeRobot (or similar) HTTP
monitor on `https://watchdog.example.com/status`. It returns **503** when
any machine is overdue or failing, and the monitor also tells you if the
VPS itself dies.

---

## 5. Everyday commands (on the VPS)

| Task | Command |
|---|---|
| List machines and their state | `sudo sentinel-watchdog machine list` |
| Add a server | `sudo sentinel-watchdog machine add <id> [--interval 4h]` |
| Show a server's token again | `sudo sentinel-watchdog machine token <id>` |
| Stop watching a server | `sudo sentinel-watchdog machine remove <id>` |
| Change domain, bot or dashboard password | `sudo sentinel-watchdog setup` (machines are kept) |
| Validate the config | `sudo sentinel-watchdog check` |
| Logs | `journalctl -u sentinel-watchdog -f` |
| Restart | `sudo systemctl restart sentinel-watchdog` |
| **Upgrade** | Re-run the installer from step 2.1. It keeps the config, refreshes the systemd unit and restarts the service |

The `machine` commands restart the service for you. Hand edits in
`watchdog.toml` apply within a minute; only `listen` needs a restart.

On the **servers**, the matching commands are `sudo sentinel watchdog test`
(send a test heartbeat) and `sudo sentinel watchdog disconnect`.

---

## 6. What's on the VPS

| Path | Contents |
|---|---|
| `/usr/local/bin/sentinel-watchdog` | The binary |
| `/etc/sentinel-watchdog/watchdog.toml` | Config: machine secrets, bot token, dashboard password. Root-only (0600) |
| `/etc/systemd/system/sentinel-watchdog.service` | The service. It runs as an unprivileged throwaway user; systemd hands it a private copy of the config (`LoadCredential=`) |
| `/var/lib/sentinel-watchdog/state.json` | Last-seen times and recent run history. Losing it resets those and sends a "no saved state" message; the next heartbeats rebuild them |
| `/etc/caddy/Caddyfile` | The HTTPS site block added by setup |

**Backing up the watchdog:** only `watchdog.toml` matters. Keep a copy in
your password manager, or just re-run setup and `machine add` on a new VPS.
New tokens then need `sentinel watchdog connect` on each server.

---

## 7. Troubleshooting

| Problem | Fix |
|---|---|
| `https://… not reachable yet` during setup | DNS not pointing here yet (`dig +short <domain>`), or ports 80/443 closed (ufw **and** the provider's cloud firewall). Then run `journalctl -u caddy -n 50` and re-run `sudo sentinel-watchdog setup` |
| `apt-get install caddy failed` | Older distros lack the package. Install Caddy from <https://caddyserver.com/docs/install>, then re-run setup |
| `systemctl status sentinel-watchdog` shows *failed* | Check `journalctl -u sentinel-watchdog -n 30`. A config error names the bad key. `LoadCredential` errors mean systemd is older than 250 |
| No test message in Telegram | Make sure you sent `/start` to the **watchdog** bot, then re-run setup. Telegram also needs outbound HTTPS from the VPS |
| `connect` says **HTTP 401** | The machine isn't registered or the token is stale. Run `machine token <id>` on the VPS and connect again |
| `connect` says **HTTP 400** (skew) | The server's clock is more than 10 minutes off: `sudo timedatectl set-ntp true` |
| `connect` says the token is for another machine | Register the right ID: `sudo sentinel-watchdog machine add <this server's id>` |
| Dashboard keeps asking for the password | The username is `admin` unless changed. Set a new password with `sudo sentinel-watchdog setup` → answer *n* to "Keep the current dashboard password?" |
| A server shows `unknown` | It has never sent a heartbeat. Run `sudo sentinel watchdog test` on that server |

See also: [watchdog guide](../guides/watchdog.md) (rules, protocol,
dashboard), [production deployment](production.md) (the whole stack).
