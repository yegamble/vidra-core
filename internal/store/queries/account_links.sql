-- Accounts that look linked (0222), and what staff decided about them (0223).
-- See internal/admin/investigation.go. No digest is ever selected.

-- name: ListLinkedAccounts :many
-- The accounts sharing a fingerprint with this one, or already reviewed against
-- it, one row per account and kind of evidence (kind '' when only a review is
-- left; seen and other_seen then mean nothing). Confirmed first, then undecided by strength, dismissed last.
--
-- An address or network more than @crowd accounts share says nothing about any of
-- them and is skipped. A device is one browser, so a crowd on it is a finding,
-- not noise: it stays, as moderate. Counting stops at @crowd + 1 either way.
-- Without @include_staff staff are left out before anything is counted: any number
-- they had moved would tell a moderator a staff account is there.
-- weight: 3 strong, 2 moderate, 1 weak, 0 nothing shared any more.
WITH mine AS (
    SELECT f.kind, f.digest, f.last_seen_at, n.accounts
    FROM account_fingerprints f
    CROSS JOIN LATERAL (
        SELECT count(*) AS accounts
        FROM (SELECT 1 FROM account_fingerprints o
              JOIN users u ON u.id = o.user_id AND u.deleted_at IS NULL
              WHERE o.kind = f.kind AND o.digest = f.digest
                AND (sqlc.arg('include_staff')::bool OR (u.role = 'user' AND NOT u.is_owner))
              LIMIT sqlc.arg('crowd')::int + 1) c
    ) n
    WHERE f.user_id = sqlc.arg('user_id')
), shared AS (
    SELECT o.user_id, m.kind, count(*) AS shared, min(m.accounts) AS accounts,
           max(m.last_seen_at) AS seen, max(o.last_seen_at) AS other_seen,
           max(CASE WHEN m.kind = 'device' AND m.accounts <= sqlc.arg('few')::int THEN 3
                    WHEN m.kind = 'device' OR (m.kind = 'address' AND m.accounts <= sqlc.arg('few')::int) THEN 2
                    ELSE 1 END) AS weight
    FROM mine m
    JOIN account_fingerprints o ON o.kind = m.kind AND o.digest = m.digest AND o.user_id <> sqlc.arg('user_id')
    WHERE m.kind = 'device' OR m.accounts <= sqlc.arg('crowd')::int
    GROUP BY o.user_id, m.kind
), reviewed AS (
    SELECT CASE WHEN r.user_low = sqlc.arg('user_id') THEN r.user_high ELSE r.user_low END AS user_id,
           r.verdict, r.decided_by, r.decided_at
    FROM account_link_reviews r
    WHERE r.user_low = sqlc.arg('user_id') OR r.user_high = sqlc.arg('user_id')
), linked AS (
    SELECT u.id, u.username, u.display_name, u.role, u.is_owner, u.is_active, u.created_at,
           b.banned_at, sp.ends_at AS suspended_until,
           r.verdict, r.decided_at, d.username AS decided_by,
           COALESCE(s.weight, 0)::int AS weight,
           count(*) OVER () AS total,
           row_number() OVER (ORDER BY
               CASE r.verdict WHEN 'confirmed' THEN 0 WHEN 'dismissed' THEN 2 ELSE 1 END,
               COALESCE(s.weight, 0) DESC, (u.is_active AND sp.ends_at IS NULL), s.other_seen DESC NULLS LAST, u.id) AS place
    FROM (SELECT user_id FROM shared UNION SELECT user_id FROM reviewed) ids
    JOIN users u ON u.id = ids.user_id AND u.deleted_at IS NULL
    LEFT JOIN (SELECT user_id, max(weight) AS weight, max(other_seen) AS other_seen
               FROM shared GROUP BY user_id) s ON s.user_id = u.id
    LEFT JOIN reviewed r ON r.user_id = u.id
    LEFT JOIN users d ON d.id = r.decided_by AND d.deleted_at IS NULL
    LEFT JOIN user_bans b ON b.user_id = u.id
    LEFT JOIN account_sanctions sp ON sp.user_id = u.id AND sp.kind = 'suspension'
         AND sp.lifted_at IS NULL AND sp.ends_at > now()
    WHERE sqlc.arg('include_staff')::bool OR (u.role = 'user' AND NOT u.is_owner)
)
SELECT l.id, l.username, l.display_name, l.role, l.is_owner, l.is_active, l.created_at,
       l.banned_at, l.suspended_until, l.verdict, l.decided_at, l.decided_by, l.weight, l.total,
       COALESCE(e.kind, '')::text AS kind, COALESCE(e.shared, 0)::bigint AS shared,
       COALESCE(e.accounts, 0)::bigint AS accounts, COALESCE(e.seen, l.created_at)::timestamptz AS seen,
       COALESCE(e.other_seen, l.created_at)::timestamptz AS other_seen
FROM linked l
LEFT JOIN shared e ON e.user_id = l.id
WHERE l.place <= sqlc.arg('max_accounts')::int
ORDER BY l.place, e.weight DESC, e.kind;

-- name: CountAccountFingerprints :one
-- How much there is to compare, and how much of it ListLinkedAccounts skipped as
-- too common; the two must count alike.
SELECT count(*)::bigint AS recorded,
       (count(*) FILTER (WHERE f.kind <> 'device' AND n.accounts > sqlc.arg('crowd')::int))::bigint AS too_common
FROM account_fingerprints f
CROSS JOIN LATERAL (
    SELECT count(*) AS accounts
    FROM (SELECT 1 FROM account_fingerprints o
          JOIN users u ON u.id = o.user_id AND u.deleted_at IS NULL
          WHERE o.kind = f.kind AND o.digest = f.digest
            AND (sqlc.arg('include_staff')::bool OR (u.role = 'user' AND NOT u.is_owner))
          LIMIT sqlc.arg('crowd')::int + 1) c
) n
WHERE f.user_id = sqlc.arg('user_id');

-- name: ReviewAccountLink :execrows
-- Zero rows when either account is gone.
INSERT INTO account_link_reviews (user_low, user_high, verdict, decided_by)
SELECT least(a.id, b.id), greatest(a.id, b.id), sqlc.arg('verdict'), sqlc.arg('decided_by')::uuid
FROM users a, users b
WHERE a.id = sqlc.arg('user_id') AND b.id = sqlc.arg('other_id') AND a.id <> b.id
  AND a.deleted_at IS NULL AND b.deleted_at IS NULL
ON CONFLICT (user_low, user_high) DO UPDATE
SET verdict = EXCLUDED.verdict, decided_by = EXCLUDED.decided_by, decided_at = now();

-- name: ClearAccountLinkReview :exec
DELETE FROM account_link_reviews
WHERE user_low = least(sqlc.arg('user_id')::uuid, sqlc.arg('other_id')::uuid)
  AND user_high = greatest(sqlc.arg('user_id')::uuid, sqlc.arg('other_id')::uuid);
