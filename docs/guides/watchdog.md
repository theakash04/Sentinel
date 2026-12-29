# The watchdog (dead-man switch)

After every run, the agent sends an HMAC-signed heartbeat. The watchdog runs
**somewhere else** and alerts you when heartbeats stop, so silence itself
becomes an alarm. It also catches anomalies a compromised server would rather
you didn't see.

**Placement rule:** different provider > different region > same company. A
€4 VPS at another provider is fine. Your own server is not, and neither is a
machine on the same home network: a power or internet outage takes both down.

## What it checks

| Rule | Fires when | Alert |
|---|---|---|
| Dead-man | No heartbeat for `2 × interval + grace` (grace defaults to 30 min) | 🔴 at once, then reminders after 1h, 4h, 12h, then daily |
| Recovery | A heartbeat arrives after an alert | 🟢 back after X |
| Repeated failures | 2 failed runs in a row (then every 6th) | 🔴 with the last error |
| Growth spike | A run uploads > max(5 × median of recent runs, 1 GiB) | ⚠️ possible ransomware |
| Snapshot drop | Snapshot count falls below 80% of the previous run (with ≥ 5 before) | 🚨 possible tampering |
| Repo shrink | Repository falls below 70% of its previous size (if ≥ 100 MiB) | 🚨 possible tampering |
| Drill / check failed | The agent reports a failed restore drill or integrity check (on transition) | 🧪/🔍 |
| Never reported | A registered machine hasn't sent a heartbeat by its first deadline | 🟠 once |
| Watchdog was offline | No check ran for more than 30 min | 🟠 at most once a day; every machine gets a fresh deadline |
| Started without saved state | First start, or the storage was lost | 🛡 once. Repeated: the storage isn't permanent |
| Pause | `/pause` sends `paused_until`; the dead-man waits until then | ⏸ info |

While a long backup makes progress, the agent reports every 30 minutes, so a slow
first upload doesn't raise a dead-man alert.

An alert that Telegram doesn't accept is tried again for 24 hours.

Weekly digest (Monday 08:00 UTC by default): runs, runs with changes,
failures, bytes uploaded, repo size, last drill and check.

## Dashboard

An optional read-only web page at `https://<watchdog>/` shows every machine at a
glance:

- its state (OK, overdue, failing, paused, never reported) and when it last reported
- how long until the dead-man alert fires
- snapshot count, repository size, and the last upload
- the last integrity check and restore drill, and the agent version
- the error text from failed runs
- a chart of the recent runs (data added per run), with a table view

It refreshes itself every 30 seconds. The page is read-only: it can't pause,
restore or change anything.

**It is protected.** The dashboard is **off** until you set a password, and
then it requires HTTP Basic auth. The password must be at least 16
characters (generate one with `openssl rand -base64 24`). There is no lockout,
because behind a reverse proxy every client shares one address, so the
password's length is what stops guessing. Always serve it over HTTPS. (The
serverless hosts do. For the Go watchdog, put Caddy or another proxy in front.)

| | Every host | Go watchdog also |
|---|---|---|
| Enable | `UI_PASSWORD` | `[ui] password = "…"` in `watchdog.toml` |
| Username (default `admin`) | `UI_USERNAME` | `[ui] username = "…"` |

The page never shows machine secrets. Data is rendered as text, never as
HTML, and the page sends a strict Content-Security-Policy and can't be framed.

## Status endpoint

`GET /status` returns JSON, with **HTTP 503** if any machine is overdue or
failing. Point a free uptime monitor (for example UptimeRobot) at it to watch
the watchman.

There are two implementations with identical behavior. Both pass the shared
vectors in `watchdog/testdata/`.

## Where it runs

| | Hosts | Guide |
|---|---|---|
| Go (`watchdog/`) | VPS, Raspberry Pi, containers, AWS Lambda | [watchdog-vps.md](../deployment/watchdog-vps.md), [docker.md](../deployment/docker.md), [serverless.md](../deployment/serverless.md#aws-lambda) |
| TypeScript (`watchdog/worker/`) | Cloudflare Workers, Netlify, Vercel | [serverless.md](../deployment/serverless.md) |

[where-to-run.md](../deployment/where-to-run.md) compares them and lists the settings.

`GET` or `POST /tick` runs the checks now, for hosts that sleep between requests. Every
heartbeat and `/status` request does the same. It is limited to once a minute.

The state is one JSON document. Losing it resets the anomaly baselines and the
"last seen" times; the next heartbeats fill it again.

## Protocol

```
POST /hb/<machine-id>
X-Sentinel-Sig: hex(HMAC-SHA256(raw body, machine secret))
Content-Type: application/json

{"ts":1732032000,"status":"ok","bytes_added":1048576,"snapshot_id":"a1b2c3d4",
 "snapshot_count":87,"repo_size":41000000000,"duration_s":42,"interval_s":14400,
 "drill_ok":true,"check_ok":true,"version":"v0.1.0"}
```

- `status`: `ok` | `nochange` | `failed` | `paused` (with `paused_until`) |
  `running` (a long backup makes progress; only moves the deadline)
- Rejected: bad signature or unknown machine (401), a `ts` more than 10
  minutes from the watchdog clock (400), and `ts` ≤ the last accepted (409, replay).
- Body ≤ 16 KiB.
