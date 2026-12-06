-- Narrows the ipfs-reference-origin's group role (0203). 1: it loses INSERT/
-- UPDATE on the byte counters (it could lower, reset or inflate any count) and
-- writes only through this SECURITY DEFINER function: its own consumers
-- ('enrolment', 'gateway'; never 'swarm'), a delta >= 0, today (UTC). 2: 0203
-- granted to a pre-existing role of that name unchecked; one that can log in,
-- holds an elevated attribute or belongs to another role loses every 0203
-- grant, with a WARNING, so the origin never listens (docs/operations.md).
CREATE OR REPLACE FUNCTION public.ipfs_reference_origin_add_budget_bytes(p_consumer text, p_bytes bigint)
RETURNS bigint
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $fn$
DECLARE total bigint;
BEGIN
  IF p_consumer IS NULL OR p_consumer NOT IN ('enrolment', 'gateway') THEN
    RAISE EXCEPTION 'the origin may not write the % counter', p_consumer USING ERRCODE = 'insufficient_privilege';
  END IF;
  IF p_bytes IS NULL OR p_bytes < 0 THEN
    RAISE EXCEPTION 'a byte counter only grows (got %)', p_bytes USING ERRCODE = 'invalid_parameter_value';
  END IF;
  INSERT INTO public.ipfs_reference_budget_days (day, consumer, bytes)
  VALUES ((now() AT TIME ZONE 'UTC')::date, p_consumer, p_bytes)
  ON CONFLICT (day, consumer) DO UPDATE
  SET bytes = public.ipfs_reference_budget_days.bytes + EXCLUDED.bytes, updated_at = now()
  RETURNING bytes INTO total;
  RETURN total;
END
$fn$;

REVOKE ALL ON FUNCTION public.ipfs_reference_origin_add_budget_bytes(text, bigint) FROM PUBLIC;

DO $migration$
DECLARE r pg_roles%ROWTYPE;
BEGIN
  SELECT * INTO r FROM pg_roles WHERE rolname = 'vidra_ipfs_reference_origin';
  IF NOT FOUND THEN
    RETURN; -- 0203 could not create it and already warned
  END IF;
  IF r.rolcanlogin OR r.rolsuper OR r.rolcreatedb OR r.rolcreaterole OR r.rolreplication OR r.rolbypassrls
     OR EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
    REVOKE ALL ON ipfs_reference_objects, ipfs_reference_pins, ipfs_public_reference_videos,
      instance_settings, settings_version, ipfs_reference_budget_days FROM vidra_ipfs_reference_origin;
    -- Moot while PUBLIC holds USAGE and CONNECT; the table revokes protect.
    REVOKE USAGE ON SCHEMA public FROM vidra_ipfs_reference_origin;
    EXECUTE format('REVOKE CONNECT ON DATABASE %I FROM vidra_ipfs_reference_origin', current_database());
    RAISE WARNING 'role vidra_ipfs_reference_origin can log in, holds an elevated attribute or belongs to another role, so its grants were revoked and the ipfs-reference-origin will not start; make it NOLOGIN with no attributes or memberships, then grant it as docs/operations.md, "Reference origin", says';
    RETURN;
  END IF;
  REVOKE INSERT, UPDATE ON ipfs_reference_budget_days FROM vidra_ipfs_reference_origin;
  GRANT EXECUTE ON FUNCTION public.ipfs_reference_origin_add_budget_bytes(text, bigint) TO vidra_ipfs_reference_origin;
END
$migration$;
