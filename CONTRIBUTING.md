# Contributing

By submitting a contribution you agree to license it under the repository terms:
AGPL-3.0-only for the Core, Apache-2.0 for specifications, schemas and examples
(see `LICENSE`, `LICENSE-APACHE-2.0`, `NOTICE`).

## Before you start

1. Read [CONSTITUTION.md](CONSTITUTION.md) and the active stage spec in `specs/`.
2. For non-trivial changes open an issue describing the invariant it preserves.
   Architecture/security decisions require an ADR in `docs/adr/`.
3. Never weaken tenant isolation, default-deny authorization or secret handling.

## Development

```bash
go build ./...
go test ./...
scripts/ci.sh
```

Requirements: Go 1.26.12+, no CGO. Integration tests use `httptest` and temp
directories; `scripts/smoke-bare-metal.sh` exercises the two binaries end to end
on a host without extra runtimes.

## Rules

- Every new endpoint/tool checks account ownership, role and scope; cross-tenant
  tests are mandatory.
- New permanent dependencies need justification in an ADR; prefer stdlib.
- No secrets, tokens or PII in logs, fixtures or docs.
- Public contracts (OpenAPI, MCP tools, schemas) must stay in sync; CI fails on
  drift.
- Changelog entry for user-visible changes; release notes for behaviour changes.
- Formatting: `gofmt`; no generated code without a documented generator.

## Pull requests

- Keep changes focused; include tests and docs.
- Describe impact on data, migrations, compatibility and security.
- CI must be green: gofmt, vet, unit/integration, race, vulnerability and secret
  scans.
