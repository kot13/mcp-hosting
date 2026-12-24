CREATE TABLE integration_secrets (
    site_id    TEXT NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    name       TEXT NOT NULL,
    kind       TEXT NOT NULL CHECK (kind IN ('telegram', 'webhook')),
    ciphertext BLOB NOT NULL,
    PRIMARY KEY (site_id, name)
);
