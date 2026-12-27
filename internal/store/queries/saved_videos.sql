-- name: SaveVideo :exec
-- Add a video to the user's library (idempotent).
INSERT INTO saved_videos (user_id, video_id)
VALUES ($1, $2)
ON CONFLICT (user_id, video_id) DO NOTHING;

-- name: UnsaveVideo :exec
DELETE FROM saved_videos
WHERE user_id = $1 AND video_id = $2;

-- name: ListSavedVideos :many
-- The user's saved videos, newest-saved first, with the same discovery-card data
-- as the main feed. Only public, published videos are returned.
SELECT v.id, v.channel_id, v.title, v.description, v.privacy, v.state,
       v.created_at, v.updated_at,
       COALESCE(vc.views, 0)::bigint AS views,
       EXISTS (
           SELECT 1 FROM video_files f
           WHERE f.video_id = v.id AND f.kind = 'thumbnail'
       ) AS has_thumbnail,
       c.handle AS channel_handle, c.display_name AS channel_display_name,
       au.display_name AS author_display_name,
       vm.duration_seconds, v.is_sensitive, v.sensitive_flags, v.sensitive_reason, COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at, v.short_code
FROM saved_videos s
JOIN videos v ON v.id = s.video_id
JOIN channels c ON c.id = v.channel_id
JOIN users au ON au.id = c.owner_id
LEFT JOIN video_view_counts vc ON vc.video_id = v.id
LEFT JOIN video_metadata vm ON vm.video_id = v.id
WHERE s.user_id = sqlc.arg('user_id')
  AND v.privacy = 'public' AND v.state = 'published'
  AND NOT EXISTS (SELECT 1 FROM users hu WHERE hu.id = c.owner_id AND NOT hu.is_active)
ORDER BY s.created_at DESC, v.id DESC
LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset');

-- name: CountSavedVideos :one
-- How many rows ListSavedVideos would return, ignoring pagination. The
-- public+published predicate must stay identical: a saved video since made
-- private is not listed and must not be counted.
SELECT count(*)::bigint
FROM saved_videos s
JOIN videos v ON v.id = s.video_id
JOIN channels c ON c.id = v.channel_id
WHERE s.user_id = sqlc.arg('user_id')
  AND v.privacy = 'public' AND v.state = 'published'
  AND NOT EXISTS (SELECT 1 FROM users hu WHERE hu.id = c.owner_id AND NOT hu.is_active);
