-- Roll back 0200. Nothing before 0200 reads these tables. Dropping them loses
-- the record of which roots the reference node holds: withdraw every pinned
-- video first (or wipe the node's repo) before running this.
DROP TABLE ipfs_reference_budget_days;
DROP TABLE ipfs_reference_objects;
DROP TABLE ipfs_reference_pins;
