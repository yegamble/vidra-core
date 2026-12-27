-- Self-service deactivation and reactivation (0198). The marker row is the
-- ONLY evidence that an inactive account was closed by its owner; see the
-- migration for why "inactive and not banned" cannot stand in for it.

-- name: SelfDeactivateUser :execrows
-- The owner closes their own account: the flag and the marker are ONE
-- statement, so neither can exist without the other. Only an account that is
-- active right now is locked (and marked): if a staff action disabled it first,
-- this changes nothing and writes no marker — the account stays admin-only.
-- Under READ COMMITTED an UPDATE that waited on the row re-checks is_active
-- against the committed row, so a racing ban is honoured, not overwritten.
WITH deactivated AS (
    UPDATE users
    SET is_active  = FALSE,
        updated_at = now()
    WHERE id = $1 AND is_active AND deleted_at IS NULL
    RETURNING id
)
INSERT INTO user_self_deactivations (user_id)
SELECT id FROM deactivated
ON CONFLICT (user_id) DO UPDATE SET deactivated_at = now();

-- name: ClearSelfDeactivation :exec
-- A staff write of is_active (ban, unban, re-enable) takes the account out of
-- its owner's hands. Run in the SAME transaction as, and AFTER, that write:
-- the write holds the users row lock, so this statement's snapshot already
-- includes any self-deactivation that committed while the write waited.
DELETE FROM user_self_deactivations WHERE user_id = $1;

-- name: GetSelfReactivationState :one
-- Why (or whether) an inactive account may be reactivated by its owner. Read
-- only after the password is proven; the answer never reaches the HTTP
-- response beyond the login hint, and the audit trail records the reason.
SELECT (u.deleted_at IS NOT NULL)::boolean AS deleted,
       EXISTS (SELECT 1 FROM user_self_deactivations d WHERE d.user_id = u.id) AS has_marker,
       EXISTS (SELECT 1 FROM user_bans b WHERE b.user_id = u.id) AS banned,
       -- A CONFIRMED second factor (a pending enrollment is not one), the
       -- same rule login's MFA gate applies.
       EXISTS (SELECT 1 FROM user_mfa m WHERE m.user_id = u.id AND m.enabled) AS mfa_enrolled
FROM users u
WHERE u.id = $1;

-- name: LockUserForReactivation :one
-- Takes the account's row lock before ReactivateSelfDeactivatedUser runs as a
-- SEPARATE statement in the same transaction. Every writer of is_active locks
-- this row first, so under READ COMMITTED the reactivation's snapshot is taken
-- only after any of them still in flight has committed: a staff ban that
-- cleared the marker is seen, never overtaken. One statement could not give
-- that guarantee — its EXISTS subqueries would read a snapshot from before the
-- wait.
SELECT id FROM users WHERE id = $1 FOR UPDATE;

-- name: ReactivateSelfDeactivatedUser :one
-- The whole eligibility rule in one conditional write: inactive, not deleted,
-- marked as closed by its owner, not banned, and no confirmed second factor
-- (a password alone must not reopen an account login protects with one). The
-- marker is consumed in the same statement, so a second run changes nothing.
-- Returns the number of accounts reactivated (0 or 1).
WITH reactivated AS (
    UPDATE users u
    SET is_active  = TRUE,
        updated_at = now()
    WHERE u.id = $1
      AND NOT u.is_active
      AND u.deleted_at IS NULL
      AND EXISTS (SELECT 1 FROM user_self_deactivations d WHERE d.user_id = u.id)
      AND NOT EXISTS (SELECT 1 FROM user_bans b WHERE b.user_id = u.id)
      AND NOT EXISTS (SELECT 1 FROM user_mfa m WHERE m.user_id = u.id AND m.enabled)
      AND NOT EXISTS (SELECT 1 FROM account_sanctions x
                      WHERE x.user_id = u.id AND x.kind = 'suspension'
                        AND x.lifted_at IS NULL AND x.ends_at > now())
    RETURNING u.id
), consumed AS (
    DELETE FROM user_self_deactivations d
    USING reactivated r
    WHERE d.user_id = r.id
)
SELECT count(*) FROM reactivated;
