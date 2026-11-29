-- The database's metadata as one JSON document (format 2): its owner and privileges, its extensions and every role its
-- objects refer to, which bootstrap.py creates in the empty target before pg_restore. Role names rather than
-- cluster-local OIDs; a null grantee denotes PUBLIC, a null extension owner the server's bootstrap superuser (OID 10),
-- whose name differs between a source and its target. capture.sql runs it at the dump's snapshot, a verify step on the
-- restored database. Run by psql --tuples-only --no-align.
SET search_path = pg_catalog;
SET client_encoding = 'UTF8';
SELECT jsonb_build_object(
  'format', 2,
  'owner', pg_get_userbyid(d.datdba),
  'privileges', (SELECT coalesce(jsonb_agg(entry ORDER BY entry::text COLLATE "C"), '[]')
    FROM (SELECT jsonb_build_array(pg_get_userbyid(a.grantor),
                   CASE WHEN a.grantee <> 0 THEN pg_get_userbyid(a.grantee) END,
                   a.privilege_type, a.is_grantable) AS entry
          FROM aclexplode(coalesce(d.datacl, acldefault('d', d.datdba))) AS a) acl),
  'extensions', (SELECT coalesce(jsonb_agg(jsonb_build_array(e.extname, e.extversion, n.nspname,
                                          CASE WHEN e.extowner <> 10 THEN pg_get_userbyid(e.extowner) END)
                       ORDER BY e.extname::text COLLATE "C"), '[]')
                 FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace),
  'roles', (WITH ns AS (SELECT oid FROM pg_namespace
                        WHERE nspname NOT IN ('pg_catalog', 'information_schema') AND nspname !~ '^pg_(toast|temp_)'),
                 owned(classid, objid, role, acl) AS (
                   SELECT 'pg_namespace'::regclass::oid, oid, nspowner, nspacl FROM pg_namespace WHERE oid IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_class'::regclass::oid, oid, relowner, relacl FROM pg_class
                     WHERE relnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_class'::regclass::oid, a.attrelid, 0::oid, a.attacl FROM pg_attribute a
                     JOIN pg_class c ON c.oid = a.attrelid WHERE a.attacl IS NOT NULL AND c.relnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_proc'::regclass::oid, oid, proowner, proacl FROM pg_proc
                     WHERE pronamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_type'::regclass::oid, oid, typowner, typacl FROM pg_type
                     WHERE typnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_operator'::regclass::oid, oid, oprowner, NULL FROM pg_operator
                     WHERE oprnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_opclass'::regclass::oid, oid, opcowner, NULL FROM pg_opclass
                     WHERE opcnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_opfamily'::regclass::oid, oid, opfowner, NULL FROM pg_opfamily
                     WHERE opfnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_collation'::regclass::oid, oid, collowner, NULL FROM pg_collation
                     WHERE collnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_conversion'::regclass::oid, oid, conowner, NULL FROM pg_conversion
                     WHERE connamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_ts_config'::regclass::oid, oid, cfgowner, NULL FROM pg_ts_config
                     WHERE cfgnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_ts_dict'::regclass::oid, oid, dictowner, NULL FROM pg_ts_dict
                     WHERE dictnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_statistic_ext'::regclass::oid, oid, stxowner, NULL FROM pg_statistic_ext
                     WHERE stxnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_default_acl'::regclass::oid, oid, defaclrole, defaclacl FROM pg_default_acl
                   UNION ALL SELECT 'pg_largeobject'::regclass::oid, oid, lomowner, lomacl FROM pg_largeobject_metadata
                   UNION ALL SELECT 'pg_language'::regclass::oid, oid, lanowner, lanacl FROM pg_language WHERE lanispl
                   UNION ALL SELECT 'pg_foreign_data_wrapper'::regclass::oid, oid, fdwowner, fdwacl FROM pg_foreign_data_wrapper
                   UNION ALL SELECT 'pg_foreign_server'::regclass::oid, oid, srvowner, srvacl FROM pg_foreign_server
                   UNION ALL SELECT 'pg_user_mapping'::regclass::oid, umid, umuser, NULL FROM pg_user_mappings
                   UNION ALL SELECT 'pg_event_trigger'::regclass::oid, oid, evtowner, NULL FROM pg_event_trigger
                   UNION ALL SELECT 'pg_publication'::regclass::oid, oid, pubowner, NULL FROM pg_publication
                   UNION ALL SELECT 'pg_policy'::regclass::oid, oid, unnest(polroles), NULL FROM pg_policy),
                 -- an extension's own objects (plpgsql among them) keep the owner the extension gives them on any
                 -- server, so only the grants on them count
                 kept AS (SELECT o.*, EXISTS (SELECT FROM pg_depend x WHERE x.classid = o.classid AND x.objid = o.objid
                                                AND x.deptype = 'e') AS of_extension FROM owned o),
                 referred(role) AS (
                   SELECT role FROM kept WHERE NOT of_extension
                   UNION SELECT g.grantor FROM kept CROSS JOIN LATERAL aclexplode(kept.acl) g WHERE NOT kept.of_extension
                   UNION SELECT g.grantee FROM kept CROSS JOIN LATERAL aclexplode(kept.acl) g)
            SELECT coalesce(jsonb_agg(r.rolname ORDER BY r.rolname), '[]')
              FROM pg_roles r WHERE r.oid IN (SELECT role FROM referred))
) FROM pg_database d WHERE d.datname = current_database();
