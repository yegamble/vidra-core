-- The ipfs-reference-enroll subcommand heartbeats like the api and worker, so
-- the admin status page shows it and reports it stale when it dies. Only the
-- role CHECK changes.
ALTER TABLE process_heartbeats DROP CONSTRAINT process_heartbeats_role_check;
ALTER TABLE process_heartbeats ADD CONSTRAINT process_heartbeats_role_check
    CHECK (role IN ('all', 'api', 'worker', 'ipfs-reference-enroll'));
