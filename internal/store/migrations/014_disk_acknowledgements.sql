-- 014: lifetime error counts a user acknowledged per disk, so an old count
-- stops showing as a warning while a higher one shows again.
CREATE TABLE IF NOT EXISTS disk_acknowledgements (
    disk TEXT NOT NULL, -- serial number
    counter TEXT NOT NULL,
    value INTEGER NOT NULL,
    actor TEXT NOT NULL DEFAULT '',
    acknowledged_at TEXT NOT NULL,
    PRIMARY KEY (disk, counter)
) WITHOUT ROWID;
