-- The first into step, in one transaction (psql --single-transaction) as the target's login, with the Restore's
-- namespace/name as the psql variable restore and whether it replaces what the store holds (true or false) as the
-- psql variable replace. It claims an empty target for that Restore, or empties what an earlier attempt of the same
-- Restore wrote, and refuses every other target before anything is written; a Restore that replaces empties a target
-- of every object its login owns instead.
--
-- The claim is the schema yoink_into, owned by the login: the table claim names the Restore, and the table kept lists
-- every object the login owned in this database once the claim existed, the claim's own objects among them. A later
-- attempt of the same Restore drops every other object the login owns here, all of which the earlier attempt wrote,
-- and keeps the claim. The comparing steps leave the schema out, and the into's last step drops it.
--
-- A Restore that replaces drops every object the login owns here that a restore writes, whatever Restore or app wrote
-- it, except what a claim still lists as owned before its restore and the claim itself, then claims the store as an
-- empty one. It refuses a target with relations of another role, which no restore as this login wrote.
--
-- Every drop takes only the kinds of object a restore writes, those of every catalog of a database with an owner
-- (schemas but public, relations, types, functions, operators and their classes and families, collations,
-- conversions, text search dictionaries and configurations, extensions, large objects, statistics objects, foreign-data
-- wrappers and servers, languages, publications and event triggers). The objects of any other kind that
-- the login owns stay, as a deploy or provisioner made them in the login's name, such as the default privileges it
-- gives a reader: a restore writes none of them, and no DROP takes them.
SET LOCAL yoink.restore TO :'restore';
SET LOCAL yoink.replace TO :'replace';
DO $$
DECLARE
  ours text := current_setting('yoink.restore');
  replacing boolean := current_setting('yoink.replace') = 'true';
  login oid := (SELECT oid FROM pg_catalog.pg_roles WHERE rolname = current_user);
  db oid := (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database());
  claimed text;
  -- the kinds of object a restore writes, which alone the drop below takes
  droppable regclass[] := ARRAY['pg_catalog.pg_namespace', 'pg_catalog.pg_class', 'pg_catalog.pg_type', 'pg_catalog.pg_proc',
    'pg_catalog.pg_operator', 'pg_catalog.pg_opclass', 'pg_catalog.pg_opfamily', 'pg_catalog.pg_collation',
    'pg_catalog.pg_conversion', 'pg_catalog.pg_ts_dict', 'pg_catalog.pg_ts_config', 'pg_catalog.pg_extension',
    'pg_catalog.pg_largeobject', 'pg_catalog.pg_statistic_ext', 'pg_catalog.pg_foreign_data_wrapper',
    'pg_catalog.pg_foreign_server', 'pg_catalog.pg_language', 'pg_catalog.pg_publication',
    'pg_catalog.pg_event_trigger']::regclass[];
  -- the objects the drop below leaves, as <classid>:<objid>
  keep text[] := '{}';
  emptying boolean := false;
  victim record;
  kind text;
  identity text;
BEGIN
  IF ours !~ '^[^/]+/[^/]+$' THEN
    RAISE EXCEPTION 'the psql variable restore names no Restore as <namespace>/<name>';
  END IF;
  IF current_setting('yoink.replace') NOT IN ('true', 'false') THEN
    RAISE EXCEPTION 'the psql variable replace is neither true nor false';
  END IF;
  IF to_regnamespace('yoink_into') IS NOT NULL THEN
    -- the claim counts only as the login's own schema with its two tables and exactly one Restore's name
    IF (SELECT nspowner FROM pg_catalog.pg_namespace WHERE nspname = 'yoink_into') <> login
       OR (SELECT count(*) FROM pg_catalog.pg_class WHERE relnamespace = 'yoink_into'::regnamespace AND relowner = login
           AND relkind = 'r' AND relname IN ('claim', 'kept')) <> 2 THEN
      RAISE EXCEPTION 'the target database holds a schema yoink_into that is no claim of this login; select an empty database for the restore';
    END IF;
    IF (SELECT count(*) FROM yoink_into.claim) <> 1 THEN
      RAISE EXCEPTION 'the claim in the target database names no single Restore; select an empty database for the restore';
    END IF;
    SELECT c.restore INTO claimed FROM yoink_into.claim c;
    IF claimed IS DISTINCT FROM ours AND NOT replacing THEN
      RAISE EXCEPTION 'the target database holds what the Restore % wrote; select an empty database for the restore', claimed;
    END IF;
    SELECT coalesce(pg_catalog.array_agg(k.classid::text || ':' || k.objid::text), '{}') INTO keep FROM yoink_into.kept k;
    emptying := true;
  END IF;
  IF replacing THEN
    emptying := true;
  END IF;

  IF emptying THEN
    -- the earlier attempt and the apps wrote as this login alone: a relation of another role is someone else's, and stays
    IF EXISTS (SELECT FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
               WHERE n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\_toast%'
                 AND c.relkind IN ('r', 'p', 'v', 'm', 'S', 'f') AND c.relowner <> login) THEN
      RAISE EXCEPTION 'the target database contains relations of other roles besides what the login wrote; select an empty database for the restore';
    END IF;
    -- drop each object the login owns that it did not own at the claim, schemas and extensions first, which take what
    -- they hold along; an extension's members and an object's internal parts go with the object they belong to
    LOOP
      SELECT s.classid, s.objid INTO victim FROM pg_catalog.pg_shdepend s
      WHERE s.dbid = db AND s.refclassid = 'pg_catalog.pg_authid'::regclass AND s.refobjid = login AND s.deptype = 'o'
        AND NOT (s.classid::text || ':' || s.objid::text) = ANY (keep)
        AND s.classid = ANY (droppable)
        -- the schema public stays, which a dump does not create: what it holds goes
        AND NOT (s.classid = 'pg_catalog.pg_namespace'::regclass AND s.objid IS NOT DISTINCT FROM to_regnamespace('public')::oid)
        AND NOT EXISTS (SELECT FROM pg_catalog.pg_depend d WHERE d.classid = s.classid AND d.objid = s.objid AND d.deptype IN ('e', 'i'))
      ORDER BY s.classid = 'pg_catalog.pg_namespace'::regclass DESC, s.classid = 'pg_catalog.pg_extension'::regclass DESC, s.classid, s.objid
      LIMIT 1;
      EXIT WHEN NOT FOUND;
      SELECT o.type, o.identity INTO kind, identity FROM pg_catalog.pg_identify_object(victim.classid, victim.objid, 0) o;
      IF victim.classid = 'pg_catalog.pg_largeobject'::regclass THEN
        PERFORM pg_catalog.lo_unlink(victim.objid);
      ELSE
        EXECUTE pg_catalog.format('DROP %s %s CASCADE', CASE kind
          WHEN 'foreign-data wrapper' THEN 'FOREIGN DATA WRAPPER'
          WHEN 'statistics object' THEN 'STATISTICS'
          WHEN 'composite type' THEN 'TYPE'
          ELSE pg_catalog.upper(kind) END, identity);
      END IF;
      IF EXISTS (SELECT FROM pg_catalog.pg_shdepend s WHERE s.dbid = db AND s.classid = victim.classid AND s.objid = victim.objid
                 AND s.refobjid = login AND s.deptype = 'o') THEN
        RAISE EXCEPTION 'the % % that an earlier restore wrote is still there', kind, identity;
      END IF;
    END LOOP;
    IF replacing AND claimed IS NOT NULL THEN
      -- a replacing Restore claims the emptied store anew, under its own name
      DROP SCHEMA yoink_into CASCADE;
      claimed := NULL;
    END IF;
  END IF;
  IF EXISTS (SELECT FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
             WHERE n.nspname NOT IN ('pg_catalog', 'information_schema', 'yoink_into') AND n.nspname NOT LIKE 'pg\_toast%'
               AND c.relkind IN ('r', 'p', 'v', 'm', 'S', 'f')) THEN
    RAISE EXCEPTION 'the target database contains relations; select an empty database for the restore';
  END IF;
  IF claimed IS NULL THEN
    CREATE SCHEMA yoink_into;
    CREATE TABLE yoink_into.claim (restore text NOT NULL);
    INSERT INTO yoink_into.claim VALUES (ours);
    CREATE TABLE yoink_into.kept (classid oid NOT NULL, objid oid NOT NULL);
    INSERT INTO yoink_into.kept SELECT s.classid, s.objid FROM pg_catalog.pg_shdepend s
    WHERE s.dbid = db AND s.refclassid = 'pg_catalog.pg_authid'::regclass AND s.refobjid = login AND s.deptype = 'o';
  END IF;
END
$$;
