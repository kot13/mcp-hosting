-- Stage 006A: custom domains and TLS eligibility.
--
-- A domain belongs to exactly one site and is unique installation-wide. The
-- challenge is independent for every domain and never reused. Status is a
-- provisioning state, not a promise: only "active" means TLS works and the site
-- answers on that hostname.

CREATE TABLE domains (
    id TEXT PRIMARY KEY,
    site_id TEXT NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    hostname TEXT NOT NULL UNIQUE,
    status TEXT NOT NULL CHECK (status IN
        ('pending_verification', 'verified', 'provisioning_tls', 'active', 'failed')),
    challenge TEXT NOT NULL,
    target TEXT NOT NULL DEFAULT '',
    is_primary INTEGER NOT NULL DEFAULT 0 CHECK (is_primary IN (0, 1)),
    revision INTEGER NOT NULL DEFAULT 1,
    auto_verified INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    verified_at TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX domains_site ON domains (site_id, created_at);
CREATE UNIQUE INDEX domains_one_primary ON domains (site_id) WHERE is_primary = 1;
