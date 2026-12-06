-- Revokes this database's grants to the origin group role, then drops the role
-- if nothing else in the cluster still depends on it. Roles are cluster-wide:
-- when another database (or an operator's own grant) still names it, the DROP
-- is refused and the role is left in place with a NOTICE, because failing here
-- would block rolling this database back over another database's state.
-- Dropping the group also removes its members' membership.
DO $migration$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'vidra_ipfs_reference_origin') THEN
    RETURN;
  END IF;
  REVOKE ALL ON ipfs_reference_objects, ipfs_reference_pins, ipfs_public_reference_videos,
    instance_settings, settings_version, ipfs_reference_budget_days FROM vidra_ipfs_reference_origin;
  REVOKE USAGE ON SCHEMA public FROM vidra_ipfs_reference_origin;
  EXECUTE format('REVOKE CONNECT ON DATABASE %I FROM vidra_ipfs_reference_origin', current_database());
  BEGIN
    DROP ROLE vidra_ipfs_reference_origin;
  EXCEPTION
    WHEN dependent_objects_still_exist OR insufficient_privilege OR undefined_object THEN
      RAISE NOTICE 'role vidra_ipfs_reference_origin kept: %', SQLERRM;
  END;
END
$migration$;
