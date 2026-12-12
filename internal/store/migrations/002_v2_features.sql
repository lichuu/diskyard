-- 002_v2_features.sql: Remote mounts, alert routes, active alerts, and cloud remotes.

CREATE TABLE IF NOT EXISTS remote_mounts (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE COLLATE NOCASE,
    protocol TEXT NOT NULL,
    source TEXT NOT NULL,
    mountpoint TEXT NOT NULL UNIQUE,
    username TEXT NOT NULL DEFAULT '',
    options TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS alert_routes (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE COLLATE NOCASE,
    kind TEXT NOT NULL,
    enabled INTEGER NOT NULL DEFAULT 1,
    endpoint TEXT NOT NULL,
    min_level TEXT NOT NULL DEFAULT 'warning',
    config_json TEXT NOT NULL DEFAULT '{}',
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS active_alerts (
    key TEXT PRIMARY KEY,
    source TEXT NOT NULL,
    level TEXT NOT NULL,
    message TEXT NOT NULL,
    first_seen TEXT NOT NULL,
    last_seen TEXT NOT NULL,
    resolved_at TEXT
);
