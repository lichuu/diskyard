-- People who signed in through single sign-on, so an administrator can see
-- them, sign them out and block them. The provider's issuer and subject name
-- a person; the actor (verified email, or sub:<subject>) is what sessions and
-- connected assistants carry.

CREATE TABLE IF NOT EXISTS sso_users (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    issuer         TEXT NOT NULL DEFAULT '',
    subject        TEXT NOT NULL DEFAULT '',
    actor          TEXT NOT NULL,
    role           TEXT NOT NULL,
    first_sign_in  TEXT NOT NULL,
    last_sign_in   TEXT NOT NULL,
    blocked_at     TEXT NOT NULL DEFAULT ''
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_sso_users_subject ON sso_users(issuer, subject) WHERE subject != '';
CREATE INDEX IF NOT EXISTS idx_sso_users_actor ON sso_users(actor);

-- Anyone signed in right now, from before this list existed. The subject is
-- filled in at their next sign-in.
INSERT INTO sso_users(actor, role, first_sign_in, last_sign_in)
SELECT actor, role, MIN(created_at), MAX(created_at) FROM sessions
WHERE auth_method = 'oidc' AND actor NOT IN (SELECT actor FROM sso_users)
GROUP BY actor;
