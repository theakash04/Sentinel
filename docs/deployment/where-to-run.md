# Where to run Sentinel

Sentinel has two parts with different needs:

- The **agent** makes the backups. It must run on the machine whose files it
  backs up, so it can't be serverless.
- The **watchdog** alerts you when backups stop. It can run almost anywhere, as
  long as that place doesn't fail together with the machines it watches.

> **Don't put the watchdog on the same home network as the machines it
> watches.** If the power or the internet connection fails, it fails too and
> can't tell you. A Raspberry Pi at home is a good watchdog for servers
> elsewhere. For machines at home, use one of the hosted options.

## Agent

| Machine | How | Guide |
|---|---|---|
| Server or VPS | Binary + systemd | [production.md](production.md) |
| Any Raspberry Pi, including 32-bit ones and the Zero | Binary + systemd | [raspberry-pi.md](raspberry-pi.md) |
| NAS, Docker host, Kubernetes volumes | Container | [docker.md](docker.md) |

To back up a whole system and restore it in place, use the binary. The container
backs up the folders you mount into it.

## Watchdog

| Host | State is kept in | What runs the checks | Guide |
|---|---|---|---|
| **Cloudflare Workers** (free, recommended) | Durable Object | Cron, every 5 min | [serverless.md](serverless.md#cloudflare-workers) |
| AWS Lambda | S3 | EventBridge, every 5 min | [serverless.md](serverless.md#aws-lambda) |
| Netlify | Netlify Blobs | Scheduled function, every 10 min | [serverless.md](serverless.md#netlify) |
| Vercel | Redis (Upstash) | Cron **once a day** on the free plan, plus an uptime monitor | [serverless.md](serverless.md#vercel) |
| VPS or Raspberry Pi | Local file | Built-in timer | [watchdog-vps.md](watchdog-vps.md) |
| Docker, Kubernetes | Volume | Built-in timer | [docker.md](docker.md) |
| Fly.io | Volume | Built-in timer | [docker.md](docker.md#flyio) |
| Google Cloud Run | Storage bucket | Cloud Scheduler, every 5 min | [docker.md](docker.md#google-cloud-run) |
| Other container platforms | Volume or S3 | Built-in timer, or a scheduler that opens `/tick` | [docker.md](docker.md#other-container-platforms) |

Deno Deploy is not on the list because it [shuts down in April
2027](https://docs.deno.com/deploy/).

All of them follow the same rules and use the same settings, so you can move
later: deploy the new one with the same settings file, then run
`sudo sentinel watchdog connect <new URL>` on each machine and add the line it
prints. Only the history starts again.

## Settings

Every host reads the same environment variables. Put them into one file,
[`deploy/watchdog/.env`](../../deploy/watchdog/.env.example); each guide shows
how to load it.

| Variable | Meaning |
|---|---|
| `TELEGRAM_TOKEN`, `TELEGRAM_CHAT_IDS` | The bot that sends the alerts, and the chats it writes to (separated by commas) |
| `MACHINE_<NAME>` | One per machine: the `swd1_…` token from `sentinel watchdog connect <URL>` |
| `MACHINES` | Several tokens in one variable, separated by commas |
| `UI_PASSWORD`, `UI_USERNAME` | The [dashboard](../guides/watchdog.md#dashboard). Off without a password (16+ characters). User: `admin` |
| `GRACE_S` | Extra seconds before a silent machine is overdue. Default 1800 |
| `DIGEST_WEEKDAY`, `DIGEST_HOUR_UTC` | When the weekly summary comes. Default `monday`, `8`. `off` disables it |
| `STATE_URL` | Go watchdog only: `file:///data/state.json` or `s3://bucket/key?region=…` |
| `PORT`, `PUBLIC_URL` | Go watchdog only: port to listen on, and the address that `machine add` puts into tokens |

## Is it working?

1. `curl https://<watchdog>/healthz` prints `ok`. A mistake in the settings is
   named here on the serverless hosts; the Go watchdog refuses to start and logs it.
2. Telegram shows "🛡 The watchdog is running". It comes when there is no saved
   state, so **once**. If you see it again and again, the storage isn't permanent
   and silent machines can go unnoticed.
3. On each machine, `sudo sentinel watchdog test` reports `ok`.
4. Point a free uptime monitor at `https://<watchdog>/status`. It answers 503
   while a machine is overdue or failing, and it notices when the watchdog
   itself is gone. Each visit also runs the checks (at most once a minute).
