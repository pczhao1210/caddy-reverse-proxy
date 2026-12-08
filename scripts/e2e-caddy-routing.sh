#!/bin/sh
set -eu

ROOT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
marker=$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')
project="gateway-e2e-$marker"
GATEWAY_ADMIN_TOKEN=$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')
export GATEWAY_ADMIN_TOKEN

compose() {
  docker compose --env-file /dev/null -p "$project" -f "$ROOT_DIR/scripts/e2e-compose.yml" "$@"
}

cleanup() {
  compose down --volumes --rmi local
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

compose up --build -d --wait --wait-timeout 120
control="http://$(compose port platform 8080)"
edge="http://$(compose port platform 80)"
api() {
  # curl reads the credential through stdin, not a command-line argument.
  printf 'header = "Authorization: Bearer %s"\n' "$GATEWAY_ADMIN_TOKEN" |
    curl --config - -fsS -H 'Content-Type: application/json' "$@"
}

api \
  -d '{"host":"e2e.localhost","exposure":"public","enabled":true,"https":false,"source":"explicit","upstreams":[{"name":"httpbin","url":"http://httpbin:8080","healthPath":"/status/200"}]}' \
  "$control/api/routes" | jq -e '.pendingApply == true' >/dev/null

probe="$edge/response-headers?X-Gateway-E2E=$marker"
headers=$(curl -sS -D - -o /dev/null -H 'Host: e2e.localhost' "$probe")
if printf '%s\n' "$headers" | tr -d '\r' | grep -iqx "X-Gateway-E2E: $marker"; then
  echo 'The draft reached the backend before Apply.' >&2
  exit 1
fi

review=$(api "$control/api/changes?mode=apply" | jq -ce 'select(.desiredRevision > .appliedRevision) | {mode,reviewId}')
api -d "$review" "$control/api/changes/apply" | jq -e '.committed and .caddyLoaded and (.error == null)' >/dev/null
api "$control/api/status" | jq -e '(.routingChangesPending == false) and (.routing.desiredRevision == .routing.appliedRevision) and (.runtime.confirmedRevision == .routing.appliedRevision)' >/dev/null

headers=$(curl -fsS --retry 10 --retry-all-errors --retry-delay 1 -D - -o /dev/null -H 'Host: e2e.localhost' "$probe")
printf '%s\n' "$headers" | tr -d '\r' | grep -iqx "X-Gateway-E2E: $marker"

echo 'E2E Caddy routing check passed'
