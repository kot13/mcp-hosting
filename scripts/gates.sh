#!/usr/bin/env bash
# Release gates: secrets, dependency/license inventory, SBOM and fuzz seeds.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"
status=0

echo "== secret scan =="
SECRET_RE="(BEGIN (RSA|OPENSSH|EC|PGP) PRIVATE KEY|AKIA[0-9A-Z]{16}|ghp_[A-Za-z0-9]{30,}|xox[baprs]-[A-Za-z0-9-]{10,}|mch_[A-Za-z0-9]{20,}|password[[:space:]]*[:=])"
if grep -RInE --exclude-dir=.cache --exclude-dir=.git --exclude-dir=dist --exclude-dir=bin \
    --exclude-dir=data --exclude-dir=node_modules --exclude='*.sum' --exclude='SHA256SUMS' \
    "$SECRET_RE" . ; then
  echo "secret-like material found" >&2
  status=1
else
  echo "no secrets found"
fi

echo "== dependency and license inventory =="
python3 - <<'PY'
import json, subprocess
raw = subprocess.check_output(["go", "list", "-m", "-json", "all"], text=True)
decoder = json.JSONDecoder(); index = 0; modules = []
while index < len(raw):
    while index < len(raw) and raw[index].isspace(): index += 1
    if index >= len(raw): break
    obj, index = decoder.raw_decode(raw, index)
    modules.append(obj)
deny = ("github.com/ory/fosite",)  # rejected in ADR-0024
violations = [m["Path"] for m in modules if any(m["Path"].startswith(d) for d in deny)]
if violations:
    raise SystemExit("denied dependency present: " + ", ".join(violations))
print(f"{len(modules)} modules, no denied dependencies")
with open("dist-license-inventory.json", "w") as f:
    json.dump([{"path": m["Path"], "version": m.get("Version", "")} for m in modules], f, indent=2)
PY
rm -f dist-license-inventory.json

echo "== SBOM =="
python3 - <<'PY'
import json, subprocess
raw = subprocess.check_output(["go", "list", "-m", "-json", "all"], text=True)
decoder = json.JSONDecoder(); index = 0; components = []
while index < len(raw):
    while index < len(raw) and raw[index].isspace(): index += 1
    if index >= len(raw): break
    obj, index = decoder.raw_decode(raw, index)
    components.append({"name": obj["Path"], "version": obj.get("Version", "devel"),
                       "indirect": bool(obj.get("Indirect", False))})
components.sort(key=lambda c: c["name"])
document = {"bomFormat": "mch-sbom-1", "specVersion": "1.0",
            "metadata": {"component": {"name": "mcp-hosting", "version": "dev"}},
            "components": components}
with open("sbom.json", "w") as f:
    json.dump(document, f, indent=2); f.write("\n")
print(f"sbom.json: {len(components)} components")
PY

echo "== agent knowledge deterministic acceptance =="
go test ./internal/platform/agentknowledge \
  -run '^(TestMaterializeProjectInstructions|TestApplyManagedBlockDowngradeRemovesStaleCapabilityClaim|TestExamplesTopicRendersCanonicalFixtures|TestTopicsAreGeneratedFromCanonicalFacts)' \
  -count=1
MCP_HOSTING_PACKAGED_SMOKE=1 go test ./tests \
  -run '^(TestA008ReleaseProductionComposeHasOnlyCore|TestA009_ContractObservabilityContainsNoBodies|TestA009_ProtocolOnlyClientPublishesFromCleanWorkspace|TestA009_NoFilesystemClientGetsPayloadWithoutSuccessClaim|TestA009_RuntimeFactsMatchRegistryAndConfig|TestA009_UntrustedSiteContentNeverBecomesInstructionsOrAuditData|TestA009PackagedBinaryServesKnowledgeAfterRestart)$' \
  -count=1
echo "real coding-agent acceptance is opt-in: scripts/acceptance-agent.sh"

echo "== fuzz smoke (3s each) =="
for target in FuzzParseManifest FuzzNormalizeHost FuzzParseSchema FuzzNormalizeAnalytics; do
  case "$target" in
    FuzzParseManifest) pkg=./internal/platform/bundle ;;
    FuzzNormalizeHost) pkg=./internal/platform/domain ;;
    FuzzParseSchema) pkg=./internal/platform/schemacontract ;;
    FuzzNormalizeAnalytics) pkg=./internal/platform/analytics ;;
  esac
  fuzz_ok=0
  for attempt in 1 2; do
    if go test "$pkg" -run '^$' -fuzz "^${target}$" -fuzztime=3s -parallel=2 >/tmp/mch-fuzz.log 2>&1; then
      fuzz_ok=1
      break
    fi
    echo "fuzz target $target attempt $attempt failed; retrying" >&2
  done
  if [[ "$fuzz_ok" -ne 1 ]]; then
    cat /tmp/mch-fuzz.log >&2
    echo "fuzz target $target failed" >&2
    status=1
  fi
done
echo "fuzz smoke completed"

if [[ "$status" -ne 0 ]]; then
  echo "release gates failed" >&2
  exit 1
fi
echo "all release gates passed"
