-- Reopen accounts that only a content-hiding suspension closed; without the
-- table nothing would record why they are shut, or when to let them back in.
UPDATE users u SET is_active = TRUE
FROM account_sanctions s
WHERE s.user_id = u.id AND s.kind = 'suspension' AND s.lifted_at IS NULL AND s.hide_content
  AND u.deleted_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM user_bans b WHERE b.user_id = u.id)
  AND NOT EXISTS (SELECT 1 FROM user_self_deactivations d WHERE d.user_id = u.id);
DROP TABLE IF EXISTS account_sanctions;
