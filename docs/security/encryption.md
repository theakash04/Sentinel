# Encryption — what Google sees, and what it doesn't

**Short version:** your server encrypts everything before upload. Google
stores only random-looking blobs. Without your repository password, nobody
can read your backups: not Google, not us, and not you.

## What Google sees on Drive

Opaque encrypted pack files with random names, plus their sizes. It does
**not** see file contents, file **names**, folder structure, `.env` contents,
or how many files you have.

You can check this yourself. The end-to-end test (`scripts/e2e.sh`) backs up
a `.env` containing a known secret, then searches the raw remote for that
secret and for file names, and fails if it finds either.

## How it works

Sentinel doesn't implement any cryptography. It uses
[restic's](https://restic.readthedocs.io/en/stable/100_references.html#design),
which has been in production for over a decade:

1. `sentinel init` generates a **32-character random password** (~185 bits,
   unambiguous alphabet) and stores it in `/etc/sentinel/repo.pass` (mode 0600).
2. restic derives a key from it with **scrypt**, a memory-hard KDF that makes
   brute force expensive by design.
3. Every chunk of every file, plus all tree metadata (names, paths,
   permissions), is encrypted **on your server** with AES-256 and
   authenticated with Poly1305-AES. Tampering is detected on read.
4. Chunks are content-addressed and deduplicated, so identical data anywhere
   in your history is stored once.

## Drive access is narrow too

Sentinel's Google OAuth client uses the **`drive.file`** scope. rclone, and so
Sentinel, can only see files it created. It cannot read the rest of your
Drive.

## Threat model (summary)

| Attacker | Result |
|---|---|
| Google / Drive breach | Gets encrypted blobs. Cannot read anything |
| Someone steals your Drive files | Useless without the password |
| Someone has the password but not Drive access | Useless without the repo |
| Server compromised, backups deleted | Watchdog anomaly alert fires; Drive keeps deleted files in trash for 30 days |
| **You lose the password** | **Data is gone. Permanently. By design.** |

That last row is why `init` creates a **Recovery Kit**. It prints the kit in
your terminal and sends it to your Telegram chat with a **Stored ✅** button,
then reminds you monthly until you tap it. Put the kit in your password
manager. See [threat-model.md](threat-model.md) for the full analysis.
