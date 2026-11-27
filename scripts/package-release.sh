#!/usr/bin/env bash
# Build a reproducible release bundle: linux binaries for amd64/arm64, compose
# templates, installer, runbooks, SBOM, checksums and (optional) cosign signature.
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
cp "$ROOT/deploy/release/compose.yaml" "$BUNDLE/compose.yaml"
cp "$ROOT/deploy/release/compose.production.yaml" "$BUNDLE/compose.production.yaml"
cp "$ROOT/deploy/release/README.md" "$BUNDLE/README.md"
cp "$ROOT/install.sh" "$BUNDLE/install.sh"
cp "$ROOT/deploy/Caddyfile" "$BUNDLE/Caddyfile"
cp "$ROOT/deploy/Caddyfile.production" "$BUNDLE/Caddyfile.production"
cp "$ROOT/LICENSE" "$ROOT/LICENSE-APACHE-2.0" "$ROOT/NOTICE" "$BUNDLE/"
cp "$ROOT/docs/runbooks/upgrade.md" "$ROOT/docs/runbooks/restore.md" "$BUNDLE/docs/runbooks/" 2>/dev/null || true
chmod +x "$BUNDLE/install.sh"

for arch in amd64 arm64; do
  for cmd in server cli; do
    name=hosting
    [[ "$cmd" == "server" ]] && name=hosting-server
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

cat > "$BUNDLE/.env.example" <<'ENV'
# Copy to .env and fill in. Never commit real secrets.
MCP_HOSTING_MANAGEMENT_HOSTS=localhost,127.0.0.1
MCP_HOSTING_SITE_BASE_DOMAIN=localhost
MCP_HOSTING_HTTP_PORT=8080
PUBLIC_SCHEME=http
PUBLIC_ADDRESSES=
TLS_ASK_TOKEN=
BACKUP_KEY=
BACKUP_EXTERNAL_DIR=
BACKUP_RETENTION=7
SMTP_ADDR=
SMTP_FROM=
SMTP_USERNAME=
SMTP_PASSWORD=
ENV

cat > "$BUNDLE/verify.md" <<'VERIFY'
# Verifying this release

1. Compare the published SHA-256 of the tarball with `sha256sum mcp-hosting-<version>.tar.gz`.
2. From the unpacked bundle run `sha256sum -c SHA256SUMS`.
3. If signatures were published: `cosign verify-blob --signature SHA256SUMS.sig --key <public key> SHA256SUMS`.
4. Inspect `sbom.json` for the module inventory.
5. Pin images by digest: `CORE_IMAGE=ghcr.io/<owner>/mcp-hosting-core@sha256:...`.
6. The installer refuses to touch firewall, DNS or system packages.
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
