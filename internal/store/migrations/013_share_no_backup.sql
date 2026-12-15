-- 013: shares marked as needing no backup.
ALTER TABLE shares ADD COLUMN no_backup INTEGER NOT NULL DEFAULT 0;
