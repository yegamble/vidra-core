-- Verified-IPFS reference ledger (migration 0200). The write queries are for
-- the enroller only; the origin and the API use the reads.

-- name: InsertReferencePin :one
-- Record a new (video, generation) enrolment with the add parameters it uses.
-- A finished row (withdrawn / failed) is re-armed to enrolling under the
-- parameters given now; a live row is left alone and yields pgx.ErrNoRows.
INSERT INTO ipfs_reference_pins (video_id, master_key, chunker, chunk_size,
                                 cid_version, raw_leaves, wrap_with_directory)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (video_id, master_key) DO UPDATE
SET state = 'enrolling', root_cid = NULL, chunker = EXCLUDED.chunker,
    chunk_size = EXCLUDED.chunk_size, cid_version = EXCLUDED.cid_version,
    raw_leaves = EXCLUDED.raw_leaves, wrap_with_directory = EXCLUDED.wrap_with_directory,
    bytes = 0, objects = 0, last_error_code = '', enrolled_at = NULL,
    withdrawal_started_at = NULL, withdrawn_at = NULL, updated_at = now()
WHERE ipfs_reference_pins.state IN ('withdrawn', 'failed')
RETURNING *;

-- name: InsertReferenceObject :execrows
-- Record one object of a pin. Re-recording the same oid for the same pin
-- refreshes it; an oid owned by another pin is not taken over (0 rows).
INSERT INTO ipfs_reference_objects (oid, pin_id, rel_path, object_key, size, sha256)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (oid) DO UPDATE
SET rel_path = EXCLUDED.rel_path, object_key = EXCLUDED.object_key,
    size = EXCLUDED.size, sha256 = EXCLUDED.sha256
WHERE ipfs_reference_objects.pin_id = EXCLUDED.pin_id;

-- name: MarkReferencePinPinned :execrows
UPDATE ipfs_reference_pins
SET state = 'pinned', root_cid = sqlc.arg(root_cid)::text, bytes = sqlc.arg(bytes)::bigint,
    objects = sqlc.arg(objects)::integer, last_error_code = '', enrolled_at = now(), updated_at = now()
WHERE id = sqlc.arg(id) AND state = 'enrolling';

-- name: SetReferencePinState :execrows
-- Compare-and-set transition to withdrawing, withdrawn or failed (enrolment
-- uses InsertReferencePin, pinning MarkReferencePinPinned). A writer whose view
-- of the row is stale moves nothing.
UPDATE ipfs_reference_pins
SET state = sqlc.arg(to_state)::text,
    last_error_code = sqlc.arg(error_code)::text,
    withdrawal_started_at = CASE WHEN sqlc.arg(to_state)::text IN ('withdrawing', 'withdrawn')
                                 THEN COALESCE(withdrawal_started_at, now())
                                 ELSE withdrawal_started_at END,
    withdrawn_at = CASE WHEN sqlc.arg(to_state)::text = 'withdrawn' THEN now() ELSE withdrawn_at END,
    updated_at = now()
WHERE id = sqlc.arg(id) AND state = sqlc.arg(from_state)::text
  AND sqlc.arg(to_state)::text IN ('withdrawing', 'withdrawn', 'failed');

-- name: AddReferenceBudgetBytes :one
-- Add to today's (UTC) counter for one consumer and return the new total.
INSERT INTO ipfs_reference_budget_days (day, consumer, bytes)
VALUES ((now() AT TIME ZONE 'UTC')::date, sqlc.arg(consumer)::text, sqlc.arg(bytes)::bigint)
ON CONFLICT (day, consumer) DO UPDATE
SET bytes = ipfs_reference_budget_days.bytes + EXCLUDED.bytes, updated_at = now()
RETURNING bytes;

-- name: ReferenceBudgetToday :many
SELECT consumer, bytes FROM ipfs_reference_budget_days
WHERE day = (now() AT TIME ZONE 'UTC')::date
ORDER BY consumer;

-- name: ReferenceObjectApproval :one
-- The origin's per-read gate: an object is served only while its pin is live
-- (enrolling or pinned) AND its video/generation is still in the 0194
-- eligibility view, so leaving the view revokes reads before any sweep runs.
SELECT o.oid, o.object_key, o.size, o.sha256, p.id AS pin_id, p.video_id, p.state
FROM ipfs_reference_objects o
JOIN ipfs_reference_pins p ON p.id = o.pin_id
JOIN ipfs_public_reference_videos v ON v.video_id = p.video_id AND v.master_key = p.master_key
WHERE o.oid = $1 AND p.state IN ('enrolling', 'pinned');

-- name: PinnedReferenceForVideo :one
-- What the API may offer a browser: a pinned root whose video is still eligible.
-- The caller compares the recorded parameters with the frozen ones.
SELECT p.* FROM ipfs_reference_pins p
JOIN ipfs_public_reference_videos v ON v.video_id = p.video_id AND v.master_key = p.master_key
WHERE p.video_id = $1 AND p.master_key = $2 AND p.state = 'pinned';

-- name: ListReferencePinsByState :many
SELECT * FROM ipfs_reference_pins
WHERE state = sqlc.arg(state)::text
ORDER BY updated_at, id
LIMIT sqlc.arg(lim)::integer;
