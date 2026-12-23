-- 015: how big each backup repository is, what its storage costs, and what
-- each job's last run added. A repository is named by a hash of its address;
-- the address is kept without a login. The sizes over time are in metrics.
CREATE TABLE IF NOT EXISTS backup_repo_sizes (
    repo_id TEXT PRIMARY KEY,
    repo TEXT NOT NULL,
    current_bytes INTEGER NOT NULL,
    old_bytes INTEGER, -- NULL: unknown
    method TEXT NOT NULL,
    measured_at TEXT NOT NULL
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS backup_repo_prices (
    repo_id TEXT PRIMARY KEY,
    repo TEXT NOT NULL,
    price_per_tb REAL, -- NULL: no price, also where there is a default
    free_gb REAL NOT NULL DEFAULT 0
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS backup_added (
    job_id TEXT PRIMARY KEY,
    repo_id TEXT NOT NULL,
    added_bytes INTEGER NOT NULL,
    added_at TEXT NOT NULL
) WITHOUT ROWID;
