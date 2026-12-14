-- 009: placement activation records what it verified.
--
-- approved_assignments is one nullable JSON document per rule: the storage
-- activation observed and took as approved under each branch directory.
-- Draft rules and imported rules carry none; only activation writes them.
ALTER TABLE placement_rules ADD COLUMN approved_assignments TEXT;
