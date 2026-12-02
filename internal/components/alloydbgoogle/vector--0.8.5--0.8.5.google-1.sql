-- CloudBurrow's AlloyDB pgvector additions (#2317): pgvector 0.8.5 as
-- AlloyDB's "0.8.5.google-1" (reference/extensions), with the recall
-- evaluator of ai/measure-vector-query-recall (read 2026-12-02), which
-- Google's vector extension has from 0.8.0.google-3. versions.sh makes
-- vector--0.8.5.google-1.sql (and 0.8.0.google-3's) from pgvector's
-- vector--0.8.5.sql and this file.
\echo Use "ALTER EXTENSION vector UPDATE TO '0.8.5.google-1'" to load this file. \quit

-- evaluate_query_recall(ann_query, configurations, index_methods): the
-- recall of an ANN query on each index method's index, the share of the
-- ground truth (the query run with no vector index, a sequential scan's
-- exact answer) that the index scan returned, with both runs' times in
-- milliseconds. The configurations (query-time settings such as
-- scann.num_leaves_to_search or hnsw.ef_search) apply to both runs and are
-- undone after: the session's settings are untouched. Each method's run
-- sees only that method's vector indexes (alloydb_scann's planner hook,
-- scann_internal.recall_index_method); when its plan uses none, the
-- recall is 1, with Google's notice.
CREATE FUNCTION evaluate_query_recall(
	ann_query text,
	vector_search_configurations json DEFAULT NULL,
	index_methods text[] DEFAULT ARRAY['scann'])
RETURNS TABLE (id int, query text, configurations json, recall float8,
	ann_execution_time float8, ground_truth_execution_time float8, index_type text)
LANGUAGE plpgsql VOLATILE AS $fn$
DECLARE
	q text := regexp_replace(ann_query, '[;[:space:]]+$', '');
	methods text[] := coalesce(index_methods, ARRAY['scann']);
	m text;
	n int := 0;
	truth text[];
	ann text[];
	t0 timestamptz;
	gt_ms float8;
	ann_ms float8;
	plan json;
	used boolean;
	hit bigint;
	kv record;
BEGIN
	IF q IS NULL OR q = '' THEN
		RAISE EXCEPTION 'ann_query must not be empty' USING ERRCODE = 'invalid_parameter_value';
	END IF;
	IF cardinality(methods) IS NULL OR cardinality(methods) = 0 THEN
		methods := ARRAY['scann'];
	END IF;
	FOREACH m IN ARRAY methods LOOP
		IF m IS NULL OR lower(m) NOT IN ('scann', 'hnsw', 'ivf', 'ivfflat') THEN
			RAISE EXCEPTION 'invalid index method "%"', m USING ERRCODE = 'invalid_parameter_value',
				HINT = 'index_methods must be a subset of {scann, hnsw, ivf, ivfflat}.';
		END IF;
	END LOOP;

	-- The ground truth: no vector index, the exact nearest neighbours.
	BEGIN
		PERFORM set_config('scann_internal.recall_index_method', 'none', true);
		IF vector_search_configurations IS NOT NULL THEN
			FOR kv IN SELECT * FROM json_each_text(vector_search_configurations) LOOP
				PERFORM set_config(kv.key, kv.value, true);
			END LOOP;
		END IF;
		t0 := clock_timestamp();
		EXECUTE format('SELECT array_agg(to_jsonb(s)::text) FROM (%s) s', q) INTO truth;
		gt_ms := extract(epoch FROM clock_timestamp() - t0) * 1000;
		RAISE EXCEPTION USING ERRCODE = 'VR001';
	EXCEPTION WHEN SQLSTATE 'VR001' THEN
		NULL;
	END;

	FOREACH m IN ARRAY methods LOOP
		m := lower(m);
		n := n + 1;
		BEGIN
			PERFORM set_config('scann_internal.recall_index_method', m, true);
			IF vector_search_configurations IS NOT NULL THEN
				FOR kv IN SELECT * FROM json_each_text(vector_search_configurations) LOOP
					PERFORM set_config(kv.key, kv.value, true);
				END LOOP;
			END IF;
			EXECUTE 'EXPLAIN (FORMAT JSON) ' || q INTO plan;
			SELECT EXISTS (
				SELECT 1
				FROM (SELECT jsonb_path_query(plan::jsonb, 'strict $.**."Index Name"') #>> '{}' AS name
					  UNION ALL
					  SELECT substring(jsonb_path_query(plan::jsonb, 'strict $.**."Execution Strategy"') #>> '{}' FROM ' on ([^ ]+)$')) i
				JOIN pg_class c ON c.relname = i.name AND c.relkind = 'i'
				JOIN pg_am a ON a.oid = c.relam
				WHERE a.amname = m) INTO used;
			t0 := clock_timestamp();
			EXECUTE format('SELECT array_agg(to_jsonb(s)::text) FROM (%s) s', q) INTO ann;
			ann_ms := extract(epoch FROM clock_timestamp() - t0) * 1000;
			RAISE EXCEPTION USING ERRCODE = 'VR001';
		EXCEPTION WHEN SQLSTATE 'VR001' THEN
			NULL;
		END;
		IF NOT used OR coalesce(cardinality(truth), 0) = 0 THEN
			recall := 1;
			RAISE NOTICE 'Recall is 1. This might mean that the vector index is not present on the table or index scan not chosen during query execution.';
		ELSE
			SELECT coalesce(sum(least(a.c, b.c)), 0) INTO hit
			FROM (SELECT x, count(*) AS c FROM unnest(ann) x GROUP BY x) a
			JOIN (SELECT x, count(*) AS c FROM unnest(truth) x GROUP BY x) b USING (x);
			recall := hit::float8 / cardinality(truth);
		END IF;
		id := n;
		query := ann_query;
		configurations := vector_search_configurations;
		ann_execution_time := round(ann_ms::numeric, 3)::float8;
		ground_truth_execution_time := round(gt_ms::numeric, 3)::float8;
		index_type := m;
		RETURN NEXT;
	END LOOP;
END
$fn$;
