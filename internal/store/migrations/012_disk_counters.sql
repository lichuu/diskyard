-- 012: lifetime error counters per disk, to tell an old count from a growing one.
--
-- previous is the count before the increase at increased_at; increased_at is
-- empty while the count has not grown since the disk was first seen.
CREATE TABLE IF NOT EXISTS disk_counters (
    disk TEXT NOT NULL, -- serial number
    counter TEXT NOT NULL,
    value INTEGER NOT NULL,
    previous INTEGER NOT NULL,
    increased_at TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (disk, counter)
) WITHOUT ROWID;
