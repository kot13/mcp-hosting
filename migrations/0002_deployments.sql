-- 0002_deployments: Website Bundle releases, deployment state machine and
-- installation-level settings (stage 002).
--
-- Release pointers are added with ALTER TABLE instead of rebuilding sites:
-- rebuilding would drop a table referenced by tokens (SQLite cannot drop a
-- parent table with foreign keys inside a migration transaction). The legacy
-- status CHECK stays 'unpublished'; "published" is derived from
-- sites.active_deployment_id by the management API (stage 002).
ALTER TABLE sites ADD COLUMN active_deployment_id TEXT;
ALTER TABLE sites ADD COLUMN previous_deployment_id TEXT;

CREATE TABLE deployments (
    id                     TEXT PRIMARY KEY,
    site_id                TEXT NOT NULL REFERENCES sites (id) ON DELETE RESTRICT,
    state                  TEXT NOT NULL CHECK (state IN (
        'pending_upload', 'uploaded', 'validating', 'ready',
        'publishing', 'active', 'superseded', 'failed', 'expired'
    )),
    requested_size_bytes   INTEGER NOT NULL,
    requested_sha256       TEXT NOT NULL,
    uploaded_size_bytes    INTEGER,
    uploaded_sha256        TEXT,
    manifest_name          TEXT,
    bundle_path            TEXT,
    public_path            TEXT,
    files_checksum         TEXT,
    file_count             INTEGER,
    total_bytes            INTEGER,
    error_code             TEXT,
    error_message          TEXT,
    validation_report      TEXT,
    manifest_json          TEXT,
    created_by             TEXT,
    created_at             TEXT NOT NULL,
    updated_at             TEXT NOT NULL,
    validated_at           TEXT,
    published_at           TEXT,
    expires_at             TEXT,
    upload_token_hash      BLOB,
    upload_token_prefix    TEXT,
    upload_expires_at      TEXT,
    upload_max_bytes       INTEGER NOT NULL,
    rollback_of            TEXT,
    last_step              TEXT
);

CREATE INDEX deployments_site_created ON deployments (site_id, created_at);
CREATE INDEX deployments_state ON deployments (state);
CREATE UNIQUE INDEX deployments_upload_token ON deployments (upload_token_hash)
    WHERE upload_token_hash IS NOT NULL;

CREATE TABLE platform_settings (
    key        TEXT PRIMARY KEY,
    value      BLOB NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
