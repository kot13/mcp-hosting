# Security policy

## Supported versions

Security fixes land on the latest released minor. Pre-release/`main` builds are
supported only for testing.

## Reporting a vulnerability

Do **not** open a public issue. Send a private report to the maintainers via the
security contact listed in the repository profile, including:

- affected version/commit and deployment mode (local/public, OAuth or PAT),
- reproduction steps and impact (tenant escape, credential exposure, data loss),
- whether the report includes personal data (do not send real user data).

We acknowledge within 3 business days and coordinate a fix and disclosure date.
Please give us a reasonable window before publishing details.

## Threat model and guarantees

See [docs/security/threat-model.md](docs/security/threat-model.md). Key points:

- The platform isolates tenants logically (account/site ownership, roles, scopes).
  It is **not** an OS-level sandbox between sites: both run as the same non-root
  user. Arbitrary server-side code from bundles is never executed.
- Management, OAuth and the Account Portal must be exposed over HTTPS in
  production; cookies are `HttpOnly`, `SameSite=Lax`, `Secure` under HTTPS.
- Secrets are never logged; credentials are stored as hashes and are shown once.
- Backups can be encrypted with `BACKUP_KEY`; losing the key means losing
  encrypted external copies.
- Known deliberate limits: SMTP delivery is at-least-once, analytics is
  best-effort, wildcard TLS/automatic DNS are not provided.
