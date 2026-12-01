-- CloudBurrow's google_db_advisor 1.1 (#2317): AlloyDB's index advisor
-- (use-index-advisor, index-advisor-overview, reference/index-advisor-flags;
-- read 2026-12-01). The tracked queries are pg_stat_statements' (preloaded
-- on every server) of this database, normalized, "all literals removed";
-- google_db_advisor_reset() empties the collection by counting only the
-- executions after it. An analysis takes the top_k_slowest_statements by
-- total execution time, plans each (a generic plan: its parameters
-- unknown), and for each sequential scan with a filter tries B-tree
-- indexes on the filter's columns, at most max_index_width wide, as
-- HypoPG's hypothetical indexes (hypopg's library, #2311), keeping each
-- statement's best one that makes its plan cheaper; a statement that
-- orders a large table by a vector distance gets a ScaNN index
-- (vector_index). The google_columnar_engine library's job scheduler runs
-- the analysis every auto_advisor_schedule (enable_auto_advisor).
\echo Use "CREATE EXTENSION google_db_advisor" to load this file. \quit

CREATE SCHEMA google_db_advisor_internal;
GRANT USAGE ON SCHEMA google_db_advisor_internal TO PUBLIC;

-- HypoPG's functions, from its library, so that the database needs no
-- hypopg extension.
CREATE FUNCTION google_db_advisor_internal.hypo_create(IN sql_order text, OUT indexrelid oid, OUT indexname text)
	RETURNS SETOF record LANGUAGE C STRICT VOLATILE AS '$libdir/hypopg', 'hypopg_create_index';
CREATE FUNCTION google_db_advisor_internal.hypo_reset() RETURNS void
	LANGUAGE C VOLATILE AS '$libdir/hypopg', 'hypopg_reset';
CREATE FUNCTION google_db_advisor_internal.hypo_size(IN indexid oid) RETURNS bigint
	LANGUAGE C STRICT VOLATILE AS '$libdir/hypopg', 'hypopg_relation_size';
-- pg_stat_statements' statements (its 1.9 interface, which PostgreSQL 14
-- to 18's library all have), so that the database needs no
-- pg_stat_statements extension.
CREATE FUNCTION google_db_advisor_internal.statements(IN showtext boolean,
	OUT userid oid, OUT dbid oid, OUT toplevel bool, OUT queryid bigint, OUT query text,
	OUT plans int8, OUT total_plan_time float8, OUT min_plan_time float8, OUT max_plan_time float8,
	OUT mean_plan_time float8, OUT stddev_plan_time float8,
	OUT calls int8, OUT total_exec_time float8, OUT min_exec_time float8, OUT max_exec_time float8,
	OUT mean_exec_time float8, OUT stddev_exec_time float8,
	OUT rows int8, OUT shared_blks_hit int8, OUT shared_blks_read int8, OUT shared_blks_dirtied int8,
	OUT shared_blks_written int8, OUT local_blks_hit int8, OUT local_blks_read int8, OUT local_blks_dirtied int8,
	OUT local_blks_written int8, OUT temp_blks_read int8, OUT temp_blks_written int8,
	OUT blk_read_time float8, OUT blk_write_time float8, OUT wal_records int8, OUT wal_fpi int8, OUT wal_bytes numeric)
	RETURNS SETOF record LANGUAGE C STRICT VOLATILE AS '$libdir/pg_stat_statements', 'pg_stat_statements_1_9';
REVOKE ALL ON FUNCTION google_db_advisor_internal.statements(boolean) FROM PUBLIC;

-- The executions counted before the last google_db_advisor_reset().
CREATE TABLE google_db_advisor_internal.baseline (
	userid oid NOT NULL,
	queryid bigint NOT NULL,
	calls bigint NOT NULL,
	total_exec_time float8 NOT NULL,
	PRIMARY KEY (userid, queryid)
);
-- The last analysis: each statement's recommended index, and each index.
CREATE TABLE google_db_advisor_internal.report (
	userid oid NOT NULL,
	queryid bigint NOT NULL,
	recommended_index text NOT NULL,
	PRIMARY KEY (userid, queryid)
);
CREATE TABLE google_db_advisor_internal.indexes (
	index text PRIMARY KEY,
	estimated_storage_size_in_mb bigint NOT NULL
);
REVOKE ALL ON ALL TABLES IN SCHEMA google_db_advisor_internal FROM PUBLIC;

-- sees_all is whether the caller sees every user's recommendations: postgres
-- and alloydbsuperuser's members do; other users "only see recommendations
-- for queries issued by the current database user".
CREATE FUNCTION google_db_advisor_internal.sees_all() RETURNS boolean
	LANGUAGE sql STABLE SET search_path = pg_catalog, pg_temp AS $$
	SELECT (SELECT rolsuper FROM pg_roles WHERE rolname = session_user)
		OR (EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'alloydbsuperuser') AND pg_has_role(session_user, 'alloydbsuperuser', 'MEMBER'))
$$;

-- workload is the tracked statements of this database since the last
-- reset that the caller may see.
CREATE FUNCTION google_db_advisor_internal.workload()
	RETURNS TABLE (userid oid, queryid bigint, query text, calls bigint, total_exec_time float8)
	LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
	SELECT s.userid, s.queryid, s.query, (sum(s.calls) - coalesce(max(b.calls), 0))::bigint,
		sum(s.total_exec_time) - coalesce(max(b.total_exec_time), 0)
	FROM google_db_advisor_internal.statements(true) s
	LEFT JOIN google_db_advisor_internal.baseline b ON b.userid = s.userid AND b.queryid = s.queryid
	WHERE s.dbid = (SELECT oid FROM pg_database WHERE datname = current_database())
		AND s.queryid IS NOT NULL
		AND length(s.query) <= coalesce(nullif(current_setting('google_db_advisor.max_statement_length', true), '')::int, 102400)
		AND (google_db_advisor_internal.sees_all() OR s.userid = (SELECT oid FROM pg_roles WHERE rolname = session_user))
		AND s.query !~* '(google_db_advisor|google_columnar_engine|hypopg|pg_stat_statements|cloudburrow-insights)'
	GROUP BY s.userid, s.queryid, s.query
	HAVING sum(s.calls) - coalesce(max(b.calls), 0) > 0
$$;

-- explain_cost is query's generic plan's cost and JSON plan, or NULL when it
-- cannot be planned here.
-- It runs as the caller, with the caller's search_path, as the statement
-- was run.
CREATE FUNCTION google_db_advisor_internal.explain(query text, OUT cost float8, OUT plan jsonb)
	LANGUAGE plpgsql VOLATILE AS $$
DECLARE
	nparams int := coalesce((SELECT max(m[1]::int) FROM regexp_matches(query, '\$([0-9]+)', 'g') m), 0);
	j json;
BEGIN
	IF current_setting('server_version_num')::int >= 160000 THEN
		EXECUTE 'EXPLAIN (GENERIC_PLAN, VERBOSE, FORMAT JSON) ' || query INTO j;
	ELSIF nparams = 0 THEN
		EXECUTE 'EXPLAIN (VERBOSE, FORMAT JSON) ' || query INTO j;
	ELSE
		EXECUTE 'PREPARE google_db_advisor_q AS ' || query;
		PERFORM set_config('plan_cache_mode', 'force_generic_plan', true);
		EXECUTE 'EXPLAIN (VERBOSE, FORMAT JSON) EXECUTE google_db_advisor_q(' ||
			array_to_string(array_fill('NULL'::text, ARRAY[nparams]), ', ') || ')' INTO j;
		DEALLOCATE google_db_advisor_q;
	END IF;
	plan := (j::jsonb) -> 0 -> 'Plan';
	cost := (plan ->> 'Total Cost')::float8;
EXCEPTION WHEN OTHERS THEN
	BEGIN
		DEALLOCATE google_db_advisor_q;
	EXCEPTION WHEN OTHERS THEN
		NULL;
	END;
	cost := NULL;
	plan := NULL;
END
$$;

CREATE FUNCTION google_db_advisor_internal.quote(name text) RETURNS text
	LANGUAGE sql IMMUTABLE AS $$ SELECT '"' || replace(name, '"', '""') || '"' $$;

-- save records a statement's recommended index; begin_analysis empties the
-- caller's report; finish drops the indexes no statement recommends.
CREATE FUNCTION google_db_advisor_internal.save(uid oid, qid bigint, ddl text, size bigint) RETURNS void
	LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
BEGIN
	IF NOT google_db_advisor_internal.sees_all() AND uid <> (SELECT oid FROM pg_roles WHERE rolname = session_user) THEN
		RETURN;
	END IF;
	INSERT INTO google_db_advisor_internal.report VALUES (uid, qid, ddl)
		ON CONFLICT (userid, queryid) DO UPDATE SET recommended_index = excluded.recommended_index;
	INSERT INTO google_db_advisor_internal.indexes VALUES (ddl, size)
		ON CONFLICT (index) DO UPDATE SET estimated_storage_size_in_mb = excluded.estimated_storage_size_in_mb;
END
$$;
CREATE FUNCTION google_db_advisor_internal.begin_analysis() RETURNS void
	LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
	DELETE FROM google_db_advisor_internal.report r
		WHERE google_db_advisor_internal.sees_all() OR r.userid = (SELECT oid FROM pg_roles WHERE rolname = session_user)
$$;
CREATE FUNCTION google_db_advisor_internal.finish() RETURNS void
	LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
	DELETE FROM google_db_advisor_internal.indexes i
		WHERE NOT EXISTS (SELECT 1 FROM google_db_advisor_internal.report r WHERE r.recommended_index = i.index)
$$;

-- vector_index is a ScaNN index for a statement's plan, when it orders a
-- sequential scan of a table of at least 10,000 rows (ScaNN's automatic
-- mode's least) by a vector distance (<-> L2, <=> cosine, <#> dot
-- product) of a vector column no ScaNN index has, with its size in MB:
-- enable_vector_index_advisor's "Recommends ScaNN vector indexes depending
-- on the workload", which needs the alloydb_scann extension.
CREATE FUNCTION google_db_advisor_internal.vector_index(plan jsonb, OUT ddl text, OUT size bigint)
	LANGUAGE plpgsql STABLE AS $$
DECLARE
	node jsonb;
	scan jsonb;
	m text[];
	rel oid;
	att record;
BEGIN
	IF coalesce(current_setting('google_db_advisor.enable_vector_index_advisor', true), 'on') <> 'on'
		OR NOT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'alloydb_scann') THEN
		RETURN;
	END IF;
	FOR node IN SELECT x FROM jsonb_path_query(plan, 'strict $.** ? (@."Node Type" == "Sort" || @."Node Type" == "Incremental Sort")') x LOOP
		m := regexp_match(node -> 'Sort Key' ->> 0, '^\(*(?:[^ .()]+\.)?"?([^ "().]+)"?\s*(<->|<=>|<#>)');
		CONTINUE WHEN m IS NULL;
		FOR scan IN SELECT x FROM jsonb_path_query(node, 'strict $.** ? (@."Node Type" == "Seq Scan")') x LOOP
			rel := to_regclass(google_db_advisor_internal.quote(scan ->> 'Schema') || '.' || google_db_advisor_internal.quote(scan ->> 'Relation Name'));
			CONTINUE WHEN rel IS NULL OR (SELECT reltuples FROM pg_class WHERE oid = rel) < 10000;
			SELECT a.attnum, a.atttypmod INTO att FROM pg_attribute a
				WHERE a.attrelid = rel AND a.attname = m[1] AND NOT a.attisdropped AND a.atttypid = (SELECT t.oid FROM pg_type t JOIN pg_extension e ON e.extnamespace = t.typnamespace
					WHERE e.extname = 'vector' AND t.typname = 'vector');
			CONTINUE WHEN att IS NULL OR att.attnum IS NULL;
			CONTINUE WHEN EXISTS (SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_am am ON am.oid = c.relam
				WHERE i.indrelid = rel AND am.amname = 'scann' AND att.attnum = ANY (i.indkey::int2[]));
			ddl := 'CREATE INDEX ON ' || google_db_advisor_internal.quote(scan ->> 'Schema') || '.' ||
				google_db_advisor_internal.quote(scan ->> 'Relation Name') || ' USING scann (' ||
				google_db_advisor_internal.quote(m[1]) || ' ' ||
				CASE m[2] WHEN '<->' THEN 'l2' WHEN '<=>' THEN 'cosine' ELSE 'dot_product' END || ')';
			size := greatest(1, ceil((SELECT reltuples FROM pg_class WHERE oid = rel) *
				(greatest(att.atttypmod, 1) * 4 + 24) / 1048576.0))::bigint;
			RETURN;
		END LOOP;
	END LOOP;
END
$$;

-- The analysis runs as the caller, so that it plans each statement as the
-- caller may: a statement of another user's tables the caller cannot read
-- is passed over.
CREATE FUNCTION google_db_advisor_recommend_indexes()
	RETURNS TABLE (index text, estimated_storage_size_in_mb bigint)
	LANGUAGE plpgsql AS $$
DECLARE
	top int := coalesce(nullif(current_setting('google_db_advisor.top_k_slowest_statements', true), '')::int, 100);
	width int := greatest(coalesce(nullif(current_setting('google_db_advisor.max_index_width', true), '')::int, 2), 1);
	st record;
	scan jsonb;
	base record;
	tried record;
	col text;
	rel oid;
	cols text[];
	cand text[];
	ddl text;
	best_ddl text;
	best_cost float8;
	best_size bigint;
	h record;
	n int;
BEGIN
	IF coalesce(current_setting('google_db_advisor.enabled', true), 'on') <> 'on' THEN
		RAISE EXCEPTION 'the index advisor is not enabled on this instance'
			USING ERRCODE = 'object_not_in_prerequisite_state', HINT = 'Set the database flag google_db_advisor.enabled to on.';
	END IF;
	PERFORM google_db_advisor_internal.begin_analysis();
	FOR st IN SELECT * FROM google_db_advisor_internal.workload() w
		WHERE w.query ~* '^\s*(select|with|update|delete)\M' ORDER BY w.total_exec_time DESC LIMIT top
	LOOP
		SELECT * INTO base FROM google_db_advisor_internal.explain(st.query);
		CONTINUE WHEN base.cost IS NULL;
		best_ddl := NULL;
		best_cost := base.cost * 0.9;
		FOR scan IN SELECT x FROM jsonb_path_query(base.plan, 'strict $.** ? (@."Node Type" == "Seq Scan" && exists(@."Filter"))') x LOOP
			rel := to_regclass(google_db_advisor_internal.quote(scan ->> 'Schema') || '.' || google_db_advisor_internal.quote(scan ->> 'Relation Name'));
			CONTINUE WHEN rel IS NULL;
			-- The filter's columns, in the order the table has them.
			cols := ARRAY(SELECT a.attname::text FROM pg_attribute a
				WHERE a.attrelid = rel AND a.attnum > 0 AND NOT a.attisdropped
				AND (scan ->> 'Filter') ~ ('(^|[^A-Za-z0-9_$"])(' || regexp_replace(a.attname, '([^A-Za-z0-9_])', '\\\1', 'g') || '|' ||
					regexp_replace(google_db_advisor_internal.quote(a.attname), '([^A-Za-z0-9_])', '\\\1', 'g') || ')($|[^A-Za-z0-9_$"])')
				ORDER BY a.attnum);
			CONTINUE WHEN cardinality(cols) = 0;
			FOR n IN 1 .. least(width, cardinality(cols)) LOOP
				FOREACH col IN ARRAY cols LOOP
					cand := CASE WHEN n = 1 THEN ARRAY[col] ELSE (ARRAY[col] || ARRAY(SELECT x FROM unnest(cols) x WHERE x <> col))[1:n] END;
					ddl := 'CREATE INDEX ON ' || google_db_advisor_internal.quote(scan ->> 'Schema') || '.' ||
						google_db_advisor_internal.quote(scan ->> 'Relation Name') || '(' ||
						array_to_string(ARRAY(SELECT google_db_advisor_internal.quote(c) FROM unnest(cand) c), ', ') || ')';
					PERFORM google_db_advisor_internal.hypo_reset();
					SELECT * INTO h FROM google_db_advisor_internal.hypo_create(ddl);
					SELECT * INTO tried FROM google_db_advisor_internal.explain(st.query);
					IF tried.cost IS NOT NULL AND tried.cost < best_cost THEN
						best_cost := tried.cost;
						best_ddl := ddl;
						best_size := ceil(google_db_advisor_internal.hypo_size(h.indexrelid) / 1048576.0)::bigint;
					END IF;
				END LOOP;
			END LOOP;
		END LOOP;
		PERFORM google_db_advisor_internal.hypo_reset();
		IF best_ddl IS NULL THEN
			SELECT * INTO h FROM google_db_advisor_internal.vector_index(base.plan);
			best_ddl := h.ddl;
			best_size := h.size;
		END IF;
		CONTINUE WHEN best_ddl IS NULL;
		PERFORM google_db_advisor_internal.save(st.userid, st.queryid, best_ddl, best_size);
	END LOOP;
	PERFORM google_db_advisor_internal.finish();
	RETURN QUERY SELECT v.index, v.estimated_storage_size_in_mb FROM google_db_advisor_internal.recommended() v;
END
$$;

-- recommended are the indexes the caller may see, with the number of
-- its statements each speeds up.
CREATE FUNCTION google_db_advisor_internal.recommended()
	RETURNS TABLE (index text, estimated_storage_size_in_mb bigint, number_of_queries bigint)
	LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
	SELECT i.index, i.estimated_storage_size_in_mb, count(*)
	FROM google_db_advisor_internal.indexes i
	JOIN google_db_advisor_internal.report r ON r.recommended_index = i.index
	WHERE google_db_advisor_internal.sees_all() OR r.userid = (SELECT oid FROM pg_roles WHERE rolname = session_user)
	GROUP BY i.index, i.estimated_storage_size_in_mb
$$;

CREATE FUNCTION google_db_advisor_internal.report_rows()
	RETURNS TABLE (query_id bigint, recommended_indexes text)
	LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
	SELECT r.queryid, r.recommended_index FROM google_db_advisor_internal.report r
	WHERE google_db_advisor_internal.sees_all() OR r.userid = (SELECT oid FROM pg_roles WHERE rolname = session_user)
$$;

CREATE FUNCTION google_db_advisor_reset() RETURNS void
	LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
BEGIN
	INSERT INTO google_db_advisor_internal.baseline
		SELECT s.userid, s.queryid, sum(s.calls), sum(s.total_exec_time)
		FROM google_db_advisor_internal.statements(false) s
		WHERE s.dbid = (SELECT oid FROM pg_database WHERE datname = current_database()) AND s.queryid IS NOT NULL
			AND (google_db_advisor_internal.sees_all() OR s.userid = (SELECT oid FROM pg_roles WHERE rolname = session_user))
		GROUP BY s.userid, s.queryid
		ON CONFLICT (userid, queryid) DO UPDATE SET calls = excluded.calls, total_exec_time = excluded.total_exec_time;
	DELETE FROM google_db_advisor_internal.report r
		WHERE google_db_advisor_internal.sees_all() OR r.userid = (SELECT oid FROM pg_roles WHERE rolname = session_user);
	DELETE FROM google_db_advisor_internal.indexes i WHERE NOT EXISTS (SELECT 1 FROM google_db_advisor_internal.report r WHERE r.recommended_index = i.index);
END
$$;

CREATE VIEW google_db_advisor_recommended_indexes AS
	SELECT index, estimated_storage_size_in_mb, number_of_queries FROM google_db_advisor_internal.recommended();
CREATE VIEW google_db_advisor_workload_report AS
	SELECT query_id, recommended_indexes FROM google_db_advisor_internal.report_rows();
CREATE VIEW google_db_advisor_workload_statements AS
	SELECT queryid AS query_id, query, userid AS user_id, calls AS execution_count, total_exec_time AS total_exec_time_in_ms
	FROM google_db_advisor_internal.workload();
GRANT SELECT ON google_db_advisor_recommended_indexes, google_db_advisor_workload_report, google_db_advisor_workload_statements TO PUBLIC;
