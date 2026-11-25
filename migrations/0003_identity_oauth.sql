-- Stage 005 (multi-tenancy and OAuth for MCP).
--
-- Users own nothing directly: accounts own sites. Users join accounts through
-- memberships with a role. Credentials belong to a user (personal), to an
-- account (service) or to an OAuth client grant.

CREATE TABLE users (
    id TEXT PRIMARY KEY,
    email TEXT NOT NULL UNIQUE,
    display_name TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'disabled')),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE identities (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('password')),
    secret_hash BLOB NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE (user_id, kind)
);

CREATE TABLE memberships (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    role TEXT NOT NULL CHECK (role IN ('owner', 'admin', 'member', 'viewer')),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE (user_id, account_id)
);
CREATE INDEX idx_memberships_account ON memberships(account_id);

ALTER TABLE accounts ADD COLUMN owner_user_id TEXT;
ALTER TABLE accounts ADD COLUMN status TEXT NOT NULL DEFAULT 'active';

ALTER TABLE tokens ADD COLUMN user_id TEXT;
ALTER TABLE tokens ADD COLUMN account_id TEXT;
ALTER TABLE tokens ADD COLUMN kind TEXT NOT NULL DEFAULT 'service';
ALTER TABLE tokens ADD COLUMN audience TEXT NOT NULL DEFAULT 'management';

CREATE TABLE portal_sessions (
    id_hash TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    csrf TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE TABLE oauth_clients (
    client_id TEXT PRIMARY KEY,
    client_name TEXT NOT NULL,
    redirect_uris TEXT NOT NULL,
    grant_types TEXT NOT NULL,
    response_types TEXT NOT NULL,
    scopes TEXT NOT NULL,
    token_endpoint_auth_method TEXT NOT NULL DEFAULT 'none',
    client_secret_hash BLOB,
    created_at TEXT NOT NULL
);

CREATE TABLE oauth_grants (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    client_id TEXT NOT NULL REFERENCES oauth_clients(client_id) ON DELETE CASCADE,
    scopes TEXT NOT NULL,
    created_at TEXT NOT NULL,
    last_used_at TEXT,
    revoked_at TEXT,
    UNIQUE (user_id, account_id, client_id)
);
CREATE INDEX idx_oauth_grants_user ON oauth_grants(user_id);

-- Fosite-compatible session storage: authorization codes, access tokens,
-- refresh tokens and PKCE requests are all opaque signatures pointing at one row.
CREATE TABLE oauth_sessions (
    signature TEXT PRIMARY KEY,
    kind TEXT NOT NULL,
    request_id TEXT NOT NULL DEFAULT '',
    client_id TEXT NOT NULL,
    user_id TEXT,
    account_id TEXT,
    grant_id TEXT,
    scopes TEXT NOT NULL,
    audience TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    active INTEGER NOT NULL DEFAULT 1,
    payload TEXT NOT NULL
);
CREATE INDEX idx_oauth_sessions_request ON oauth_sessions(request_id);
CREATE INDEX idx_oauth_sessions_grant ON oauth_sessions(grant_id);