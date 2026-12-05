-- Roll back 0199_qoe_source_ipfs_verified. Raw rows already at 'ipfs-verified'
-- become 'api-proxy' — exactly what a pre-0199 classifier records for the same
-- same-origin URL — before the narrower CHECK is restored (it would reject any
-- row still at the new value, and the down migration must not fail on them).
--
-- qoe_rollups is left alone: it has no CHECK, its primary key would collide with
-- the api-proxy rows of the same hour, and a pre-0199 binary reads the column as
-- plain text. Those rollup rows age out under the normal retention prune.
UPDATE qoe_events SET delivery_source = 'api-proxy' WHERE delivery_source = 'ipfs-verified';

ALTER TABLE qoe_events DROP CONSTRAINT qoe_events_delivery_source_check;
ALTER TABLE qoe_events ADD CONSTRAINT qoe_events_delivery_source_check
    CHECK (delivery_source IN ('api-proxy', 'presigned', 'cdn',
                               'ipfs-gateway', 'origin-live', 'other'));
