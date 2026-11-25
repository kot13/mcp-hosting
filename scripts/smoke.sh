#!/usr/bin/env bash
# A001-01: real Docker Compose environment, bootstrap, site CRUD through Caddy,
# tenant isolation, restart persistence and idempotency replay.
set -euo pipefail

cd "$(dirname "$0")/.."

export MCP_HOSTING_SMOKE=1
go test -tags smoke -count=1 -v ./tests/smoke
