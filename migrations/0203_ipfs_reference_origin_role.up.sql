-- The ipfs-reference-origin subcommand serves bucket bytes to the instance's own
-- IPFS node and is the most exposed component of the reference tier. It must
-- not run with the api's credentials: a flaw in it would then reach every
-- table. This creates the NOLOGIN group role it connects through and grants
-- exactly what its code reads and writes (proven against a member in
-- cmd/api/ipfs_reference_origin_role_integration_test.go):
--
--   * SELECT on the ledger tables and the 0194 eligibility view (the approval
--     query; the view runs with its owner's rights, so nothing behind it);
--   * SELECT, INSERT, UPDATE on the daily byte counters (an upsert RETURNING);
--   * SELECT on instance_settings and settings_version (the two limits and the
--     token that says when to re-read them).
--
-- No password and no LOGIN here: the operator creates a login role and adds it
-- to this group (docs/operations.md, "Reference origin").
--
-- Roles are cluster-wide; this file runs once per database. So it:
--   * tolerates the role already existing (a second database in the cluster,
--     or an operator who re-created it after restoring a dump into a new
--     cluster), including a concurrent migrator creating it at the same moment;
--   * does not fail the migration when the migrating user may not create
--     roles. The api and workers never use this role, so a deploy must not stop
--     over it; the WARNING says what to run, and the origin, lacking the role,
--     fails closed (it never opens its listener without a counter write).
DO $migration$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'vidra_ipfs_reference_origin') THEN
    BEGIN
      CREATE ROLE vidra_ipfs_reference_origin NOLOGIN NOINHERIT;
    EXCEPTION
      WHEN duplicate_object OR unique_violation THEN
        NULL; -- created by a concurrent migrator of another database
      WHEN insufficient_privilege THEN
        RAISE WARNING 'role vidra_ipfs_reference_origin was not created: % (the ipfs-reference-origin needs it; see docs/operations.md, "Reference origin")', SQLERRM;
        RETURN;
    END;
  END IF;

  EXECUTE format('GRANT CONNECT ON DATABASE %I TO vidra_ipfs_reference_origin', current_database());
  GRANT USAGE ON SCHEMA public TO vidra_ipfs_reference_origin;
  GRANT SELECT ON ipfs_reference_objects, ipfs_reference_pins, ipfs_public_reference_videos,
    instance_settings, settings_version TO vidra_ipfs_reference_origin;
  GRANT SELECT, INSERT, UPDATE ON ipfs_reference_budget_days TO vidra_ipfs_reference_origin;
END
$migration$;
