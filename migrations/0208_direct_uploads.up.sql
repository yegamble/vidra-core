-- Empty bindings keep pre-existing sessions on their original chunk path.
-- The worker freezes S3's composite SHA-256 before completing the multipart
-- upload so a retry can verify an object whose completion reply was lost.
ALTER TABLE upload_sessions
    ADD COLUMN s3_upload_id text NOT NULL DEFAULT '',
    ADD COLUMN s3_checksum text NOT NULL DEFAULT '';
