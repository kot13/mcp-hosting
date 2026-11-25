#!/usr/bin/env bash
# Restore drill: snapshot a running installation, restore it into an independent
# data directory and verify that sites and records survive. Writes evidence JSON.
set -euo pipefail
cd "$(dirname "$0")/.."
report="${1:-docs/reports/007-restore-drill.json}"
mkdir -p "$(dirname "$report")"
report="$(cd "$(dirname "$report")" && pwd)/$(basename "$report")"
DRILL_REPORT="$report" go test -tags drill -count=1 -run TestRestoreDrill -v ./tests/ | tee /tmp/mch-drill.log
grep -q "DRILL_RESULT" /tmp/mch-drill.log
[[ -s "$report" ]] || { echo "drill evidence was not written" >&2; exit 1; }
echo "evidence: $report"
