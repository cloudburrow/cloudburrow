-- CloudBurrow's parameterized_views (#2317): AlloyDB's parameterized
-- secure views' SQL surface (manage-application-data-security-
-- parameterized-secure-views, read 2026-12-01): the schema
-- parameterized_views with execute_parameterized_query's JSON and CURSOR
-- forms and the all_parameterized_views view. The instance rewrites a
-- view's $@NAME parameters to view_parameter('NAME') calls
-- (internal/service/alloydb/psv.go), which the library types and gives
-- values to (parameterized_views.c).
\echo Use "CREATE EXTENSION parameterized_views" to load this file. \quit

DO $$
BEGIN
	IF coalesce(current_setting('parameterized_views.enabled', true), 'off') <> 'on' THEN
		RAISE EXCEPTION 'extension "parameterized_views" is not enabled on this instance'
			USING ERRCODE = 'object_not_in_prerequisite_state',
				HINT = 'Set the database flag parameterized_views.enabled to on.';
	END IF;
END
$$;

GRANT USAGE ON SCHEMA @extschema@ TO PUBLIC;

-- A named view parameter, $@NAME. Its value is given only while one of
-- the APIs runs; reached at run time otherwise, it refuses the query.
CREATE FUNCTION @extschema@.view_parameter(name text) RETURNS text
	AS 'MODULE_PATHNAME', 'pv_view_parameter'
	LANGUAGE C STABLE PARALLEL RESTRICTED;

-- JSON API: one json row per result row (ROW_TO_JSON()).
CREATE FUNCTION @extschema@.execute_parameterized_query(query text, param_names text[], param_values anyarray)
	RETURNS SETOF json
	AS 'MODULE_PATHNAME', 'pv_execute_json'
	LANGUAGE C VOLATILE CALLED ON NULL INPUT;

-- CURSOR API: declares cursor_name (NO SCROLL, WITHOUT HOLD).
CREATE FUNCTION @extschema@.execute_parameterized_query(query text, cursor_name text, param_names text[], param_values anyarray)
	RETURNS refcursor
	AS 'MODULE_PATHNAME', 'pv_execute_cursor'
	LANGUAGE C VOLATILE CALLED ON NULL INPUT;

-- definition is a view's definition with its view_parameter calls (and
-- the casts CREATE VIEW typed them with) written back as $@NAME.
CREATE FUNCTION @extschema@.view_definition(definition text) RETURNS text
	LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
	AS $f$
SELECT regexp_replace(
	regexp_replace($1,
		'\((?:parameterized_views\.)?view_parameter\(''([^'']*)''::text\)\)::'
		'(?:timestamp with(?:out)? time zone|time with(?:out)? time zone|double precision|character varying|bit varying|'
		'"[^"]+"|[a-z_][a-z0-9_$]*)(?:\.(?:"[^"]+"|[a-z_][a-z0-9_$]*))?(?:\[\])*',
		'$@\1', 'g'),
	'(?:parameterized_views\.)?view_parameter\(''([^'']*)''::text\)', '$@\1', 'g')
$f$;

-- Every view with a named view parameter, as pg_views lists it.
CREATE VIEW @extschema@.all_parameterized_views AS
SELECT v.schemaname, v.viewname, v.viewowner, @extschema@.view_definition(v.definition) AS definition
FROM pg_catalog.pg_views v
WHERE format('%I.%I', v.schemaname, v.viewname)::regclass IN (
	SELECT r.ev_class
	FROM pg_catalog.pg_rewrite r
	JOIN pg_catalog.pg_depend d ON d.classid = 'pg_catalog.pg_rewrite'::regclass AND d.objid = r.oid
	WHERE d.refclassid = 'pg_catalog.pg_proc'::regclass
		AND d.refobjid = pg_catalog.to_regprocedure('@extschema@.view_parameter(text)'));

GRANT SELECT ON @extschema@.all_parameterized_views TO PUBLIC;
