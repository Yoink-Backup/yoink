-- Check for relations outside the system schemas before writing to a restore target.
DO $$
BEGIN
  IF EXISTS (SELECT FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
             WHERE n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\_toast%'
               AND c.relkind IN ('r', 'p', 'v', 'm', 'S', 'f')) THEN
    RAISE EXCEPTION 'the target database contains relations; select an empty database for the restore';
  END IF;
END
$$;
