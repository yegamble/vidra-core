-- name: CreateVideoFile :one
-- sha256 is the lowercase hex digest of the bytes just stored, computed in the
-- same pass that uploaded them. Empty when the write path could not produce one;
-- the backfill worker picks those rows up (see migration 0106).
INSERT INTO video_files (video_id, kind, storage_key, content_type, original_name, size_bytes, sha256)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING id, video_id, kind, storage_key, content_type, original_name, size_bytes, created_at, sha256;

-- name: ListVideoFiles :many
SELECT id, video_id, kind, storage_key, content_type, original_name, size_bytes, created_at, sha256
FROM video_files
WHERE video_id = $1
ORDER BY created_at;

-- name: GetVideoFileByKind :one
SELECT id, video_id, kind, storage_key, content_type, original_name, size_bytes, created_at, sha256
FROM video_files
WHERE video_id = $1 AND kind = $2
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: ListNewestThumbnailSHA256s :many
-- The digest of each given video's NEWEST poster row, in ONE round trip for a
-- whole page of cards (never one lookup per card). Newest by the order
-- GetVideoFileByKind uses, so a card names the very poster the thumbnail route
-- serves. A video with no poster row is simply absent from the result.
SELECT DISTINCT ON (video_id) video_id, sha256
FROM video_files
WHERE video_id = ANY(sqlc.arg(video_ids)::uuid[]) AND kind = 'thumbnail'
ORDER BY video_id, created_at DESC, id DESC;

-- name: ListUnhashedVideoFiles :many
-- The content-hash backfill's scan: the oldest rows still carrying the empty
-- (not-computed) state, in batches. Served by video_files_unhashed_idx. A plain
-- SELECT with no lease or claim is correct here because the worker driving it is
-- leader-gated, so exactly one instance is ever reading this.
SELECT id, storage_key
FROM video_files
WHERE sha256 = ''
ORDER BY created_at
LIMIT $1;

-- name: GetVideoFileSHA256ByStorageKey :one
-- The recorded digest of the file stored at an object key, for storage
-- migration's cross-check: a copy whose bytes hash to something other than what
-- the database says the source held is a corrupt SOURCE, and no amount of
-- re-copying fixes it. Keyed by storage_key (the same handle the migration
-- ledger uses) rather than by id, because the migration only ever knows the key.
-- LIMIT 1 keeps the query total; one file per stored key is the invariant.
SELECT sha256 FROM video_files WHERE storage_key = $1 LIMIT 1;

-- name: SetVideoFileSHA256 :exec
-- Records a computed digest (or the 'missing' sentinel). The still-empty guard
-- makes it a no-op against a row something else already hashed, so a backfill
-- racing a re-upload can never overwrite a fresher digest with a staler one.
UPDATE video_files SET sha256 = $2 WHERE id = $1 AND sha256 = '';

-- name: DeleteVideoFilesByVideoAndKind :exec
DELETE FROM video_files WHERE video_id = $1 AND kind = $2;

-- name: DeleteVideoFilesByVideoAndKindReturningSHA256 :many
-- The same delete, reporting the digest of every row it removed, so an in-place
-- replacement can name the bytes it displaced. A SELECT ahead of the delete
-- cannot: two concurrent replacements both read the same row. More than one row
-- is possible — nothing makes (video_id, kind) unique.
DELETE FROM video_files WHERE video_id = $1 AND kind = $2 RETURNING sha256;

-- name: DeleteOtherVideoFilesByKindReturningSHA256 :many
-- Every row of a kind OLDER than the one just written ((created_at, id) order,
-- the order GetVideoFileByKind uses to pick the newest), reporting each digest.
-- Concurrent replacements converge on the newest row and the versions of the
-- rows they remove are named for the edge purge. "Every row but mine" would let
-- two replacements each delete the other's row and leave none.
DELETE FROM video_files
WHERE video_id = $1 AND kind = $2
  AND (created_at, id) < (sqlc.arg(created_at)::timestamptz, sqlc.arg(file_id)::uuid)
RETURNING sha256;

-- name: SumUserStorageUsage :one
-- A user's storage usage: the total stored bytes of every video file
-- (originals, renditions, and thumbnails) across the videos owned via their
-- channels. Computed live — correctness over a denormalized counter.
SELECT COALESCE(SUM(vf.size_bytes), 0)::bigint AS used_bytes
FROM video_files vf
JOIN videos v ON v.id = vf.video_id
JOIN channels c ON c.id = v.channel_id
WHERE c.owner_id = $1;

-- name: SwapVideoOriginalIfOwner :one
-- Makes a stored replacement the video's original — in ONE statement, and only
-- while the video still belongs to owner_id (its owner when the replacement
-- began). The UPDATE takes the video row lock that accepting an ownership
-- change also takes, so a transfer either commits first (the owner check then
-- fails and nothing is swapped: pgx.ErrNoRows) or waits until the swap is done.
WITH owned AS (
    UPDATE videos v SET updated_at = now()
    FROM channels c
    WHERE v.id = sqlc.arg('video_id')
      AND c.id = v.channel_id
      AND c.owner_id = sqlc.arg('owner_id')
    RETURNING v.id
), dropped AS (
    DELETE FROM video_files vf
    USING owned
    WHERE vf.video_id = owned.id AND vf.kind = 'original'
)
INSERT INTO video_files (video_id, kind, storage_key, content_type, original_name, size_bytes, sha256)
SELECT owned.id, 'original', sqlc.arg('storage_key'), sqlc.arg('content_type'),
       sqlc.arg('original_name'), sqlc.arg('size_bytes'), sqlc.arg('sha256')
FROM owned
RETURNING id, video_id, kind, storage_key, content_type, original_name, size_bytes, created_at, sha256;

-- name: SumVideoStorageUsage :one
-- One video's share of SumUserStorageUsage: what moving it to another owner
-- adds to theirs (the quota check on accepting an ownership change, 0165).
SELECT COALESCE(SUM(size_bytes), 0)::bigint AS used_bytes
FROM video_files
WHERE video_id = $1;

-- name: SumAllStorageUsage :one
-- Instance-wide media storage: the total stored bytes of every video file
-- (originals, renditions, thumbnails) across all accounts — the "media stored"
-- figure on the admin overview. The instance-wide counterpart of
-- SumUserStorageUsage; computed live over the same authoritative column.
SELECT COALESCE(SUM(size_bytes), 0)::bigint AS used_bytes
FROM video_files;
