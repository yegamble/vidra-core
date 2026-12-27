-- 0220: an account holder's appeal against a warning, suspension or ban.
--
--   * one appeal per sanction, as a DATABASE guarantee: it is answered once, and
--     a second one is not a way to keep asking. A new sanction is a new appeal.
--   * the appeal belongs to the sanction, so erasing an account's sanctions
--     erases what the person wrote about them too.
--   * there is no "closed" status. An appeal whose sanction ended some other way
--     (lifted, replaced, ran out) is read as closed from the sanction itself.
CREATE TABLE account_appeals (
    id          UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    sanction_id UUID NOT NULL UNIQUE REFERENCES account_sanctions (id) ON DELETE CASCADE,
    message     TEXT NOT NULL CHECK (char_length(message) BETWEEN 1 AND 2000),
    status      TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'accepted', 'declined')),
    -- Staff's answer, shown to the account holder.
    reply       TEXT NOT NULL DEFAULT '' CHECK (char_length(reply) <= 1000),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    decided_at  TIMESTAMPTZ,
    decided_by  UUID REFERENCES users (id) ON DELETE SET NULL,
    CHECK ((status = 'open') = (decided_at IS NULL))
);
CREATE INDEX account_appeals_created_idx ON account_appeals (created_at DESC, id DESC);

-- new_appeal (staff) and appeal_decided (the account holder), the 0156 pattern.
ALTER TABLE notifications
    ADD COLUMN appeal_id UUID REFERENCES account_appeals (id) ON DELETE CASCADE;
CREATE UNIQUE INDEX notifications_appeal_unique_idx
    ON notifications (user_id, appeal_id, type)
    WHERE appeal_id IS NOT NULL;

-- Bans made between 0155 and 0218 have an explanation but no history row, and an
-- appeal needs one to belong to. An account closed before 0155 says nothing about
-- why, so it gets none.
INSERT INTO account_sanctions (user_id, kind, reason, created_at, created_by)
SELECT b.user_id, 'ban', b.reason, b.banned_at, b.banned_by
FROM user_bans b
JOIN users u ON u.id = b.user_id
WHERE NOT u.is_active
  AND u.deleted_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM account_sanctions s
                  WHERE s.user_id = b.user_id AND s.kind = 'ban' AND s.lifted_at IS NULL);
