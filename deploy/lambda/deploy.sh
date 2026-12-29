#!/usr/bin/env bash
# Deploys Sentinel's watchdog to AWS Lambda with the template next to this file.
#
#   cp deploy/watchdog/.env.example deploy/watchdog/.env      # and fill it in
#   deploy/lambda/deploy.sh [REGION]
#
# Run it again after changing .env, for example to add a machine, or to update.
# Needs the AWS CLI version 2 (signed in), Go and zip. With a downloaded
# sentinel-watchdog_lambda.zip you don't need the last two: set ZIP to its path.
# Docs: docs/deployment/serverless.md
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
REGION="${1:-${AWS_REGION:-$(aws configure get region || true)}}"
ENV_FILE="${ENV_FILE:-$ROOT/deploy/watchdog/.env}"
NAME="${NAME:-sentinel-watchdog}"

[ -n "$REGION" ] || { echo "usage: deploy.sh REGION (for example eu-central-1)" >&2; exit 1; }
[ -f "$ENV_FILE" ] || { echo "$ENV_FILE not found: copy .env.example there and fill it in" >&2; exit 1; }
aws() { command aws --region "$REGION" "$@"; }

TMP="$(mktemp -d)"
trap 'rm -f "$TMP"/parameters.json "$TMP"/template.yaml "$TMP"/packaged.yaml; rmdir "$TMP"' EXIT

# --- .env to the template's parameters ----------------------------------------------
json() { local s="${1//\\/\\\\}"; printf '"%s"' "${s//\"/\\\"}"; }
parameters="" machines=""
set_parameter() { parameters+="${parameters:+, }\"$1\": $(json "$2")"; }
while IFS= read -r line || [ -n "$line" ]; do
  key="${line%%=*}" value="${line#*=}"
  [[ "$line" == *=* && "$key" =~ ^[A-Z][A-Z0-9_]*$ && -n "$value" ]] || continue
  case "$value" in \'*\' | \"*\") value="${value:1:${#value}-2}" ;; esac
  case "$key" in
    MACHINES | MACHINE_*)
      [[ "$value" == swd1_* ]] || { echo "$key: expected a token (swd1_...)" >&2; exit 1; }
      machines+="${machines:+,}$value" ;;
    TELEGRAM_TOKEN) set_parameter TelegramToken "$value" ;;
    TELEGRAM_CHAT_IDS) set_parameter TelegramChatIds "$value" ;;
    UI_USERNAME) set_parameter UiUsername "$value" ;;
    UI_PASSWORD) set_parameter UiPassword "$value" ;;
    GRACE_S) set_parameter GraceS "$value" ;;
    DIGEST_WEEKDAY) set_parameter DigestWeekday "$value" ;;
    DIGEST_HOUR_UTC) set_parameter DigestHourUtc "$value" ;;
    PUBLIC_URL | TUNNEL_TOKEN) ;; # not needed here
    *) echo "! $key is not a setting of template.yaml, ignoring it" >&2 ;;
  esac
done < "$ENV_FILE"
set_parameter Machines "$machines"
(umask 077 && printf '{"Parameters": {%s}}\n' "$parameters" > "$TMP/parameters.json")

# --- code ----------------------------------------------------------------------------
if [ -z "${ZIP:-}" ]; then
  make -C "$ROOT" lambda
  ZIP="$ROOT/dist/sentinel-watchdog_lambda.zip"
fi
ZIP="$(cd "$(dirname "$ZIP")" && pwd)/$(basename "$ZIP")"
sed "s|\.\./\.\./dist/sentinel-watchdog_lambda.zip|$ZIP|" "$ROOT/deploy/lambda/template.yaml" > "$TMP/template.yaml"

ACCOUNT="$(aws sts get-caller-identity --query Account --output text)"
BUCKET="${BUCKET:-$NAME-code-$ACCOUNT-$REGION}"
aws s3api head-bucket --bucket "$BUCKET" >/dev/null 2>&1 || aws s3 mb "s3://$BUCKET"
aws cloudformation package --template-file "$TMP/template.yaml" --s3-bucket "$BUCKET" \
  --output-template-file "$TMP/packaged.yaml" >/dev/null

# --- deploy --------------------------------------------------------------------------
aws cloudformation deploy --template-file "$TMP/packaged.yaml" --stack-name "$NAME" \
  --capabilities CAPABILITY_IAM --no-fail-on-empty-changeset \
  --parameter-overrides "file://$TMP/parameters.json"
URL="$(aws cloudformation describe-stacks --stack-name "$NAME" \
  --query "Stacks[0].Outputs[?OutputKey=='Url'].OutputValue" --output text)"
URL="${URL%/}"

cat <<MSG

✔ watchdog running at $URL
  On each machine: sudo sentinel watchdog connect $URL
  Add the line it prints to $ENV_FILE and run this script again.
MSG
