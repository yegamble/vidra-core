-- An enroller's row would violate the old CHECK; it is only a heartbeat, so it
-- goes (a still-running enroller's next beat then fails and is logged).
DELETE FROM process_heartbeats WHERE role = 'ipfs-reference-enroll';
ALTER TABLE process_heartbeats DROP CONSTRAINT process_heartbeats_role_check;
ALTER TABLE process_heartbeats ADD CONSTRAINT process_heartbeats_role_check
    CHECK (role IN ('all', 'api', 'worker'));
