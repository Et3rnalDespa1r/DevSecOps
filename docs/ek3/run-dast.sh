#!/usr/bin/env bash
set -euo pipefail

# Run only against the disposable Compose stack on a GitHub Linux runner.
: "${RUNNER_TEMP:?}"
: "${INVENTORY_DEMO_STAFF_PASSWORD:?}"

base=${DAST_HOST_BASE:-http://127.0.0.1:8080}
scan_base=${DAST_SCAN_BASE:-http://127.0.0.1:8080}
scan_network=${DAST_NETWORK:-host}
work="$RUNNER_TEMP/ek3-dast"
stage=prepare
mkdir -p "$work" evidence
chmod 0777 "$work"
on_exit() {
  local result=$?
  if (( result != 0 )); then
    printf '::error title=DAST stage::stage=%s exit=%s\n' "$stage" "$result"
  fi
  if (( result != 0 )) && [[ -f "$work/zap.log" ]]; then
    SCAN_TOKEN="${token:-}" python3 - "$work/zap.log" <<'PY'
import os
import pathlib
import sys

log = pathlib.Path(sys.argv[1]).read_text()
token = os.environ.get("SCAN_TOKEN")
if token:
    log = log.replace(token, "[REDACTED-SESSION]")
pathlib.Path("evidence/zap-error.log").write_text(log)
print(log[-4000:])
annotation = log[-800:].replace("%", "%25").replace("\r", "").replace("\n", "%0A")
print("::error title=ZAP diagnostic::" + annotation)
PY
  fi
  rm -f "$work/zap.properties"
}
trap on_exit EXIT
DAST_SCAN_BASE="$scan_base" python3 - "$work" <<'PY'
import os
import pathlib
import sys

work = pathlib.Path(sys.argv[1])
for name in ("openapi.yaml", "zap_hooks.py"):
    text = (pathlib.Path("docs/ek3") / name).read_text()
    work.joinpath(name).write_text(text.replace("http://127.0.0.1:8080", os.environ["DAST_SCAN_BASE"]))
PY
chmod 0644 "$work/openapi.yaml" "$work/zap_hooks.py"

stage=login
token=$(jq -nc --arg login staff --arg password "$INVENTORY_DEMO_STAFF_PASSWORD" \
  '{login:$login,password:$password}' |
  curl --fail --silent --show-error --max-time 5 -H 'Content-Type: application/json' \
    --data-binary @- "$base/login" | jq -er '.token')

stage=preflight
unauth_status=$(curl --silent --output /dev/null --write-out '%{http_code}' --max-time 5 "$base/items")
auth_status=$(curl --silent --output /dev/null --write-out '%{http_code}' --max-time 5 \
  -H "Authorization: Bearer $token" "$base/items")
test "$unauth_status" = 401
test "$auth_status" = 200
printf 'DAST preflight: unauthenticated /items=%s, staff /items=%s\n' "$unauth_status" "$auth_status"

{
  printf 'replacer.full_list(0).description=ek3-session\n'
  printf 'replacer.full_list(0).enabled=true\n'
  printf 'replacer.full_list(0).matchtype=REQ_HEADER\n'
  printf 'replacer.full_list(0).matchstr=Authorization\n'
  printf 'replacer.full_list(0).regex=false\n'
  printf 'replacer.full_list(0).replacement=Bearer %s\n' "$token"
} > "$work/zap.properties"
chmod 0644 "$work/zap.properties"

stage=scan
set +e
docker run --rm --network "$scan_network" \
  --mount "type=bind,src=$work,dst=/zap/wrk" \
  ghcr.io/zaproxy/zaproxy:2.17.1 \
  zap-api-scan.py -t /zap/wrk/openapi.yaml -f openapi \
  -z '-configfile /zap/wrk/zap.properties' \
  --hook /zap/wrk/zap_hooks.py -J zap-report.json -r zap-report.html -T 15 \
  > "$work/zap.log" 2>&1
scan_exit=$?
set -e

stage=file-checks
for file in zap-report.json zap-report.html zap.log dast-coverage.json; do
  test -s "$work/$file" || { echo "::error title=DAST output::missing $file"; exit 1; }
done

# The session is a disposable fixture, but do not publish it in artifacts.
stage=redaction
SCAN_TOKEN="$token" python3 - "$work" <<'PY'
import os
import pathlib
import sys

directory = pathlib.Path(sys.argv[1])
token = os.environ["SCAN_TOKEN"]
for name in ("zap-report.json", "zap-report.html", "zap.log", "dast-coverage.json"):
    path = directory / name
    path.write_text(path.read_text().replace(token, "[REDACTED-SESSION]"))
PY

stage=copy
cp "$work"/{zap-report.json,zap-report.html,zap.log,dast-coverage.json} evidence/
jq -n --argjson exit "$scan_exit" --arg unauth "$unauth_status" --arg auth "$auth_status" \
  '{scanner_exit:$exit,preflight:{unauthenticated_items:$unauth,authenticated_items:$auth}}' \
  > evidence/dast-summary.json
stage=report-check
jq -e 'has("site")' evidence/zap-report.json >/dev/null
stage=coverage-check
jq -e 'any(.[]; .method == "GET" and .path == "/items" and .status == "200")' \
  evidence/dast-coverage.json >/dev/null
stage=scanner-exit
case "$scan_exit" in
  0|1|2) ;;
  *) echo "ZAP failed technically with exit $scan_exit" >&2; exit 1 ;;
esac
