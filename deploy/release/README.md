# MCP-native Hosting — release bundle

Everything needed to run the platform self-hosted. Verified checksums and SBOM are
next to this file.

## Requirements

- Linux amd64/arm64, Docker Engine 24+ with Compose v2, 1 GiB RAM, 5 GiB disk.
- Local mode: no DNS, S3, SMTP or external LLM.
- Public mode: DNS for the management and site domains, ports 80/443.

## Install

```bash
sha256sum -c SHA256SUMS
./install.sh                     # local mode: http://localhost:8080
# or
sudo ./install.sh --domain example.org --management admin.example.org
```

The installer keeps an existing `.env`, never rotates secrets and never edits
firewall/DNS/system packages. Then create the first administrator:

```bash
docker compose --project-name mcp-hosting exec -T core /hosting bootstrap --json
```

Open the Account Portal, sign in, connect an MCP client via OAuth and publish a
site. Backups: set `BACKUP_EXTERNAL_DIR` and keep `BACKUP_KEY` outside the server.

## Operations

```bash
docker compose --project-name mcp-hosting ps
docker compose --project-name mcp-hosting exec -T core /hosting status --json
docker compose --project-name mcp-hosting exec -T core /hosting backup create --json
./install.sh --upgrade
./install.sh --uninstall          # keep data
./install.sh --uninstall --purge --yes
```

Runbooks: `docs/runbooks/upgrade.md`, `docs/runbooks/restore.md`.
