-- 0001_init: платформенный реестр этапа 001.
--
-- Создаются только таблицы, которые используются реализованными сценариями
-- (FR-002: «таблицы вводятся по мере использования»). Таблицы deployments и
-- domains появятся на этапах 002 и 006.

CREATE TABLE accounts (
    id         TEXT PRIMARY KEY,
    name       TEXT NOT NULL,
    kind       TEXT NOT NULL CHECK (kind IN ('installation_admin', 'owner')),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE UNIQUE INDEX accounts_name_unique ON accounts (name);

-- Ровно один installation admin на установку.
CREATE UNIQUE INDEX accounts_single_installation_admin
    ON accounts (kind)
    WHERE kind = 'installation_admin';

CREATE TABLE principals (
    id         TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts (id) ON DELETE RESTRICT,
    kind       TEXT NOT NULL CHECK (kind IN ('account', 'service')),
    name       TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX principals_account_id ON principals (account_id);

CREATE TABLE sites (
    id         TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts (id) ON DELETE RESTRICT,
    slug       TEXT NOT NULL,
    name       TEXT NOT NULL,
    status     TEXT NOT NULL CHECK (status IN ('unpublished')),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE UNIQUE INDEX sites_slug_unique ON sites (slug);
CREATE INDEX sites_account_id ON sites (account_id);

CREATE TABLE tokens (
    id           TEXT PRIMARY KEY,
    principal_id TEXT NOT NULL REFERENCES principals (id) ON DELETE RESTRICT,
    site_id      TEXT REFERENCES sites (id) ON DELETE RESTRICT,
    token_hash   BLOB NOT NULL,
    token_prefix TEXT NOT NULL,
    scopes       TEXT NOT NULL,
    created_at   TEXT NOT NULL,
    expires_at   TEXT,
    revoked_at   TEXT,
    revoked_note TEXT
);

CREATE UNIQUE INDEX tokens_hash_unique ON tokens (token_hash);
CREATE INDEX tokens_principal_id ON tokens (principal_id);
CREATE INDEX tokens_site_id ON tokens (site_id);

CREATE TABLE audit_events (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    occurred_at        TEXT NOT NULL,
    actor_principal_id TEXT,
    actor_account_id   TEXT,
    site_id            TEXT,
    action             TEXT NOT NULL,
    result             TEXT NOT NULL CHECK (result IN ('success', 'denied', 'error')),
    request_id         TEXT NOT NULL,
    note               TEXT
);

CREATE INDEX audit_events_occurred_at ON audit_events (occurred_at);
CREATE INDEX audit_events_site_id ON audit_events (site_id);
CREATE INDEX audit_events_actor_principal_id ON audit_events (actor_principal_id);

CREATE TABLE jobs (
    id           TEXT PRIMARY KEY,
    type         TEXT NOT NULL,
    payload      TEXT NOT NULL,
    state        TEXT NOT NULL CHECK (state IN ('pending', 'running', 'completed', 'failed')),
    lease_owner  TEXT,
    lease_until  TEXT,
    attempt      INTEGER NOT NULL DEFAULT 0,
    max_attempts INTEGER NOT NULL DEFAULT 3,
    next_run_at  TEXT NOT NULL,
    dedup_key    TEXT,
    last_error   TEXT,
    created_at   TEXT NOT NULL,
    updated_at   TEXT NOT NULL,
    finished_at  TEXT
);

CREATE UNIQUE INDEX jobs_dedup_key_unique
    ON jobs (dedup_key)
    WHERE dedup_key IS NOT NULL;
CREATE INDEX jobs_ready ON jobs (state, next_run_at);

CREATE TABLE idempotency_keys (
    principal_id TEXT NOT NULL,
    operation    TEXT NOT NULL,
    key          TEXT NOT NULL,
    request_hash TEXT NOT NULL,
    status_code  INTEGER NOT NULL,
    resource_id  TEXT NOT NULL,
    created_at   TEXT NOT NULL,
    PRIMARY KEY (principal_id, operation, key)
);
