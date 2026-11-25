-- Stage 006B: installation snapshots and portable site exports.

CREATE TABLE backups (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK (kind IN ('installation', 'site')),
    state TEXT NOT NULL CHECK (state IN ('creating', 'ready', 'verified', 'failed')),
    file_name TEXT NOT NULL,
    size_bytes INTEGER NOT NULL DEFAULT 0,
    sha256 TEXT NOT NULL DEFAULT '',
    encrypted INTEGER NOT NULL DEFAULT 0,
    external_state TEXT NOT NULL DEFAULT 'disabled',
    site_id TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    verified_at TEXT,
    last_error TEXT NOT NULL DEFAULT ''
);

CREATE INDEX backups_created ON backups (created_at DESC);
