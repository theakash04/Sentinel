# Getting your data back

Every snapshot is a restore point. With the default retention (48 hourly, 14
daily, 8 weekly, 12 monthly) you can go back about a year.

Every restore runs restic with `--verify`, which re-reads the restored files and
checks them against the repository. You then get a receipt on Telegram.

## 1. Server alive: one file or folder

```sh
sentinel restore                                    # wizard: pick snapshot → browse → pick → confirm
sentinel snapshots                                  # list restore points
sentinel restore latest --path /home/app/.env       # one file, back in place
sentinel restore latest --path /var/www             # one folder, back in place
sentinel restore a1b2c3d4 --path /etc --to /tmp/etc-check   # older point, safe target
sentinel restore latest                             # EVERYTHING to / (asks first)
```

Add `--yes` to skip the confirmation in scripts. Single files are restored
next to their destination and then renamed into place atomically.

## 2. Browse a snapshot like a disk

```sh
sudo apt install fuse3       # once
sentinel mount a1b2c3d4 /mnt/past      # or: latest, or: all (whole repo)
cp /mnt/past/home/app/.env /tmp/
# Ctrl-C unmounts
```

## 3. From your phone

Send `/restore`, pick a snapshot, reply with a path, choose *original
location* or *safe copy*, confirm (and enter your PIN if you set one). You get
a receipt when it's done. See [telegram.md](telegram.md).

## 4. Total server loss

**Realistic time: 30–90 minutes**, mostly spent downloading.

You need your **Recovery Kit** (password manager or Telegram) and a computer
with a browser and rclone (for the one-time Google sign-in).

1. **Fresh OS.** On Hetzner, use Robot → *Rescue* → `installimage`. Install
   **the same distribution and release** as before. The old one is recorded in
   `/var/backups/sentinel/os-release.txt` inside every snapshot. Other providers:
   reinstall from the console.
2. **Install Sentinel.**
   ```sh
   curl -fsSL https://get.sentinel.sh | sudo sh
   ```
3. **Recover.**
   ```sh
   sudo sentinel recover
   ```
   - Paste the Recovery Kit.
   - Set up Drive access. It prints a `rclone authorize "drive" "…"` command for
     your laptop; paste the result back. (The original OAuth client ID and secret
     work. Create new ones if you've lost them.)
   - Pick a snapshot (default: the newest for this machine).
   - Choose what to restore:

   | `--mode` | Restores | Use when |
   |---|---|---|
   | `data` *(default)* | `/etc`, homes, `/root`, `/opt`, `/srv`, `/var/www`, `/var/lib` (minus package DBs), `/usr/local`, dumps | Fresh OS of the same release. Safest |
   | `full` | Everything except boot, disk and network config | Same hardware, same release, and you want an exact clone |
   | `dir --target /restored` | Everything into a folder | Different server, or you want to pick by hand |

   Every mode skips `/boot`, `/etc/fstab`, `/etc/crypttab`, mdadm config,
   machine-id and network config, because those describe the *new* disks and NICs.
4. **Reinstall packages.** `recover` prints the exact command, for example:
   ```sh
   dpkg --set-selections < /var/backups/sentinel/packages.txt && apt-get -y dselect-upgrade
   ```
5. **Load database dumps** from `/var/backups/` (the pre-hooks created them),
   for example `zstd -dc /var/backups/postgres/all.sql.zst | sudo -u postgres psql`.
6. **Restart services, or reboot.**
7. **Check.** `sentinel doctor`. In `data` and `full` mode the restored config
   brings back your Telegram and watchdog settings, and the agent is re-enabled.
   Its first heartbeat re-arms the watchdog automatically.

## 5. Without Sentinel at all (the escape hatch)

The repository is plain restic. With the kit's password:

```sh
export RESTIC_PASSWORD='…from the kit…'
restic -r rclone:gdrive:backups/hetzner-01 snapshots
restic -r rclone:gdrive:backups/hetzner-01 restore latest --target /restored
```

Any rclone with a `gdrive` remote works (`rclone config`).

## 6. When verification fails

- **Integrity check failed:** run `sentinel verify` again. If it still fails,
  run `restic check --read-data` manually for the full picture, and see
  restic's [repair guide](https://restic.readthedocs.io/en/stable/077_troubleshooting.html).
  Keep the server's local data until a later check passes.
- **Restore drill failed:** the drill report names the files that differ.
  Check whether something rewrote them in place between the backup and the
  drill. If not, treat it like a failed integrity check.
- **Snapshot count dropped / repo shrank:** someone may be deleting backups.
  Check Drive's trash (kept for 30 days) and your server's auth logs. Rotate
  the rclone token in the Google account's security settings.
