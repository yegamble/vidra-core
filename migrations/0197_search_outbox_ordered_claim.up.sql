-- 0197: keep the search outbox's "oldest first" contract across retries
-- (vidra-core#267).
--
-- The claim used to order only among rows that were DUE. A drain that failed
-- while vidra-search was unreachable rescheduled its rows (reconcile.begin /
-- page / end, say) 30 s out, and a video.upsert enqueued a moment later was due
-- at once -- so it was delivered FIRST. Any later event for a document
-- overtaking an earlier one leaves the index stale; against a search service
-- that still sweeps on reconcile.end, the overtaken end suppressed the fresh
-- video as reconcile_orphan for up to a day, with no error anywhere.
--
-- The claim is now head-of-line: it takes the leading run of due pending rows
-- in id order and stops at the first pending row that is NOT due and
-- holds_order. Two things make that work:
--
--   * holds_order says whether a backing-off row was ever RECEIVED. A transport
--     failure (or a live lease: the row is in flight) holds the queue, because
--     the receiver has applied nothing behind it. A row vidra-search rejected
--     INDIVIDUALLY does not: the receiver already applied the rest of that
--     batch, and a deterministic rejection (catalog_legacy_disabled, a payload
--     it cannot parse) would otherwise stall every event behind it until it
--     dead-lettered, hours later. Dead rows are not pending and never hold.
--   * search_outbox_pending_id_idx walks pending rows in id order, so the claim
--     reads O(batch) index entries instead of every pending row. The 0092
--     due index stays: a rolled-back binary still claims through it.
--
-- DEFAULT true is what a freshly enqueued row needs (nothing has received it).
-- Rows already retrying when this migration runs were failed by a binary that
-- did not record WHY; marking them non-holding keeps exactly the pre-0197
-- behaviour for them rather than letting a deterministic rejection already in
-- the queue stall everything behind it.
--
-- Rollback-safe: the previous binary never reads holds_order (its INSERT takes
-- the default, its claim ignores the column), so an app-only rollback simply
-- returns to due-only ordering.
ALTER TABLE search_outbox
    ADD COLUMN holds_order BOOLEAN NOT NULL DEFAULT true;

UPDATE search_outbox
SET holds_order = false
WHERE state = 'pending' AND attempts > 0;

CREATE INDEX search_outbox_pending_id_idx
    ON search_outbox (id)
    WHERE state = 'pending';
