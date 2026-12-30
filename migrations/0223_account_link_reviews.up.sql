-- 0223: what staff decided about two accounts that look linked (0222): the same
-- person ('confirmed') or not ('dismissed'). One row per pair whichever account
-- it was decided from, so the lower id always comes first.
--
-- A decision outlives the fingerprints that prompted it, like a staff note, and
-- goes when either account is deleted. It changes nothing about the accounts.
CREATE TABLE account_link_reviews (
    user_low   UUID        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    user_high  UUID        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    verdict    TEXT        NOT NULL CHECK (verdict IN ('confirmed', 'dismissed')),
    decided_by UUID        REFERENCES users (id) ON DELETE SET NULL,
    decided_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_low, user_high),
    CHECK (user_low < user_high)
);

CREATE INDEX account_link_reviews_high_idx ON account_link_reviews (user_high);
