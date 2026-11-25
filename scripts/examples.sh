#!/usr/bin/env bash
# Validate every example as a Website Bundle without a server.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
BIN="${TMPDIR:-/tmp}/hosting-examples-$$"
trap 'rm -rf "$BIN" /tmp/mch-example-*.zip' EXIT
CGO_ENABLED=0 go build -trimpath -o "$BIN" "$ROOT/cmd/cli"
for example in "$ROOT"/examples/*/; do
  name="$(basename "$example")"
  [[ "$name" == "README.md" ]] && continue
  zip="/tmp/mch-example-$name.zip"
  (cd "$example" && find . -type f ! -name '*.astro' ! -path './src/*' ! -name '*.md' -print \
    | sed 's|^\./||' | sort | zip -q -X "$zip" -@)
  echo "== $name"
  "$BIN" bundle validate "$zip"
done
echo "all examples are valid bundles"
