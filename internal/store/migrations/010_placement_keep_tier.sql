-- 010: a draining placement rule remembers the tier it keeps.
--
-- keep_tier is 'primary' or 'secondary' while the rule is draining and NULL in
-- every other state; only a verified drain writes it and detach clears it.
ALTER TABLE placement_rules ADD COLUMN keep_tier TEXT CHECK (keep_tier IS NULL OR keep_tier IN ('primary', 'secondary'));
