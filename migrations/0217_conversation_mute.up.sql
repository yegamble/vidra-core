-- 0217: muting a group.
--
-- Nobody agrees to being put in a group, so a member must be able to stop it
-- notifying them without leaving it. The flag is the member's own: it changes
-- what they are notified of and nothing anyone else sees.
ALTER TABLE conversation_participants
    ADD COLUMN muted BOOLEAN NOT NULL DEFAULT false;
