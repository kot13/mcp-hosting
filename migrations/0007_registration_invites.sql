CREATE TABLE registration_invites (
    email      TEXT PRIMARY KEY,
    code_hash  BLOB NOT NULL,
    expires_at TEXT NOT NULL
);
