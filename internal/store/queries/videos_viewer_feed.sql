-- The signed-in, local, unfiltered feed. A viewer changes three things about
-- the anonymous statements above: internal videos are listed, the viewer's
-- muted and blocked owners are hidden, and vidra_sensitive_hidden reads the
-- viewer's per-flag policy. Rows, columns and order are ListPublicVideosSorted's
-- for the same request (TestListPublicMatchesTheGeneralStatement). The page is
-- chosen on narrow rows and hydrated by primary key, so a page costs a page.

-- name: ListPublicVideosRecentViewer :many
WITH hidden AS MATERIALIZED (
    SELECT hc.id FROM muted_accounts m JOIN channels hc ON hc.owner_id = m.muted_id
    WHERE m.muter_id = sqlc.arg('viewer_id')::uuid
    UNION ALL
    SELECT hc.id FROM user_blocks ub JOIN channels hc ON hc.owner_id = ub.blocked_id
    WHERE ub.blocker_id = sqlc.arg('viewer_id')::uuid
    UNION ALL
    SELECT hc.id FROM users u JOIN channels hc ON hc.owner_id = u.id
    WHERE u.unlisted
), page AS MATERIALIZED (
    SELECT e.id, e.published_sort
    FROM (
        (SELECT v.id, COALESCE(v.peertube_published_at, v.created_at) AS published_sort
         FROM videos v
         WHERE v.privacy = 'public' AND v.state = 'published'
           AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
           AND v.channel_id NOT IN (SELECT h.id FROM hidden h)
           AND NOT (v.is_sensitive AND vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.arg('viewer_id')::uuid))
         ORDER BY published_sort DESC, v.id DESC
         LIMIT (sqlc.arg('result_limit')::int::bigint + sqlc.arg('result_offset')::int::bigint))
        UNION ALL
        (SELECT v.id, COALESCE(v.peertube_published_at, v.created_at) AS published_sort
         FROM videos v
         WHERE v.privacy = 'internal' AND v.state = 'published'
           AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
           AND v.channel_id NOT IN (SELECT h.id FROM hidden h)
           AND NOT (v.is_sensitive AND vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.arg('viewer_id')::uuid))
         ORDER BY published_sort DESC, v.id DESC
         LIMIT (sqlc.arg('result_limit')::int::bigint + sqlc.arg('result_offset')::int::bigint))
    ) e
    ORDER BY e.published_sort DESC, e.id DESC
    LIMIT sqlc.arg('result_limit')::int OFFSET sqlc.arg('result_offset')::int
)
SELECT h.id, h.remote, h.channel_id, h.title, h.description,
       h.privacy, h.state, h.created_at, h.updated_at, h.views,
       h.has_thumbnail, h.channel_handle, h.channel_display_name,
       h.author_display_name,
       h.duration_seconds, h.domain, h.watch_url, h.stream_url,
       h.is_sensitive, h.sensitive_flags, h.sensitive_reason, h.listed_at, h.short_code
FROM page p
CROSS JOIN LATERAL (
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
           v.is_sensitive, v.sensitive_flags, v.sensitive_reason,
           COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at, v.short_code
    FROM videos v
    JOIN channels c ON c.id = v.channel_id
    JOIN users au ON au.id = c.owner_id
    LEFT JOIN video_view_counts vc ON vc.video_id = v.id
    LEFT JOIN video_metadata vm ON vm.video_id = v.id
    WHERE v.id = p.id
    OFFSET 0
) h
ORDER BY p.published_sort DESC, p.id DESC;

-- name: ListPublicVideosRankedViewer :many
WITH page AS MATERIALIZED (
    SELECT v.id, v.created_at,
           CASE WHEN sqlc.arg('sort')::text = 'popular' THEN COALESCE(vc.views, 0)::bigint END AS by_views,
           CASE WHEN sqlc.arg('sort')::text = 'trending'
                THEN COALESCE(vc.views, 0)::float8
                     / power(EXTRACT(EPOCH FROM (now() - v.created_at))::float8 / 3600.0 + 2.0, 1.5)
           END AS by_score,
           CASE WHEN sqlc.arg('sort')::text = 'originally_published_at'
                THEN COALESCE(v.originally_published_at, v.created_at) END AS by_date,
           CASE WHEN sqlc.arg('sort')::text = 'name' THEN lower(v.title) END AS by_name
    FROM videos v
    LEFT JOIN video_view_counts vc ON vc.video_id = v.id
    WHERE v.privacy IN ('public', 'internal') AND v.state = 'published'
      AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
      AND v.channel_id NOT IN (
          SELECT hc.id FROM muted_accounts m JOIN channels hc ON hc.owner_id = m.muted_id
          WHERE m.muter_id = sqlc.arg('viewer_id')::uuid
          UNION ALL
          SELECT hc.id FROM user_blocks ub JOIN channels hc ON hc.owner_id = ub.blocked_id
          WHERE ub.blocker_id = sqlc.arg('viewer_id')::uuid
          UNION ALL
          SELECT hc.id FROM users u JOIN channels hc ON hc.owner_id = u.id
          WHERE u.unlisted
      )
      AND NOT (v.is_sensitive AND vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.arg('viewer_id')::uuid))
    ORDER BY by_views DESC, by_score DESC, by_date DESC, by_name ASC, v.created_at DESC, v.id DESC
    LIMIT sqlc.arg('result_limit')::int OFFSET sqlc.arg('result_offset')::int
)
SELECT h.id, h.remote, h.channel_id, h.title, h.description,
       h.privacy, h.state, h.created_at, h.updated_at, h.views,
       h.has_thumbnail, h.channel_handle, h.channel_display_name,
       h.author_display_name,
       h.duration_seconds, h.domain, h.watch_url, h.stream_url,
       h.is_sensitive, h.sensitive_flags, h.sensitive_reason, h.listed_at, h.short_code
FROM page p
CROSS JOIN LATERAL (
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
           v.is_sensitive, v.sensitive_flags, v.sensitive_reason,
           COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at, v.short_code
    FROM videos v
    JOIN channels c ON c.id = v.channel_id
    JOIN users au ON au.id = c.owner_id
    LEFT JOIN video_view_counts vc ON vc.video_id = v.id
    LEFT JOIN video_metadata vm ON vm.video_id = v.id
    WHERE v.id = p.id
    OFFSET 0
) h
ORDER BY p.by_views DESC, p.by_score DESC, p.by_date DESC, p.by_name ASC, p.created_at DESC, p.id DESC;

-- name: CountPublicVideosViewer :one
WITH hidden AS MATERIALIZED (
    SELECT hc.id FROM muted_accounts m JOIN channels hc ON hc.owner_id = m.muted_id
    WHERE m.muter_id = sqlc.arg('viewer_id')::uuid
    UNION ALL
    SELECT hc.id FROM user_blocks ub JOIN channels hc ON hc.owner_id = ub.blocked_id
    WHERE ub.blocker_id = sqlc.arg('viewer_id')::uuid
    UNION ALL
    SELECT hc.id FROM users u JOIN channels hc ON hc.owner_id = u.id
    WHERE u.unlisted
)
SELECT (
    (SELECT count(*) FROM videos v WHERE v.privacy = 'public' AND v.state = 'published')
  + (SELECT count(*) FROM videos v WHERE v.privacy = 'internal' AND v.state = 'published')
  - (SELECT count(*) FROM (
        SELECT v.id FROM video_blocks b JOIN videos v ON v.id = b.video_id
        WHERE v.privacy IN ('public', 'internal') AND v.state = 'published'
        UNION
        SELECT v.id FROM hidden h JOIN videos v ON v.channel_id = h.id
        WHERE v.privacy IN ('public', 'internal') AND v.state = 'published'
        UNION
        SELECT v.id FROM videos v
        WHERE v.is_sensitive AND v.state = 'published' AND v.privacy IN ('public', 'internal')
          AND vidra_sensitive_hidden(true, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.arg('viewer_id')::uuid)
    ) excluded)
)::bigint;
