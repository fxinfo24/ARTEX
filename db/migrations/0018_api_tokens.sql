-- Scoped machine credentials (the A6 fix on the Aegis dispatcher side).
--
-- Until now the only way into the API was the operator session: an HS256 JWT
-- for the single subject "ARTEX", bound to the password version. Everything a
-- machine did therefore looked exactly like the operator, and rotating the
-- password killed every in-flight machine token at once.
--
-- An api_tokens row is a named, scope-limited credential with its own lifetime:
--   * only a SHA-256 of the secret is stored; the plaintext is returned once, at
--     creation, and is unrecoverable afterwards;
--   * scopes name the API families the credential may call and are enforced by
--     deny-by-default routing, so a token cannot reach a route nobody listed;
--   * revoked_at ends a credential without touching the operator password.
--
-- The name is unique among active rows only: revoking frees the name so a
-- rotation keeps the same principal label in the audit trail.
CREATE TABLE IF NOT EXISTS api_tokens (
    id          BIGSERIAL PRIMARY KEY,
    name        TEXT NOT NULL,
    scopes      TEXT[] NOT NULL DEFAULT '{}',
    -- hex SHA-256 of the secret half of the token; never the token itself
    secret_hash TEXT NOT NULL,
    -- the operator session that issued this credential
    created_by  TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ,
    revoked_at  TIMESTAMPTZ
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_api_tokens_active_name
    ON api_tokens(name) WHERE revoked_at IS NULL;

-- Who created a task, so a dispatch is attributable in ARTEX's own records and
-- not only in the dispatcher's audit log: "ARTEX" for the operator session,
-- "machine:<token name>" for a scoped credential. '' means the row predates
-- attribution or was created outside an HTTP request (an agent-spawned task).
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS created_by TEXT NOT NULL DEFAULT '';