-- Roll back 0201. Nothing before 0201 reads video_public_since. Re-applying
-- 0201 afterwards treats every then-public video as having waited, so a
-- down/up cycle skips the hold-back for videos that went public in between.
DROP TRIGGER IF EXISTS video_public_since_track ON videos;
DROP FUNCTION IF EXISTS video_public_since_track();
DROP TABLE IF EXISTS video_public_since;
