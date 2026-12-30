-- name: CreateAccountSanction :one
-- sent_at is the clock and not now(): writers hold the user's row lock here, so
-- it follows the order messages become visible in, which created_at (the start
-- of the transaction, before the wait for the lock) does not.
INSERT INTO account_sanctions (user_id, kind, reason, internal_note, hide_content, ends_at, created_by, sent_at)
VALUES (sqlc.arg('user_id'), sqlc.arg('kind'), sqlc.arg('reason'), sqlc.arg('internal_note'),
        sqlc.arg('hide_content'), sqlc.narg('ends_at'), sqlc.narg('created_by'),
        CASE WHEN sqlc.arg('send')::bool THEN clock_timestamp() END)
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

-- name: ListStaffMessages :many
-- The notes staff chose to send to this account holder, newest first. sent_at is
-- what keeps every other note private; who wrote it is never selected.
SELECT id, internal_note AS body, sent_at, acknowledged_at AS read_at
FROM account_sanctions
WHERE user_id = $1 AND kind = 'note' AND sent_at IS NOT NULL
ORDER BY sent_at DESC, id DESC
LIMIT 200;

-- name: MarkStaffMessagesRead :execrows
-- Marks one of the holder's messages, and those before it, as read. Bounded by
-- the message they saw, so one that arrives meanwhile stays unread. Zero rows
-- means it is not theirs; an already read one still counts.
WITH seen AS (
    SELECT s.sent_at FROM account_sanctions s
    WHERE s.id = sqlc.arg('id') AND s.user_id = sqlc.arg('user_id') AND s.sent_at IS NOT NULL
), told AS (
    UPDATE notifications n
    SET read_at = now()
    FROM seen
    WHERE n.user_id = sqlc.arg('user_id') AND n.type = 'staff_message' AND n.read_at IS NULL
      AND NOT EXISTS (SELECT 1 FROM account_sanctions later
                      WHERE later.user_id = sqlc.arg('user_id') AND later.sent_at > seen.sent_at)
)
UPDATE account_sanctions m
SET acknowledged_at = COALESCE(m.acknowledged_at, now())
FROM seen
WHERE m.user_id = sqlc.arg('user_id') AND m.sent_at <= seen.sent_at;
