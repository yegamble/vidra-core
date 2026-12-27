-- name: ListHolderSanctions :many
-- What an account holder may see of their own record: never a note, never the
-- staff-only text, never who acted.
SELECT s.id, s.kind, s.reason, s.hide_content, s.ends_at, s.created_at, s.lifted_at, s.acknowledged_at,
       (s.lifted_at IS NULL AND (s.ends_at IS NULL OR s.ends_at > now()))::bool AS in_force,
       a.id AS appeal_id, a.message AS appeal_message, a.status AS appeal_status, a.reply AS appeal_reply,
       a.created_at AS appealed_at, a.decided_at AS appeal_decided_at
FROM account_sanctions s
LEFT JOIN account_appeals a ON a.sanction_id = s.id
WHERE s.user_id = $1 AND s.kind <> 'note'
ORDER BY s.created_at DESC, s.id DESC
LIMIT 50;

-- name: AcknowledgeWarning :execrows
-- Matches an already acknowledged warning too, so a repeat is not a 404.
UPDATE account_sanctions
SET acknowledged_at = COALESCE(acknowledged_at, now())
WHERE id = $1 AND user_id = $2 AND kind = 'warning';

-- name: GetHolderSanctionForAppeal :one
SELECT s.id, (s.lifted_at IS NULL AND (s.ends_at IS NULL OR s.ends_at > now()))::bool AS in_force
FROM account_sanctions s
WHERE s.id = $1 AND s.user_id = $2 AND s.kind <> 'note';

-- name: CreateAccountAppeal :one
-- No row back means this sanction was already appealed.
INSERT INTO account_appeals (sanction_id, message)
VALUES ($1, $2)
ON CONFLICT (sanction_id) DO NOTHING
RETURNING *;

-- name: ListAccountAppeals :many
-- The staff queue. waiting_only keeps what still needs an answer, oldest first;
-- otherwise everything, newest first. ordinary_only is a moderator's view: they
-- may not read a colleague's record.
SELECT a.*, s.user_id, u.username, u.display_name, s.kind, s.reason, s.ends_at,
       s.created_at AS sanctioned_at, cu.username AS sanctioned_by, du.username AS decided_by_username,
       (s.lifted_at IS NULL AND (s.ends_at IS NULL OR s.ends_at > now()))::bool AS in_force
FROM account_appeals a
JOIN account_sanctions s ON s.id = a.sanction_id
JOIN users u ON u.id = s.user_id
LEFT JOIN users cu ON cu.id = s.created_by
LEFT JOIN users du ON du.id = a.decided_by
WHERE (NOT sqlc.arg('waiting_only')::bool
       OR (a.status = 'open' AND s.lifted_at IS NULL AND (s.ends_at IS NULL OR s.ends_at > now())))
  AND (NOT sqlc.arg('ordinary_only')::bool OR (u.role = 'user' AND NOT u.is_owner))
ORDER BY CASE WHEN sqlc.arg('waiting_only')::bool THEN a.created_at END ASC, a.created_at DESC, a.id
LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset');

-- name: CountAccountAppeals :one
-- The total for ListAccountAppeals' filters.
SELECT count(*)
FROM account_appeals a
JOIN account_sanctions s ON s.id = a.sanction_id
JOIN users u ON u.id = s.user_id
WHERE (NOT sqlc.arg('waiting_only')::bool
       OR (a.status = 'open' AND s.lifted_at IS NULL AND (s.ends_at IS NULL OR s.ends_at > now())))
  AND (NOT sqlc.arg('ordinary_only')::bool OR (u.role = 'user' AND NOT u.is_owner));

-- name: GetAccountAppeal :one
SELECT a.id, a.status, a.sanction_id, s.user_id, s.kind, s.hide_content,
       (s.lifted_at IS NULL AND (s.ends_at IS NULL OR s.ends_at > now()))::bool AS in_force
FROM account_appeals a
JOIN account_sanctions s ON s.id = a.sanction_id
WHERE a.id = $1;

-- name: DecideAccountAppeal :execrows
-- Zero rows means someone else answered first.
UPDATE account_appeals
SET status = sqlc.arg('status'), reply = sqlc.arg('reply'), decided_at = now(), decided_by = sqlc.narg('decided_by')
WHERE id = sqlc.arg('id') AND status = 'open';
