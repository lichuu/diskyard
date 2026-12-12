-- 005_webpush.sql: Browser and phone Web Push (RFC 8030/8291/8292) subscriptions.
-- Idempotent so it is safe to apply lazily and again from the migration chain.

CREATE TABLE IF NOT EXISTS push_subscriptions (
    id TEXT PRIMARY KEY,
    actor TEXT NOT NULL,
    endpoint TEXT NOT NULL UNIQUE,
    p256dh TEXT NOT NULL,
    auth TEXT NOT NULL,
    user_agent TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS push_subscriptions_actor ON push_subscriptions(actor);
