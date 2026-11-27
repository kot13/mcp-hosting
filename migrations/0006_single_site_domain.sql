-- One site, one public domain.
--
-- A site is served either on its slug host <slug>.<base-domain> or on exactly
-- one active custom domain — never on both. Two pieces of state enforce this:
--
--   1. at most one domain per site may be 'active' (a custom domain that
--      failed to serve stays 'failed'/'provisioning_tls' until it takes over);
--   2. site_domain_routes names the host a site answers on. The row is created
--      when a custom domain becomes active (retiring the slug host) and removed
--      when that domain is removed (restoring the slug host).
--
-- The index cannot be derived from `domains` alone: a retired slug host and an
-- active custom domain are indistinguishable there.

CREATE UNIQUE INDEX IF NOT EXISTS domains_one_active ON domains (site_id) WHERE status = 'active';

CREATE TABLE IF NOT EXISTS site_domain_routes (
    site_id    TEXT PRIMARY KEY REFERENCES sites(id) ON DELETE CASCADE,
    hostname   TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
