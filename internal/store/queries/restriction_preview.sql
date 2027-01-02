-- What automatic restrictions would do if they were switched on. Read only: see
-- internal/admin/restriction_preview.go. No digest is ever selected.

-- name: PreviewRestrictions :many
-- The accounts in use that look like a banned or suspended person coming back,
-- strongest first. Always at least one row: with nobody to list, user_id is NULL
-- and only the totals mean anything.
--
-- Staff are on neither side and in no count, whoever asks: nothing automatic may
-- touch them, and a number they moved would tell a moderator one is there. An
-- account closed without a recorded ban does not count as banned (0198).
--
-- weight, per pair: 3 confirmed by staff, or a device few accounts use plus the same
-- address or network on an account opened after the first penalty; 2 any other shared
-- device; 1 the rest: an address alone is never more. The device alone, or an
-- account that was already there, is as likely to be a relative. Crowds as in
-- ListLinkedAccounts.
--
-- 2 lapses @grace_days after the match began or the account last had a report
-- upheld, a warning or the end of a suspension; 1, and a lapsed 2, matter only
-- past a threshold of recent trouble. Reports are read from the account's record
-- (0224), so deleting what was reported does not make them go away.
WITH RECURSIVE penalised AS (
    SELECT u.id, u.username, COALESCE(b.banned_at, sp.created_at)::timestamptz AS since,
           (b.user_id IS NOT NULL)::bool AS banned
    FROM users u
    LEFT JOIN user_bans b ON b.user_id = u.id AND NOT u.is_active
    LEFT JOIN account_sanctions sp ON sp.user_id = u.id AND sp.kind = 'suspension'
         AND sp.lifted_at IS NULL AND sp.ends_at > now()
    WHERE u.deleted_at IS NULL AND u.role = 'user' AND NOT u.is_owner
      AND (b.user_id IS NOT NULL OR sp.id IS NOT NULL)
), spells AS (
    -- A ban or suspension that replaces a suspension closes it in the same
    -- transaction, so at the same now(): follow those back to when it all began.
    SELECT p.id, p.since FROM penalised p
    UNION
    SELECT s.user_id, s.created_at
    FROM spells sl
    JOIN account_sanctions s ON s.user_id = sl.id AND s.kind = 'suspension' AND s.lifted_at = sl.since
), held AS (
    SELECT p.id, p.username, p.banned, p.since, min(sl.since)::timestamptz AS first_since
    FROM penalised p JOIN spells sl ON sl.id = p.id
    GROUP BY p.id, p.username, p.banned, p.since
), things AS (
    SELECT t.kind, t.digest, n.accounts
    FROM (SELECT DISTINCT f.kind, f.digest FROM account_fingerprints f JOIN held h ON h.id = f.user_id) t
    CROSS JOIN LATERAL (
        SELECT count(*) AS accounts
        FROM (SELECT 1 FROM account_fingerprints o
              JOIN users u ON u.id = o.user_id AND u.deleted_at IS NULL AND u.role = 'user' AND NOT u.is_owner
              WHERE o.kind = t.kind AND o.digest = t.digest
              LIMIT sqlc.arg('crowd')::int + 1) c
    ) n
    WHERE n.accounts > 1
), shared AS (
    SELECT o.user_id, f.user_id AS held_id,
           -- From the best evidence there is: older, weaker evidence must not have
           -- used up its time.
           COALESCE(min(o.first_seen_at) FILTER (WHERE t.kind = 'device' AND t.accounts <= sqlc.arg('few')::int),
                    min(o.first_seen_at) FILTER (WHERE t.kind = 'device'), min(o.first_seen_at)) AS began,
           bool_or(t.kind = 'device') AS device, bool_or(t.kind = 'address') AS address, bool_or(t.kind = 'network') AS network,
           bool_or(t.kind = 'device' AND t.accounts <= sqlc.arg('few')::int) AS close_device
    FROM things t
    JOIN account_fingerprints f ON f.kind = t.kind AND f.digest = t.digest
    JOIN held h ON h.id = f.user_id
    JOIN account_fingerprints o ON o.kind = t.kind AND o.digest = t.digest AND o.user_id <> f.user_id
    WHERE t.kind = 'device' OR t.accounts <= sqlc.arg('crowd')::int
    GROUP BY o.user_id, f.user_id
), reviewed AS (
    SELECT CASE WHEN r.user_low = h.id THEN r.user_high ELSE r.user_low END AS user_id, h.id AS held_id, r.verdict, r.decided_at
    FROM account_link_reviews r
    JOIN held h ON h.id IN (r.user_low, r.user_high)
), pairs AS (
    SELECT ids.user_id, h.id AS held_id, h.username AS held_username, h.since, h.first_since, h.banned,
           COALESCE(r.verdict = 'confirmed', false) AS confirmed, u.created_at > h.first_since AS opened_after,
           COALESCE(s.device, false) AS device, COALESCE(s.address, false) AS address, COALESCE(s.network, false) AS network,
           GREATEST(h.since, u.created_at, s.began, r.decided_at) AS began,
           CASE WHEN r.verdict = 'confirmed'
                     OR (s.close_device AND (s.address OR s.network) AND u.created_at > h.first_since) THEN 3
                WHEN s.device THEN 2
                ELSE 1 END AS weight
    FROM (SELECT user_id, held_id FROM shared UNION SELECT user_id, held_id FROM reviewed) ids
    JOIN held h ON h.id = ids.held_id
    JOIN users u ON u.id = ids.user_id AND u.deleted_at IS NULL AND u.is_active AND u.role = 'user' AND NOT u.is_owner
    LEFT JOIN shared s ON s.user_id = ids.user_id AND s.held_id = ids.held_id
    LEFT JOIN reviewed r ON r.user_id = ids.user_id AND r.held_id = ids.held_id
    WHERE r.verdict IS DISTINCT FROM 'dismissed'
      AND NOT EXISTS (SELECT 1 FROM held x WHERE x.id = ids.user_id)
), best AS (
    SELECT DISTINCT ON (p.user_id) p.*, count(*) OVER (PARTITION BY p.user_id) AS matches
    FROM pairs p
    ORDER BY p.user_id, p.weight DESC, p.began DESC, p.held_id
), reported AS (
    SELECT r.user_id,
           -- As CountRecentReporters.
           count(DISTINCT COALESCE(r.reporter_id::text, r.reporter_domain)) FILTER (WHERE r.status <> 'rejected'
               AND r.reporter_id IS DISTINCT FROM r.user_id
               AND r.reported_at > now() - make_interval(days => sqlc.arg('window_days')::int)) AS reporters,
           max(r.resolved_at) FILTER (WHERE r.status = 'accepted') AS upheld_at
    FROM account_report_records r
    GROUP BY r.user_id
), judged AS (
    SELECT b.*, COALESCE(rp.reporters, 0) AS reporters, d.dislikes, w.warned_at,
           (GREATEST(b.began, rp.upheld_at, w.warned_at) + make_interval(days => sqlc.arg('grace_days')::int))::timestamptz AS lapses_at,
           (COALESCE(rp.reporters, 0) >= sqlc.arg('min_reporters')::int
            OR (d.dislikes >= sqlc.arg('min_dislikes')::int AND d.dislikes > d.likes)
            OR COALESCE(w.warned_at > now() - make_interval(days => sqlc.arg('window_days')::int), false)) AS troubled
    FROM best b
    LEFT JOIN reported rp ON rp.user_id = b.user_id
    CROSS JOIN LATERAL (
        SELECT count(DISTINCT vr.user_id) FILTER (WHERE vr.rating = 'dislike') AS dislikes,
               count(DISTINCT vr.user_id) FILTER (WHERE vr.rating = 'like') AS likes
        FROM channels ch
        JOIN videos v ON v.channel_id = ch.id
        JOIN video_ratings vr ON vr.video_id = v.id AND vr.user_id <> b.user_id
             AND vr.updated_at > now() - make_interval(days => sqlc.arg('window_days')::int)
        WHERE ch.owner_id = b.user_id
    ) d
    CROSS JOIN LATERAL (
        -- One that ran out still counts; one staff withdrew does not.
        SELECT max(COALESCE(s.ends_at, s.created_at))::timestamptz AS warned_at FROM account_sanctions s
        WHERE s.user_id = b.user_id AND s.kind IN ('warning', 'suspension') AND s.lifted_by IS NULL
    ) w
), decided AS (
    SELECT j.*, CASE WHEN j.weight = 3 THEN 'very_strong'
                     WHEN j.weight = 2 AND j.lapses_at > now() THEN 'moderate'
                     WHEN j.troubled THEN 'weak'
                     WHEN j.weight = 2 THEN 'lapsed'
                     ELSE 'waiting' END AS outcome
    FROM judged j
), totals AS (
    SELECT (SELECT count(*) FROM held) AS held,
           (SELECT count(*) FROM held h WHERE EXISTS (SELECT 1 FROM account_fingerprints f WHERE f.user_id = h.id)) AS comparable,
           count(*) FILTER (WHERE outcome = 'very_strong') AS very_strong,
           count(*) FILTER (WHERE outcome = 'moderate') AS moderate,
           count(*) FILTER (WHERE outcome = 'weak') AS weak,
           count(*) FILTER (WHERE outcome = 'lapsed') AS lapsed,
           count(*) FILTER (WHERE outcome = 'waiting') AS waiting
    FROM decided
), listed AS (
    SELECT d.*, u.username, u.display_name, u.created_at,
           row_number() OVER (ORDER BY array_position(ARRAY['very_strong', 'moderate', 'weak'], d.outcome),
                              d.began DESC, d.user_id) AS place
    FROM decided d JOIN users u ON u.id = d.user_id
    WHERE d.outcome IN ('very_strong', 'moderate', 'weak')
)
SELECT t.held, t.comparable, t.very_strong, t.moderate, t.weak, t.lapsed, t.waiting,
       l.user_id, COALESCE(l.username, '')::text AS username, COALESCE(l.display_name, '')::text AS display_name,
       l.created_at, COALESCE(l.outcome, '')::text AS outcome,
       l.held_id, COALESCE(l.held_username, '')::text AS held_username, COALESCE(l.banned, false)::bool AS held_banned,
       l.since AS held_since, l.first_since AS held_first_since, COALESCE(l.matches, 0)::bigint AS matches,
       COALESCE(l.confirmed, false)::bool AS confirmed, COALESCE(l.opened_after, false)::bool AS opened_after,
       COALESCE(l.device, false)::bool AS device, COALESCE(l.address, false)::bool AS address, COALESCE(l.network, false)::bool AS network,
       COALESCE(l.reporters, 0)::bigint AS reporters, COALESCE(l.dislikes, 0)::bigint AS dislikes,
       l.warned_at, l.lapses_at
FROM totals t
LEFT JOIN listed l ON l.place <= sqlc.arg('max_accounts')::int
ORDER BY l.place;

-- name: PreviewSevereSpammers :many
-- The accounts in use that enough different people reported for spam lately, each
-- report accepted by staff: whom a moderator would be asked to suspend. total
-- ignores the limit.
--
-- It counts people, not reports, a remote server being one, and leaves out the
-- account itself. What was reported before a suspension or ban ended is dealt
-- with, so serving one, or having it lifted, does not lead straight to the next.
-- Staff and accounts already penalised are left out, as above.
--
-- The same people count again when they report an account that came back to it: they
-- can once staff resolved their last report of it (0225). One comment, video or
-- message they can report only once, ever.
SELECT u.id, u.username, u.display_name, u.created_at,
       s.reporters, s.reports, s.last_reported_at, count(*) OVER () AS total
FROM (
    SELECT r.user_id, count(DISTINCT COALESCE(r.reporter_id::text, r.reporter_domain)) AS reporters,
           count(*) AS reports, max(r.reported_at)::timestamptz AS last_reported_at
    FROM account_report_records r
    WHERE r.status = 'accepted' AND r.reasons @> ARRAY[sqlc.arg('spam_reason')::text]
      AND COALESCE(r.reporter_id::text, r.reporter_domain) IS NOT NULL
      AND r.reporter_id IS DISTINCT FROM r.user_id
      AND r.reported_at > now() - make_interval(days => sqlc.arg('window_days')::int)
      AND NOT EXISTS (SELECT 1 FROM account_sanctions p
                      WHERE p.user_id = r.user_id AND p.kind IN ('suspension', 'ban')
                        AND COALESCE(p.lifted_at, p.ends_at, p.created_at) >= r.reported_at)
    GROUP BY r.user_id
) s
JOIN users u ON u.id = s.user_id AND u.deleted_at IS NULL AND u.is_active AND u.role = 'user' AND NOT u.is_owner
WHERE s.reporters >= sqlc.arg('min_reporters')::int
  AND NOT EXISTS (SELECT 1 FROM user_bans b WHERE b.user_id = u.id)
  AND NOT EXISTS (SELECT 1 FROM account_sanctions p
                  WHERE p.user_id = u.id AND p.kind = 'suspension' AND p.lifted_at IS NULL AND p.ends_at > now())
ORDER BY s.reporters DESC, s.last_reported_at DESC, u.id
LIMIT sqlc.arg('max_accounts');
