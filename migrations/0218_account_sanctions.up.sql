-- 0218: the enforcement history of an account: staff notes, warnings,
-- suspensions (timed) and bans, one row each, kept after they end.
--
-- users.is_active stays THE ban flag and user_bans (0155) stays the current
-- ban's explanation; a 'ban' row here is its history. A suspension is different:
-- it is in force exactly while lifted_at IS NULL AND ends_at > now(), so the
-- session lookup stops honouring it at the deadline with no job involved.
--
-- hide_content: a suspension normally locks out the PERSON and leaves their
-- published work up. When staff also hide it, is_active is cleared for the
-- duration, because every public read already filters on that flag; a worker
-- sets it back once ends_at passes. A binary that predates this table therefore
-- keeps a content-hiding suspension closed (fail closed) but does not enforce
-- one that left the content up.
CREATE TABLE account_sanctions (
    id              UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    user_id         UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    kind            TEXT NOT NULL CHECK (kind IN ('note', 'warning', 'suspension', 'ban')),
    -- Shown to the account holder.
    reason          TEXT NOT NULL DEFAULT '' CHECK (char_length(reason) <= 500),
    -- Staff only; never leaves the admin routes.
    internal_note   TEXT NOT NULL DEFAULT '' CHECK (char_length(internal_note) <= 2000),
    hide_content    BOOLEAN NOT NULL DEFAULT FALSE,
    ends_at         TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_by      UUID REFERENCES users(id) ON DELETE SET NULL,
    lifted_at       TIMESTAMPTZ,
    -- NULL with lifted_at set means it ran out by itself.
    lifted_by       UUID REFERENCES users(id) ON DELETE SET NULL,
    acknowledged_at TIMESTAMPTZ,
    CHECK ((kind = 'suspension') = (ends_at IS NOT NULL)),
    CHECK (kind = 'suspension' OR NOT hide_content)
);

CREATE INDEX account_sanctions_user_idx ON account_sanctions (user_id, created_at DESC);

-- At most one open suspension per account; also the session lookup's probe.
CREATE UNIQUE INDEX account_sanctions_open_suspension_idx
    ON account_sanctions (user_id) WHERE kind = 'suspension' AND lifted_at IS NULL;
