#!/bin/sh
# Sets up Sentinel with Docker from the published images:
#
#   sh docker-setup.sh watchdog
#   sh docker-setup.sh agent /home /etc        (the folders to back up)
#
# Writes compose.yaml into ./sentinel-watchdog or ./sentinel-agent, asks for
# what is missing and starts it. Run it again to update.
#
# Environment:
#   SENTINEL_REPO     GitHub repository that published the images
#   SENTINEL_VERSION  image tag: a release, "latest" or "edge" (the main branch)
#   SENTINEL_DIR      where to put the files
#   SENTINEL_START=0  write the files, don't start anything
#   SENTINEL_FILES    read compose.yaml from a checkout instead of GitHub
set -eu

say() { printf '%s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }
tty_ok() { [ -r /dev/tty ] && [ -w /dev/tty ] && (: </dev/tty) 2>/dev/null; }

fetch() { # path-in-repository destination
  if [ -n "${SENTINEL_FILES:-}" ]; then
    cp "$SENTINEL_FILES/$1" "$2"
  else
    curl -fsSL --proto '=https' --tlsv1.2 --retry 3 -o "$2" \
      "https://raw.githubusercontent.com/$REPO/$REF/$1" || die "could not download $1 from $REPO"
  fi
}

# ask VARIABLE "question" pattern: fills an empty line of .env from the terminal
ask() {
  [ -z "$(sed -n "s/^$1=//p" .env)" ] || return 0
  while :; do
    printf '%s: ' "$2" >/dev/tty
    IFS= read -r answer </dev/tty || return 0
    [ -n "$answer" ] || return 0 # skipped
    printf '%s\n' "$answer" | grep -Eqx -e "$3" && break
    printf 'That does not look right. Try again, or press Enter to skip.\n' >/dev/tty
  done
  NAME="$1" VALUE="$answer" awk \
    'index($0, ENVIRON["NAME"] "=") == 1 { print ENVIRON["NAME"] "=" ENVIRON["VALUE"]; next } { print }' \
    .env >.env.new
  cat .env.new >.env # keeps the file's permissions
  rm -f .env.new
}

# The folders replace the example line in compose.yaml.
add_folders() {
  volumes=""
  for folder in "$@"; do
    case "$folder" in
      /) die "name the folders to back up; for a whole server use the binary installer" ;;
      /*) ;;
      *) die "not a full path: $folder" ;;
    esac
    case "$folder" in *[:\"\$\\]*) die "unsupported character in: $folder" ;; esac
    folder=${folder%/}
    [ -d "$folder" ] || die "no such folder: $folder"
    volumes="$volumes      - \"$folder:/backup$folder:ro\"
"
  done
  VOLUMES="$volumes" awk \
    '$0 == "      - /srv:/backup/srv:ro" { printf "%s", ENVIRON["VOLUMES"]; next } { print }' \
    compose.yaml >compose.new
  mv compose.new compose.yaml
}

main() {
  REPO="${SENTINEL_REPO:-sentinel-backup/sentinel}"
  VERSION="${SENTINEL_VERSION:-edge}"
  case "$VERSION" in edge | latest) REF=HEAD ;; *) REF=$VERSION ;; esac
  owner=$(printf '%s' "${REPO%%/*}" | tr '[:upper:]' '[:lower:]')

  what=${1:-}
  [ $# -eq 0 ] || shift
  case "$what" in
    watchdog) name=sentinel-watchdog ;;
    agent) name=sentinel ;;
    *) die "usage: docker-setup.sh watchdog | agent FOLDER..." ;;
  esac
  image="ghcr.io/$owner/$name:$VERSION"
  dir="${SENTINEL_DIR:-sentinel-$what}"
  start="${SENTINEL_START:-1}"

  if [ "$start" != 0 ]; then
    docker compose version >/dev/null 2>&1 || die "Docker with the compose plugin is required: https://docs.docker.com/engine/install/"
    docker info >/dev/null 2>&1 || die "cannot talk to Docker; run this with sudo"
  fi

  if [ -f "$dir/compose.yaml" ]; then
    [ $# -eq 0 ] || die "$dir is already set up; change the folders in $dir/compose.yaml"
    cd "$dir"
    sed "s|^    image: ghcr\.io/.*/$name:.*|    image: $image|" compose.yaml >compose.new
    mv compose.new compose.yaml
    say "→ keeping your settings in $dir, image $image"
  else
    [ "$what" != agent ] || [ $# -gt 0 ] || die "name the folders to back up, e.g.: docker-setup.sh agent /home /etc"
    mkdir -p "$dir"
    cd "$dir"
    fetch "deploy/$what/compose.yaml" compose.tmp
    # use the published image instead of building from a checkout
    sed -e '/^    # Built from this repository/,/^      target: /d' \
      -e "s|^    image: $name\$|    image: $image|" compose.tmp >compose.new
    rm -f compose.tmp
    if ! grep -qx "    image: $image" compose.new || grep -q '^    build:' compose.new; then
      die "this script does not match the compose.yaml it downloaded"
    fi
    mv compose.new compose.yaml
    if [ "$what" = agent ]; then
      # a failed check must not leave a half set up folder behind
      (add_folders "$@") || { rm -f compose.yaml compose.new; exit 1; }
    fi
    say "→ wrote $dir/compose.yaml"
  fi

  if [ "$what" = watchdog ]; then
    if [ ! -f .env ]; then
      fetch deploy/watchdog/.env.example .env.new
      (umask 077 && sed 's|^PUBLIC_URL=.*|PUBLIC_URL=|' .env.new >.env)
      rm -f .env.new
    fi
    if [ "$start" != 0 ] && tty_ok; then
      ask TELEGRAM_TOKEN "Telegram bot token (from @BotFather)" '[0-9]+:[A-Za-z0-9_-]+'
      ask TELEGRAM_CHAT_IDS "Telegram chat ID" '-?[0-9]+(,-?[0-9]+)*'
      ask PUBLIC_URL "HTTPS address agents will use (Enter to set it later)" 'https://[A-Za-z0-9._:/-]+'
    fi
  fi

  [ "$start" != 0 ] || return 0
  if [ "$what" = watchdog ] && { [ -z "$(sed -n 's/^TELEGRAM_TOKEN=//p' .env)" ] ||
    [ -z "$(sed -n 's/^TELEGRAM_CHAT_IDS=//p' .env)" ]; }; then
    say "Fill in TELEGRAM_TOKEN and TELEGRAM_CHAT_IDS in $dir/.env, then run this again."
    return 0
  fi

  docker compose pull ||
    die "could not pull $image. Is it published, and is the package public (or did you 'docker login ghcr.io')?"
  docker compose up -d

  if [ "$what" = watchdog ]; then
    say ""
    say "✔ The watchdog is running on 127.0.0.1:8080. Put HTTPS in front of it (see docs/deployment/docker.md)."
    say "  Add a machine: run 'sentinel watchdog connect https://<address>' there, add the printed"
    say "  line to $dir/.env, then: cd $dir && docker compose up -d"
  elif [ -f config/config.toml ]; then
    say "✔ The agent is running. Check it: cd $dir && docker compose exec agent sentinel doctor"
  elif tty_ok; then
    docker compose exec agent sentinel init </dev/tty
  else
    say "Next: cd $dir && docker compose exec agent sentinel init"
  fi
}

# in a function so that a cut-off download runs nothing
main "$@"
