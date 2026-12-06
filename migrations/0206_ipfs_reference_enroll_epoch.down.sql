-- Dropping the token unfences the ledger writes; the previous release never
-- reads it.
DROP TABLE IF EXISTS ipfs_reference_enroll_epoch;
