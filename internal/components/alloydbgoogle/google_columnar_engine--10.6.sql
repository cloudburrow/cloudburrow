-- CloudBurrow's google_columnar_engine (#2317): AlloyDB's columnar engine's
-- SQL functions and views (columnar-engine/manage-content-manually,
-- manage-content-recommendations, monitor-tune, configure; read
-- 2026-12-01). The column store is the columns these functions and the
-- google_columnar_engine.relations flag add: its planner side is the
-- preloaded google_columnar_engine library's columnar scan. Columns added
-- by function do not persist across restarts ("The new columns don't
-- persist within the store across instance restarts"): each row is kept
-- with the server's start time and read only while that is the server's.
\echo Use "CREATE EXTENSION google_columnar_engine" to load this file. \quit

DO $$
BEGIN
	IF coalesce(current_setting('google_columnar_engine.enabled', true), 'off') <> 'on' THEN
		RAISE EXCEPTION 'extension "google_columnar_engine" is not enabled on this instance'
			USING ERRCODE = 'object_not_in_prerequisite_state',
				HINT = 'Set the database flag google_columnar_engine.enabled to on.';
	END IF;
END
$$;

CREATE SCHEMA google_columnar_engine_internal;
GRANT USAGE ON SCHEMA google_columnar_engine_internal TO PUBLIC;

-- The columns added by function (manual), by recommendation
-- (recommended), and the flag's columns dropped by function (dropped),
-- each for the server start it was made in.
CREATE TABLE google_columnar_engine_internal.columns (
	relid oid NOT NULL,
	attnum int2 NOT NULL,
	kind text NOT NULL CHECK (kind IN ('manual', 'recommended', 'dropped')),
	started timestamptz NOT NULL,
	PRIMARY KEY (relid, attnum, kind)
);
-- The recommendations of the last run (g_columnar_recommended_columns).
CREATE TABLE google_columnar_engine_internal.recommended (
	relid oid NOT NULL,
	attnum int2 NOT NULL,
	started timestamptz NOT NULL,
	PRIMARY KEY (relid, attnum)
);
-- The vector indexes in the index cache.
CREATE TABLE google_columnar_engine_internal.indexes (
	indexrelid oid PRIMARY KEY,
	created bigint NOT NULL,
	started timestamptz NOT NULL
);
-- Each relation's refreshes.
CREATE TABLE google_columnar_engine_internal.refreshes (
	relid oid PRIMARY KEY,
	count bigint NOT NULL,
	started timestamptz NOT NULL,
	at timestamptz NOT NULL
);
-- The virtual columns for expressions (add-frequent-expressions,
-- PostgreSQL 16 and later), each for the server start it was added in:
-- node is the expression's parse tree, which the columnar scan matches
-- in queries; expression is its description.
CREATE TABLE google_columnar_engine_internal.virtual_columns (
	id serial PRIMARY KEY,
	relid oid NOT NULL,
	expression text NOT NULL,
	node text NOT NULL,
	data_type text NOT NULL,
	started timestamptz NOT NULL,
	UNIQUE (relid, expression)
);
GRANT SELECT ON ALL TABLES IN SCHEMA google_columnar_engine_internal TO PUBLIC;

CREATE FUNCTION google_columnar_engine_internal.parse_expression(rel oid, expression text,
	OUT node text, OUT data_type text, OUT description text)
	AS 'MODULE_PATHNAME', 'ce_parse_expression' LANGUAGE C STRICT;
-- The statements' columnar statistics, the virtual columns' accesses and
-- the scheduled jobs, which the library keeps in shared memory.
CREATE FUNCTION google_columnar_engine_internal.stat_statements(OUT user_id oid, OUT db_id oid, OUT query_id bigint,
	OUT columnar_unit_read bigint, OUT page_read bigint, OUT rows_filtered bigint, OUT columnar_scan_time bigint,
	OUT vectorized_join_time bigint, OUT vectorized_aggregation_time bigint, OUT vectorized_aggregation_vj_time bigint)
	RETURNS SETOF record AS 'MODULE_PATHNAME', 'ce_stat_statements' LANGUAGE C;
CREATE FUNCTION google_columnar_engine_internal.reset_stat_statements() RETURNS void
	AS 'MODULE_PATHNAME', 'ce_reset_stat_statements' LANGUAGE C;
REVOKE ALL ON FUNCTION google_columnar_engine_internal.reset_stat_statements() FROM PUBLIC;
CREATE FUNCTION google_columnar_engine_internal.virtual_column_accesses(OUT id int, OUT num_times_accessed bigint,
	OUT last_accessed_time timestamptz)
	RETURNS SETOF record AS 'MODULE_PATHNAME', 'ce_virtual_column_accesses' LANGUAGE C;
CREATE FUNCTION google_columnar_engine_internal.schedules(OUT schedule_name text, OUT schedule text,
	OUT last_run_start_time timestamptz, OUT last_run_end_time timestamptz, OUT next_run_time timestamptz,
	OUT run_count bigint, OUT last_run_status text, OUT run_requested boolean)
	RETURNS SETOF record AS 'MODULE_PATHNAME', 'ce_schedules' LANGUAGE C;
-- run_schedule runs a scheduled job of this database at the scheduler's
-- next wakeup: superusers and alloydbsuperuser's members, which the
-- function checks itself (the extension's objects are the bootstrap
-- superuser's), as the jobs run as postgres.
CREATE FUNCTION google_columnar_engine_internal.run_schedule(name text) RETURNS void
	AS 'MODULE_PATHNAME', 'ce_run_schedule' LANGUAGE C STRICT;

-- expressions splits a function's expressions argument: each in double
-- quotes, comma-separated ('"col -> ''a''", "col ->> ''b''"'), or, with
-- no double quotes, a comma-separated list.
CREATE FUNCTION google_columnar_engine_internal.expressions(expressions text) RETURNS SETOF text
	LANGUAGE sql IMMUTABLE AS $$
	SELECT btrim(e) FROM (
		SELECT m[1] AS e FROM regexp_matches(expressions, '"([^"]*)"', 'g') m WHERE position('"' IN expressions) > 0
		UNION ALL
		SELECT e FROM regexp_split_to_table(expressions, ',') e WHERE position('"' IN expressions) = 0
	) x WHERE btrim(e) <> ''
$$;

-- supported is whether a column of type typ can be in the column store
-- (columnar-engine/about: "array, bigint, boolean, bytea, char, date,
-- decimal, double precision, enum, float4, float8, integer, json, jsonb,
-- numeric, real, serial, short, smallint, text, timestamp, timestamptz,
-- uuid, varchar, vector").
CREATE FUNCTION google_columnar_engine_internal.supported(typ oid) RETURNS boolean
	LANGUAGE sql STABLE AS $$
	SELECT t.typcategory = 'A' OR t.typtype = 'e' OR t.typname = 'vector' OR typ = ANY (ARRAY[
		'int8', 'bool', 'bytea', 'bpchar', 'char', 'date', 'numeric', 'float8', 'float4', 'int4', 'json', 'jsonb',
		'int2', 'text', 'timestamp', 'timestamptz', 'uuid', 'varchar']::regtype[]::oid[])
	FROM pg_type t WHERE t.oid = typ
$$;

-- flag_columns are the google_columnar_engine.relations flag's columns of
-- this database: DATABASE.SCHEMA.TABLE(COLUMN_LIST), comma-separated, a
-- table without a list with all its columns.
CREATE FUNCTION google_columnar_engine_internal.flag_columns() RETURNS TABLE (relid oid, attnum int2)
	LANGUAGE plpgsql STABLE SET search_path = pg_catalog, pg_temp AS $$
DECLARE
	m text[];
	parts text[];
	rel oid;
BEGIN
	FOR m IN SELECT regexp_matches(coalesce(current_setting('google_columnar_engine.relations', true), ''), '([^,()]+)(\(([^)]*)\))?', 'g') LOOP
		parts := regexp_split_to_array(btrim(m[1]), '\.');
		CONTINUE WHEN array_length(parts, 1) <> 3 OR parts[1] <> current_database();
		rel := to_regclass(quote_ident(parts[2]) || '.' || quote_ident(parts[3]));
		CONTINUE WHEN rel IS NULL;
		IF m[3] IS NULL OR btrim(m[3]) = '' THEN
			RETURN QUERY SELECT a.attrelid, a.attnum FROM pg_attribute a WHERE a.attrelid = rel AND a.attnum > 0 AND NOT a.attisdropped;
		ELSE
			RETURN QUERY SELECT a.attrelid, a.attnum FROM pg_attribute a
				WHERE a.attrelid = rel AND a.attnum > 0 AND NOT a.attisdropped
				AND a.attname = ANY (SELECT btrim(c) FROM unnest(string_to_array(m[3], ',')) c);
		END IF;
	END LOOP;
END
$$;

-- store_columns are the column store's columns: the flag's but those
-- dropped since the server started, and those added since, of a type the
-- store supports.
CREATE FUNCTION google_columnar_engine_internal.store_columns() RETURNS TABLE (relid oid, attnum int2)
	LANGUAGE sql STABLE SET search_path = pg_catalog, pg_temp AS $$
	WITH s AS (
		SELECT f.relid, f.attnum FROM google_columnar_engine_internal.flag_columns() f
		WHERE NOT EXISTS (SELECT 1 FROM google_columnar_engine_internal.columns c
			WHERE c.relid = f.relid AND c.attnum = f.attnum AND c.kind = 'dropped' AND c.started = pg_postmaster_start_time())
		UNION
		SELECT c.relid, c.attnum FROM google_columnar_engine_internal.columns c
		WHERE c.kind IN ('manual', 'recommended') AND c.started = pg_postmaster_start_time()
	)
	SELECT s.relid, s.attnum FROM s
	JOIN pg_attribute a ON a.attrelid = s.relid AND a.attnum = s.attnum AND NOT a.attisdropped
	WHERE google_columnar_engine_internal.supported(a.atttypid)
$$;

-- column_size estimates a column's bytes in the store: its average width
-- (pg_stats, else its type's length, else 32) times the table's rows.
CREATE FUNCTION google_columnar_engine_internal.column_size(rel oid, att int2) RETURNS bigint
	LANGUAGE sql STABLE SET search_path = pg_catalog, pg_temp AS $$
	SELECT (greatest(c.reltuples, 0) * coalesce(
		(SELECT s.avg_width FROM pg_stats s WHERE s.schemaname = n.nspname AND s.tablename = c.relname AND s.attname = a.attname),
		nullif(t.typlen, -1), 32))::bigint
	FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
	JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = att
	JOIN pg_type t ON t.oid = a.atttypid
	WHERE c.oid = rel
$$;

-- relation resolves a function's relation argument: TABLE, SCHEMA.TABLE or
-- DATABASE.SCHEMA.TABLE, a table or materialized view the caller can read.
CREATE FUNCTION google_columnar_engine_internal.relation(relation text) RETURNS oid
	LANGUAGE plpgsql STABLE SET search_path = pg_catalog, pg_temp AS $$
DECLARE
	parts text[] := parse_ident(relation);
	rel oid;
	kind "char";
BEGIN
	IF array_length(parts, 1) = 3 THEN
		IF parts[1] <> current_database() THEN
			RAISE EXCEPTION 'relation "%" is not in the current database', relation USING ERRCODE = 'feature_not_supported';
		END IF;
		parts := parts[2:3];
	END IF;
	IF array_length(parts, 1) = 1 THEN
		parts := ARRAY['public'] || parts;
	END IF;
	rel := to_regclass(quote_ident(parts[1]) || '.' || quote_ident(parts[2]));
	IF rel IS NULL THEN
		RAISE EXCEPTION 'relation "%" does not exist', relation USING ERRCODE = 'undefined_table';
	END IF;
	SELECT c.relkind INTO kind FROM pg_class c WHERE c.oid = rel;
	IF kind = 'p' THEN
		RAISE EXCEPTION 'relation "%" is a partitioned table: add each of its leaf partitions', relation USING ERRCODE = 'wrong_object_type';
	ELSIF kind NOT IN ('r', 'm') THEN
		RAISE EXCEPTION 'relation "%" is not a table or materialized view', relation USING ERRCODE = 'wrong_object_type';
	END IF;
	IF NOT has_table_privilege(session_user, rel, 'SELECT') THEN
		RAISE EXCEPTION 'permission denied for table %', parts[2] USING ERRCODE = 'insufficient_privilege';
	END IF;
	RETURN rel;
END
$$;

-- attnums are the columns of rel a function names: a comma-separated,
-- case-sensitive list, or all of them.
CREATE FUNCTION google_columnar_engine_internal.attnums(rel oid, columns text) RETURNS int2[]
	LANGUAGE plpgsql STABLE SET search_path = pg_catalog, pg_temp AS $$
DECLARE
	name text;
	att int2;
	out int2[] := '{}';
BEGIN
	IF columns IS NULL OR btrim(columns) = '' THEN
		RETURN ARRAY(SELECT a.attnum FROM pg_attribute a WHERE a.attrelid = rel AND a.attnum > 0 AND NOT a.attisdropped ORDER BY a.attnum);
	END IF;
	FOREACH name IN ARRAY string_to_array(columns, ',') LOOP
		name := btrim(name);
		SELECT a.attnum INTO att FROM pg_attribute a WHERE a.attrelid = rel AND a.attname = name AND a.attnum > 0 AND NOT a.attisdropped;
		IF att IS NULL THEN
			RAISE EXCEPTION 'column "%" of relation "%" does not exist', name, rel::regclass USING ERRCODE = 'undefined_column';
		END IF;
		out := out || att;
	END LOOP;
	RETURN out;
END
$$;

CREATE FUNCTION google_columnar_engine_add(relation text, columns text DEFAULT NULL, expressions text DEFAULT NULL) RETURNS integer
	LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
	rel oid := google_columnar_engine_internal.relation(relation);
	att int2;
	expr text;
	p record;
BEGIN
	IF expressions IS NOT NULL THEN
		FOR expr IN SELECT google_columnar_engine_internal.expressions(expressions) LOOP
			p := google_columnar_engine_internal.parse_expression(rel, expr);
			INSERT INTO google_columnar_engine_internal.virtual_columns (relid, expression, node, data_type, started)
				VALUES (rel, p.description, p.node, p.data_type, pg_postmaster_start_time())
				ON CONFLICT (relid, expression) DO UPDATE SET node = excluded.node, data_type = excluded.data_type, started = excluded.started;
		END LOOP;
		-- Only expressions: the columns are not all added.
		IF columns IS NULL THEN
			RETURN 0;
		END IF;
	END IF;
	FOREACH att IN ARRAY google_columnar_engine_internal.attnums(rel, columns) LOOP
		-- "The columnar engine ignores any attempts to manually add
		-- columns with unsupported data types."
		CONTINUE WHEN NOT google_columnar_engine_internal.supported((SELECT a.atttypid FROM pg_attribute a WHERE a.attrelid = rel AND a.attnum = att));
		DELETE FROM google_columnar_engine_internal.columns c WHERE c.relid = rel AND c.attnum = att AND c.kind = 'dropped';
		INSERT INTO google_columnar_engine_internal.columns VALUES (rel, att, 'manual', pg_postmaster_start_time())
			ON CONFLICT (relid, attnum, kind) DO UPDATE SET started = excluded.started;
	END LOOP;
	RETURN 0;
END
$$;

CREATE FUNCTION google_columnar_engine_drop(relation text, columns text DEFAULT NULL, expressions text DEFAULT NULL) RETURNS integer
	LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
	rel oid := google_columnar_engine_internal.relation(relation);
	att int2;
	expr text;
BEGIN
	IF expressions IS NOT NULL THEN
		FOR expr IN SELECT google_columnar_engine_internal.expressions(expressions) LOOP
			DELETE FROM google_columnar_engine_internal.virtual_columns v
			WHERE v.relid = rel AND v.expression = (google_columnar_engine_internal.parse_expression(rel, expr)).description;
		END LOOP;
		IF columns IS NULL THEN
			RETURN 0;
		END IF;
	END IF;
	FOREACH att IN ARRAY google_columnar_engine_internal.attnums(rel, columns) LOOP
		DELETE FROM google_columnar_engine_internal.columns c WHERE c.relid = rel AND c.attnum = att AND c.kind IN ('manual', 'recommended');
		-- The flag's columns come back when the instance restarts.
		IF EXISTS (SELECT 1 FROM google_columnar_engine_internal.flag_columns() f WHERE f.relid = rel AND f.attnum = att) THEN
			INSERT INTO google_columnar_engine_internal.columns VALUES (rel, att, 'dropped', pg_postmaster_start_time())
				ON CONFLICT (relid, attnum, kind) DO UPDATE SET started = excluded.started;
		END IF;
	END LOOP;
	RETURN 0;
END
$$;

-- google_columnar_engine_estimate is the bytes the columns would take.
CREATE FUNCTION google_columnar_engine_estimate(relation text, columns text DEFAULT NULL) RETURNS bigint
	LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
	rel oid := google_columnar_engine_internal.relation(relation);
BEGIN
	RETURN (SELECT coalesce(sum(google_columnar_engine_internal.column_size(rel, a)), 0)::bigint
		FROM unnest(google_columnar_engine_internal.attnums(rel, columns)) a);
END
$$;

CREATE FUNCTION google_columnar_engine_refresh(relation text) RETURNS integer
	LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
	rel oid := google_columnar_engine_internal.relation(relation);
BEGIN
	IF NOT EXISTS (SELECT 1 FROM google_columnar_engine_internal.store_columns() s WHERE s.relid = rel) THEN
		RAISE EXCEPTION 'relation "%" is not in the column store', relation USING ERRCODE = 'object_not_in_prerequisite_state';
	END IF;
	INSERT INTO google_columnar_engine_internal.refreshes VALUES (rel, 1, pg_postmaster_start_time(), clock_timestamp())
		ON CONFLICT (relid) DO UPDATE SET
			count = CASE WHEN refreshes.started = excluded.started THEN refreshes.count + 1 ELSE 1 END,
			started = excluded.started, at = excluded.at;
	RETURN 0;
END
$$;

-- The store's memory, in bytes, of its columns.
CREATE FUNCTION google_columnar_engine_internal.used() RETURNS bigint
	LANGUAGE sql STABLE SET search_path = pg_catalog, pg_temp AS $$
	SELECT coalesce(sum(google_columnar_engine_internal.column_size(s.relid, s.attnum)), 0)::bigint
	FROM google_columnar_engine_internal.store_columns() s
$$;

-- "the available memory in megabytes (MB)".
CREATE FUNCTION google_columnar_engine_memory_available() RETURNS integer
	LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
	SELECT greatest(current_setting('google_columnar_engine.memory_size_in_mb')::bigint
		- ceil(google_columnar_engine_internal.used() / 1048576.0)::bigint, 0)::integer
$$;

-- Auto-columnarization (manage-content-recommendations): every supported
-- column of this database's tables that are not too small for the
-- columnar scan, the most rows read by sequential scans first, while the store's
-- memory lasts. RECOMMEND_SIZE records them (g_columnar_recommended_columns)
-- and answers the memory they need; the default mode also populates them.
CREATE FUNCTION google_columnar_engine_recommend(mode text DEFAULT 'RECOMMEND_AND_POPULATE_COLUMNS')
	RETURNS TABLE (recommended_size_in_mb integer)
	LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
	budget bigint := current_setting('google_columnar_engine.memory_size_in_mb')::bigint * 1048576 - google_columnar_engine_internal.used();
	total bigint := 0;
	r record;
BEGIN
	IF upper(mode) NOT IN ('RECOMMEND_AND_POPULATE_COLUMNS', 'RECOMMEND_SIZE') THEN
		RAISE EXCEPTION 'invalid mode "%"', mode USING ERRCODE = 'invalid_parameter_value',
			HINT = 'The mode is RECOMMEND_AND_POPULATE_COLUMNS or RECOMMEND_SIZE.';
	END IF;
	DELETE FROM google_columnar_engine_internal.recommended;
	FOR r IN
		SELECT t.relid, sum(google_columnar_engine_internal.column_size(t.relid, a.attnum)) AS size, array_agg(a.attnum) AS atts
		FROM pg_stat_user_tables t
		JOIN pg_class c ON c.oid = t.relid AND c.relkind IN ('r', 'm')
		JOIN pg_attribute a ON a.attrelid = t.relid AND a.attnum > 0 AND NOT a.attisdropped
		WHERE greatest(c.reltuples, t.n_live_tup) >= 5000
			AND t.schemaname NOT IN ('google_columnar_engine_internal')
			AND google_columnar_engine_internal.supported(a.atttypid)
		GROUP BY t.relid, t.seq_tup_read
		ORDER BY t.seq_tup_read DESC, t.relid
	LOOP
		CONTINUE WHEN total + r.size > budget;
		total := total + r.size;
		INSERT INTO google_columnar_engine_internal.recommended
			SELECT r.relid, x, pg_postmaster_start_time() FROM unnest(r.atts) x;
	END LOOP;
	IF upper(mode) = 'RECOMMEND_AND_POPULATE_COLUMNS' THEN
		INSERT INTO google_columnar_engine_internal.columns
			SELECT relid, attnum, 'recommended', started FROM google_columnar_engine_internal.recommended
			ON CONFLICT (relid, attnum, kind) DO UPDATE SET started = excluded.started;
	END IF;
	RETURN QUERY SELECT ceil(total / 1048576.0)::integer;
END
$$;

CREATE FUNCTION google_columnar_engine_reset_recommendation(drop_columns boolean DEFAULT false) RETURNS integer
	LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
BEGIN
	DELETE FROM google_columnar_engine_internal.recommended;
	IF drop_columns THEN
		DELETE FROM google_columnar_engine_internal.columns WHERE kind = 'recommended';
	END IF;
	RETURN 0;
END
$$;

-- The index cache: HNSW and ScaNN indexes.
CREATE FUNCTION google_columnar_engine_add_index(index text) RETURNS integer
	LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
	idx oid := to_regclass(index);
BEGIN
	IF idx IS NULL OR NOT EXISTS (SELECT 1 FROM pg_class c JOIN pg_am am ON am.oid = c.relam
			WHERE c.oid = idx AND c.relkind = 'i' AND am.amname IN ('hnsw', 'scann')) THEN
		RAISE EXCEPTION 'index "%" is not an HNSW or ScaNN index', index USING ERRCODE = 'wrong_object_type';
	END IF;
	IF NOT has_table_privilege(session_user, (SELECT indrelid FROM pg_index WHERE indexrelid = idx), 'SELECT') THEN
		RAISE EXCEPTION 'permission denied for index %', index USING ERRCODE = 'insufficient_privilege';
	END IF;
	INSERT INTO google_columnar_engine_internal.indexes VALUES (idx, extract(epoch FROM clock_timestamp())::bigint, pg_postmaster_start_time())
		ON CONFLICT (indexrelid) DO UPDATE SET created = excluded.created, started = excluded.started;
	RETURN 0;
END
$$;

CREATE FUNCTION google_columnar_engine_drop_index(index text) RETURNS integer
	LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
BEGIN
	DELETE FROM google_columnar_engine_internal.indexes WHERE indexrelid = to_regclass(index);
	RETURN 0;
END
$$;

CREATE VIEW g_columnar_columns AS
SELECT current_database()::name AS database_name, n.nspname AS schema_name, c.relname AS relation_name, a.attname AS column_name,
	google_columnar_engine_internal.column_size(s.relid, s.attnum) AS size_in_bytes,
	NULL::timestamptz AS last_accessed_time
FROM google_columnar_engine_internal.store_columns() s
JOIN pg_class c ON c.oid = s.relid
JOIN pg_namespace n ON n.oid = c.relnamespace
JOIN pg_attribute a ON a.attrelid = s.relid AND a.attnum = s.attnum;

CREATE VIEW g_columnar_relations AS
SELECT current_database()::name AS database_name, n.nspname AS schema_name, c.relname AS relation_name,
	'Usable'::text AS status,
	sum(google_columnar_engine_internal.column_size(s.relid, s.attnum))::bigint AS size,
	0::bigint AS invalid_block_count,
	(pg_relation_size(c.oid) / current_setting('block_size')::bigint) AS block_count_in_cc,
	(pg_relation_size(c.oid) / current_setting('block_size')::bigint) AS total_block_count,
	coalesce(max(r.count) FILTER (WHERE r.started = pg_postmaster_start_time()), 0)::bigint AS auto_refresh_trigger_count,
	0::bigint AS auto_refresh_failure_count,
	max(r.at) FILTER (WHERE r.started = pg_postmaster_start_time()) AS auto_refresh_trigger_timestamp,
	max(r.at) FILTER (WHERE r.started = pg_postmaster_start_time()) AS auto_refresh_start_timestamp,
	max(r.at) FILTER (WHERE r.started = pg_postmaster_start_time()) AS auto_refresh_end_timestamp,
	CASE WHEN max(r.at) FILTER (WHERE r.started = pg_postmaster_start_time()) IS NULL THEN 'NONE YET' ELSE 'SUCCESS' END AS auto_refresh_recent_status
FROM google_columnar_engine_internal.store_columns() s
JOIN pg_class c ON c.oid = s.relid
JOIN pg_namespace n ON n.oid = c.relnamespace
LEFT JOIN google_columnar_engine_internal.refreshes r ON r.relid = s.relid
GROUP BY n.nspname, c.relname, c.oid;

CREATE VIEW g_columnar_recommended_columns AS
SELECT current_database()::name AS database_name, n.nspname AS schema_name, c.relname AS relation_name, a.attname AS column_name
FROM google_columnar_engine_internal.recommended r
JOIN pg_class c ON c.oid = r.relid
JOIN pg_namespace n ON n.oid = c.relnamespace
JOIN pg_attribute a ON a.attrelid = r.relid AND a.attnum = r.attnum AND NOT a.attisdropped;

CREATE VIEW g_columnar_indexes AS
SELECT current_database()::name AS database_name, n.nspname AS schema_name, c.relname AS index_name, 'Usable'::name AS status,
	pg_relation_size(c.oid) AS size,
	1::bigint AS total_partition_count, 0::bigint AS non_leaf_partition_count, 1::bigint AS leaf_partition_count,
	0::bigint AS invalid_block_count,
	(pg_relation_size(c.oid) / current_setting('block_size')::bigint) AS block_count_in_cc,
	(pg_relation_size(c.oid) / current_setting('block_size')::bigint) AS total_block_count,
	i.created AS creation_time,
	0::bigint AS auto_refresh_trigger_count, 0::bigint AS auto_refresh_failure_count,
	NULL::bigint AS auto_refresh_trigger_timestamp, NULL::bigint AS auto_refresh_start_timestamp, NULL::bigint AS auto_refresh_end_timestamp,
	'NONE YET'::text AS auto_refresh_recent_status
FROM google_columnar_engine_internal.indexes i
JOIN pg_class c ON c.oid = i.indexrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE i.started = pg_postmaster_start_time();

-- g_columnar_virtual_columns (add-frequent-expressions): a row an expression.
CREATE VIEW g_columnar_virtual_columns AS
SELECT 'expression'::text AS category, current_database()::name AS database_name,
	ARRAY[n.nspname]::name[] AS schemas, ARRAY[c.relname]::name[] AS relations,
	v.expression AS description, v.data_type AS column_data_type, 'Usable'::text AS status,
	a.last_accessed_time, coalesce(a.num_times_accessed, 0)::bigint AS num_times_accessed
FROM google_columnar_engine_internal.virtual_columns v
JOIN pg_class c ON c.oid = v.relid
JOIN pg_namespace n ON n.oid = c.relnamespace
LEFT JOIN google_columnar_engine_internal.virtual_column_accesses() a ON a.id = v.id
WHERE v.started = pg_postmaster_start_time();

-- g_columnar_stat_statements (monitor-tune): "requires the
-- pg_stat_statements extension".
CREATE VIEW g_columnar_stat_statements AS
SELECT s.* FROM google_columnar_engine_internal.stat_statements() s
WHERE EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_stat_statements');

-- g_columnar_schedules (manage-content-recommendations): the scheduled
-- jobs of this database.
CREATE VIEW g_columnar_schedules AS
SELECT schedule_name, schedule, last_run_start_time, last_run_end_time, next_run_time, run_count, last_run_status
FROM google_columnar_engine_internal.schedules();

GRANT SELECT ON g_columnar_columns, g_columnar_relations, g_columnar_recommended_columns, g_columnar_indexes,
	g_columnar_virtual_columns, g_columnar_stat_statements, g_columnar_schedules TO PUBLIC;
