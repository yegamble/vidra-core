-- Back to 0203's counter writes, unless the up stripped the role as unsafe.
DO $migration$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'vidra_ipfs_reference_origin')
     AND has_table_privilege('vidra_ipfs_reference_origin', 'ipfs_reference_budget_days', 'SELECT') THEN
    GRANT INSERT, UPDATE ON ipfs_reference_budget_days TO vidra_ipfs_reference_origin;
  END IF;
END
$migration$;

DROP FUNCTION IF EXISTS public.ipfs_reference_origin_add_budget_bytes(text, bigint);
