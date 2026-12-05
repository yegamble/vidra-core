-- 0199: QoE delivery source 'ipfs-verified'.
--
-- Verified IPFS playback is served same-origin under /ipfs/, so without its own
-- source it classifies as 'api-proxy' and its first-frame time is folded into
-- the proxy's — the comparison the owner needs before making it the default
-- cannot be made. internal/qoe/classify.go derives the new value; nothing else
-- changes.
--
-- Only the CHECK widens (same drop/add pattern as 0160; the inline column check
-- 0109 wrote is auto-named qoe_events_delivery_source_check). qoe_rollups has no
-- CHECK on delivery_source, so it needs nothing.
--
-- Rollback: a binary from before 0199 never writes the new value and reads
-- delivery_source as plain text, so it runs unchanged against this schema. The
-- down migration remaps existing rows rather than failing on them.
ALTER TABLE qoe_events DROP CONSTRAINT qoe_events_delivery_source_check;
ALTER TABLE qoe_events ADD CONSTRAINT qoe_events_delivery_source_check
    CHECK (delivery_source IN ('api-proxy', 'presigned', 'cdn', 'ipfs-gateway',
                               'ipfs-verified', 'origin-live', 'other'));
