-- Mirrors db/schema/sqlite/auth/0010_oauth_issuers.sql.
-- Platform issuers: token issuers, beyond the one the --cloud-oauth-issuer
-- setting names, whose id_tokens POST /auth/oauth/enroll accepts. A platform
-- signs a short token for one of its own subjects (a customer, a project, an
-- app); the subject's first enroll makes a tenant, as a person's does.
--
-- Only an operator writes these rows (super_admin, POST /v1/issuers): the
-- chassis fetches keys from the issuer's URL, so that URL must never come
-- from a tenant or from a token. A token's `iss` only selects a row.
--
-- The issuer for people is NOT a row. It stays the two settings, so a copy
-- here cannot drift from them.

CREATE TABLE IF NOT EXISTS oauth_issuers (
    issuer            TEXT PRIMARY KEY,           -- the exact `iss`, no trailing slash
    audience          TEXT NOT NULL,              -- required `aud`
    jwks_uri          TEXT NOT NULL DEFAULT '',   -- empty: read it from the discovery document
    slug_prefix       TEXT NOT NULL,              -- every tenant this issuer creates starts with it
    tenant_quota      INTEGER NOT NULL DEFAULT 0, -- most tenants it may create; 0 = none
    max_token_seconds INTEGER NOT NULL DEFAULT 300, -- longest exp - iat accepted
    require_key_claim INTEGER NOT NULL DEFAULT 1, -- token must name the enrolling key (cnf.jkt)
    enabled           INTEGER NOT NULL DEFAULT 1,
    created_at        TEXT NOT NULL
);

-- One row per platform token that enrolled a key, so a token works once.
-- Kept until the token's own expiry, then swept: an expired token is refused
-- on its exp, so the row has nothing left to guard.

CREATE TABLE IF NOT EXISTS oauth_token_uses (
    issuer     TEXT NOT NULL,
    jti        TEXT NOT NULL,
    expires_at TEXT NOT NULL,                     -- RFC 3339, UTC
    PRIMARY KEY (issuer, jti)
);
CREATE INDEX IF NOT EXISTS oauth_token_uses_expires_idx ON oauth_token_uses(expires_at);
