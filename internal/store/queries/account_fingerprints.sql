-- Account fingerprints (migration 0222). See internal/auth/fingerprints.go.

-- name: RecordAccountFingerprints :exec
-- One row per (kind, digest) pair of the two arrays. A pair seen within the hour
-- is left alone, so a session refresh every few minutes writes nothing. A deleted
-- account gets none.
INSERT INTO account_fingerprints (user_id, kind, digest, first_seen_at, last_seen_at)
SELECT u.id, s.kind, s.digest, sqlc.arg('first_seen_at')::timestamptz, sqlc.arg('last_seen_at')::timestamptz
FROM users u
CROSS JOIN (SELECT unnest(sqlc.arg('kinds')::text[]) AS kind, unnest(sqlc.arg('digests')::text[]) AS digest) s
WHERE u.id = sqlc.arg('user_id') AND u.deleted_at IS NULL
ON CONFLICT (user_id, kind, digest) DO UPDATE
SET last_seen_at = EXCLUDED.last_seen_at
WHERE account_fingerprints.last_seen_at < EXCLUDED.last_seen_at - interval '1 hour';

-- name: ListFingerprintBackfill :many
-- What is already remembered about accounts staff closed that have no fingerprint: they
-- cannot sign in, so nothing else would ever record one. source is a device hash
-- (0175) or the coarse network of a past successful sign-in.
SELECT u.id AS user_id, 'device'::text AS kind, d.device_hash AS source, d.first_seen_at, d.last_seen_at
FROM users u JOIN user_known_devices d ON d.user_id = u.id
WHERE NOT u.is_active AND u.deleted_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM user_self_deactivations o WHERE o.user_id = u.id)
  AND NOT EXISTS (SELECT 1 FROM account_fingerprints f WHERE f.user_id = u.id)
UNION ALL
SELECT u.id, 'network'::text, substring(t.scope FROM 4), t.window_start, t.window_start
FROM users u JOIN login_throttles t ON t.user_id = u.id AND t.scope LIKE 'ok:ip:%' AND t.scope <> 'ok:ip:unknown'
WHERE NOT u.is_active AND u.deleted_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM user_self_deactivations o WHERE o.user_id = u.id)
  AND NOT EXISTS (SELECT 1 FROM account_fingerprints f WHERE f.user_id = u.id);

-- name: PruneAccountFingerprints :execrows
-- Retention. Accounts staff closed or suspended keep theirs; one its owner
-- closed ages out like any other, a deleted one never keeps any,
-- and an account keeps only its newest @keep of each kind.
DELETE FROM account_fingerprints f
USING users u
WHERE u.id = f.user_id
  AND (u.deleted_at IS NOT NULL
       OR (f.last_seen_at < sqlc.arg('cutoff')::timestamptz
           AND (u.is_active OR EXISTS (SELECT 1 FROM user_self_deactivations o WHERE o.user_id = u.id))
           AND NOT EXISTS (SELECT 1 FROM account_sanctions s
                           WHERE s.user_id = u.id AND s.kind = 'suspension' AND s.lifted_at IS NULL))
       OR (f.user_id, f.kind, f.digest) IN (
           SELECT r.user_id, r.kind, r.digest
           FROM (SELECT a.user_id, a.kind, a.digest,
                        row_number() OVER (PARTITION BY a.user_id, a.kind ORDER BY a.last_seen_at DESC, a.digest) AS n
                 FROM account_fingerprints a) r
           WHERE r.n > sqlc.arg('keep')::int));
