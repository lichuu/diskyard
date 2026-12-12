-- 006_oauth_mcp.sql: OAuth 2.0 + PKCE for remote MCP assistants.
-- Registered public clients (RFC 7591) and single-use authorization codes.
-- Only the SHA-256 of each code is stored. Idempotent so it is safe to apply
-- at startup and again lazily from the OAuth handlers.

CREATE TABLE IF NOT EXISTS oauth_clients (
    client_id TEXT PRIMARY KEY,
    client_name TEXT NOT NULL,
    redirect_uris_json TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS oauth_clients_created ON oauth_clients(created_at);

CREATE TABLE IF NOT EXISTS oauth_codes (
    code_hash TEXT PRIMARY KEY,
    client_id TEXT NOT NULL,
    redirect_uri TEXT NOT NULL,
    code_challenge TEXT NOT NULL,
    scopes_json TEXT NOT NULL,
    actor TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    used INTEGER NOT NULL DEFAULT 0,
    -- API key minted when the code was redeemed; revoked if the code is replayed.
    api_key_id TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS oauth_codes_expires ON oauth_codes(expires_at);
