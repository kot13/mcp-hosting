#!/usr/bin/env bash
# Opt-in external acceptance: a real Codex coding agent starts from an empty
# workspace with only the MCP URL and task, obtains an OAuth-scoped connection,
# materializes AGENTS.md, publishes a site and verifies it over HTTP.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

: "${GOCACHE:=/tmp/mcp-hosting-agent-acceptance-gocache}"
export GOCACHE MCP_HOSTING_REAL_AGENT=1

go test ./tests -run "${1:-^TestA(009RealCodexAgentToURL|010RealCodexAgentPublishesDynamicSite)$}" -count=1 -timeout 20m -v
