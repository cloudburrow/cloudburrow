-- CloudBurrow's vector_assist (#2317), written from Google's
-- ai/vector-assist-overview, ai/use-vector-assist and
-- reference/ai/vector-assist (read 2026-12-02): a vector spec declares a
-- table's vector search workload, and recommendations, SQL each, deploy
-- it. PostgreSQL 17 and later, HNSW and IVFFlat (pgvector's) only, as
-- Google's. The tuning is CloudBurrow's own (Google does not document its
-- algorithm): define_spec builds each candidate index inside a
-- subtransaction it rolls back, measures the recall of nearest-neighbour
-- searches for rows of the table against exact ones, and recommends the
-- cheapest build parameters and the smallest ef_search (or probes) that
-- reach target_recall, or the best it found.
\echo Use "CREATE EXTENSION vector_assist" to load this file. \quit

CREATE TABLE vector_assist.vector_specs (
	spec_id text PRIMARY KEY,
	table_name text NOT NULL,
	schema_name text NOT NULL,
	vector_column_name text,
	text_column_name text,
	vector_index_type text NOT NULL,
	embeddings_available boolean NOT NULL,
	embedding_model text,
	num_vectors bigint,
	dimensionality int,
	distance_func text NOT NULL,
	quantization text NOT NULL,
	prefilter_column_names text[],
	memory_budget_kb int,
	target_recall float8 NOT NULL,
	target_top_k int NOT NULL,
	tune_vector_index boolean NOT NULL,
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE vector_assist.recommendations (
	recommendation_id text PRIMARY KEY,
	vector_spec_id text NOT NULL REFERENCES vector_assist.vector_specs (spec_id) ON DELETE CASCADE,
	table_name text NOT NULL,
	schema_name text NOT NULL,
	query text NOT NULL,
	recommendation text NOT NULL,
	applied boolean NOT NULL DEFAULT false,
	modified boolean NOT NULL DEFAULT false,
	created_at timestamptz NOT NULL DEFAULT now(),
	step int NOT NULL
);

GRANT USAGE ON SCHEMA vector_assist TO PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON vector_assist.vector_specs, vector_assist.recommendations TO PUBLIC;

-- The vector_assist.enabled flag (reference/alloydb-flags: on by default).
CREATE FUNCTION vector_assist._check_enabled() RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
	IF coalesce(current_setting('vector_assist.enabled', true), 'on') IN ('off', 'false', '0') THEN
		RAISE EXCEPTION 'vector assist is disabled'
			USING ERRCODE = 'object_not_in_prerequisite_state', HINT = 'Set the vector_assist.enabled flag to on.';
	END IF;
END $$;

-- The schema the vector extension is in (it is relocatable).
CREATE FUNCTION vector_assist._vector_schema() RETURNS text
LANGUAGE sql STABLE AS $$
	SELECT n.nspname::text FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace WHERE e.extname = 'vector'
$$;

-- Each distance's operator and operator class suffix.
CREATE FUNCTION vector_assist._operator(distance_func text) RETURNS text
LANGUAGE sql IMMUTABLE AS $$
	SELECT CASE distance_func WHEN 'cosine' THEN '<=>' WHEN 'ip' THEN '<#>' WHEN 'l2' THEN '<->' WHEN 'l1' THEN '<+>'
		WHEN 'hamming' THEN '<~>' WHEN 'jaccard' THEN '<%>' END
$$;

-- The spec's indexed expression of col (quantization's cast) and its
-- operator class.
CREATE FUNCTION vector_assist._index_expr(s vector_assist.vector_specs, OUT expr text, OUT opclass text)
LANGUAGE plpgsql STABLE AS $$
DECLARE
	col text := quote_ident(coalesce(s.vector_column_name, s.text_column_name || '_embedding'));
	vs text := quote_ident(vector_assist._vector_schema());
BEGIN
	CASE s.quantization
	WHEN 'none' THEN
		expr := col;
		opclass := 'vector_' || s.distance_func || '_ops';
	WHEN 'halfvec' THEN
		expr := format('(%s::%s.halfvec(%s))', col, vs, s.dimensionality);
		opclass := 'halfvec_' || s.distance_func || '_ops';
	ELSE
		expr := format('(%s.binary_quantize(%s)::bit(%s))', vs, col, s.dimensionality);
		opclass := 'bit_' || s.distance_func || '_ops';
	END CASE;
END $$;

-- The search vector v in the spec's quantization.
CREATE FUNCTION vector_assist._query_expr(s vector_assist.vector_specs, v text) RETURNS text
LANGUAGE plpgsql STABLE AS $$
DECLARE
	vs text := quote_ident(vector_assist._vector_schema());
BEGIN
	RETURN CASE s.quantization
		WHEN 'none' THEN format('%s::%s.vector', v, vs)
		WHEN 'halfvec' THEN format('%s::%s.halfvec(%s)', v, vs, s.dimensionality)
		ELSE format('%s.binary_quantize(%s::%s.vector)::bit(%s)', vs, v, vs, s.dimensionality) END;
END $$;

-- The average recall@k of searches for sample rows' own vectors with
-- method's index, under setting = value, against the exact answers;
-- filters, a WHERE clause, restricts both.
CREATE FUNCTION vector_assist._measure(s vector_assist.vector_specs, method text, setting text, value int, samples text[],
	filters text DEFAULT '')
RETURNS float8
LANGUAGE plpgsql AS $$
DECLARE
	ie record := vector_assist._index_expr(s);
	op text := vector_assist._operator(s.distance_func);
	rel text := format('%I.%I', s.schema_name, s.table_name);
	v text;
	truth tid[];
	ann tid[];
	total float8 := 0;
	n int := 0;
BEGIN
	FOREACH v IN ARRAY samples LOOP
		PERFORM set_config('scann_internal.recall_index_method', 'none', true);
		EXECUTE format('SELECT array_agg(ctid) FROM (SELECT ctid FROM %s%s ORDER BY %s %s %s LIMIT %s) x',
			rel, filters, ie.expr, op, vector_assist._query_expr(s, quote_literal(v)), s.target_top_k) INTO truth;
		PERFORM set_config('scann_internal.recall_index_method', method, true);
		PERFORM set_config(setting, value::text, true);
		EXECUTE format('SELECT array_agg(ctid) FROM (SELECT ctid FROM %s%s ORDER BY %s %s %s LIMIT %s) x',
			rel, filters, ie.expr, op, vector_assist._query_expr(s, quote_literal(v)), s.target_top_k) INTO ann;
		PERFORM set_config('scann_internal.recall_index_method', '', true);
		IF coalesce(cardinality(truth), 0) > 0 THEN
			total := total + (SELECT count(*) FROM unnest(ann) a WHERE a = ANY (truth))::float8 / cardinality(truth);
			n := n + 1;
		END IF;
	END LOOP;
	RETURN CASE WHEN n = 0 THEN 1 ELSE total / n END;
END $$;

-- Tunes one candidate index: builds it in a subtransaction it rolls back
-- and answers the smallest query setting reaching the target recall, or
-- the best one, with its recall.
CREATE FUNCTION vector_assist._tune(s vector_assist.vector_specs, with_clause text, OUT setting_value int, OUT recall float8)
LANGUAGE plpgsql AS $$
DECLARE
	ie record := vector_assist._index_expr(s);
	samples text[];
	cand int[];
	c int;
	r float8;
	setting text := CASE s.vector_index_type WHEN 'hnsw' THEN 'hnsw.ef_search' ELSE 'ivfflat.probes' END;
	lists int;
BEGIN
	EXECUTE format('SELECT array_agg(v::text) FROM (SELECT %I AS v FROM %I.%I WHERE %I IS NOT NULL ORDER BY md5(ctid::text) LIMIT 10) x',
		coalesce(s.vector_column_name, s.text_column_name || '_embedding'), s.schema_name, s.table_name,
		coalesce(s.vector_column_name, s.text_column_name || '_embedding')) INTO samples;
	IF s.vector_index_type = 'hnsw' THEN
		cand := ARRAY[10, 20, 40, 64, 100, 150, 200, 300, 400, 600, 800, 1000];
	ELSE
		lists := substring(with_clause FROM 'lists = ([0-9]+)')::int;
		SELECT array_agg(p ORDER BY p) INTO cand FROM (SELECT DISTINCT least(lists, 1 << g) AS p FROM generate_series(0, 15) g) x;
	END IF;
	recall := -1;
	BEGIN
		EXECUTE format('CREATE INDEX vector_assist_candidate ON %I.%I USING %s (%s %s) %s',
			s.schema_name, s.table_name, s.vector_index_type, ie.expr, ie.opclass, with_clause);
		FOREACH c IN ARRAY cand LOOP
			r := vector_assist._measure(s, s.vector_index_type, setting, c, samples);
			IF r > recall THEN
				recall := r;
				setting_value := c;
			END IF;
			EXIT WHEN r >= s.target_recall;
		END LOOP;
		RAISE EXCEPTION USING ERRCODE = 'VA001';
	EXCEPTION WHEN SQLSTATE 'VA001' THEN
		NULL;
	END;
END $$;

-- Generates spec_id's recommendations, replacing its earlier ones.
CREATE FUNCTION vector_assist._recommend(sid text) RETURNS SETOF vector_assist.recommendations
LANGUAGE plpgsql AS $$
#variable_conflict use_variable
DECLARE
	s vector_assist.vector_specs;
	ie record;
	rel text;
	col text;
	steps text[] := '{}';
	why text[] := '{}';
	idxname text;
	with_clause text;
	best_with text;
	best_value int;
	best_recall float8 := -1;
	t record;
	grid text[];
	g text;
	nrows bigint;
	lists int;
	bytes float8;
	setting text;
	vs text := quote_ident(vector_assist._vector_schema());
	pc text;
BEGIN
	SELECT * INTO s FROM vector_assist.vector_specs v WHERE v.spec_id = sid;
	rel := format('%I.%I', s.schema_name, s.table_name);
	col := coalesce(s.vector_column_name, s.text_column_name || '_embedding');
	DELETE FROM vector_assist.recommendations r WHERE r.vector_spec_id = sid;

	-- Embeddings from the text column, with google_ml_integration.
	IF NOT s.embeddings_available THEN
		steps := steps || format('ALTER TABLE %s ADD COLUMN IF NOT EXISTS %I %s.vector(%s)', rel, col, vs, s.dimensionality);
		why := why || format('Add the vector column %I for embeddings of %I (%s dimensions).', col, s.text_column_name, s.dimensionality);
		steps := steps || format('SELECT ai.initialize_embeddings(model_id => %L, table_name => %L, content_column => %L, embedding_column => %L, incremental_refresh_mode => %L)',
			s.embedding_model, rel, s.text_column_name, col, 'transactional');
		why := why || format('Generate the embeddings of %I with the model %s, kept up to date on each insert and update (google_ml_integration''s auto embeddings).',
			s.text_column_name, s.embedding_model);
	END IF;

	IF s.memory_budget_kb IS NOT NULL THEN
		steps := steps || format('SET maintenance_work_mem TO ''%skB''', s.memory_budget_kb);
		why := why || format('Limit the memory the index build uses to the budget of %s kB.', s.memory_budget_kb);
	END IF;

	nrows := coalesce(s.num_vectors, 0);
	ie := vector_assist._index_expr(s);
	IF s.vector_index_type = 'hnsw' THEN
		setting := 'hnsw.ef_search';
		grid := CASE WHEN s.tune_vector_index THEN ARRAY['WITH (m = 16, ef_construction = 64)', 'WITH (m = 24, ef_construction = 96)',
			'WITH (m = 32, ef_construction = 128)', 'WITH (m = 48, ef_construction = 192)', 'WITH (m = 64, ef_construction = 256)']
			ELSE ARRAY['WITH (m = 16, ef_construction = 64)'] END;
	ELSE
		setting := 'ivfflat.probes';
		-- pgvector's guidance: rows / 1000 lists up to 1M rows, sqrt(rows) after.
		lists := greatest(1, CASE WHEN nrows <= 1000000 THEN nrows / 1000 ELSE floor(sqrt(nrows))::bigint END)::int;
		grid := CASE WHEN s.tune_vector_index THEN ARRAY[format('WITH (lists = %s)', lists), format('WITH (lists = %s)', greatest(1, lists / 2)),
			format('WITH (lists = %s)', greatest(1, lists / 4))]
			ELSE ARRAY[format('WITH (lists = %s)', lists)] END;
	END IF;
	IF s.embeddings_available AND nrows > 0 THEN
		FOREACH g IN ARRAY grid LOOP
			t := vector_assist._tune(s, g);
			IF t.recall > best_recall THEN
				best_recall := t.recall;
				best_with := g;
				best_value := t.setting_value;
			END IF;
			EXIT WHEN t.recall >= s.target_recall;
		END LOOP;
	ELSE
		best_with := grid[1];
		best_value := CASE WHEN s.vector_index_type = 'hnsw' THEN 40 ELSE greatest(1, floor(sqrt(lists))::int) END;
	END IF;

	idxname := left(format('%s_%s_%s_idx', s.table_name, col, s.vector_index_type), 63);
	-- The estimated size: each vector at its quantized width, plus HNSW's
	-- 2 * m neighbour links of 6 bytes, or IVFFlat's list pages.
	bytes := nrows * (CASE s.quantization WHEN 'none' THEN 4 * s.dimensionality WHEN 'halfvec' THEN 2 * s.dimensionality
		ELSE ceil(s.dimensionality / 8.0) END + 8 + 8 +
		CASE WHEN s.vector_index_type = 'hnsw' THEN 12 * coalesce(substring(best_with FROM 'm = ([0-9]+)')::int, 16) ELSE 0 END);
	steps := steps || format('CREATE INDEX %I ON %s USING %s (%s %s) %s', idxname, rel, s.vector_index_type, ie.expr, ie.opclass, best_with);
	why := why || format('Create an %s index on %I with %s distance%s, %s. Estimated index size: %s.%s',
		upper(s.vector_index_type), col, s.distance_func,
		CASE s.quantization WHEN 'none' THEN '' ELSE format(' over %s quantized vectors', s.quantization) END,
		regexp_replace(best_with, '^WITH \((.*)\)$', '\1'), pg_size_pretty(bytes::bigint),
		CASE WHEN best_recall < 0 THEN ' Recall was not measured: the table has no vectors yet.'
			WHEN best_recall >= s.target_recall THEN format(' Measured recall@%s: %s, meeting the target of %s.', s.target_top_k, round(best_recall::numeric, 3), s.target_recall)
			ELSE format(' Measured recall@%s: %s, the best reachable; below the target of %s.', s.target_top_k, round(best_recall::numeric, 3), s.target_recall) END);

	IF s.prefilter_column_names IS NOT NULL THEN
		FOREACH pc IN ARRAY s.prefilter_column_names LOOP
			steps := steps || format('CREATE INDEX IF NOT EXISTS %I ON %s (%I)', left(format('%s_%s_idx', s.table_name, pc), 63), rel, pc);
			why := why || format('Create a B-tree index on %I for filtered vector searches that pre-filter on it.', pc);
		END LOOP;
	END IF;

	steps := steps || format('SET %s TO %s', setting, best_value);
	why := why || format('Search with %s = %s for a recall@%s of %s.', setting, best_value, s.target_top_k,
		CASE WHEN best_recall < 0 THEN 'the target' ELSE round(best_recall::numeric, 3)::text END);

	FOR i IN 1 .. cardinality(steps) LOOP
		INSERT INTO vector_assist.recommendations (recommendation_id, vector_spec_id, table_name, schema_name, query, recommendation, step)
		VALUES (sid || '_' || i, sid, s.table_name, s.schema_name, steps[i], why[i], i);
	END LOOP;
	RETURN QUERY SELECT * FROM vector_assist.recommendations r WHERE r.vector_spec_id = sid ORDER BY r.step;
END $$;

-- Checks and completes a spec's fields from its table, then stores it.
CREATE FUNCTION vector_assist._store_spec(s vector_assist.vector_specs, is_new boolean) RETURNS text
LANGUAGE plpgsql AS $$
#variable_conflict use_variable
DECLARE
	relid oid;
	vcols text[];
	typ text;
	typmod int;
	k int := 0;
BEGIN
	IF s.table_name IS NULL THEN
		RAISE EXCEPTION 'table_name is required' USING ERRCODE = 'invalid_parameter_value';
	END IF;
	IF s.schema_name IS NULL THEN
		relid := to_regclass(quote_ident(s.table_name));
		IF relid IS NULL THEN
			RAISE EXCEPTION 'relation "%" does not exist', s.table_name USING ERRCODE = 'undefined_table';
		END IF;
		SELECT ns.nspname INTO s.schema_name FROM pg_class c JOIN pg_namespace ns ON ns.oid = c.relnamespace WHERE c.oid = relid;
	ELSE
		relid := to_regclass(format('%I.%I', s.schema_name, s.table_name));
		IF relid IS NULL THEN
			RAISE EXCEPTION 'relation "%.%" does not exist', s.schema_name, s.table_name USING ERRCODE = 'undefined_table';
		END IF;
	END IF;
	s.vector_index_type := lower(coalesce(s.vector_index_type, 'hnsw'));
	IF s.vector_index_type NOT IN ('hnsw', 'ivfflat') THEN
		RAISE EXCEPTION 'unsupported vector_index_type "%"', s.vector_index_type USING ERRCODE = 'invalid_parameter_value',
			HINT = 'vector assist supports the hnsw and ivfflat index types.';
	END IF;
	SELECT array_agg(a.attname::text ORDER BY a.attnum) INTO vcols FROM pg_attribute a
	WHERE a.attrelid = relid AND a.attnum > 0 AND NOT a.attisdropped AND format_type(a.atttypid, NULL) IN ('vector', 'halfvec');
	IF s.vector_column_name IS NULL AND s.text_column_name IS NULL THEN
		IF coalesce(cardinality(vcols), 0) = 1 THEN
			s.vector_column_name := vcols[1];
		ELSIF coalesce(cardinality(vcols), 0) > 1 THEN
			RAISE EXCEPTION 'table "%" has more than one vector column', s.table_name USING ERRCODE = 'invalid_parameter_value',
				HINT = 'Set vector_column_name.';
		ELSE
			RAISE EXCEPTION 'table "%" has no vector column', s.table_name USING ERRCODE = 'invalid_parameter_value',
				HINT = 'Set text_column_name to generate embeddings from a text column.';
		END IF;
	END IF;
	IF s.vector_column_name IS NOT NULL THEN
		SELECT format_type(a.atttypid, NULL), a.atttypmod INTO typ, typmod FROM pg_attribute a
		WHERE a.attrelid = relid AND a.attname = s.vector_column_name AND NOT a.attisdropped;
		IF typ IS NULL THEN
			RAISE EXCEPTION 'column "%" of relation "%" does not exist', s.vector_column_name, s.table_name USING ERRCODE = 'undefined_column';
		ELSIF typ <> 'vector' THEN
			RAISE EXCEPTION 'column "%" is not a vector column', s.vector_column_name USING ERRCODE = 'datatype_mismatch';
		END IF;
		s.embeddings_available := coalesce(s.embeddings_available, true);
		IF s.dimensionality IS NULL THEN
			IF typmod > 0 THEN
				s.dimensionality := typmod;
			ELSE
				EXECUTE format('SELECT %I.vector_dims(%I) FROM %I.%I WHERE %I IS NOT NULL LIMIT 1', vector_assist._vector_schema(),
					s.vector_column_name, s.schema_name, s.table_name, s.vector_column_name) INTO s.dimensionality;
			END IF;
		END IF;
	ELSE
		IF NOT EXISTS (SELECT 1 FROM pg_attribute a WHERE a.attrelid = relid AND a.attname = s.text_column_name AND NOT a.attisdropped) THEN
			RAISE EXCEPTION 'column "%" of relation "%" does not exist', s.text_column_name, s.table_name USING ERRCODE = 'undefined_column';
		END IF;
		s.embeddings_available := coalesce(s.embeddings_available, false);
		s.embedding_model := coalesce(s.embedding_model, 'text-embedding-005');
		-- text-embedding-005's 768 dimensions, unless given.
		s.dimensionality := coalesce(s.dimensionality, 768);
	END IF;
	IF s.dimensionality IS NULL THEN
		RAISE EXCEPTION 'the dimensionality of "%" is unknown', s.vector_column_name USING ERRCODE = 'invalid_parameter_value',
			HINT = 'Set dimensionality.';
	END IF;
	IF s.num_vectors IS NULL AND s.vector_column_name IS NOT NULL THEN
		EXECUTE format('SELECT count(%I) FROM %I.%I', s.vector_column_name, s.schema_name, s.table_name) INTO s.num_vectors;
	ELSIF s.num_vectors IS NULL THEN
		EXECUTE format('SELECT count(%I) FROM %I.%I', s.text_column_name, s.schema_name, s.table_name) INTO s.num_vectors;
	END IF;
	s.quantization := lower(coalesce(s.quantization,
		CASE WHEN s.dimensionality < 2000 THEN 'none' WHEN s.dimensionality <= 4000 THEN 'halfvec' ELSE 'bit' END));
	IF s.quantization NOT IN ('none', 'halfvec', 'bit') THEN
		RAISE EXCEPTION 'unsupported quantization "%"', s.quantization USING ERRCODE = 'invalid_parameter_value',
			HINT = 'quantization is none, halfvec or bit.';
	END IF;
	s.distance_func := lower(coalesce(s.distance_func, CASE WHEN s.quantization = 'bit' THEN 'hamming' ELSE 'cosine' END));
	IF s.distance_func NOT IN ('cosine', 'ip', 'l2', 'l1', 'jaccard', 'hamming') THEN
		RAISE EXCEPTION 'unsupported distance_func "%"', s.distance_func USING ERRCODE = 'invalid_parameter_value',
			HINT = 'distance_func is cosine, ip, l2, l1, jaccard or hamming.';
	END IF;
	IF (s.quantization = 'bit') <> (s.distance_func IN ('jaccard', 'hamming')) THEN
		RAISE EXCEPTION 'distance_func "%" does not apply to quantization "%"', s.distance_func, s.quantization
			USING ERRCODE = 'invalid_parameter_value', HINT = 'bit quantization uses the hamming or jaccard distance; none and halfvec the others.';
	END IF;
	IF s.vector_index_type = 'ivfflat' AND s.distance_func IN ('l1', 'jaccard') THEN
		RAISE EXCEPTION 'ivfflat does not support the % distance', s.distance_func USING ERRCODE = 'invalid_parameter_value';
	END IF;
	s.target_recall := coalesce(s.target_recall, 0.95);
	IF s.target_recall <= 0 OR s.target_recall > 1 THEN
		RAISE EXCEPTION 'target_recall must be greater than 0 and at most 1' USING ERRCODE = 'invalid_parameter_value';
	END IF;
	s.target_top_k := coalesce(s.target_top_k, 10);
	IF s.target_top_k < 1 THEN
		RAISE EXCEPTION 'target_top_k must be positive' USING ERRCODE = 'invalid_parameter_value';
	END IF;
	s.tune_vector_index := coalesce(s.tune_vector_index, false);
	IF s.spec_id IS NULL THEN
		s.spec_id := format('%s_%s_spec', s.table_name, coalesce(s.vector_column_name, s.text_column_name));
		WHILE EXISTS (SELECT 1 FROM vector_assist.vector_specs v WHERE v.spec_id = s.spec_id || CASE WHEN k = 0 THEN '' ELSE '_' || k END) LOOP
			k := k + 1;
		END LOOP;
		s.spec_id := s.spec_id || CASE WHEN k = 0 THEN '' ELSE '_' || k END;
	END IF;
	s.updated_at := now();
	IF is_new THEN
		IF EXISTS (SELECT 1 FROM vector_assist.vector_specs v WHERE v.spec_id = s.spec_id) THEN
			RAISE EXCEPTION 'vector spec "%" already exists', s.spec_id USING ERRCODE = 'unique_violation';
		END IF;
		s.created_at := now();
		INSERT INTO vector_assist.vector_specs SELECT s.*;
	ELSE
		DELETE FROM vector_assist.vector_specs v WHERE v.spec_id = s.spec_id;
		INSERT INTO vector_assist.vector_specs SELECT s.*;
	END IF;
	RETURN s.spec_id;
END $$;

CREATE FUNCTION vector_assist.define_spec(
	spec_id text DEFAULT NULL,
	table_name text DEFAULT NULL,
	schema_name text DEFAULT NULL,
	vector_column_name text DEFAULT NULL,
	text_column_name text DEFAULT NULL,
	vector_index_type text DEFAULT NULL,
	embeddings_available boolean DEFAULT NULL,
	embedding_model text DEFAULT NULL,
	num_vectors int DEFAULT NULL,
	dimensionality int DEFAULT NULL,
	distance_func text DEFAULT NULL,
	quantization text DEFAULT NULL,
	prefilter_column_names text[] DEFAULT NULL,
	memory_budget_kb int DEFAULT NULL,
	target_recall float8 DEFAULT NULL,
	target_top_k int DEFAULT NULL,
	tune_vector_index boolean DEFAULT false)
RETURNS SETOF vector_assist.recommendations
LANGUAGE plpgsql AS $$
DECLARE
	s vector_assist.vector_specs;
	sid text;
BEGIN
	PERFORM vector_assist._check_enabled();
	s.spec_id := spec_id;
	s.table_name := table_name;
	s.schema_name := schema_name;
	s.vector_column_name := vector_column_name;
	s.text_column_name := text_column_name;
	s.vector_index_type := vector_index_type;
	s.embeddings_available := embeddings_available;
	s.embedding_model := embedding_model;
	s.num_vectors := num_vectors;
	s.dimensionality := dimensionality;
	s.distance_func := distance_func;
	s.quantization := quantization;
	s.prefilter_column_names := prefilter_column_names;
	s.memory_budget_kb := memory_budget_kb;
	s.target_recall := target_recall;
	s.target_top_k := target_top_k;
	s.tune_vector_index := tune_vector_index;
	sid := vector_assist._store_spec(s, true);
	RETURN QUERY SELECT * FROM vector_assist._recommend(sid);
END $$;

CREATE FUNCTION vector_assist.modify_spec(
	spec_id text,
	table_name text DEFAULT NULL,
	schema_name text DEFAULT NULL,
	vector_column_name text DEFAULT NULL,
	text_column_name text DEFAULT NULL,
	vector_index_type text DEFAULT NULL,
	embeddings_available boolean DEFAULT NULL,
	num_vectors int DEFAULT NULL,
	dimensionality int DEFAULT NULL,
	embedding_model text DEFAULT NULL,
	prefilter_column_names text[] DEFAULT NULL,
	distance_func text DEFAULT NULL,
	quantization text DEFAULT NULL,
	memory_budget_kb int DEFAULT NULL,
	target_recall float8 DEFAULT NULL,
	target_top_k int DEFAULT NULL,
	tune_vector_index boolean DEFAULT NULL)
RETURNS SETOF vector_assist.recommendations
LANGUAGE plpgsql AS $$
#variable_conflict use_variable
DECLARE
	s vector_assist.vector_specs;
	sid text;
BEGIN
	PERFORM vector_assist._check_enabled();
	SELECT * INTO s FROM vector_assist.vector_specs v WHERE v.spec_id = spec_id;
	IF NOT FOUND THEN
		RAISE EXCEPTION 'vector spec "%" does not exist', spec_id USING ERRCODE = 'undefined_object';
	END IF;
	s.table_name := coalesce(table_name, s.table_name);
	s.schema_name := coalesce(schema_name, s.schema_name);
	s.vector_column_name := coalesce(vector_column_name, s.vector_column_name);
	s.text_column_name := coalesce(text_column_name, s.text_column_name);
	s.vector_index_type := coalesce(vector_index_type, s.vector_index_type);
	s.embeddings_available := coalesce(embeddings_available, s.embeddings_available);
	s.num_vectors := coalesce(num_vectors, s.num_vectors);
	s.dimensionality := coalesce(dimensionality, s.dimensionality);
	s.embedding_model := coalesce(embedding_model, s.embedding_model);
	s.prefilter_column_names := coalesce(prefilter_column_names, s.prefilter_column_names);
	-- A distance or quantization given alone resets the other's default.
	IF quantization IS NOT NULL AND distance_func IS NULL THEN
		s.distance_func := NULL;
	END IF;
	s.distance_func := coalesce(distance_func, s.distance_func);
	s.quantization := coalesce(quantization, s.quantization);
	s.memory_budget_kb := coalesce(memory_budget_kb, s.memory_budget_kb);
	s.target_recall := coalesce(target_recall, s.target_recall);
	s.target_top_k := coalesce(target_top_k, s.target_top_k);
	s.tune_vector_index := coalesce(tune_vector_index, s.tune_vector_index);
	sid := vector_assist._store_spec(s, false);
	RETURN QUERY SELECT * FROM vector_assist._recommend(sid);
END $$;

CREATE FUNCTION vector_assist.get_spec(spec_id text) RETURNS SETOF vector_assist.vector_specs
LANGUAGE sql STABLE AS $$
	SELECT * FROM vector_assist.vector_specs v WHERE v.spec_id = get_spec.spec_id
$$;

CREATE FUNCTION vector_assist.list_specs(table_name text, column_name text DEFAULT NULL) RETURNS SETOF vector_assist.vector_specs
LANGUAGE sql STABLE AS $$
	SELECT * FROM vector_assist.vector_specs v
	WHERE v.table_name = list_specs.table_name
	  AND (list_specs.column_name IS NULL OR list_specs.column_name IN (v.vector_column_name, v.text_column_name))
	ORDER BY v.created_at, v.spec_id
$$;

CREATE FUNCTION vector_assist.get_recommendations(spec_id text) RETURNS SETOF vector_assist.recommendations
LANGUAGE plpgsql STABLE AS $$
#variable_conflict use_variable
BEGIN
	IF NOT EXISTS (SELECT 1 FROM vector_assist.vector_specs v WHERE v.spec_id = spec_id) THEN
		RAISE EXCEPTION 'vector spec "%" does not exist', spec_id USING ERRCODE = 'undefined_object';
	END IF;
	RETURN QUERY SELECT * FROM vector_assist.recommendations r WHERE r.vector_spec_id = spec_id ORDER BY r.step;
END $$;

CREATE FUNCTION vector_assist.apply_recommendation(recommendation_id text) RETURNS boolean
LANGUAGE plpgsql AS $$
#variable_conflict use_variable
DECLARE
	q text;
BEGIN
	PERFORM vector_assist._check_enabled();
	SELECT r.query INTO q FROM vector_assist.recommendations r WHERE r.recommendation_id = recommendation_id;
	IF NOT FOUND THEN
		RAISE EXCEPTION 'recommendation "%" does not exist', recommendation_id USING ERRCODE = 'undefined_object';
	END IF;
	EXECUTE q;
	UPDATE vector_assist.recommendations r SET applied = true WHERE r.recommendation_id = recommendation_id;
	RETURN true;
END $$;

CREATE FUNCTION vector_assist.apply_spec(spec_id text DEFAULT NULL, table_name text DEFAULT NULL, schema_name text DEFAULT NULL,
	column_name text DEFAULT NULL) RETURNS boolean
LANGUAGE plpgsql AS $$
#variable_conflict use_variable
DECLARE
	sid text := spec_id;
	specs text[];
	rec record;
BEGIN
	PERFORM vector_assist._check_enabled();
	IF sid IS NULL THEN
		IF table_name IS NULL THEN
			RAISE EXCEPTION 'spec_id or table_name is required' USING ERRCODE = 'invalid_parameter_value';
		END IF;
		SELECT array_agg(v.spec_id) INTO specs FROM vector_assist.vector_specs v
		WHERE v.table_name = table_name AND (schema_name IS NULL OR v.schema_name = schema_name)
		  AND (column_name IS NULL OR column_name IN (v.vector_column_name, v.text_column_name));
		IF coalesce(cardinality(specs), 0) = 0 THEN
			RAISE EXCEPTION 'table "%" has no vector spec', table_name USING ERRCODE = 'undefined_object';
		ELSIF cardinality(specs) > 1 THEN
			RAISE EXCEPTION 'table "%" has more than one vector spec', table_name USING ERRCODE = 'invalid_parameter_value',
				HINT = 'Set spec_id or column_name.';
		END IF;
		sid := specs[1];
	ELSIF NOT EXISTS (SELECT 1 FROM vector_assist.vector_specs v WHERE v.spec_id = sid) THEN
		RAISE EXCEPTION 'vector spec "%" does not exist', sid USING ERRCODE = 'undefined_object';
	END IF;
	FOR rec IN SELECT r.recommendation_id FROM vector_assist.recommendations r WHERE r.vector_spec_id = sid AND NOT r.applied ORDER BY r.step LOOP
		PERFORM vector_assist.apply_recommendation(rec.recommendation_id);
	END LOOP;
	RETURN true;
END $$;

CREATE FUNCTION vector_assist.modify_recommendation(recommendation_id text, modified_query text) RETURNS boolean
LANGUAGE plpgsql AS $$
#variable_conflict use_variable
BEGIN
	PERFORM vector_assist._check_enabled();
	UPDATE vector_assist.recommendations r SET query = modified_query, modified = true WHERE r.recommendation_id = recommendation_id;
	IF NOT FOUND THEN
		RAISE EXCEPTION 'recommendation "%" does not exist', recommendation_id USING ERRCODE = 'undefined_object';
	END IF;
	RETURN true;
END $$;

-- The spec of spec_id, or table_name's (and column_name's) one spec.
CREATE FUNCTION vector_assist._find_spec(spec_id text, table_name text, schema_name text, column_name text) RETURNS vector_assist.vector_specs
LANGUAGE plpgsql STABLE AS $$
#variable_conflict use_variable
DECLARE
	s vector_assist.vector_specs;
	n int;
BEGIN
	IF spec_id IS NOT NULL THEN
		SELECT * INTO s FROM vector_assist.vector_specs v WHERE v.spec_id = spec_id;
		IF NOT FOUND THEN
			RAISE EXCEPTION 'vector spec "%" does not exist', spec_id USING ERRCODE = 'undefined_object';
		END IF;
		RETURN s;
	END IF;
	IF table_name IS NULL THEN
		RAISE EXCEPTION 'spec_id or table_name is required' USING ERRCODE = 'invalid_parameter_value';
	END IF;
	SELECT count(*) INTO n FROM vector_assist.vector_specs v
	WHERE v.table_name = table_name AND (schema_name IS NULL OR v.schema_name = schema_name)
	  AND (column_name IS NULL OR column_name IN (v.vector_column_name, v.text_column_name));
	IF n = 0 THEN
		RAISE EXCEPTION 'table "%" has no vector spec', table_name USING ERRCODE = 'undefined_object';
	ELSIF n > 1 THEN
		RAISE EXCEPTION '% "%" has more than one vector spec', CASE WHEN column_name IS NULL THEN 'table' ELSE 'column' END,
			coalesce(column_name, table_name) USING ERRCODE = 'invalid_parameter_value', HINT = 'Set spec_id.';
	END IF;
	SELECT * INTO s FROM vector_assist.vector_specs v
	WHERE v.table_name = table_name AND (schema_name IS NULL OR v.schema_name = schema_name)
	  AND (column_name IS NULL OR column_name IN (v.vector_column_name, v.text_column_name));
	RETURN s;
END $$;

CREATE FUNCTION vector_assist.generate_query(
	spec_id text DEFAULT NULL,
	table_name text DEFAULT NULL,
	schema_name text DEFAULT NULL,
	column_name text DEFAULT NULL,
	search_text text DEFAULT NULL,
	search_vector vector DEFAULT NULL,
	output_column_names text[] DEFAULT NULL,
	top_k int DEFAULT NULL,
	filter_expressions text[] DEFAULT NULL,
	target_recall float8 DEFAULT NULL,
	iterative_index_search boolean DEFAULT NULL)
RETURNS text
LANGUAGE plpgsql AS $$
#variable_conflict use_variable
DECLARE
	s vector_assist.vector_specs;
	ie record;
	v text;
	k int := coalesce(top_k, 10);
	cols text;
	filters text := '';
	setting text;
	value int;
	r float8;
	best float8 := -1;
	cand int[];
	c int;
	out text := '';
	vs text := quote_ident(vector_assist._vector_schema());
	idx_exists boolean;
BEGIN
	PERFORM vector_assist._check_enabled();
	s := vector_assist._find_spec(spec_id, table_name, schema_name, column_name);
	IF (search_text IS NULL) = (search_vector IS NULL) THEN
		RAISE EXCEPTION 'set either search_text or search_vector' USING ERRCODE = 'invalid_parameter_value';
	END IF;
	IF k < 1 THEN
		RAISE EXCEPTION 'top_k must be positive' USING ERRCODE = 'invalid_parameter_value';
	END IF;
	ie := vector_assist._index_expr(s);
	IF search_vector IS NOT NULL THEN
		v := quote_literal(search_vector::text);
	ELSE
		v := format('google_ml.embedding(%L, %L)', coalesce(s.embedding_model, 'text-embedding-005'), search_text);
	END IF;
	cols := CASE WHEN output_column_names IS NULL THEN '*'
		ELSE (SELECT string_agg(quote_ident(x), ', ') FROM unnest(output_column_names) x) END;
	IF filter_expressions IS NOT NULL AND cardinality(filter_expressions) > 0 THEN
		filters := ' WHERE ' || (SELECT string_agg('(' || f || ')', ' AND ') FROM unnest(filter_expressions) f);
	END IF;
	setting := CASE s.vector_index_type WHEN 'hnsw' THEN 'hnsw.ef_search' ELSE 'ivfflat.probes' END;
	-- The spec's tuned search setting, from its recommendation.
	SELECT substring(r2.query FROM 'TO ([0-9]+)$')::int INTO value FROM vector_assist.recommendations r2
	WHERE r2.vector_spec_id = s.spec_id AND r2.query LIKE 'SET ' || setting || ' TO %';
	-- A target recall for this query: the smallest setting reaching it
	-- for this search vector, with the spec's index.
	IF target_recall IS NOT NULL AND search_vector IS NOT NULL THEN
		SELECT EXISTS (SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_am a ON a.oid = c.relam
			WHERE i.indrelid = format('%I.%I', s.schema_name, s.table_name)::regclass AND a.amname = s.vector_index_type) INTO idx_exists;
		IF idx_exists THEN
			s.target_top_k := k;
			cand := CASE WHEN s.vector_index_type = 'hnsw' THEN ARRAY[10, 20, 40, 64, 100, 150, 200, 300, 400, 600, 800, 1000]
				ELSE ARRAY[1, 2, 4, 8, 16, 32, 64, 128, 256, 512, 1024] END;
			-- Measured in a subtransaction rolled back: the settings are undone.
			BEGIN
				FOREACH c IN ARRAY cand LOOP
					r := vector_assist._measure(s, s.vector_index_type, setting, c, ARRAY[search_vector::text], filters);
					IF r > best THEN
						best := r;
						value := c;
					END IF;
					EXIT WHEN r >= target_recall;
				END LOOP;
				RAISE EXCEPTION USING ERRCODE = 'VA001';
			EXCEPTION WHEN SQLSTATE 'VA001' THEN
				NULL;
			END;
		END IF;
	END IF;
	IF value IS NOT NULL THEN
		out := format('SET %s TO %s; ', setting, value);
	END IF;
	IF coalesce(iterative_index_search, false) THEN
		out := out || format('SET %s.iterative_scan TO relaxed_order; ', s.vector_index_type);
	END IF;
	RETURN out || format('SELECT %s FROM %I.%I%s ORDER BY %s %s %s LIMIT %s;', cols, s.schema_name, s.table_name, filters,
		ie.expr, vector_assist._operator(s.distance_func), vector_assist._query_expr(s, v), k);
END $$;

-- The recall of a pgvector ANN query (reference/ai/vector-assist): the
-- vector extension's evaluate_query_recall for the index method the
-- query's plan uses (HNSW or IVFFLAT), or 1 when it uses none.
CREATE FUNCTION vector_assist.evaluate_query_recall(ann_query text, vector_search_configurations json DEFAULT NULL,
	OUT recall float8, OUT ann_execution_time float8, OUT ground_truth_execution_time float8, OUT index_type text)
RETURNS record
LANGUAGE plpgsql AS $$
DECLARE
	plan json;
	m text;
	kv record;
	r record;
BEGIN
	PERFORM vector_assist._check_enabled();
	BEGIN
		IF vector_search_configurations IS NOT NULL THEN
			FOR kv IN SELECT * FROM json_each_text(vector_search_configurations) LOOP
				PERFORM set_config(kv.key, kv.value, true);
			END LOOP;
		END IF;
		EXECUTE 'EXPLAIN (FORMAT JSON) ' || regexp_replace(ann_query, '[;[:space:]]+$', '') INTO plan;
		SELECT a.amname INTO m
		FROM jsonb_path_query(plan::jsonb, 'strict $.**."Index Name"') i
		JOIN pg_class c ON c.relname = i #>> '{}' AND c.relkind = 'i'
		JOIN pg_am a ON a.oid = c.relam
		WHERE a.amname IN ('hnsw', 'ivfflat') LIMIT 1;
		RAISE EXCEPTION USING ERRCODE = 'VA001';
	EXCEPTION WHEN SQLSTATE 'VA001' THEN
		NULL;
	END;
	EXECUTE format('SELECT * FROM %I.evaluate_query_recall($1, $2, $3)', vector_assist._vector_schema())
		INTO r USING ann_query, vector_search_configurations, ARRAY[coalesce(m, 'hnsw')];
	recall := r.recall;
	ann_execution_time := r.ann_execution_time;
	ground_truth_execution_time := r.ground_truth_execution_time;
	index_type := upper(coalesce(m, 'hnsw'));
END $$;
