-- Approved SSD-first placement configuration, kept separate from live
-- observations. A rule is inert in state draft until activation; the revision
-- is the token that rejects stale concurrent edits. Client paths are unique
-- and may not nest; the store enforces nesting across rows.

CREATE TABLE IF NOT EXISTS placement_rules (
    id          TEXT PRIMARY KEY,
    client_path TEXT NOT NULL UNIQUE,
    revision    INTEGER NOT NULL,
    policy_json TEXT NOT NULL,
    state       TEXT NOT NULL CHECK (state IN ('draft', 'active', 'paused', 'draining')),
    created_at  TEXT NOT NULL,
    updated_at  TEXT NOT NULL
);

-- One shared space budget per stable pool ID. Reserve and recovery target are
-- pool-wide, never per rule; the revision follows the same stale rule as
-- placement_rules.
CREATE TABLE IF NOT EXISTS placement_budgets (
    pool_id               TEXT PRIMARY KEY,
    revision              INTEGER NOT NULL,
    reserve_bytes         INTEGER NOT NULL,
    recovery_target_bytes INTEGER NOT NULL DEFAULT 0,
    created_at            TEXT NOT NULL,
    updated_at            TEXT NOT NULL
);
