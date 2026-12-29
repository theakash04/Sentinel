# Containers: Docker, NAS, Kubernetes, Fly.io, Cloud Run

Both images build for amd64, arm64 and 32-bit ARM (v7 and v6). The Compose files
build them from this repository; once you [publish a
release](production.md#1-publish-a-release-maintainers-only), you can use
`ghcr.io/<owner>/sentinel` and `ghcr.io/<owner>/sentinel-watchdog` instead.

## Quick setup from published images

Once the images are on `ghcr.io` (see [below](#publishing-the-images)), one command
on the target machine sets everything up. It needs Docker and nothing else from
this repository. Replace `OWNER/REPO` with your GitHub repository.

```sh
# the watchdog, on its own machine
curl -fsSL https://github.com/OWNER/REPO/releases/latest/download/docker-setup.sh | sudo sh -s -- watchdog

# the agent, on each machine to back up: name the folders
curl -fsSL https://github.com/OWNER/REPO/releases/latest/download/docker-setup.sh | sudo sh -s -- agent /home /etc
```

It writes `compose.yaml` into `./sentinel-watchdog` or `./sentinel-agent`, asks for
the Telegram token and chat ID (the agent then starts `sentinel init`) and starts
the container. Run it again to update; your settings are kept. The commands in the
rest of this page work in that directory too.

To try the main branch before the first release:

```sh
curl -fsSL https://raw.githubusercontent.com/OWNER/REPO/HEAD/install/docker-setup.sh |
  sudo SENTINEL_REPO=OWNER/REPO sh -s -- watchdog
```

### Publishing the images

Push this repository to GitHub. There is nothing to configure:

- **Every push to `main` or `master`** runs all tests, then builds both images and
  publishes them as `edge` (`.github/workflows/publish.yml`; it also has a "Run
  workflow" button).
- **A version tag** (`git tag v0.1.0 && git push origin v0.1.0`) publishes that
  version and `latest`, plus a release with `docker-setup.sh` and the binaries.

The run's summary page shows the commands with your repository filled in.

**Once, after the first run:** GitHub creates new packages as private. Make
`sentinel` and `sentinel-watchdog` public (your profile → Packages → the package →
Package settings → Change visibility; this can't be undone), or run
`docker login ghcr.io` on each machine. The `curl` commands also need a public
repository.

## Agent, from a checkout

```sh
cd deploy/agent
# list your folders under "volumes" in compose.yaml, e.g.  - /srv:/backup/srv:ro
docker compose up -d
docker compose exec agent sentinel init
```

It backs up everything under `/backup`, plus its own settings.

- Run every command in the running container: `docker compose exec agent sentinel status`
  (or `run`, `snapshots`, `doctor`, …). Don't use `docker compose run`.
- **Restore** into `/restore`, which is the folder `deploy/agent/restore`:
  ```sh
  docker compose exec agent sentinel restore latest --path /backup/srv --to /restore/srv
  ```
  Your folders are mounted read-only, so a restore can't overwrite them. Move the
  files back yourself.
- **Lost everything?** `sentinel recover` in a new container also restores to `/restore`.
- **Databases:** dump hooks run inside the container, and the image has no database
  clients. Build an image on top of ours that adds them, or let the database's own
  container write dumps into a folder you back up.
- **A whole server, system files included:** use the [binary](production.md) instead.
- The settings, with the repository password, are in `deploy/agent/config`. Keep the
  Recovery Kit somewhere else.

It runs as root to read files of every owner, but with four capabilities only, a
read-only file system and no new privileges.

## Watchdog, from a checkout

```sh
cd deploy/watchdog
cp .env.example .env && chmod 600 .env     # and fill it in
docker compose up -d
```

It listens on `127.0.0.1:8080`. Put your reverse proxy with HTTPS in front, or use
the Cloudflare Tunnel that is prepared in `compose.yaml` (64-bit systems only).

To add a machine, run `sudo sentinel watchdog connect https://<watchdog>` **on that
machine**, add the line it prints to `.env`, and run `docker compose up -d` again.

## Kubernetes

`deploy/kubernetes/watchdog.yaml` and `agent.yaml`; the steps are at the top of each
file. Don't run the watchdog in the cluster it watches.

## Fly.io

`deploy/fly.toml`; the steps are at the top of the file. It has to stay awake, so it
runs one small Machine all the time.

## Google Cloud Run

```sh
cp deploy/watchdog/.env.example deploy/watchdog/.env     # and fill it in
deploy/cloud-run.sh PROJECT REGION
```

Needs `gcloud` (signed in) and Docker. The script creates the service, a private
bucket for the state and a schedule that opens `/tick` every 5 minutes. Run it again
after changing `.env`.

## Other container platforms

The watchdog image needs four things:

1. **Port:** it listens on `PORT`, or 8080.
2. **State that survives:** a volume at `/data` (writable for user 65532 if the
   platform doesn't run it as root), or `STATE_URL=s3://bucket/key?region=…` with
   `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`. Other S3-compatible services
   work with `&endpoint=https://…`. Test one with
   `docker run --rm --env-file .env <image> check`.
3. **A check every few minutes:** if the platform puts idle containers to sleep, let
   a scheduler or uptime monitor open `/tick` or `/status` every 5 minutes.
4. **One instance**, if the state is a file. With S3 there can be several.
