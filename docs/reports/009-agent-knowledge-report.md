# Stage 009 — agent knowledge acceptance report

**Date:** 2026-11-26  
**Result:** PASS

## Deterministic release gates

`scripts/gates.sh` runs the following stage-009 checks:

- public filesystem materializer: creation/update/idempotency, byte preservation,
  damaged markers, payload digest validation and external-symlink rejection;
- official MCP protocol client without `resources/read`: contract → local
  `AGENTS.md` → prepare/upload/validate/publish → HTTP GET;
- contract audit fields and Prometheus calls/errors/bytes/unchanged counters;
- registry/config/tool parity and prompt-injection isolation;
- upgrade/downgrade managed-block fixture;
- packaged release binaries outside the source checkout, resource reads before
  and after process restart;
- rendered production Compose contains only Core and uses the configured
  management host for readiness.

## Real coding-agent acceptance

Command:

```bash
scripts/acceptance-agent.sh
```

Observed result on 2026-11-26:

```text
=== RUN   TestA009RealCodexAgentToURL
--- PASS: TestA009RealCodexAgentToURL (188.58s)
PASS
```

The test uses the installed Codex CLI in an empty temporary workspace with user
configuration and project rules disabled. The platform issues an OAuth access
token through authorization-code + PKCE and gives the agent only the connected
MCP URL and the user task. The independent test assertions require:

1. a locally materialized `AGENTS.md`;
2. a non-empty published URL and deployment ID;
3. an HTTP 200 response containing the requested `REAL_AGENT_OK` marker.

No production tenant, DNS name or external hosting installation is used; the
acceptance runs against an isolated local platform stack.
