-- 0215: what makes a conversation a group.
--
-- Until now every conversation was a pair, found by its dm_key. A group is a
-- conversation of three or more people: it has no pair key (the same people
-- may hold several separate groups), an optional title, and a creator.
--
-- kind says which one a row is, instead of leaving "dm_key IS NULL" to mean
-- it. Every existing row is a pair and takes the default. A binary that
-- predates the column keeps inserting pairs and gets the default too.
ALTER TABLE conversations
    ADD COLUMN kind TEXT NOT NULL DEFAULT 'direct'
        CONSTRAINT conversations_kind_check CHECK (kind IN ('direct', 'group')),
    ADD COLUMN title TEXT
        CONSTRAINT conversations_title_check CHECK (title IS NULL OR char_length(title) BETWEEN 1 AND 80),
    -- Who made the group. SET NULL: deleting that account must not delete the
    -- group out from under its other members.
    ADD COLUMN created_by UUID REFERENCES users (id) ON DELETE SET NULL;

-- A group is never end-to-end encrypted: an encrypted message is sealed to the
-- devices that existed when it was sent, so a member added later could not read
-- what came before. And it never carries a pair key, which is what would make
-- "start or get" hand back an existing group instead of a new one.
ALTER TABLE conversations
    ADD CONSTRAINT conversations_group_shape_check
        CHECK (kind = 'direct' OR (dm_key IS NULL AND NOT encrypted));

-- When each member joined. Rights over a group fall to its longest-standing
-- member once the creator has gone. For rows that predate this column the value
-- is the time of the upgrade; those are all pairs, where it is never read.
ALTER TABLE conversation_participants
    ADD COLUMN joined_at TIMESTAMPTZ NOT NULL DEFAULT now();
