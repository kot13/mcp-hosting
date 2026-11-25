#!/usr/bin/env bash
# Local mirror of the CI checks. Run from anywhere.
set -euo pipefail

cd "$(dirname "$0")/.."

echo "== gofmt =="
unformatted="$(gofmt -l $(go list -f '{{.Dir}}' ./...))"
if [ -n "$unformatted" ]; then
  echo "unformatted files:"
  echo "$unformatted"
  exit 1
fi

echo "== go vet =="
go vet ./...

echo "== go build =="
go build ./...

echo "== go test =="
go test ./...

echo "== go test -race =="
go test -race ./...

echo "== dependency scan (govulncheck) =="
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...

echo "== shell scripts =="
for script in install.sh scripts/*.sh; do
  bash -n "$script"
done

echo "== examples =="
./scripts/examples.sh >/dev/null

echo "== release gates =="
./scripts/gates.sh

echo "== all CI checks passed =="
