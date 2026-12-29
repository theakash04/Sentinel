# Threat model

Sentinel runs as root, holds the repository password and a Drive token, and
accepts commands from Telegram. This page lists what each actor can do, and
what limits them.

## Assets

1. **Backup data** (confidentiality and availability)
2. **Repository password** (`/etc/sentinel/repo.pass`): reads everything
3. **Drive OAuth token** (`/etc/sentinel/rclone.conf`): reads, writes and
   deletes Sentinel's files (`drive.file` scope only)
4. **Telegram bot token**: sends messages as the bot, reads commands
5. **Watchdog secret**: signs heartbeats

All secrets live in `/etc/sentinel/` with mode 0600. `sentinel doctor` fails
if any of them is group- or world-readable.

## Actors

| Actor | Can | Cannot | Mitigation |
|---|---|---|---|
| Google / Drive breach | See blob sizes and counts | Read contents, names or structure | Client-side encryption (restic) |
| Thief with the Drive files | Hold encrypted blobs | Decrypt without the password | scrypt KDF, 185-bit password |
| Stranger who finds your bot | Send it messages | Get any response or run commands | Chat-ID allowlist; ignored attempts are audited |
| Member of an allowlisted group chat | Message the group | Run commands unless also allowlisted | Sender must be allowlisted too in non-private chats |
| Someone holding your unlocked phone | Run read-only commands | Restore or pause without the PIN (if set) | Inline confirmation + optional argon2id PIN; 3 failures → 15-minute lockout + alert |
| **Root attacker on the server** | Read all secrets, delete backups via the Drive token, stop the agent | Hide that it happened | Watchdog: silence → dead-man alert; snapshot-count drop / repo shrink → anomaly alert; Drive trash keeps deletions 30 days |
| Attacker who spoofs heartbeats to hide a dead server | Nothing without the secret | Forge or replay heartbeats | HMAC-SHA256 over the body, ±10-minute timestamp window, monotonic `ts` (replays rejected with 409) |
| Network attacker | Observe TLS traffic | Read or alter it | HTTPS to Drive, Telegram and the watchdog |
| Tampered restic/rclone binary | — | Pass the installer or doctor unnoticed | Installer verifies upstream SHA-256; `doctor` re-checks install-time hashes |
| Compromised Sentinel release | Everything (it runs as root) | — | Open source, reproducible `-trimpath` builds, checksums. **This is why the code must be public.** |

## Known limits (honest list)

- **A root attacker can delete your backups.** restic over Drive has no
  append-only mode. What you get is *detection* (watchdog anomalies, the
  dead-man switch) and *Drive's 30-day trash*. If you need immutability, add a
  second repo on append-only storage (for example `restic copy` to a
  `rest-server --append-only`).
- **A root attacker can read the Telegram token** and impersonate the bot,
  sending you fake "✅" messages. They cannot fake *watchdog* messages, because
  the watchdog runs elsewhere with its own token, and its silence detection
  doesn't rely on the agent's honesty.
- **The watchdog's `/status` endpoint is public** (uptime monitors need it).
  It shows machine IDs, states and last-seen times, and nothing else. Choose
  machine IDs accordingly. The dashboard (`/`), which also shows sizes, run
  history and error text, is off by default and behind HTTP Basic auth
  with a password of at least 16 characters when enabled.
- **`/tick` is public too.** It runs checks that are due, at most once a minute per
  process, and returns nothing about your machines.
- **The host of the watchdog can read its settings:** the bot token, the dashboard
  password and the machines' heartbeat secrets. It can't read your backups. With the
  secrets it could fake heartbeats, so choose a host you trust to raise the alarm.
- **The agent's container runs as root** with four capabilities and the backed-up
  folders mounted read-only. Whoever controls Docker on that machine controls the agent.
- **Losing the password means losing the data.** That's by design.
- **Google account bans** take the storage with them. Keep a second copy with
  `restic copy` if your data justifies it.
