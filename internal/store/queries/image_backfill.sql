-- Queries for the one-time `normalize-images` operator backfill
-- (internal/imagebackfill). Listing is keyset-paged so a resumed or repeated run
-- never holds a library-sized result set; every Swap is an optimistic
-- compare-and-swap on the values the run LISTED, so an image a user replaced
-- while the backfill was working is never overwritten with a re-encode of the
-- image it replaced (0 rows affected = "the row moved on, leave it").

-- name: ListUserImagesForBackfill :many
SELECT user_id, kind, storage_key, content_type, size_bytes
FROM user_images
WHERE (user_id, kind) > (sqlc.arg(after_user_id)::uuid, sqlc.arg(after_kind)::text)
ORDER BY user_id, kind
LIMIT sqlc.arg(page_size);

-- name: ListChannelImagesForBackfill :many
SELECT channel_id, kind, storage_key, content_type, size_bytes
FROM channel_images
WHERE (channel_id, kind) > (sqlc.arg(after_channel_id)::uuid, sqlc.arg(after_kind)::text)
ORDER BY channel_id, kind
LIMIT sqlc.arg(page_size);

-- name: ListPosterRowsForBackfill :many
SELECT id, video_id, storage_key, content_type, size_bytes, sha256
FROM video_files
WHERE kind = 'thumbnail' AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(page_size);

-- name: GetPosterRowForBackfill :one
SELECT id, video_id, storage_key, content_type, size_bytes, sha256
FROM video_files
WHERE id = $1 AND kind = 'thumbnail';

-- name: ListPlaylistCoversForBackfill :many
SELECT id, thumbnail_ext
FROM playlists
WHERE thumbnail_ext IS NOT NULL AND thumbnail_ext <> '' AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(page_size);

-- name: GetPlaylistCoverExtForBackfill :one
SELECT thumbnail_ext FROM playlists WHERE id = $1;

-- name: SwapUserImageForBackfill :execrows
-- updated_at advances: it is the version clients read an avatar's freshness from.
UPDATE user_images
SET storage_key = sqlc.arg(new_storage_key), content_type = sqlc.arg(new_content_type),
    size_bytes = sqlc.arg(new_size_bytes), updated_at = now()
WHERE user_id = sqlc.arg(user_id) AND kind = sqlc.arg(kind)
  AND storage_key = sqlc.arg(old_storage_key) AND size_bytes = sqlc.arg(old_size_bytes);

-- name: SwapChannelImageForBackfill :execrows
UPDATE channel_images
SET storage_key = sqlc.arg(new_storage_key), content_type = sqlc.arg(new_content_type),
    size_bytes = sqlc.arg(new_size_bytes), updated_at = now()
WHERE channel_id = sqlc.arg(channel_id) AND kind = sqlc.arg(kind)
  AND storage_key = sqlc.arg(old_storage_key) AND size_bytes = sqlc.arg(old_size_bytes);

-- name: SwapInstanceImageForBackfill :execrows
UPDATE instance_images
SET storage_key = sqlc.arg(new_storage_key), content_type = sqlc.arg(new_content_type),
    size_bytes = sqlc.arg(new_size_bytes), updated_at = now()
WHERE kind = sqlc.arg(kind)
  AND storage_key = sqlc.arg(old_storage_key) AND size_bytes = sqlc.arg(old_size_bytes);

-- name: SwapPosterRowForBackfill :execrows
-- sha256 is the poster's cache version (?v=): a new digest is what makes shared
-- caches ask again. The key never changes (media.VideoThumbnailKey is always .jpg).
UPDATE video_files
SET content_type = sqlc.arg(new_content_type), size_bytes = sqlc.arg(new_size_bytes),
    sha256 = sqlc.arg(new_sha256)
WHERE id = sqlc.arg(id) AND kind = 'thumbnail'
  AND storage_key = sqlc.arg(storage_key) AND size_bytes = sqlc.arg(old_size_bytes)
  AND sha256 = sqlc.arg(old_sha256);

-- name: SwapPlaylistCoverExtForBackfill :execrows
-- updated_at is deliberately NOT advanced: it orders playlist lists, and a
-- backfill over every playlist must not reshuffle them.
UPDATE playlists SET thumbnail_ext = sqlc.arg(new_ext)
WHERE id = sqlc.arg(id) AND thumbnail_ext = sqlc.arg(old_ext);
