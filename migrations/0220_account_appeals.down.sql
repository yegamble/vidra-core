-- The history rows added for older bans stay: they are true, and indistinguishable
-- from the ones 0218 wrote.
ALTER TABLE notifications DROP COLUMN IF EXISTS appeal_id;
DROP TABLE IF EXISTS account_appeals;
