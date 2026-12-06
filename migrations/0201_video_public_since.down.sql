-- Roll back 0201. Nothing before 0201 reads video_public_since. Every clock
-- is lost: re-applying 0201 treats then-public videos as having waited only
-- if the ipfs_reference_pins ledger is empty (enrolment never ran); otherwise
-- their clocks restart at the re-up.
DROP TRIGGER IF EXISTS video_public_since_track ON videos;
DROP FUNCTION IF EXISTS video_public_since_track();
DROP TABLE IF EXISTS video_public_since;
