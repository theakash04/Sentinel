# Telegram: alerts and remote control

Telegram is Sentinel's control plane, so your backup system lives in a chat.

## Setup (part of `sentinel init`)

1. In Telegram, talk to **@BotFather** → `/newbot` → copy the token.
2. `sentinel init` asks for the token, then waits for you to send `/start` to
   your new bot. That chat becomes the **owner** (its ID goes into
   `telegram.allowed_chat_ids`).
3. The Recovery Kit is sent there. **Forward it to Saved Messages**, store it
   in your password manager, and tap **Stored ✅**.

Optional: `sudo sentinel pin set` requires a PIN for destructive actions.

## Messages you'll get

| Message | When | Muted by `/mute`? |
|---|---|---|
| ✅ backup OK (+bytes, duration, snapshot) | Run with changes | no (silent notification off) |
| 🟢 no changes · alive | Run without file changes (disable with `notify_nochange = false`) | yes |
| 🔴 BACKUP FAILED + error | Any failed run | **never** |
| 🔍 integrity check passed/failed | Weekly | failures never |
| 🧪 restore drill passed/failed | One day after the first backup, then monthly | failures never |
| 📦 Recovery Kit / monthly reminder | At init, then monthly until you tap Stored ✅ | **never** |
| `[watchdog]` 🔴 dead-man alert, reminders | From the **watchdog**, when heartbeats stop | n/a (separate bot config) |
| `[watchdog]` ⚠️/🚨 anomalies | Growth spike, snapshot drop, repo shrink, repeated failures | n/a |
| `[watchdog]` 📊 weekly digest | Mondays 08:00 UTC by default | n/a |

## Commands

| Command | Action | Confirmation |
|---|---|---|
| `/status` | Last run, next run, repo size, checks, uptime | — |
| `/snapshots` | Last 10 restore points, tap one to restore | — |
| `/run` | Back up now | — |
| `/verify` | Integrity check now | — |
| `/drill` | Restore drill now | — |
| `/restore` | Guided restore: snapshot → path → destination | ✅ + PIN |
| `/pause 6h` | Pause backups (max 7d), tells the watchdog | ✅ + PIN |
| `/resume` | Resume and back up immediately (re-arms the watchdog) | — |
| `/report` | Digest of the last 7 days | — |
| `/mute 12h` · `/unmute` | Silence routine messages (max 30d) | — |
| `/audit` | Last 15 audit entries | — |
| `/cancel` | Abort a restore wizard or PIN prompt | — |

Jobs run one at a time in the agent's queue. A second `/run` while one is
queued is rejected with a message rather than stacking up.

## Security model

- **Allowlist.** The bot ignores every chat not in `allowed_chat_ids`. In
  group chats, the *sender* must be allowlisted too. Ignored attempts are
  written to the audit log, at most once per chat per hour.
- **Stale commands are ignored.** Commands older than 5 minutes (for example,
  queued while the server was down) are not executed.
- **Inline confirmation.** Restore and pause show a ✅ Confirm button tied to a
  random, single-use nonce. It expires after 5 minutes and only works from the
  chat that requested it.
- **PIN (optional).** It's stored as an argon2id hash in the config. The bot
  deletes your PIN message from the chat. Three wrong PINs lock destructive
  commands for 15 minutes and send a 🚨 alert.
- **Audit.** Every command, confirmation, cancellation and outcome is written
  to the local SQLite audit log (`/audit`, `sentinel audit`).
- **If the server is compromised,** the attacker can read alerts and the bot
  token. Destructive actions requested *through the bot* still need your tap
  (and PIN). The watchdog runs elsewhere with its own token and alerts you
  when something looks wrong.

## Email fallback

If Telegram is unreachable, **critical** messages can fall back to SMTP:

```toml
[notify.email]
enabled = true
host = "smtp.example.com"
port = 587
username = "…"
password = "…"
from = "sentinel@example.com"
to = "you@example.com"
```
