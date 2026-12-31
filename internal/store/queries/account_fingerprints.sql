-- Account fingerprints (migration 0222). See internal/auth/fingerprints.go.

-- name: RecordAccountFingerprints :exec
-- One row per position of the parallel arrays, all or none. A pair seen within the
-- hour is left alone, so a session refresh every few minutes writes nothing. A
-- deleted account gets none.
INSERT INTO account_fingerprints (user_id, kind, digest, first_seen_at, last_seen_at)
SELECT u.id, s.kind, s.digest, s.first_seen, s.last_seen
FROM users u
CROSS JOIN (SELECT unnest(sqlc.arg('kinds')::text[]) AS kind,
                   unnest(sqlc.arg('digests')::text[]) AS digest,
                   unnest(sqlc.arg('first_seen')::timestamptz[]) AS first_seen,
                   unnest(sqlc.arg('last_seen')::timestamptz[]) AS last_seen) s
WHERE u.id = sqlc.arg('user_id') AND u.deleted_at IS NULL
ON CONFLICT (user_id, kind, digest) DO UPDATE
SET last_seen_at = EXCLUDED.last_seen_at
WHERE account_fingerprints.last_seen_at < EXCLUDED.last_seen_at - interval '1 hour';

-- name: ListFingerprintBackfill :many
-- What is already remembered about accounts staff closed or suspended that have no
-- fingerprint: they cannot sign in, so nothing else would ever record one. source
-- is a device hash (0175) or the coarse network of a past successful sign-in.
-- Anything already past the retention when the account was closed stays gone; an
-- account closed before closures were dated has no such limit. Ordered by account.
WITH held AS (
    SELECT u.id,
           COALESCE((SELECT min(s.created_at) FROM account_sanctions s
                     WHERE s.user_id = u.id AND s.kind IN ('ban', 'suspension') AND s.lifted_at IS NULL),
                    (SELECT b.banned_at FROM user_bans b WHERE b.user_id = u.id),
                    '-infinity'::timestamptz) - make_interval(secs => sqlc.arg('retention_seconds')::float8) AS since
    FROM users u
    WHERE u.deleted_at IS NULL
      AND ((NOT u.is_active AND NOT EXISTS (SELECT 1 FROM user_self_deactivations o WHERE o.user_id = u.id))
           OR EXISTS (SELECT 1 FROM account_sanctions s
                      WHERE s.user_id = u.id AND s.kind = 'suspension' AND s.lifted_at IS NULL))
      AND NOT EXISTS (SELECT 1 FROM account_fingerprints f WHERE f.user_id = u.id)
)
SELECT h.id AS user_id, 'device'::text AS kind, d.device_hash AS source, d.first_seen_at, d.last_seen_at
FROM held h JOIN user_known_devices d ON d.user_id = h.id AND d.last_seen_at >= h.since
UNION ALL
SELECT h.id, 'network'::text, substring(t.scope FROM 4), t.window_start, t.window_start
FROM held h JOIN login_throttles t ON t.user_id = h.id AND t.window_start >= h.since
WHERE t.scope LIKE 'ok:ip:%'
ORDER BY user_id;

-- name: PruneAccountFingerprints :execrows
-- Retention. Accounts staff closed or suspended keep theirs; one its owner
-- closed ages out like any other, a deleted one never keeps any.
DELETE FROM account_fingerprints f
USING users u
WHERE u.id = f.user_id
  AND (u.deleted_at IS NOT NULL
       OR (f.last_seen_at < sqlc.arg('cutoff')::timestamptz
           AND (u.is_active OR EXISTS (SELECT 1 FROM user_self_deactivations o WHERE o.user_id = u.id))
           AND NOT EXISTS (SELECT 1 FROM account_sanctions s
                           WHERE s.user_id = u.id AND s.kind = 'suspension' AND s.lifted_at IS NULL)));

-- name: CapAccountFingerprints :execrows
-- Keep only the newest @keep of each kind per account. A join, not an IN inside
-- an OR: that form compares every row with every excess one. Only accounts over
-- the cap are ranked.
DELETE FROM account_fingerprints f
USING (SELECT a.user_id, a.kind, a.digest,
              row_number() OVER (PARTITION BY a.user_id, a.kind ORDER BY a.last_seen_at DESC, a.digest) AS n
       FROM account_fingerprints a
       JOIN (SELECT c.user_id, c.kind FROM account_fingerprints c
             GROUP BY c.user_id, c.kind HAVING count(*) > sqlc.arg('keep')::bigint) o
         ON o.user_id = a.user_id AND o.kind = a.kind) r
WHERE r.n > sqlc.arg('keep')::bigint
  AND f.user_id = r.user_id AND f.kind = r.kind AND f.digest = r.digest;

-- name: DeleteTracesOfDeletedAccounts :exec
-- Deleting an account anonymises its users row, so no cascade removes these.
-- AnonymizeDeletedUser does; this is for accounts deleted before it did, and for
-- a sign-in that was in flight during a deletion.
WITH devices AS (
    DELETE FROM user_known_devices d USING users u
    WHERE u.id = d.user_id AND u.deleted_at IS NOT NULL
), links AS (
    DELETE FROM account_link_reviews r USING users u
    WHERE u.id IN (r.user_low, r.user_high) AND u.deleted_at IS NOT NULL
), report_records AS (
    -- Also the retention of 0224: a complaint nobody upheld, whose report is gone,
    -- says nothing after the 90 days in which it counts.
    DELETE FROM account_report_records a USING users u
    WHERE u.id = a.user_id
      AND (u.deleted_at IS NOT NULL
           OR (a.status <> 'accepted' AND a.reported_at < now() - interval '90 days'
               AND NOT EXISTS (SELECT 1 FROM reports r WHERE r.id = a.report_id)))
), reporters AS (
    -- And who reported is only of use in those same 90 days.
    UPDATE account_report_records a SET reporter_id = NULL, reporter_domain = NULL
    WHERE a.reported_at < now() - interval '90 days' AND a.status = 'accepted'
      AND (a.reporter_id IS NOT NULL OR a.reporter_domain IS NOT NULL)
)
DELETE FROM login_throttles t USING users u
WHERE u.id = t.user_id AND u.deleted_at IS NOT NULL;
