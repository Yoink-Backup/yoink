-- What the empty target offers the captured extensions, as one JSON document bootstrap.py reads: the extensions
-- installed, the schemas that exist, and every available extension version with the extensions it requires. Run by
-- psql --tuples-only --no-align on the target before bootstrap.py.
SET search_path = pg_catalog;
SET client_encoding = 'UTF8';
SELECT jsonb_build_object(
  'installed', (SELECT coalesce(jsonb_agg(extname ORDER BY extname), '[]') FROM pg_extension),
  'schemas', (SELECT coalesce(jsonb_agg(nspname ORDER BY nspname), '[]') FROM pg_namespace),
  'available', (SELECT coalesce(jsonb_agg(jsonb_build_array(name, version, to_jsonb(coalesce(requires, '{}'::name[])))
                                          ORDER BY name, version), '[]')
                FROM pg_available_extension_versions));
