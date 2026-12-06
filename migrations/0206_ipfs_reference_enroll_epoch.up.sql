-- The reference enroller's fencing token. The single-enroller lock (a session
-- advisory lock) only narrows overlap: a holder whose session died keeps
-- writing through the pool until it notices. Each new holder bumps this epoch
-- on its lock session before its first pass (and again after a fenced pass),
-- and every enroller write to the ledger (not the budget charge) is
-- conditional on the epoch still equalling the one it carries, under a share
-- lock on this row in the same statement: a bump waits for in-flight writes,
-- and every write after it by an older holder matches nothing.
--
-- The api, the workers and the origin never read it, so no role is granted
-- anything here (0203's origin role holds no privilege on it).
CREATE TABLE ipfs_reference_enroll_epoch (
    id    smallint PRIMARY KEY CHECK (id = 1),
    epoch bigint NOT NULL CHECK (epoch >= 0)
);
INSERT INTO ipfs_reference_enroll_epoch (id, epoch) VALUES (1, 0);
