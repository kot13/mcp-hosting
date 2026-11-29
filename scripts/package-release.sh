#!/usr/bin/env bash
# Build a reproducible release bundle: linux binaries for amd64/arm64, runbooks,
# SBOM, checksums and (optional) cosign signature.
set -euo pipefail

VERSION="${1:-}"
OUTDIR="${2:-dist}"
if [[ -z "$VERSION" ]]; then
  VERSION=$(date -u +%Y.%m.%d)
fi
COMMIT="${GIT_COMMIT:-unknown}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
BUNDLE="$OUTDIR/mcp-hosting-$VERSION"
# Read-only module mode: packaging must never rewrite go.mod/go.sum, so the
# release is provably built from the committed dependency set.
export CGO_ENABLED=0 GOFLAGS=-mod=readonly

rm -rf "$BUNDLE"
mkdir -p "$BUNDLE/bin/linux-amd64" "$BUNDLE/bin/linux-arm64" "$BUNDLE/docs/runbooks"
cp "$ROOT/LICENSE" "$ROOT/LICENSE-APACHE-2.0" "$ROOT/NOTICE" "$BUNDLE/"
cp "$ROOT"/docs/runbooks/*.md "$BUNDLE/docs/runbooks/"

for arch in amd64 arm64; do
  # Three binaries: hosting (CLI), hosting-server (Core) and
  # hosting-render-worker (supervised SSR renderer, ADR-0033 §3). The renderer is
  # separate on purpose: it must be killable without touching Core, and
  # RENDER_WORKER_PATH points at it.
  for cmd in server cli render-worker; do
    case "$cmd" in
      server) name=hosting-server ;;
      cli) name=hosting ;;
      *) name=hosting-render-worker ;;
    esac
    GOOS=linux GOARCH="$arch" go build -trimpath -buildvcs=false \
      -ldflags "-s -w -X mcp-hosting/internal/platform/buildinfo.Version=$VERSION -X mcp-hosting/internal/platform/buildinfo.Commit=$COMMIT" \
      -o "$BUNDLE/bin/linux-$arch/$name" "$ROOT/cmd/$cmd"
  done
done

# SBOM: module inventory used to build the binaries (CycloneDX-like, deterministic).
python3 - "$ROOT" "$BUNDLE/sbom.json" "$VERSION" <<'PY'
import json, subprocess, sys
root, out, version = sys.argv[1], sys.argv[2], sys.argv[3]
raw = subprocess.check_output(["go", "list", "-m", "-json", "all"], cwd=root, text=True)
modules = []
decoder = json.JSONDecoder()
index = 0
while index < len(raw):
    while index < len(raw) and raw[index] in " \n\t\r":
        index += 1
    if index >= len(raw):
        break
    obj, index = decoder.raw_decode(raw, index)
    modules.append({"name": obj.get("Path", ""), "version": obj.get("Version", "devel"),
                    "indirect": bool(obj.get("Indirect", False))})
modules.sort(key=lambda m: m["name"])
document = {
    "bomFormat": "mch-sbom-1",
    "specVersion": "1.0",
    "metadata": {"component": {"name": "mcp-hosting", "version": version}, "tool": "scripts/package-release.sh"},
    "components": modules,
}
with open(out, "w", encoding="utf-8") as handle:
    json.dump(document, handle, indent=2, ensure_ascii=False)
    handle.write("\n")
PY

cat > "$BUNDLE/verify.md" <<'VERIFY'
# Verifying this release

1. Compare the published SHA-256 of the tarball with `sha256sum mcp-hosting-<version>.tar.gz`.
2. From the unpacked bundle run `sha256sum -c SHA256SUMS`.
3. If signatures were published: `cosign verify-blob --signature SHA256SUMS.sig --key <public key> SHA256SUMS`.
4. Inspect `sbom.json` for the module inventory.
5. Install with the three binaries (hosting, hosting-server, hosting-render-worker)
   and the systemd unit from docs/runbooks/bare-metal.md.
VERIFY

(cd "$BUNDLE" && find . -type f ! -name SHA256SUMS -print0 | sort -z | xargs -0 sha256sum > SHA256SUMS)
tar -C "$OUTDIR" -czf "$OUTDIR/mcp-hosting-$VERSION.tar.gz" "mcp-hosting-$VERSION"
( cd "$OUTDIR" && sha256sum "mcp-hosting-$VERSION.tar.gz" > "mcp-hosting-$VERSION.tar.gz.sha256" )

if [[ -n "${SIGNING_KEY:-}" ]] && command -v cosign >/dev/null 2>&1; then
  cosign sign-blob --yes --key "$SIGNING_KEY" --output-signature "$BUNDLE/SHA256SUMS.sig" "$BUNDLE/SHA256SUMS"
  echo "signed SHA256SUMS with cosign"
else
  echo "NOTE: no SIGNING_KEY/cosign; signature step skipped (documented in verify.md)"
fi

echo "bundle:  $BUNDLE"
echo "tarball: $OUTDIR/mcp-hosting-$VERSION.tar.gz"
cat "$OUTDIR/mcp-hosting-$VERSION.tar.gz.sha256"
