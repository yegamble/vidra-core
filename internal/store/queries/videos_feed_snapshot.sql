-- name: RefreshTrendingSnapshot :execrows
-- Rewrites trending_videos (0212) with the first snapshot_size videos in
-- ListPublicVideosRanked's trending order, in one statement so a reader sees
-- the old order or the new one, never a mix. Only positions whose video changed
-- are written. With no more than snapshot_size candidates it empties the table
-- instead, which sends the feed back to ranking live.
--
-- Candidates are what ANY viewer could be shown: public and internal, published,
-- not blocked, owner not unlisted. What one viewer may see is
-- ListTrendingSnapshot's job.
WITH top AS MATERIALIZED (
    SELECT v.id,
           row_number() OVER (ORDER BY v.score DESC, v.created_at DESC, v.id DESC)::int AS position
    FROM (
        SELECT v.id, v.created_at,
               COALESCE(vc.views, 0)::float8
               / power(EXTRACT(EPOCH FROM (now() - v.created_at))::float8 / 3600.0 + 2.0, 1.5) AS score
        FROM videos v
        LEFT JOIN video_view_counts vc ON vc.video_id = v.id
        WHERE v.privacy IN ('public', 'internal') AND v.state = 'published'
          AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
          AND NOT EXISTS (
              SELECT 1 FROM channels uc JOIN users u ON u.id = uc.owner_id
              WHERE uc.id = v.channel_id AND (u.unlisted OR NOT u.is_active)
          )
        ORDER BY score DESC, v.created_at DESC, v.id DESC
        LIMIT sqlc.arg('snapshot_size')::int + 1
    ) v
), needed AS (
    SELECT count(*) > sqlc.arg('snapshot_size')::int AS yes FROM top
), cleared AS (
    DELETE FROM trending_videos t
    WHERE t.position > sqlc.arg('snapshot_size')::int OR NOT (SELECT yes FROM needed)
)
INSERT INTO trending_videos AS t (position, video_id)
SELECT top.position, top.id
FROM top
WHERE top.position <= sqlc.arg('snapshot_size')::int AND (SELECT yes FROM needed)
ON CONFLICT (position) DO UPDATE SET video_id = EXCLUDED.video_id
WHERE t.video_id <> EXCLUDED.video_id;

-- name: RefreshPopularSnapshot :execrows
-- RefreshTrendingSnapshot for the most-viewed order (popular_videos, 0213). The
-- two differ in the target table and the ranking key alone.
WITH top AS MATERIALIZED (
    SELECT v.id,
           row_number() OVER (ORDER BY v.score DESC, v.created_at DESC, v.id DESC)::int AS position
    FROM (
        SELECT v.id, v.created_at,
               COALESCE(vc.views, 0)::bigint AS score
        FROM videos v
        LEFT JOIN video_view_counts vc ON vc.video_id = v.id
        WHERE v.privacy IN ('public', 'internal') AND v.state = 'published'
          AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
          AND NOT EXISTS (
              SELECT 1 FROM channels uc JOIN users u ON u.id = uc.owner_id
              WHERE uc.id = v.channel_id AND (u.unlisted OR NOT u.is_active)
          )
        ORDER BY score DESC, v.created_at DESC, v.id DESC
        LIMIT sqlc.arg('snapshot_size')::int + 1
    ) v
), needed AS (
    SELECT count(*) > sqlc.arg('snapshot_size')::int AS yes FROM top
), cleared AS (
    DELETE FROM popular_videos t
    WHERE t.position > sqlc.arg('snapshot_size')::int OR NOT (SELECT yes FROM needed)
)
INSERT INTO popular_videos AS t (position, video_id)
SELECT top.position, top.id
FROM top
WHERE top.position <= sqlc.arg('snapshot_size')::int AND (SELECT yes FROM needed)
ON CONFLICT (position) DO UPDATE SET video_id = EXCLUDED.video_id
WHERE t.video_id <> EXCLUDED.video_id;

-- name: ListTrendingSnapshot :many
-- One page of the trending feed (local scope, no filter) in the precomputed
-- order, for an anonymous or a signed-in viewer. The visibility predicates are
-- ListPublicVideosSorted's, evaluated now. A page shorter than result_limit
-- means the snapshot ran out (or is empty), not that the feed did:
-- video.listFeedSnapshot then ranks live.
WITH page AS MATERIALIZED (
    SELECT t.position, t.video_id
    FROM trending_videos t
    JOIN videos v ON v.id = t.video_id
    JOIN channels c ON c.id = v.channel_id
    WHERE (v.privacy = 'public' OR (v.privacy = 'internal' AND sqlc.narg('viewer_id')::uuid IS NOT NULL))
      AND v.state = 'published'
      AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
      AND NOT EXISTS (
          SELECT 1 FROM muted_accounts m
          WHERE m.muter_id = sqlc.narg('viewer_id') AND m.muted_id = c.owner_id
      )
      AND NOT EXISTS (
          SELECT 1 FROM user_blocks ub
          WHERE ub.blocker_id = sqlc.narg('viewer_id') AND ub.blocked_id = c.owner_id
      )
      AND NOT EXISTS (SELECT 1 FROM users u WHERE u.id = c.owner_id AND (u.unlisted OR NOT u.is_active))
      AND NOT (v.is_sensitive AND vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid))
    ORDER BY t.position
    LIMIT sqlc.arg('result_limit')::int OFFSET sqlc.arg('result_offset')::int
)
SELECT v.id, false AS remote, v.channel_id, v.title, v.description,
       v.privacy, v.state, v.created_at, v.updated_at,
       COALESCE(vc.views, 0)::bigint AS views,
       EXISTS (
           SELECT 1 FROM video_files f
           WHERE f.video_id = v.id AND f.kind = 'thumbnail'
       ) AS has_thumbnail,
       c.handle AS channel_handle, c.display_name AS channel_display_name,
       au.display_name AS author_display_name,
       vm.duration_seconds,
       ''::text AS domain, ''::text AS watch_url, NULL::text AS stream_url,
       v.is_sensitive, v.sensitive_flags, v.sensitive_reason, COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at, v.short_code
FROM page p
JOIN videos v ON v.id = p.video_id
JOIN channels c ON c.id = v.channel_id
JOIN users au ON au.id = c.owner_id
LEFT JOIN video_view_counts vc ON vc.video_id = v.id
LEFT JOIN video_metadata vm ON vm.video_id = v.id
ORDER BY p.position;

-- name: ListPopularSnapshot :many
-- ListTrendingSnapshot over popular_videos (0213). A separate statement on
-- purpose: one statement choosing the table by argument planned slower, and its
-- generic plan took 100 ms on 200k videos instead of 1.
WITH page AS MATERIALIZED (
    SELECT t.position, t.video_id
    FROM popular_videos t
    JOIN videos v ON v.id = t.video_id
    JOIN channels c ON c.id = v.channel_id
    WHERE (v.privacy = 'public' OR (v.privacy = 'internal' AND sqlc.narg('viewer_id')::uuid IS NOT NULL))
      AND v.state = 'published'
      AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
      AND NOT EXISTS (
          SELECT 1 FROM muted_accounts m
          WHERE m.muter_id = sqlc.narg('viewer_id') AND m.muted_id = c.owner_id
      )
      AND NOT EXISTS (
          SELECT 1 FROM user_blocks ub
          WHERE ub.blocker_id = sqlc.narg('viewer_id') AND ub.blocked_id = c.owner_id
      )
      AND NOT EXISTS (SELECT 1 FROM users u WHERE u.id = c.owner_id AND (u.unlisted OR NOT u.is_active))
      AND NOT (v.is_sensitive AND vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid))
    ORDER BY t.position
    LIMIT sqlc.arg('result_limit')::int OFFSET sqlc.arg('result_offset')::int
)
SELECT v.id, false AS remote, v.channel_id, v.title, v.description,
       v.privacy, v.state, v.created_at, v.updated_at,
       COALESCE(vc.views, 0)::bigint AS views,
       EXISTS (
           SELECT 1 FROM video_files f
           WHERE f.video_id = v.id AND f.kind = 'thumbnail'
       ) AS has_thumbnail,
       c.handle AS channel_handle, c.display_name AS channel_display_name,
       au.display_name AS author_display_name,
       vm.duration_seconds,
       ''::text AS domain, ''::text AS watch_url, NULL::text AS stream_url,
       v.is_sensitive, v.sensitive_flags, v.sensitive_reason, COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at, v.short_code
FROM page p
JOIN videos v ON v.id = p.video_id
JOIN channels c ON c.id = v.channel_id
JOIN users au ON au.id = c.owner_id
LEFT JOIN video_view_counts vc ON vc.video_id = v.id
LEFT JOIN video_metadata vm ON vm.video_id = v.id
ORDER BY p.position;
