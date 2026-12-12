-- A credential may expire: `expires_at` (RFC 3339, UTC), NULL for one that
-- lasts until it is revoked, as every credential did before this column.
-- txco://credential/create WITH ttl sets it. An expired credential fails a
-- login exactly as a revoked one does and no longer counts against the
-- principal's cap; its row is deleted the next time that principal is
-- issued a credential, a week or more after it expired (chassis/authn).
ALTER TABLE credentials ADD COLUMN IF NOT EXISTS expires_at TEXT;
