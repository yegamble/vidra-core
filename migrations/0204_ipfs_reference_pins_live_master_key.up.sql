-- 0204: index ReferenceMasterKeyLiveElsewhere's lookup.
--
-- The enroller asks, once per candidate, whether another video's live pin uses
-- a master key. ipfs_reference_pins is unique on (video_id, master_key), which
-- cannot serve a lookup by master_key alone, so without this the check scans the
-- whole ledger for every candidate. Partial over the live states the query
-- filters on, so finished rows (withdrawn, failed) do not grow it.
--
-- Rollback: an index only; a binary from before 0204 never notices it.
CREATE INDEX ipfs_reference_pins_live_master_key_idx ON ipfs_reference_pins (master_key)
    WHERE state IN ('enrolling', 'pinned', 'withdrawing');
