-- 004_share_history.sql: Versioned share configuration change history for rollback.

CREATE TABLE IF NOT EXISTS share_history (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    share_name TEXT NOT NULL COLLATE NOCASE,
    revision INTEGER NOT NULL,
    action TEXT NOT NULL,
    actor TEXT NOT NULL,
    snapshot_json TEXT NOT NULL,
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_share_history_name_id ON share_history(share_name, id DESC);
