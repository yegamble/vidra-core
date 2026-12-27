-- name: CreateAccountSanction :one
INSERT INTO account_sanctions (user_id, kind, reason, internal_note, hide_content, ends_at, created_by)
VALUES (sqlc.arg('user_id'), sqlc.arg('kind'), sqlc.arg('reason'), sqlc.arg('internal_note'),
        sqlc.arg('hide_content'), sqlc.narg('ends_at'), sqlc.narg('created_by'))
RETURNING *;

-- name: ListAccountSanctions :many
SELECT s.*, cu.username AS created_by_username, lu.username AS lifted_by_username,
       a.id AS appeal_id, a.message AS appeal_message, a.status AS appeal_status, a.reply AS appeal_reply,
       a.created_at AS appealed_at, a.decided_at AS appeal_decided_at, du.username AS appeal_decided_by
FROM account_sanctions s
LEFT JOIN users cu ON cu.id = s.created_by
LEFT JOIN users lu ON lu.id = s.lifted_by
LEFT JOIN account_appeals a ON a.sanction_id = s.id
LEFT JOIN users du ON du.id = a.decided_by
WHERE s.user_id = $1
ORDER BY s.created_at DESC, s.id DESC
LIMIT 200;

-- name: GetActiveSuspension :one
-- The suspension in force right now, if any.
SELECT * FROM account_sanctions
WHERE user_id = $1 AND kind = 'suspension' AND lifted_at IS NULL AND ends_at > now();

-- name: GetBanInForce :one
-- The ban in force right now, if any, and its history row: none when an older
-- version made the ban, and then there is nothing for an appeal to belong to.
SELECT b.reason, s.id AS sanction_id
FROM user_bans b
JOIN users u ON u.id = b.user_id
LEFT JOIN account_sanctions s ON s.user_id = b.user_id AND s.kind = 'ban' AND s.lifted_at IS NULL
WHERE b.user_id = $1 AND NOT u.is_active AND u.deleted_at IS NULL
ORDER BY s.created_at DESC NULLS LAST
LIMIT 1;

-- name: GetOpenSuspension :one
-- Like GetActiveSuspension, but also one that ran out and is not closed yet.
SELECT * FROM account_sanctions
WHERE user_id = $1 AND kind = 'suspension' AND lifted_at IS NULL;

-- name: CloseOpenSanctions :exec
-- Ends the account's open sanctions of one kind (a staff lift, or a ban that
-- replaces a suspension).
UPDATE account_sanctions
SET lifted_at = now(), lifted_by = sqlc.narg('lifted_by')
WHERE user_id = sqlc.arg('user_id') AND kind = sqlc.arg('kind') AND lifted_at IS NULL;

-- name: LockUserForSanction :one
-- Every writer of is_active takes this row lock first, so sanction writes and
-- the expiry below serialise instead of overtaking each other.
-- NO KEY: rows that merely name this user (created_by, banned_by) must not wait
-- on it, or two admins acting on each other would deadlock.
SELECT id FROM users WHERE id = $1 FOR NO KEY UPDATE;

-- name: ListExpiredSuspensionUsers :many
SELECT user_id FROM account_sanctions
WHERE kind = 'suspension' AND lifted_at IS NULL AND ends_at <= now()
ORDER BY ends_at
LIMIT 100;

-- name: ExpireSuspension :one
-- Closes one run-out suspension and, if it hid the content, reopens the account.
-- Run AFTER LockUserForSanction in the same transaction. A banned, deleted or
-- owner-closed account is never reopened here. Returns how many were reopened.
WITH closed AS (
    UPDATE account_sanctions
    SET lifted_at = ends_at
    WHERE account_sanctions.user_id = $1 AND kind = 'suspension' AND lifted_at IS NULL AND ends_at <= now()
    RETURNING account_sanctions.user_id, hide_content
), reopened AS (
    UPDATE users u
    SET is_active = TRUE, updated_at = now()
    FROM closed c
    WHERE u.id = c.user_id AND c.hide_content AND NOT u.is_active AND u.deleted_at IS NULL
      AND NOT EXISTS (SELECT 1 FROM user_bans b WHERE b.user_id = u.id)
      AND NOT EXISTS (SELECT 1 FROM user_self_deactivations d WHERE d.user_id = u.id)
    RETURNING u.id
)
SELECT count(*) FROM reopened;

-- name: DeleteAccountSanctions :exec
-- Sweeps up a sanction that was being written while AnonymizeDeletedUser waited
-- for its row lock: that statement's snapshot is older than the new row.
DELETE FROM account_sanctions WHERE user_id = $1;

-- name: LiftSanction :exec
-- Withdraws one sanction by id; the only way a single warning is taken back.
UPDATE account_sanctions
SET lifted_at = now(), lifted_by = sqlc.narg('lifted_by')
WHERE id = sqlc.arg('id') AND lifted_at IS NULL;
