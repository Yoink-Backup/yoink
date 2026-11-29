-- A capture of postgres-logical-v2: the database's metadata (metadata.sql) to /point/database.json and a custom-format
-- pg_dump to psql's standard output, the step's artifact, both at the same exported snapshot, uncompressed: the
-- seal finds the chunks the points share and compresses them itself. The session that exports
-- the snapshot stays open until pg_dump has finished; ROLLBACK ends its read-only transaction. Run by
-- psql --quiet --tuples-only --no-align --set=ON_ERROR_STOP=1, so nothing but the dump reaches standard output.
BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;
SET LOCAL search_path = pg_catalog;
SELECT pg_export_snapshot() AS snapshot \gset
\setenv YOINK_SNAPSHOT :snapshot
\o /point/database.json
\i /procedure/metadata.sql
\o
\! pg_dump --no-password --format=custom --compress=0 --snapshot="$YOINK_SNAPSHOT"
\if :SHELL_ERROR
DO $$ BEGIN RAISE EXCEPTION 'pg_dump failed'; END $$;
\endif
ROLLBACK;
