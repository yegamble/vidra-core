-- Verified-IPFS reference ledger (migration 0200). The write queries are for
-- the enroller only; the origin and the API use the reads.
--
-- Every enroller ledger write (not the budget charge) is fenced (0206): it changes nothing unless
-- sqlc.arg(epoch) is still the stored enroller epoch, read FOR SHARE in the same
-- statement, so BumpReferenceEnrollEpoch waits for a write in flight and every
-- write after the bump by an older holder matches nothing. A zero-row result is
-- told apart from a fenced one with ReferenceEnrollEpochHeld afterwards: within
-- one schema lifetime the epoch only grows, so once it has moved on it never
-- matches again (a 0206 down/up restarts it at 0).

-- name: BumpReferenceEnrollEpoch :one
-- A new lock holder takes the next epoch before its first pass, run on the
-- lock's own session (leaderlock OnHeldSession): the row changes only while
-- THIS session holds the advisory lock (lock_class, lock_key), so a holder
-- whose session died cannot bump late over its successor. pgx.ErrNoRows when
-- the lock is not held here.
UPDATE ipfs_reference_enroll_epoch SET epoch = epoch + 1
WHERE id = 1 AND EXISTS (SELECT 1 FROM pg_catalog.pg_locks l WHERE l.locktype = 'advisory' AND l.granted
    AND l.pid = pg_backend_pid() AND l.classid = sqlc.arg(lock_class)::int4::oid
    AND l.objid = sqlc.arg(lock_key)::int4::oid AND l.objsubid = 2)
RETURNING epoch;

-- name: ReferenceEnrollEpochHeld :one
SELECT EXISTS (SELECT 1 FROM ipfs_reference_enroll_epoch
               WHERE id = 1 AND epoch = sqlc.arg(epoch)::bigint)::boolean AS held;

-- name: InsertReferencePin :one
-- Record a new (video, generation) enrolment with the add parameters it uses.
-- A finished row is re-armed to enrolling under the parameters given now: a
-- withdrawn row (its blocks are gone) or a failed row, which by CHECK never
-- holds a root. Re-arming deletes the pin's old object rows, which the origin
-- would otherwise approve again at once. A live row yields pgx.ErrNoRows.
WITH armed AS (
    INSERT INTO ipfs_reference_pins (video_id, master_key, chunker, chunk_size,
                                     cid_version, raw_leaves, wrap_with_directory)
    SELECT sqlc.arg(video_id)::uuid, sqlc.arg(master_key)::text, sqlc.arg(chunker)::text,
           sqlc.arg(chunk_size)::integer, sqlc.arg(cid_version)::smallint,
           sqlc.arg(raw_leaves)::boolean, sqlc.arg(wrap_with_directory)::boolean
    WHERE EXISTS (SELECT 1 FROM ipfs_reference_enroll_epoch f
                  WHERE f.id = 1 AND f.epoch = sqlc.arg(epoch)::bigint FOR SHARE)
    ON CONFLICT (video_id, master_key) DO UPDATE
    SET state = 'enrolling', root_cid = NULL, chunker = EXCLUDED.chunker,
        chunk_size = EXCLUDED.chunk_size, cid_version = EXCLUDED.cid_version,
        raw_leaves = EXCLUDED.raw_leaves, wrap_with_directory = EXCLUDED.wrap_with_directory,
        bytes = 0, objects = 0, last_error_code = '', enrolled_at = NULL,
        withdrawal_started_at = NULL, withdrawn_at = NULL, updated_at = now()
    WHERE ipfs_reference_pins.state = 'withdrawn'
       OR (ipfs_reference_pins.state = 'failed' AND ipfs_reference_pins.root_cid IS NULL)
    RETURNING *
), purged AS (
    DELETE FROM ipfs_reference_objects WHERE pin_id IN (SELECT id FROM armed)
)
SELECT * FROM armed;

-- name: InsertReferenceObject :execrows
-- Record one object of a pin. Re-recording the same oid for the same pin
-- refreshes it; an oid owned by another pin is not taken over (0 rows). A
-- re-record without a hash keeps the one already recorded (0202: the hash is
-- optional), so the origin's whole-object check is never silently dropped.
INSERT INTO ipfs_reference_objects (oid, pin_id, rel_path, object_key, size, sha256)
SELECT sqlc.arg(oid)::text, sqlc.arg(pin_id)::bigint, sqlc.arg(rel_path)::text,
       sqlc.arg(object_key)::text, sqlc.arg(size)::bigint, sqlc.narg(sha256)::text
WHERE EXISTS (SELECT 1 FROM ipfs_reference_enroll_epoch f
              WHERE f.id = 1 AND f.epoch = sqlc.arg(epoch)::bigint FOR SHARE)
ON CONFLICT (oid) DO UPDATE
SET rel_path = EXCLUDED.rel_path, object_key = EXCLUDED.object_key,
    size = EXCLUDED.size, sha256 = COALESCE(EXCLUDED.sha256, ipfs_reference_objects.sha256)
WHERE ipfs_reference_objects.pin_id = EXCLUDED.pin_id;

-- name: RecordReferencePinRoot :execrows
-- Called after the add and BEFORE the pin call, so a crash between pinning and
-- MarkReferencePinPinned leaves a row that names its root: the sweep finds it
-- with ListEnrollingReferencePinsWithRoot. Written once.
UPDATE ipfs_reference_pins SET root_cid = sqlc.arg(root_cid)::text, updated_at = now()
WHERE ipfs_reference_pins.id = sqlc.arg(id) AND state = 'enrolling' AND root_cid IS NULL
  AND EXISTS (SELECT 1 FROM ipfs_reference_enroll_epoch f
              WHERE f.id = 1 AND f.epoch = sqlc.arg(epoch)::bigint FOR SHARE);

-- name: MarkReferencePinPinned :execrows
-- Only the root recorded before the pin call can be marked pinned.
UPDATE ipfs_reference_pins
SET state = 'pinned', bytes = sqlc.arg(bytes)::bigint, objects = sqlc.arg(objects)::integer,
    last_error_code = '', enrolled_at = now(), updated_at = now()
WHERE ipfs_reference_pins.id = sqlc.arg(id) AND state = 'enrolling' AND root_cid = sqlc.arg(root_cid)::text
  AND EXISTS (SELECT 1 FROM ipfs_reference_enroll_epoch f
              WHERE f.id = 1 AND f.epoch = sqlc.arg(epoch)::bigint FOR SHARE);

-- name: SetReferencePinState :execrows
-- Compare-and-set over the legal transitions only (enrolment is
-- InsertReferencePin, pinning MarkReferencePinPinned):
--   enrolling (no root)  -> failed       nothing can be on the node under a root
--   enrolling (has root) -> withdrawing  the root may be pinned (crash after the
--                                        pin call), so it is removed, never failed
--   pinned               -> withdrawing
--   withdrawing          -> withdrawing  a failed removal: record the error, retry
--   withdrawing          -> withdrawn    blocks removed
-- A writer whose view of the row is stale moves nothing.
UPDATE ipfs_reference_pins
SET state = sqlc.arg(to_state)::text,
    last_error_code = sqlc.arg(error_code)::text,
    withdrawal_started_at = CASE WHEN sqlc.arg(to_state)::text = 'withdrawing'
                                 THEN COALESCE(withdrawal_started_at, now())
                                 ELSE withdrawal_started_at END,
    withdrawn_at = CASE WHEN sqlc.arg(to_state)::text = 'withdrawn' THEN now() ELSE withdrawn_at END,
    updated_at = now()
WHERE ipfs_reference_pins.id = sqlc.arg(id) AND state = sqlc.arg(from_state)::text
  AND ((state = 'enrolling' AND root_cid IS NULL AND sqlc.arg(to_state)::text = 'failed')
    OR (state = 'enrolling' AND root_cid IS NOT NULL AND sqlc.arg(to_state)::text = 'withdrawing')
    OR (state IN ('pinned', 'withdrawing') AND sqlc.arg(to_state)::text = 'withdrawing')
    OR (state = 'withdrawing' AND sqlc.arg(to_state)::text = 'withdrawn'))
  AND EXISTS (SELECT 1 FROM ipfs_reference_enroll_epoch f
              WHERE f.id = 1 AND f.epoch = sqlc.arg(epoch)::bigint FOR SHARE);

-- name: ListEnrollingReferencePinsWithRoot :many
-- Enrolments that named a root but never reached pinned. The sweep runs under
-- the single-enroller lock, never beside a pass, so each is the leftover of an
-- interrupted one: it withdraws every such row, in the view or not.
SELECT * FROM ipfs_reference_pins
WHERE state = 'enrolling' AND root_cid IS NOT NULL
ORDER BY updated_at, id
LIMIT sqlc.arg(lim)::integer;

-- name: AddReferenceBudgetBytes :one
-- Add to today's (UTC) counter for one consumer and return the new total.
-- Not fenced: the bytes were already read, and refusing the charge would
-- undercount the daily cap on every failover.
INSERT INTO ipfs_reference_budget_days (day, consumer, bytes)
VALUES ((now() AT TIME ZONE 'UTC')::date, sqlc.arg(consumer)::text, sqlc.arg(bytes)::bigint)
ON CONFLICT (day, consumer) DO UPDATE
SET bytes = ipfs_reference_budget_days.bytes + EXCLUDED.bytes, updated_at = now()
RETURNING bytes;

-- name: AddReferenceOriginBudgetBytes :one
-- The origin's counter write (0204): its own consumers only, a delta >= 0. The
-- origin's role may run this function but not write the table.
SELECT public.ipfs_reference_origin_add_budget_bytes(sqlc.arg(consumer)::text, sqlc.arg(bytes)::bigint)::bigint AS bytes;

-- name: ReferenceBudgetToday :many
SELECT consumer, bytes FROM ipfs_reference_budget_days
WHERE day = (now() AT TIME ZONE 'UTC')::date
ORDER BY consumer;

-- name: CountReferencePinsByState :many
-- The admin status page's ledger summary: one row per state present, failed
-- rows split by whether last_error_code is a permanent refusal. Counts only,
-- so the page never carries a video id, root or error code.
SELECT state,
       (state = 'failed' AND last_error_code = ANY(sqlc.arg(permanent_codes)::text[]))::boolean AS permanent,
       count(*)::bigint AS pins
FROM ipfs_reference_pins
GROUP BY 1, 2
ORDER BY 1, 2;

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

-- name: ListReferenceEnrolmentCandidates :many
-- What the enroller may add next (owner ruling 2026-12-05, "Hold-back, no
-- opt-out"): a (video, generation) in the 0194 eligibility view that has been
-- public and published for holdback_days (0201's video_public_since), has no OPEN
-- report naming the video, and has no ledger row except a withdrawn one or a
-- failed one past its retry delay: retry_permanent_after_seconds when its
-- last_error_code is one of permanent_codes (a refusal that cannot heal until
-- the video changes), retry_failed_after_seconds otherwise. The enroller owns
-- both delays and the code list, and enforces their floors.
-- The gate (view, clock, hold-back, open report) is repeated verbatim in
-- ReferenceEnrolmentGate; a store test keeps the two in agreement.
-- holdback_days is the raw admin setting: a negative value means no wait, and
-- it is capped at 100 years so a forced huge value holds back instead of
-- overflowing the timestamp. Untried before retried, then oldest clock first, so a capped day enrols the
-- longest-waiting videos.
-- Caller's contract:
--   (a) every offered candidate must end in a ledger row (enrolling, then
--       pinned or failed); a candidate left without one is offered first again
--       forever and starves the rest of the list;
--   (b) a failed row is offered again only after the retry delay, and only
--       through this query, so a retry passes the same hold-back and report
--       gate as a first enrolment; the enroller retries it through
--       InsertReferencePin's re-arm;
--   (c) a withdrawn row is offered again with the video's original clock: a
--       moderation-driven withdrawal that does not change privacy/state does
--       not restart it. Whether it should is an open owner question.
--   (d) a withdrawn row whose last_error_code is one of self_withdrawn_codes
--       (the enroller withdrew it for a cause of its own: a failed pin, an
--       interrupted pass, a heal, or a removal that failed on the way) is a
--       failed row in all but name: it waits retry_failed_after_seconds and
--       sorts with the retried rows, so a cause the enroller made cannot
--       re-read a tree at once, ahead of untried videos. A row withdrawn
--       because the video left the view is offered as before.
SELECT e.video_id, e.master_key, s.public_since
FROM ipfs_public_reference_videos e
JOIN video_public_since s ON s.video_id = e.video_id
WHERE s.public_since <= now() - make_interval(
        days => LEAST(GREATEST(sqlc.arg(holdback_days)::bigint, 0), 36500)::integer)
  AND NOT EXISTS (SELECT 1 FROM reports r WHERE r.video_id = e.video_id AND r.status = 'open')
  AND NOT EXISTS (SELECT 1 FROM ipfs_reference_pins p
                  WHERE p.video_id = e.video_id AND p.master_key = e.master_key
                    AND (p.state <> 'withdrawn' OR p.last_error_code = ANY(sqlc.arg(self_withdrawn_codes)::text[]))
                    AND NOT (p.state IN ('failed', 'withdrawn') AND p.updated_at <= now() - make_interval(
                        secs => LEAST(GREATEST(CASE WHEN p.last_error_code = ANY(sqlc.arg(permanent_codes)::text[])
                                                    THEN sqlc.arg(retry_permanent_after_seconds)::bigint
                                                    ELSE sqlc.arg(retry_failed_after_seconds)::bigint END, 0),
                                      3153600000)::double precision)))
-- Never-attempted (and view-withdrawn) candidates come before retried failed
-- and self-withdrawn rows: a failure that keeps re-reading a large tree must
-- not spend the day's budget ahead of videos that have not been tried yet.
ORDER BY EXISTS (SELECT 1 FROM ipfs_reference_pins p
                 WHERE p.video_id = e.video_id AND p.master_key = e.master_key
                   AND (p.state = 'failed' OR (p.state = 'withdrawn'
                        AND p.last_error_code = ANY(sqlc.arg(self_withdrawn_codes)::text[])))),
         s.public_since, e.video_id
LIMIT sqlc.arg(lim)::integer;

-- name: ReferenceEnrolmentGate :one
-- The candidates gate for one (video, generation), without the ledger
-- anti-join: still in the 0194 view, public and published for holdback_days on
-- the current clock, and no OPEN report. The enroller asks it last, after the
-- add and before pinning, so a report opened or a clock restarted during a long
-- add stops the pin. Keep the WHERE clause identical to
-- ListReferenceEnrolmentCandidates'.
SELECT EXISTS (
    SELECT 1
    FROM ipfs_public_reference_videos e
    JOIN video_public_since s ON s.video_id = e.video_id
    WHERE e.video_id = sqlc.arg(video_id)::uuid AND e.master_key = sqlc.arg(master_key)::text
      AND s.public_since <= now() - make_interval(
            days => LEAST(GREATEST(sqlc.arg(holdback_days)::bigint, 0), 36500)::integer)
      AND NOT EXISTS (SELECT 1 FROM reports r WHERE r.video_id = e.video_id AND r.status = 'open')
)::boolean AS eligible;

-- name: ReferenceMasterKeyLiveElsewhere :one
-- Whether another video's live pin (enrolling, pinned or withdrawing: its
-- blocks may be on the node) already uses master_key. The enroller refuses to
-- enrol a second video over the same stored tree: an imported master can sit in
-- a directory two videos share, and one video's withdrawal would then remove
-- blocks the other still plays from.
SELECT EXISTS (SELECT 1 FROM ipfs_reference_pins
               WHERE master_key = sqlc.arg(master_key)::text AND video_id <> sqlc.arg(video_id)::uuid
                 AND state IN ('enrolling', 'pinned', 'withdrawing'))::boolean AS in_use;

-- name: ListReferencePinsLeavingGate :many
-- Pinned rows the withdrawal sweep must take: the (video, generation) has left
-- the 0194 eligibility view (private, unpublished, blocked, owner banned or
-- gone, the video deleted, a new generation, ...). Moderator actions reach the
-- view. The rest of the candidates gate is left out on purpose:
--   - hold-back: a pinned video already waited, and an admin raising K must
--     not withdraw what is already enrolled;
--   - open reports: any user, or a federated Flag activity, can file one, so a
--     report trigger would let anyone force a withdrawal and a full re-read
--     against the daily budget, while a pinned video exposes nothing the public
--     HLS path does not already serve (swarm and routing are off). Whether a
--     post-enrolment report should withdraw is an open owner question, to be
--     raised again before swarm announcement is ever enabled.
SELECT p.* FROM ipfs_reference_pins p
WHERE p.state = 'pinned'
  AND NOT EXISTS (SELECT 1 FROM ipfs_public_reference_videos e
                  WHERE e.video_id = p.video_id AND e.master_key = p.master_key)
ORDER BY p.updated_at, p.id
LIMIT sqlc.arg(lim)::integer;

-- name: ListHeldReferencePinsByRoot :many
-- Pinned or withdrawing rows (their blocks may be on the node) whose root is
-- root_cid. Two videos with byte-identical trees have the same root, and the
-- node holds one pin for it; a block the node refuses to remove reports the
-- root it is "pinned via". enrolling rows are left out: a rooted one is a
-- leftover of an interrupted pass, and the sweep moves up to a batch of them
-- to withdrawing before it removes anything, so they join the group then.
SELECT * FROM ipfs_reference_pins
WHERE root_cid = sqlc.arg(root_cid)::text AND state IN ('pinned', 'withdrawing')
ORDER BY id;
