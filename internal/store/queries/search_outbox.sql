-- Durable outbound queue + search-document sources for the vidra-search
-- integration (migration 0092, search-service W4). Mirrors the federation
-- delivery queue's claim/reschedule/dead-letter shape.

-- name: EnqueueSearchEvent :exec
-- Best-effort append of one event to the search outbox (single INSERT). The
-- caller logs + metrics on failure and NEVER fails the request path — a search
-- event is non-authoritative and the reconcile sweep is the backstop.
INSERT INTO search_outbox (event_type, payload)
VALUES ($1, $2);

-- name: ClaimDueSearchEvents :many
-- LEASES the leading run of due pending events, oldest first, building the
-- batched /internal/v1/events envelope.
--
-- HEAD-OF-LINE (migration 0197, vidra-core#267). The "oldest first" contract is
-- real: these rows carry ordered side effects (an index mutation applied out of
-- order leaves the index stale), and it has to survive the RETRY path, not just
-- the first attempt. Ordering only among DUE rows did not: a drain that failed
-- rescheduled reconcile.begin/page/end 30 s out, a video.upsert enqueued a
-- moment later was due at once, and it was delivered first. So the claim walks
-- pending rows in id order and stops at the first one that is not due and
-- holds_order -- a row that was never received (a transport failure, or a live
-- lease: another drainer has it in flight). Everything behind it waits, which
-- is exactly the order the rows were enqueued in. A row the receiver REJECTED
-- individually is rescheduled with holds_order = false and stepped over (the
-- receiver already applied the rest of its batch; see 0197), and a dead row is
-- not pending at all, so neither can stall the queue.
--
-- The lease is next_attempt_at pushed forward (and holds_order set: the row is
-- now in flight), so a crashed worker's rows become due again by themselves.
--
-- CONCURRENCY. `head` takes plain FOR UPDATE, not SKIP LOCKED: skipping a
-- locked row would step over a possible head of line. A claimer that collides
-- with another's rows waits, re-evaluates each against the version the other
-- committed, finds it leased (not due, holds_order) and stops there -- so
-- claims stay disjoint AND a second claimer cannot take the rows after an
-- in-flight batch. What row locks cannot cover is a row this statement's
-- snapshot FILTERS OUT without ever locking it (a rejected row that another
-- drainer has just re-leased reads here as not-due, not-holding), so
-- production claims through store.SearchOutboxRepo, which serialises every
-- claim behind one transaction advisory lock and so gives each a snapshot
-- that already contains the previous claimer's leases.
--
-- UPDATE ... RETURNING does not preserve the subquery's order, hence the outer
-- ORDER BY.
WITH head AS (
    SELECT o.id, o.next_attempt_at <= now() AS due
    FROM search_outbox o
    WHERE o.state = 'pending'
      AND (o.holds_order OR o.next_attempt_at <= now())
    ORDER BY o.id
    LIMIT sqlc.arg(batch_size)
    FOR UPDATE
), prefix AS (
    SELECT h.id FROM head h
    WHERE h.due
      AND NOT EXISTS (SELECT 1 FROM head b WHERE NOT b.due AND b.id < h.id)
), claimed AS (
    UPDATE search_outbox
    SET next_attempt_at = now() + (sqlc.arg(lease_seconds)::int * interval '1 second'),
        holds_order = true
    WHERE id IN (SELECT id FROM prefix)
      AND state = 'pending'
      AND next_attempt_at <= now()
    RETURNING id, event_id, event_type, payload, attempts, created_at
)
SELECT id, event_id, event_type, payload, attempts, created_at
FROM claimed
ORDER BY id;

-- name: MarkSearchEventDelivered :exec
UPDATE search_outbox SET state = 'delivered' WHERE id = $1;

-- name: RescheduleSearchEvent :exec
-- holds_order: true when the receiver never got the row (transport failure) --
-- everything behind it waits; false when the receiver rejected it individually
-- -- it retries on its own backoff without holding the queue. See 0197.
UPDATE search_outbox
SET attempts = attempts + 1, next_attempt_at = $2, last_error = $3, holds_order = $4
WHERE id = $1;

-- name: SearchOutboxHead :many
-- The lowest-id pending row plus the pending count, for the drainer's "queue is
-- held" log when a claim comes back empty. Zero or one row; rides
-- search_outbox_pending_id_idx.
SELECT o.id, o.event_type, o.attempts, o.next_attempt_at, o.holds_order,
       (SELECT count(*) FROM search_outbox p WHERE p.state = 'pending')::bigint AS pending
FROM search_outbox o
WHERE o.state = 'pending'
ORDER BY o.id
LIMIT 1;

-- name: ReleaseSearchEvents :exec
-- Hands back the lease on claimed rows that were never SENT, because an earlier
-- request in the same drain failed and sending them would deliver them ahead of
-- the rows now backing off. They become due at once but stay behind those rows
-- (head-of-line), so they go out right after them instead of waiting out the
-- whole lease. Not an attempt: attempts and last_error are untouched.
UPDATE search_outbox
SET next_attempt_at = now()
WHERE id = ANY(sqlc.arg(ids)::bigint[]) AND state = 'pending';

-- name: DeadLetterSearchEvent :exec
UPDATE search_outbox
SET state = 'dead', attempts = attempts + 1, last_error = $2
WHERE id = $1;

-- name: SearchOutboxDepth :many
-- Queue-depth gauge source (vidra_queue_depth{queue="search_outbox",state=...}).
SELECT state, count(*)::bigint AS depth
FROM search_outbox
GROUP BY state;

-- name: GetVideoSearchDoc :one
-- Full search-document payload for one local video: the video, its owning
-- channel + account, aggregate view/like counts, duration, and tag set. Drives
-- the video.upsert event payload. Eligibility is DERIVED in the search service
-- from privacy+state+owner_unlisted, so those raw fields ride along.
SELECT v.id, v.channel_id, v.title, v.description, v.privacy, v.state,
       v.category, v.language, v.license, v.is_sensitive,
       v.created_at, v.updated_at, v.publish_at, v.peertube_published_at AS source_published,
       c.handle AS channel_handle, c.display_name AS channel_name,
       c.owner_id,
       au.display_name AS owner_display_name,
       au.unlisted AS owner_unlisted,
       vm.duration_seconds,
       COALESCE(vc.views, 0)::bigint AS views,
       (SELECT count(*) FROM video_ratings r WHERE r.video_id = v.id AND r.rating = 'like')::bigint AS likes,
       COALESCE(
           (SELECT array_agg(t.tag ORDER BY t.tag) FROM video_tags t WHERE t.video_id = v.id),
           '{}'
       )::text[] AS tags
FROM videos v
JOIN channels c ON c.id = v.channel_id
JOIN users au ON au.id = c.owner_id
LEFT JOIN video_metadata vm ON vm.video_id = v.id
LEFT JOIN video_view_counts vc ON vc.video_id = v.id
WHERE v.id = $1;

-- name: ListVideoSearchDocsPage :many
-- One keyset page of eligible (public, published, not blocked, owner not
-- unlisted) local video search docs for the reconcile sweep, ordered by id for
-- stable paging (id > after; pass the nil UUID for the first page). Same column
-- projection as GetVideoSearchDoc so both build the identical doc payload.
SELECT v.id, v.channel_id, v.title, v.description, v.privacy, v.state,
       v.category, v.language, v.license, v.is_sensitive,
       v.created_at, v.updated_at, v.publish_at, v.peertube_published_at AS source_published,
       c.handle AS channel_handle, c.display_name AS channel_name,
       c.owner_id,
       au.display_name AS owner_display_name,
       au.unlisted AS owner_unlisted,
       vm.duration_seconds,
       COALESCE(vc.views, 0)::bigint AS views,
       (SELECT count(*) FROM video_ratings r WHERE r.video_id = v.id AND r.rating = 'like')::bigint AS likes,
       COALESCE(
           (SELECT array_agg(t.tag ORDER BY t.tag) FROM video_tags t WHERE t.video_id = v.id),
           '{}'
       )::text[] AS tags
FROM videos v
JOIN channels c ON c.id = v.channel_id
JOIN users au ON au.id = c.owner_id
LEFT JOIN video_metadata vm ON vm.video_id = v.id
LEFT JOIN video_view_counts vc ON vc.video_id = v.id
WHERE v.privacy = 'public' AND v.state = 'published'
  AND NOT au.unlisted
  AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
  AND v.id > sqlc.arg('after')
ORDER BY v.id
LIMIT sqlc.arg('page_size');

-- name: PruneSearchOutbox :execrows
-- One batch of expired TERMINAL outbox rows, oldest first (migration 0122).
--
-- Called once per prunable state so 'delivered' and 'dead' can carry different
-- windows: a delivered row is finished work the search service already holds,
-- while a dead row is the only surviving evidence of WHY a delivery failed.
--
-- `state <> 'pending'` is a structural guard, not a redundancy. It is what makes
-- an undelivered row undeletable by this query no matter what a caller passes:
-- a pending row is an index mutation, or a privacy-critical user.history_deleted
-- purge, that has NOT happened yet, and deleting one loses it silently -- there
-- is no second copy and nothing would ever notice. The Go worker never asks for
-- 'pending'; this is what happens if some future caller does.
--
-- Batched like PruneQoEEvents, and ordered by (created_at, id) for the same
-- reason the due claim restates its order: an unbounded DELETE would hold locks
-- across the whole backlog while the drainer is trying to claim from the same
-- table. Unlike qoe_events the id here is a BIGSERIAL, so it agrees with
-- created_at rather than being random -- it is the tiebreaker, and the ordering
-- rides search_outbox_prune_idx either way.
DELETE FROM search_outbox
WHERE id IN (
    SELECT o.id FROM search_outbox o
    WHERE o.state = sqlc.arg('state')
      AND o.state <> 'pending'
      AND o.created_at < sqlc.arg('cutoff')
    ORDER BY o.created_at, o.id
    LIMIT sqlc.arg('batch_size')
);

-- name: PurgeUserSearchOutbox :execrows
-- Erase one user's own search data from core's PRIMARY database (migration 0123).
--
-- This is the local half of "Clear search history" and of an account deletion.
-- Both used to proxy to vidra-search and touch NOTHING here, while a server-side
-- search.submitted payload carries the raw query text next to the user_id -- so
-- the searches the modal called permanently removed survived in core.
--
-- Two rules make this correct, and both are structural (in the SQL, not in the
-- caller) for the same reason `state <> 'pending'` is structural in
-- PruneSearchOutbox: a caller cannot vary them, at any call site, ever.
--
--   1. `payload->>'user_id' = $1` is the WHOLE subject predicate. It matches only
--      rows whose payload names this user at the TOP LEVEL: the behavioural
--      events (search.submitted, the POST /search/events pass-through) and
--      video.watch_progress. It deliberately does NOT match video.upsert or
--      reconcile.page, which name an owner_id NESTED under "video" -- those are
--      the public catalogue, not the user's behaviour, and erasing a creator's
--      documents on "clear my search history" would silently deindex their
--      videos. It is an equality on the extracted text, never a substring match
--      on the serialized payload, for exactly that reason.
--
--   2. The user.suppress / user.history_deleted exclusion is the subtle one, and
--      it is not an optimisation. Those two rows are not data ABOUT the user;
--      they are the durable INSTRUCTION that performs the erasure downstream in
--      vidra-search, and they carry a top-level user_id exactly like the rows
--      being deleted. Purging them alongside would cancel the erasure it was
--      meant to complete -- and it would do so silently, because a pending
--      outbox row has no second copy and nothing downstream ever notices one
--      that vanished. This has to hold for an event queued moments ago by THIS
--      request AND for one an earlier clear left pending, so ordering the two
--      statements is not sufficient on its own; the exclusion is what makes it
--      safe.
--
-- Not batched, unlike PruneSearchOutbox. That query walks the whole table and
-- must bound its lock footprint; this one is bounded to a single user's own rows
-- via search_outbox_user_purge_idx and runs a handful of times a day. One
-- statement also makes an erasure atomic: a partially applied erasure that
-- reported success is worse than one that failed and can be retried.
--
-- The rows are locked in id ORDER first. The drainer's claim locks pending rows
-- in id order too (plain FOR UPDATE, since 0197), and a DELETE locks in
-- whatever order its plan visits rows -- so the two could invert lock order and
-- deadlock, and the loser could be a user's erasure request. Same order, no
-- cycle.
DELETE FROM search_outbox
WHERE id IN (
    SELECT o.id FROM search_outbox o
    WHERE o.payload->>'user_id' = sqlc.arg('user_id')::text
      AND o.event_type <> 'user.suppress'
      AND o.event_type <> 'user.history_deleted'
    ORDER BY o.id
    FOR UPDATE
);
