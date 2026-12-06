#!/usr/bin/env bash
# A008: bare-metal smoke — the platform runs from just the two binaries
# (hosting-server + hosting) with a data directory.
#
# It boots the server in the local HTTP profile (TLS_ENABLE=false, no DNS/TLS),
# bootstraps the installation admin, creates an owner site, deploys a real bundle
# through the management HTTP API and reads it back over HTTP, then restarts the
# server to prove persistence. HTTPS issuance itself is covered by unit tests
# (tlsmagic) and, when a real CA is present, A008-01; this smoke pins the
# "copy two binaries and run" operator path.
set -euo pipefail

cd "$(dirname "$0")/.."

PORT="${BARE_PORT:-18080}"
WORK="$(mktemp -d)"
DATA_DIR="$WORK/data"
SERVER_LOG="$WORK/server.log"
SERVER_PID=""
SUITES_LOG="$WORK/failures.log"

log()  { printf '==> %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

cleanup() {
  if [[ -n "$SERVER_PID" ]] && kill -0 "$SERVER_PID" 2>/dev/null; then
    kill "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  rm -rf "$WORK"
}
trap cleanup EXIT

if [[ -n "${BARE_BIN_DIR:-}" ]]; then
  command -v curl >/dev/null || fail "curl is required"
  cp "$BARE_BIN_DIR/hosting-server" "$BARE_BIN_DIR/hosting" "$WORK/"
else
  command -v go >/dev/null && command -v curl >/dev/null || fail "Go and curl are required"
  log "building the two binaries"
  go build -o "$WORK/hosting-server" ./cmd/server
  go build -o "$WORK/hosting" ./cmd/cli
fi

export DATA_DIR
export HTTP_ADDR="127.0.0.1:$PORT"
export OPERATOR_ADDR="127.0.0.1:19090"
export MANAGEMENT_HOSTS="localhost,127.0.0.1"
export SITE_BASE_DOMAIN="localhost"
export PUBLIC_SCHEME="http"
export PUBLIC_PORT="$PORT"
export LOG_LEVEL="info"

log "starting hosting-server (local profile, no TLS)"
"$WORK/hosting-server" >"$SERVER_LOG" 2>&1 &
SERVER_PID=$!

# Wait for readiness.
ready=0
for _ in $(seq 1 60); do
  if "$WORK/hosting" healthcheck --url "http://127.0.0.1:$PORT/readyz" --host localhost >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 0.25
done
[[ "$ready" -eq 1 ]] || { cat "$SERVER_LOG"; fail "server did not become ready"; }

log "bootstrapping the installation admin"
BOOTSTRAP="$("$WORK/hosting" bootstrap --json 2>"$WORK/bootstrap.err")"
ADMIN_TOKEN="$(printf '%s' "$BOOTSTRAP" | sed -n 's/.*"token": *"\([^"]*\)".*/\1/p')"
[[ -n "$ADMIN_TOKEN" ]] || { cat "$WORK/bootstrap.err"; fail "bootstrap returned no token"; }

log "creating an owner site over the management API"
CREATE_BODY='{"name":"Bare Metal Site","slug":"bare-metal"}'
CREATE_RESP="$(curl -sS -X POST "http://127.0.0.1:$PORT/management/v1/sites" \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -H "Host: localhost" \
  --data "$CREATE_BODY")"
SITE_ID="$(printf '%s' "$CREATE_RESP" | sed -n 's/.*"id": *"\([^"]*\)".*/\1/p')"
[[ -n "$SITE_ID" ]] || fail "create site returned no id: $CREATE_RESP"

log "building a demo bundle"
mkdir -p "$WORK/site/public"
cat > "$WORK/site/manifest.json" <<'JSON'
{"schema_version":1,"name":"Bare Metal Site","public_dir":"public"}
JSON
cat > "$WORK/site/public/index.html" <<'HTML'
<!doctype html><html><head><title>bare metal</title></head><body><h1>bare metal works</h1></body></html>
HTML

log "deploying the bundle through the management API"
export HOSTING_API_URL="http://127.0.0.1:$PORT"
export HOSTING_API_TOKEN="$ADMIN_TOKEN"
"$WORK/hosting" deploy "$WORK/site" --site "$SITE_ID" >"$WORK/deploy.out" 2>"$WORK/deploy.err" \
  || { cat "$WORK/deploy.err"; fail "deploy failed"; }

log "reading the published site over HTTP"
SITE_BODY="$(curl -sS --fail -H "Host: bare-metal.localhost" "http://127.0.0.1:$PORT/")"
grep -q 'bare metal works' <<<"$SITE_BODY" || fail "site body did not contain expected content"
SITE_LIST="$("$WORK/hosting" sites list --json)"
grep -q '"status": "published"' <<<"$SITE_LIST" || fail "CLI did not show the published site"

log "restarting the server to prove persistence"
kill "$SERVER_PID" 2>/dev/null || true
wait "$SERVER_PID" 2>/dev/null || true
"$WORK/hosting-server" >"$SERVER_LOG" 2>&1 &
SERVER_PID=$!
ready=0
for _ in $(seq 1 60); do
  if "$WORK/hosting" healthcheck --url "http://127.0.0.1:$PORT/readyz" --host localhost >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 0.25
done
[[ "$ready" -eq 1 ]] || { cat "$SERVER_LOG"; fail "server did not become ready after restart"; }

SITE_BODY2="$(curl -sS --fail -H "Host: bare-metal.localhost" "http://127.0.0.1:$PORT/")"
grep -q 'bare metal works' <<<"$SITE_BODY2" || fail "site content did not survive restart"

if [[ "${BARE_TEST_DYNAMIC:-0}" == 1 ]]; then
  log "deploying the dynamic catalog through the same two binaries"
  "$WORK/hosting" deploy examples/dynamic-catalog --site "$SITE_ID" >"$WORK/deploy.out" 2>"$WORK/deploy.err" \
    || { cat "$WORK/deploy.err"; fail "dynamic deploy failed"; }
  curl -fsS -X POST "$HOSTING_API_URL/management/v1/sites/$SITE_ID/collections/products/records:upsert" \
    -H "Authorization: Bearer $ADMIN_TOKEN" -H "Host: localhost" -H "Content-Type: application/json" \
    --data '{"records":[{"title":"Example product","slug":"example","price_minor":9007199254740993,"published":true}]}' \
    >"$WORK/upsert.out" || fail "catalog seed failed"
  SSR_BODY="$(curl -fsS -H 'Host: bare-metal.localhost' "$HOSTING_API_URL/products/example/")"
  [[ "$SSR_BODY" == *'Example product'* && "$SSR_BODY" == *'$90 071 992 547 409,93'* ]] || fail "SSR data or monetary precision mismatch"
  SITEMAP_BODY="$(curl -fsS -H 'Host: bare-metal.localhost' "$HOSTING_API_URL/sitemap.xml")"
  [[ "$SITEMAP_BODY" == *'/products/example/'* ]] || fail "catalog product absent from sitemap"
fi

log "PASS: bare-metal smoke (two binaries) completed"
