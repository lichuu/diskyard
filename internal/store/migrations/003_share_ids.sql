-- 003_share_ids.sql: Give every share an immutable ID and use a globally monotonic
-- revision sequence so deleting and recreating a share with the same name can
-- NEVER be overwritten by an outdated editor tab (fixes Bug C).

ALTER TABLE shares ADD COLUMN id TEXT NOT NULL DEFAULT '';

INSERT OR IGNORE INTO config(key, value_json, revision, updated_at)
VALUES('share_seq', '0', 0, '2026-01-01T00:00:00Z');
