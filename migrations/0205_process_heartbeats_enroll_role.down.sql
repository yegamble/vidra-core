-- Locked first, so a live enroller cannot insert a row between the delete and
-- the old CHECK. An enroller's row would violate that CHECK; it is only a
-- heartbeat, so it goes (a still-running enroller's next beat fails and is
-- logged).
LOCK TABLE process_heartbeats IN SHARE ROW EXCLUSIVE MODE;
DELETE FROM process_heartbeats WHERE role = 'ipfs-reference-enroll';
ALTER TABLE process_heartbeats DROP CONSTRAINT process_heartbeats_role_check;
ALTER TABLE process_heartbeats ADD CONSTRAINT process_heartbeats_role_check
    CHECK (role IN ('all', 'api', 'worker'));
