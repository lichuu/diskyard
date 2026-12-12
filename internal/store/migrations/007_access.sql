-- Local console accounts (name + Argon2id password + role), OAuth grants for
-- connected assistants with rotating refresh tokens, and expiring API keys.

CREATE TABLE IF NOT EXISTS accounts (
    name          TEXT PRIMARY KEY,
    role          TEXT NOT NULL,
    password_hash TEXT NOT NULL,
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL
);

-- One row per connected assistant. The refresh token is stored as the hex
-- SHA-256 of the token. A grant ends at expires_at whatever happens; its
-- refresh token lapses earlier if unused until refresh_expires_at.
CREATE TABLE IF NOT EXISTS oauth_grants (
    id                 TEXT PRIMARY KEY,
    client_id          TEXT NOT NULL,
    client_name        TEXT NOT NULL,
    actor              TEXT NOT NULL,
    scopes_json        TEXT NOT NULL,
    refresh_hash       TEXT NOT NULL UNIQUE,
    refresh_expires_at TEXT NOT NULL,
    expires_at         TEXT NOT NULL,
    created_at         TEXT NOT NULL,
    last_used_at       TEXT NOT NULL DEFAULT ''
);

-- Refresh tokens already exchanged. One presented again means it leaked: the
-- grant is revoked (OAuth 2.0 Security BCP, refresh token rotation).
CREATE TABLE IF NOT EXISTS oauth_retired_refresh (
    hash     TEXT PRIMARY KEY,
    grant_id TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_oauth_retired_grant ON oauth_retired_refresh(grant_id);
