#!/usr/bin/env bash
# Runs the zip that gets deployed to AWS Lambda in AWS's own runtime image, with
# its state in an S3-compatible server and a fake Telegram: heartbeat, status,
# schedule, dashboard login, and a cold start in between.
#   scripts/lambda-test.sh
# Needs Docker, Go, zip, curl, openssl and python3. Everything it creates has a
# unique name and is removed again at the end.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
RUN="sentinel-ltest-$$"
W="$(mktemp -d "/tmp/$RUN.XXXXXX")"
SECRET=lambda-test-secret-0123456789
PASS=lambda-test-password
pass() { printf '\033[32m✔ %s\033[0m\n' "$*"; }
fail() { printf '\033[31m✘ %s\033[0m\n' "$*"; docker logs --tail 30 "$RUN-fn" 2>&1 || true; exit 1; }
cleanup() { docker rm -f "$RUN-fn" "$RUN-s3" "$RUN-tg" >/dev/null 2>&1 || true; docker network rm "$RUN" >/dev/null 2>&1 || true; }
trap cleanup EXIT

# The image runs on this machine's architecture; the deployed zip is for arm64.
ARCH="$(go env GOARCH)"
make -s -C "$ROOT" lambda LAMBDA_ARCH="$ARCH" LAMBDA_ZIP="$W/function.zip"
mkdir "$W/task"
python3 -c 'import sys, zipfile
z = zipfile.ZipFile(sys.argv[1]); i, = z.infolist()
assert i.filename == "bootstrap" and i.external_attr >> 16 & 0o111, "bootstrap must be executable"
open(sys.argv[2], "wb").write(z.read(i))' "$W/function.zip" "$W/task/bootstrap"
chmod 755 "$W/task" "$W/task/bootstrap"
pass "zip built for $ARCH"

docker network create "$RUN" >/dev/null
KEYS=(-e AWS_ACCESS_KEY_ID=lambdatest -e AWS_SECRET_ACCESS_KEY=lambdatestsecret -e AWS_REGION=eu-central-1)
docker run -d --name "$RUN-s3" --network "$RUN" -p 127.0.0.1:0:9000 -e RUSTFS_ACCESS_KEY=lambdatest -e RUSTFS_SECRET_KEY=lambdatestsecret rustfs/rustfs:latest >/dev/null
cat > "$W/telegram.py" <<'PY'
import http.server, json
class H(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        text = json.loads(self.rfile.read(int(self.headers["Content-Length"])))["text"]
        print("MESSAGE", json.dumps(text, ensure_ascii=False), flush=True)
        body = b'{"ok":true,"result":{"message_id":1,"chat":{"id":1}}}'
        self.send_response(200); self.send_header("Content-Length", str(len(body))); self.end_headers(); self.wfile.write(body)
    def log_message(self, *a): pass
http.server.HTTPServer(("", 80), H).serve_forever()
PY
docker run -d --name "$RUN-tg" --network "$RUN" -v "$W/telegram.py:/telegram.py:ro" python:3-slim python /telegram.py >/dev/null

TOKEN="swd1_$(printf '{"u":"https://x.example","i":"web-1","s":"%s","n":3600}' "$SECRET" | openssl base64 -A | tr '+/' '-_' | tr -d '=')"
# the same variables as in deploy/lambda/template.yaml, unused ones empty
start() {
  docker rm -f "$RUN-fn" >/dev/null 2>&1 || true
  docker run -d --name "$RUN-fn" --network "$RUN" -p 127.0.0.1:0:8080 -v "$W/task:/var/task:ro" "${KEYS[@]}" \
    -e "STATE_URL=s3://sentinel/state.json?endpoint=http://$RUN-s3:9000" -e "TELEGRAM_API=http://$RUN-tg" \
    -e TELEGRAM_TOKEN=1:x -e TELEGRAM_CHAT_IDS=42 -e "MACHINES=$TOKEN" -e UI_USERNAME=admin -e "UI_PASSWORD=$PASS" \
    -e GRACE_S= -e DIGEST_WEEKDAY= -e DIGEST_HOUR_UTC= public.ecr.aws/lambda/provided:al2023 bootstrap >/dev/null
  FN="http://$(docker port "$RUN-fn" 8080 | head -1)/2015-03-31/functions/function/invocations"
}
invoke() { curl -sS --retry 20 --retry-delay 1 --retry-all-errors -m 40 "$FN" -d "$1"; }
# http METHOD PATH [HEADER VALUE [BODY]]: the event for a request to the function URL
http() {
  invoke "$(python3 -c 'import json, sys
method, path, header, value, body = sys.argv[1:]
print(json.dumps({"version": "2.0", "rawPath": path, "rawQueryString": "", "headers": {header: value}, "body": body, "isBase64Encoded": False,
  "requestContext": {"domainName": "id.lambda-url.eu-central-1.on.aws", "http": {"method": method, "path": path, "sourceIp": "203.0.113.7"}}}))' \
    "$1" "$2" "${3:-accept}" "${4:-*/*}" "${5:-}")"
}
field() { python3 -c 'import json, sys
v = json.load(sys.stdin)
for k in sys.argv[1:]: v = v[int(k) if isinstance(v, list) else k]
print(v)' "$@"; }

S3="http://$(docker port "$RUN-s3" 9000 | head -1)"
curl -s -o /dev/null --retry 40 --retry-delay 1 --retry-all-errors "$S3/"
(cd "$ROOT" && AWS_ACCESS_KEY_ID=lambdatest AWS_SECRET_ACCESS_KEY=lambdatestsecret SENTINEL_TEST_S3="s3://sentinel/check.json?endpoint=$S3" \
  go test -count=1 -run TestS3Real ./watchdog/internal/store >/dev/null) || fail "storage tests against the S3 server"
pass "storage tests, bucket created"

start
[ "$(http GET /healthz | field body)" = "ok" ] || fail "healthz"
[ "$(http GET /status | field statusCode)" = 200 ] || fail "status"
pass "function answers requests"

BODY="{\"ts\":$(date +%s),\"status\":\"ok\",\"bytes_added\":5,\"snapshot_count\":1,\"repo_size\":100,\"interval_s\":3600}"
SIG="$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac "$SECRET" | sed 's/.* //')"
[ "$(http POST /hb/web-1 x-sentinel-sig "$SIG" "$BODY" | field statusCode)" = 200 ] || fail "heartbeat not accepted"
[ "$(http POST /hb/web-1 x-sentinel-sig "$SIG" "$BODY" | field statusCode)" = 409 ] || fail "replayed heartbeat accepted"
[ "$(http POST /hb/web-1 x-sentinel-sig 00 "$BODY" | field statusCode)" = 401 ] || fail "unsigned heartbeat accepted"
pass "heartbeats verified"

start # a cold start: everything it knows has to come from S3
[ "$(http GET /status | field body | field machines 0 state)" = ok ] || fail "state lost on a cold start"
[ "$(invoke '{"version":"0","detail-type":"Scheduled Event","source":"aws.events","detail":{}}')" = null ] || fail "schedule"
pass "state survives a cold start, the schedule runs the check"

[ "$(http GET / | field statusCode)" = 401 ] || fail "dashboard without a password"
http GET / | field body | grep -c '<form id="login"' >/dev/null || fail "no login form"
[ "$(http GET /api/dashboard | field statusCode)" = 401 ] || fail "dashboard data without a password"
AUTH="$(printf 'admin:%s' "$PASS" | openssl base64 -A)"
[ "$(http GET /api/dashboard authorization "Basic $AUTH" | field body | field machines 0 id)" = web-1 ] || fail "dashboard login"
pass "dashboard"

docker logs "$RUN-tg" > "$W/telegram.log" 2>&1
grep -c "MESSAGE" "$W/telegram.log" >/dev/null || fail "no Telegram message"
[ "$(grep -c "no saved state" "$W/telegram.log")" = 1 ] || fail "expected one start message: $(cat "$W/telegram.log")"
pass "alerts delivered: $(grep -c MESSAGE "$W/telegram.log") message"
printf '\n\033[32mALL LAMBDA CHECKS PASSED\033[0m\n'
