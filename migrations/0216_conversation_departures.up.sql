-- 0216: who has left a group.
--
-- Leaving a group deletes the member's participant row, so every read and
-- write is refused from then on by the same membership check as for a
-- stranger — including by a binary from the previous release. This table is
-- what remains: it lets an add be refused for someone who chose to leave, so
-- the others cannot put them back. Being removed by the group's owner is not
-- recorded here; that person can be added again.
CREATE TABLE conversation_departures (
    conversation_id UUID        NOT NULL REFERENCES conversations (id) ON DELETE CASCADE,
    user_id         UUID        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    left_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (conversation_id, user_id)
);
