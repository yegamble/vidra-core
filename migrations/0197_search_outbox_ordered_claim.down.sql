-- 0197 down: return to due-only claim ordering. Dropping the column loses only
-- the transport-vs-rejection distinction, which the pre-0197 claim never read.
DROP INDEX IF EXISTS search_outbox_pending_id_idx;
ALTER TABLE search_outbox DROP COLUMN IF EXISTS holds_order;
