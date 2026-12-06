-- Roll back 0202. NOT NULL cannot be restored over a row without a hash, and
-- there is no hash to put back, so such rows are DELETED. The origin then
-- refuses those oids (an unknown oid is a 404), so a tree enrolled through them
-- stops reading from the origin until it is withdrawn and re-enrolled. Their
-- pins are left as they are: withdrawal walks blocks from the root, not object
-- rows. Rows that carry a hash are untouched.
DELETE FROM ipfs_reference_objects WHERE sha256 IS NULL;
ALTER TABLE ipfs_reference_objects ALTER COLUMN sha256 SET NOT NULL;
