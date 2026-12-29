# Raspberry Pi

Every model works, from the first one and the Zero to the Pi 5, with 32-bit or
64-bit Raspberry Pi OS. The installers pick the build that matches the system,
also when a 64-bit kernel runs a 32-bit system.

## Back up a Pi

```sh
curl -fsSL https://get.sentinel.sh | sudo sh
sudo sentinel init
sudo sentinel doctor
```

From there on it is a normal server: see [production.md § 3](production.md#3-install-the-agent-on-each-server).

What the agent does differently on small machines, by itself:

| Memory | Upload units (packs) | Parallel uploads |
|---|---|---|
| under 1 GiB | 16 MiB | 2 |
| under 4 GiB | 32 MiB | 3 |
| more | 128 MiB | 5 |

To choose yourself, set `pack_size_mib` and `connections` under `[engine]` in
`/etc/sentinel/config.toml`. Unfinished packs are kept on disk in
`/var/lib/sentinel/tmp`, not in `/tmp`, which is in memory on newer systems.

Good to know:

- **The first upload can take days** on a slow connection. That's fine: the agent
  reports every 30 minutes while the upload makes progress, so the watchdog stays quiet.
- **A power cut** during a backup is no problem. The backup starts again soon
  after the Pi is back and continues with what was already uploaded.
- **The clock** must be right, or the watchdog rejects the heartbeats. Pis have no
  battery clock (except the Pi 5, with a battery added); check `timedatectl`.

## Run the watchdog on a Pi

A Pi at home is a good watchdog for servers **elsewhere**. It must not watch
machines in the same home: when the power or the internet fails, it is offline too.

```sh
curl -fsSL https://github.com/<org>/<repo>/releases/latest/download/install-watchdog.sh | sudo sh
```

The servers have to reach it over HTTPS. There are two ways:

- **A tunnel** (no open ports, works behind any router): create a Cloudflare
  Tunnel or similar that forwards its hostname to `http://127.0.0.1:8080`. In the
  setup, enter that hostname as the domain and answer **no** when it asks whether
  to get the certificate on this machine.
- **Port forwarding:** forward ports 80 and 443 of your router to the Pi, point a
  (dynamic) DNS name at your home, and let the setup install Caddy.

After an outage at home the watchdog says how long it was offline and gives every
machine a fresh deadline, so you don't get a pile of false alarms.

Prefer containers? [docker.md](docker.md) works on a Pi, too.
