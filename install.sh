#!/usr/bin/env bash
# MCP-native Hosting — one-command installer (stage 007).
#
# DEPRECATED (ADR-0030): рекомендуемый способ установки — bare-metal «два
# бинарника» без Docker/Compose; см. docs/runbooks/bare-metal.md. Этот инсталлер
# (Compose + Caddy) сохранён рабочим, но больше не развивается и будет удалён
# в следующем major-релизе.
#
# Safe by default: it never edits firewall rules, DNS, system packages or
# other containers. It creates .env with fresh secrets once, starts only the
# pinned compose project and waits for readiness.
#
# Local mode (no DNS/TLS):
#   ./install.sh
# Public mode (domains + HTTPS, needs DNS and ports 80/443):
#   sudo ./install.sh --domain sites.example.org --management admin.example.org
#
# Other modes:
#   ./install.sh --check                 # print preflight report, change nothing
#   ./install.sh --dry-run               # print planned actions, change nothing
#   ./install.sh --upgrade               # verified pre-upgrade backup, then start
#   ./install.sh --uninstall             # stop containers, keep data
#   ./install.sh --uninstall --purge --yes  # destroy data (explicit)
set -euo pipefail

VERSION="1.0.0"
MODE="install"
DOMAIN=""
MANAGEMENT=""
CORE_IMAGE="${CORE_IMAGE:-}"
ENV_FILE=".env"
COMPOSE_DIR="."
if [[ ! -f "compose.yaml" && -f "deploy/compose.yaml" ]]; then
  COMPOSE_DIR="deploy"
fi
COMPOSE_FILES=("-f" "${COMPOSE_DIR}/compose.yaml")
COMPOSE_PROJECT="mcp-hosting"
DRY_RUN=0
PURGE=0
ASSUME_YES=0

log()  { printf '==> %s\n' "$*"; }
warn() { printf 'WARNING: %s\n' "$*" >&2; }
die()  { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
have() { command -v "$1" >/dev/null 2>&1; }
rand_hex() { od -An -N"$1" -tx1 /dev/urandom | tr -d ' \n'; }
rand_b64() { head -c 32 /dev/urandom | base64 | tr -d '\n'; }

usage() {
  sed -n '2,20p' "$0" | sed 's/^# \{0,1\}//'
  exit 0
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --domain) DOMAIN="${2:-}"; shift 2 ;;
    --management) MANAGEMENT="${2:-}"; shift 2 ;;
    --image) CORE_IMAGE="${2:-}"; shift 2 ;;
    --local) DOMAIN=""; shift ;;
    --check) MODE="check"; shift ;;
    --dry-run) DRY_RUN=1; shift ;;
    --upgrade) MODE="upgrade"; shift ;;
    --uninstall) MODE="uninstall"; shift ;;
    --purge) PURGE=1; shift ;;
    --yes) ASSUME_YES=1; shift ;;
    --version) echo "install.sh $VERSION"; exit 0 ;;
    -h|--help) usage ;;
    *) die "unknown argument: $1 (see --help)" ;;
  esac
done

[[ "$(uname -s)" == "Linux" ]] || warn "this installer targets Linux; current OS is $(uname -s)"
ARCH="$(uname -m)"
case "$ARCH" in
  x86_64|aarch64|arm64) : ;;
  *) warn "architecture $ARCH is not a supported release target (amd64/arm64)" ;;
esac

preflight() {
  local failures=0
  log "preflight: $(uname -s) $(uname -m), kernel $(uname -r)"
  if ! have docker; then
    warn "Docker Engine is not installed. Install it from https://docs.docker.com/engine/install/ and re-run."
    failures=$((failures + 1))
  else
    docker --version || true
    if ! docker compose version >/dev/null 2>&1; then
      warn "Docker Compose v2 plugin is required ('docker compose')."
      failures=$((failures + 1))
    else
      docker compose version
    fi
    if ! docker info >/dev/null 2>&1; then
      warn "cannot talk to the Docker daemon; run as a user in the docker group or with sudo."
      failures=$((failures + 1))
    fi
  fi
  local free_kb mem_kb
  free_kb=$(df -Pk . | awk 'NR==2 {print $4}')
  mem_kb=$(awk '/MemTotal/ {print $2}' /proc/meminfo 2>/dev/null || echo 0)
  log "disk available: $((free_kb / 1024)) MiB; memory: $((mem_kb / 1024)) MiB"
  if [[ "$free_kb" -lt 5242880 ]]; then
    warn "less than 5 GiB free disk: bundles and backups may fail"
    failures=$((failures + 1))
  fi
  if [[ "$mem_kb" -gt 0 && "$mem_kb" -lt 1048576 ]]; then
    warn "less than 1 GiB RAM: the Core may be OOM-killed"
  fi
  if have ss && [[ -n "$DOMAIN" ]]; then
    for port in 80 443; do
      if ss -ltn 2>/dev/null | awk '{print $4}' | grep -qE "[:.]${port}$"; then
        warn "port $port is already in use; public mode needs it"
        failures=$((failures + 1))
      fi
    done
  fi
  if [[ -n "$DOMAIN" ]]; then
    if [[ -z "${ACME_EMAIL:-}" ]]; then
      warn "public mode requires ACME_EMAIL (Let's Encrypt account/abuse contact); set ACME_EMAIL=ops@example.org"
      failures=$((failures + 1))
    fi
    if have getent && getent hosts "$DOMAIN" >/dev/null 2>&1; then
      log "DNS: $DOMAIN resolves"
    else
      warn "DNS: $DOMAIN does not resolve yet; publish A/AAAA and a wildcard record before relying on HTTPS"
    fi
  fi
  return "$failures"
}

write_env() {
  if [[ -f "$ENV_FILE" ]]; then
    log "keeping existing $ENV_FILE (no secret is rotated)"
    # Older bundles used only MCP_HOSTING_* names; the production overlay reads
    # the short names. Add aliases without touching existing values/secrets.
    if ! grep -q '^SITE_BASE_DOMAIN=' "$ENV_FILE"; then
      local base
      base=$(grep '^MCP_HOSTING_SITE_BASE_DOMAIN=' "$ENV_FILE" | cut -d= -f2-)
      echo "SITE_BASE_DOMAIN=${base:-localhost}" >> "$ENV_FILE"
    fi
    if ! grep -q '^MANAGEMENT_HOSTS=' "$ENV_FILE"; then
      local hosts
      hosts=$(grep '^MCP_HOSTING_MANAGEMENT_HOSTS=' "$ENV_FILE" | cut -d= -f2-)
      echo "MANAGEMENT_HOSTS=${hosts:-localhost,127.0.0.1}" >> "$ENV_FILE"
    fi
    return 0
  fi
  log "creating $ENV_FILE with fresh secrets (mode 0600)"
  umask 077
  local site_base management_hosts public_scheme port
  if [[ -n "$DOMAIN" ]]; then
    site_base="$DOMAIN"
    management_hosts="${MANAGEMENT:-admin.$DOMAIN}"
    public_scheme="https"
    port="443"
  else
    site_base="localhost"
    management_hosts="localhost,127.0.0.1"
    public_scheme="http"
    port="8080"
  fi
  {
    echo "# Generated by install.sh $VERSION on $(date -u +%Y-%m-%dT%H:%M:%SZ)."
    echo "# Contains secrets: keep 0600, never commit."
    echo "MCP_HOSTING_MANAGEMENT_HOSTS=$management_hosts"
    echo "MCP_HOSTING_SITE_BASE_DOMAIN=$site_base"
    echo "# Production overlay variable names (kept in sync with compose)."
    echo "MANAGEMENT_HOSTS=$management_hosts"
    echo "HEALTHCHECK_HOST=$management_hosts"
    echo "SITE_BASE_DOMAIN=$site_base"
    echo "PUBLIC_SCHEME=$public_scheme"
    echo "MCP_HOSTING_HTTP_PORT=$port"
    echo "CORE_IMAGE=${CORE_IMAGE}"
    echo "TLS_ASK_TOKEN=$(rand_hex 24)"
    echo "BACKUP_KEY=$(rand_b64)"
    echo "ACME_EMAIL=${ACME_EMAIL:-}"
    echo "PUBLIC_ADDRESSES=${PUBLIC_ADDRESSES:-}"
    echo "BACKUP_EXTERNAL_DIR="
    echo "BACKUP_RETENTION=7"
  } > "$ENV_FILE"
  chmod 600 "$ENV_FILE"
}

compose() {
  docker compose "${COMPOSE_FILES[@]}" --project-name "$COMPOSE_PROJECT" --env-file "$ENV_FILE" "$@"
}

# management_host resolves the management origin host used for the internal
# healthcheck. Production uses the configured admin host (MANAGEMENT host), never
# "localhost", because /readyz is management-origin-only (ADR-0004) and the
# production profile's MANAGEMENT_HOSTS contains only the admin domain.
management_host() {
  if [[ -n "$DOMAIN" ]]; then
    echo "${MANAGEMENT:-admin.$DOMAIN}"
  else
    echo "localhost"
  fi
}

wait_ready() {
  local attempts=60 host
  host="$(management_host)"
  log "waiting for readiness (max ${attempts}x2s, host ${host})"
  for ((i = 1; i <= attempts; i++)); do
    if compose exec -T core /hosting healthcheck --url http://127.0.0.1:8080/readyz --host "$host" >/dev/null 2>&1; then
      log "Core is ready"
      return 0
    fi
    sleep 2
  done
  warn "readiness timeout; inspect: docker compose logs core"
  return 1
}

bootstrap_hint() {
  local port scheme management
  port="${MCP_HOSTING_HTTP_PORT:-8080}"
  if [[ -n "$DOMAIN" ]]; then
    management="${MANAGEMENT:-admin.$DOMAIN}"
    scheme="https"
    port="443"
  else
    management="localhost"
    scheme="http"
  fi
  cat <<HINT

Installation started.

  Management URL:  ${scheme}://${management}$([[ "$scheme" == "http" ]] && echo ":${port}")
  Account Portal:  ${scheme}://${management}$([[ "$scheme" == "http" ]] && echo ":${port}")/portal
  MCP endpoint:    ${scheme}://${management}$([[ "$scheme" == "http" ]] && echo ":${port}")/mcp

Create the first administrator (shown once, not logged by the installer):

  docker compose -f compose.yaml --project-name ${COMPOSE_PROJECT} exec -T core /hosting bootstrap --json

External backups are NOT configured by default. Set BACKUP_EXTERNAL_DIR (and keep
BACKUP_KEY outside this server) to protect against server loss. Without a verified
external copy the installation is reported as degraded.
HINT
}

do_install() {
  [[ -f "${COMPOSE_DIR}/compose.yaml" ]] || die "compose.yaml is missing; run install.sh from the release bundle root"
  if ! grep -q '^    build:' "${COMPOSE_DIR}/compose.yaml" 2>/dev/null && [[ -z "$CORE_IMAGE" && ! -f "$ENV_FILE" ]]; then
    die "set CORE_IMAGE to the pinned release image (see README) or pass --image"
  fi
  preflight || die "preflight failed; fix the warnings above and re-run"
  [[ "$DRY_RUN" == "1" ]] && { log "dry-run: no files or containers were changed"; return 0; }
  write_env
  if [[ -n "$DOMAIN" ]]; then
    COMPOSE_FILES=("-f" "${COMPOSE_DIR}/compose.yaml" "-f" "${COMPOSE_DIR}/compose.production.yaml")
    log "public mode: Core issues certificates on demand (in-core CertMagic) for verified domains"
  fi
  log "starting pinned compose project"
  compose pull --quiet 2>/dev/null || true
  compose up -d --wait --build
  wait_ready || die "installation did not become ready"
  bootstrap_hint
}

do_upgrade() {
  [[ -f "${COMPOSE_DIR}/compose.yaml" ]] || die "compose.yaml is missing"
  preflight || die "preflight failed"
  [[ "$DRY_RUN" == "1" ]] && { log "dry-run upgrade: would backup, pull images, restart"; return 0; }
  log "creating a pre-upgrade snapshot"
  compose exec -T core /hosting backup create --json > "pre-upgrade-backup.json" || die "pre-upgrade backup failed; upgrade aborted"
  local backup_id
  backup_id=$(python3 -c 'import json,sys; print(json.load(open("pre-upgrade-backup.json"))["id"])') \
    || die "cannot read the pre-upgrade snapshot id; upgrade aborted"
  log "verifying the pre-upgrade snapshot (checksums)"
  compose exec -T core /hosting backup verify --id "$backup_id" || die "pre-upgrade snapshot did not verify; upgrade aborted"
  log "snapshot $backup_id verified; restoring it will need BACKUP_KEY"
  log "pulling release images"
  compose pull --quiet
  compose up -d --wait
  wait_ready || die "upgrade did not become ready. Data is preserved; see docs/runbooks/upgrade.md"
  bootstrap_hint
}

do_uninstall() {
  if [[ "$PURGE" == "1" ]]; then
    if [[ "$ASSUME_YES" != "1" ]]; then
      read -r -p "This deletes ALL data volumes. Type 'purge' to continue: " answer
      [[ "$answer" == "purge" ]] || die "purge cancelled"
    fi
    log "stopping and deleting containers and volumes"
    compose down --volumes --remove-orphans || true
    log "removing generated .env and pre-upgrade artifacts"
    rm -f "$ENV_FILE" pre-upgrade-backup.json
  else
    log "stopping containers; data volumes are preserved"
    compose down --remove-orphans || true
  fi
}

case "$MODE" in
  check) preflight || true; echo "preflight checked (see warnings above)" ;;
  install) do_install ;;
  upgrade) do_upgrade ;;
  uninstall) do_uninstall ;;
esac
