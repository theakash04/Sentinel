#!/usr/bin/env bash
# Deploys Sentinel's watchdog to Google Cloud Run. It sleeps between requests, so
# a Cloud Scheduler job wakes it every 5 minutes to look for silent machines. Its
# state is a file in a Cloud Storage bucket.
#
#   cp deploy/watchdog/.env.example deploy/watchdog/.env      # and fill it in
#   deploy/cloud-run.sh PROJECT REGION
#
# Run it again after changing .env, for example to add a machine, or to update.
# Needs gcloud (signed in) and Docker. Set IMAGE to use a published image
# instead of building one. Docs: docs/deployment/docker.md
set -euo pipefail

PROJECT="${1:?usage: cloud-run.sh PROJECT REGION}"
REGION="${2:?usage: cloud-run.sh PROJECT REGION}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
ENV_FILE="${ENV_FILE:-$ROOT/deploy/watchdog/.env}"
NAME="${NAME:-sentinel-watchdog}"
BUCKET="${BUCKET:-$PROJECT-$NAME}"
ACCOUNT="$NAME@$PROJECT.iam.gserviceaccount.com"

[ -f "$ENV_FILE" ] || { echo "$ENV_FILE not found: copy .env.example there and fill it in" >&2; exit 1; }
gc() { gcloud --project "$PROJECT" --quiet "$@"; }
retry() { for _ in 1 2 3 4 5; do "$@" && return; sleep 5; done; "$@"; }

# KEY=value lines to YAML, the format every gcloud version reads
VARS="$(mktemp)"
trap 'rm -f "$VARS"' EXIT
while IFS= read -r line || [ -n "$line" ]; do
  key="${line%%=*}" value="${line#*=}"
  [[ "$line" == *=* && "$key" =~ ^[A-Z][A-Z0-9_]*$ && -n "$value" ]] || continue
  case "$value" in \'*\' | \"*\") value="${value:1:${#value}-2}" ;; esac
  printf "%s: '%s'\n" "$key" "${value//\'/\'\'}"
done < "$ENV_FILE" > "$VARS"

gc services enable run.googleapis.com storage.googleapis.com cloudscheduler.googleapis.com artifactregistry.googleapis.com

if [ -z "${IMAGE:-}" ]; then
  gc artifacts repositories describe sentinel --location "$REGION" >/dev/null 2>&1 ||
    gc artifacts repositories create sentinel --location "$REGION" --repository-format docker
  gc auth configure-docker "$REGION-docker.pkg.dev"
  IMAGE="$REGION-docker.pkg.dev/$PROJECT/sentinel/watchdog:$(date -u +%Y%m%d-%H%M%S)"
  docker buildx build --platform linux/amd64 --target watchdog -t "$IMAGE" --push "$ROOT"
fi

gc storage buckets describe "gs://$BUCKET" >/dev/null 2>&1 ||
  gc storage buckets create "gs://$BUCKET" --location "$REGION" --uniform-bucket-level-access --public-access-prevention
gc iam service-accounts describe "$ACCOUNT" >/dev/null 2>&1 ||
  gc iam service-accounts create "$NAME" --display-name "Sentinel watchdog"
# a new account takes a few seconds to be known everywhere
retry gc storage buckets add-iam-policy-binding "gs://$BUCKET" \
  --member "serviceAccount:$ACCOUNT" --role roles/storage.objectUser >/dev/null

# One instance at most: two would overwrite each other's state file.
gc run deploy "$NAME" --region "$REGION" --image "$IMAGE" --service-account "$ACCOUNT" \
  --allow-unauthenticated --max-instances 1 --env-vars-file "$VARS" \
  --add-volume "name=data,type=cloud-storage,bucket=$BUCKET" \
  --add-volume-mount "volume=data,mount-path=/data"
URL="$(gc run services describe "$NAME" --region "$REGION" --format 'value(status.url)')"

JOB="$NAME-tick"
if gc scheduler jobs describe "$JOB" --location "$REGION" >/dev/null 2>&1; then action=update; else action=create; fi
gc scheduler jobs "$action" http "$JOB" --location "$REGION" --schedule "*/5 * * * *" --uri "$URL/tick" --http-method GET

cat <<MSG

✔ watchdog running at $URL
  On each machine: sudo sentinel watchdog connect $URL
  Add the line it prints to $ENV_FILE and run this script again.
MSG
