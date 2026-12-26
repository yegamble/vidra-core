-- 0214: a read watermark that does not need a message id.
--
-- last_read_message_id points at a row in messages. An encrypted conversation
-- has no such rows (its content is per-device envelopes in e2ee_messages), so
-- it had no watermark at all and never showed an unread badge.
--
-- last_read_at is when the participant last read the conversation. Unread for
-- an encrypted conversation is the peer's messages newer than it. NULL means
-- "never read": correct for a conversation created from now on, where every
-- message is unread until it is opened.
--
-- Additive and nullable: a binary that predates the column ignores it.
ALTER TABLE conversation_participants ADD COLUMN last_read_at TIMESTAMPTZ;

-- Without this, every existing encrypted conversation would light up with all
-- the messages it ever held, for both people, on the day of the upgrade.
UPDATE conversation_participants cp
SET last_read_at = now()
FROM conversations c
WHERE c.id = cp.conversation_id AND c.encrypted AND cp.last_read_at IS NULL;
