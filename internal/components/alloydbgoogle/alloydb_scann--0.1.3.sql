-- CloudBurrow's alloydb_scann 0.1.3 (#2317): the scann index access method
-- and its operator classes, l2, dot_product and cosine, over pgvector's
-- IVFFlat, and its views (reference/vector-index-metrics).
\echo Use "CREATE EXTENSION alloydb_scann" to load this file. \quit

CREATE FUNCTION scann_handler(internal) RETURNS index_am_handler
	AS 'MODULE_PATHNAME' LANGUAGE C;

CREATE ACCESS METHOD scann TYPE INDEX HANDLER scann_handler;
COMMENT ON ACCESS METHOD scann IS 'ScaNN index access method';

CREATE OPERATOR CLASS l2
	FOR TYPE vector USING scann AS
	OPERATOR 1 <-> (vector, vector) FOR ORDER BY float_ops,
	FUNCTION 1 vector_l2_squared_distance(vector, vector),
	FUNCTION 3 l2_distance(vector, vector);

CREATE OPERATOR CLASS dot_product
	FOR TYPE vector USING scann AS
	OPERATOR 1 <#> (vector, vector) FOR ORDER BY float_ops,
	FUNCTION 1 vector_negative_inner_product(vector, vector),
	FUNCTION 3 vector_spherical_distance(vector, vector),
	FUNCTION 4 vector_norm(vector);

CREATE OPERATOR CLASS cosine
	FOR TYPE vector USING scann AS
	OPERATOR 1 <=> (vector, vector) FOR ORDER BY float_ops,
	FUNCTION 1 vector_negative_inner_product(vector, vector),
	FUNCTION 2 vector_norm(vector),
	FUNCTION 3 vector_spherical_distance(vector, vector),
	FUNCTION 4 vector_norm(vector);

-- Each index's row count at creation, its table's counters then, and
-- whether its build is deferred (create-scann-index's deferred index
-- creation).
CREATE SCHEMA scann_internal;
CREATE TABLE scann_internal.index_creation (
	indexrelid oid PRIMARY KEY,
	rows bigint NOT NULL,
	ins bigint NOT NULL,
	upd bigint NOT NULL,
	del bigint NOT NULL,
	deferred boolean NOT NULL DEFAULT false
);
GRANT USAGE ON SCHEMA scann_internal TO PUBLIC;
GRANT SELECT ON scann_internal.index_creation TO PUBLIC;

CREATE FUNCTION scann_internal.partition_sizes(regclass) RETURNS bigint[]
	AS 'MODULE_PATHNAME', 'scann_partition_sizes' LANGUAGE C STRICT;
CREATE FUNCTION scann_internal.num_leaves(regclass) RETURNS int
	AS 'MODULE_PATHNAME', 'scann_num_leaves' LANGUAGE C STRICT;

-- scann_internal.option is reloption name of an index's options.
CREATE FUNCTION scann_internal.option(opts text[], name text) RETURNS text
	LANGUAGE sql IMMUTABLE AS $$
	SELECT substr(o, length(name) + 2) FROM unnest(opts) o WHERE o LIKE name || '=%' LIMIT 1
$$;

CREATE VIEW pg_stat_ann_index_creation AS
SELECT i.indrelid AS relid, i.indexrelid, n.nspname AS schemaname, t.relname, c.relname AS indexrelname,
	cr.rows AS index_rows_at_creation_time
FROM pg_index i
JOIN pg_class c ON c.oid = i.indexrelid
JOIN pg_am am ON am.oid = c.relam AND am.amname = 'scann'
JOIN pg_class t ON t.oid = i.indrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
LEFT JOIN scann_internal.index_creation cr ON cr.indexrelid = i.indexrelid;

CREATE VIEW pg_stat_ann_indexes AS
SELECT i.indrelid AS relid, i.indexrelid, n.nspname AS schemaname, t.relname, c.relname AS indexrelname,
	'scann'::name AS indextype,
	ARRAY['num_leaves=' || scann_internal.num_leaves(i.indexrelid),
		'max_num_levels=' || coalesce(scann_internal.option(c.reloptions, 'max_num_levels'), '1'),
		'quantizer=' || upper(coalesce(scann_internal.option(c.reloptions, 'quantizer'), 'SQ8'))] AS indexconfig,
	pg_size_pretty(pg_relation_size(i.indexrelid)) AS indexsize,
	coalesce(s.idx_scan, 0) AS indexscan,
	cardinality(p.sizes)::bigint AS partitioncount,
	coalesce(cr.rows, 0) + greatest(coalesce(ts.n_tup_ins, 0) - coalesce(cr.ins, 0), 0) AS insertcount,
	greatest(coalesce(ts.n_tup_upd - ts.n_tup_hot_upd, 0) - coalesce(cr.upd, 0), 0) AS updatecount,
	greatest(coalesce(ts.n_tup_del, 0) - coalesce(cr.del, 0), 0) AS deletecount,
	(SELECT jsonb_build_object('maximum', max(x), 'minimum', min(x), 'average', avg(x)::float8,
		'outliers', (SELECT coalesce(jsonb_agg(y ORDER BY y DESC), '[]') FROM (SELECT y FROM unnest(p.sizes) y ORDER BY y DESC LIMIT 20) top))
	 FROM unnest(p.sizes) x) AS distribution,
	(SELECT jsonb_object_agg(pct::text, v)
	 FROM (SELECT pct, (SELECT percentile_disc(pct / 100.0) WITHIN GROUP (ORDER BY x) FROM unnest(p.sizes) x) AS v
		   FROM generate_series(10, 100, 10) pct) b) AS distributionpercentile
FROM pg_index i
JOIN pg_class c ON c.oid = i.indexrelid
JOIN pg_am am ON am.oid = c.relam AND am.amname = 'scann'
JOIN pg_class t ON t.oid = i.indrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
LEFT JOIN pg_stat_all_indexes s ON s.indexrelid = i.indexrelid
LEFT JOIN pg_stat_all_tables ts ON ts.relid = i.indrelid
LEFT JOIN scann_internal.index_creation cr ON cr.indexrelid = i.indexrelid
CROSS JOIN LATERAL (SELECT scann_internal.partition_sizes(i.indexrelid) AS sizes) p;

GRANT SELECT ON pg_stat_ann_indexes, pg_stat_ann_index_creation TO PUBLIC;

-- Automatic maintenance (maintain-vector-indexes): the launcher's workers
-- rebuild each due index (alloydb_scann.c).
CREATE FUNCTION scann_internal.set_build_leaves(int) RETURNS void
	AS 'MODULE_PATHNAME', 'scann_set_build_leaves' LANGUAGE C;

-- is_auto is whether an index of options opts is automatically tuned: mode
-- AUTO, or no mode and no num_leaves.
CREATE FUNCTION scann_internal.is_auto(opts text[]) RETURNS boolean
	LANGUAGE sql IMMUTABLE AS $$
	SELECT coalesce(upper(scann_internal.option(opts, 'mode')) = 'AUTO', scann_internal.option(opts, 'num_leaves') IS NULL)
$$;

-- maintained is whether it is maintained automatically: its
-- auto_maintenance, "on" by default in AUTO mode, "off" in MANUAL mode.
CREATE FUNCTION scann_internal.maintained(opts text[]) RETURNS boolean
	LANGUAGE sql IMMUTABLE AS $$
	SELECT CASE
		WHEN lower(scann_internal.option(opts, 'auto_maintenance')) IN ('on', 'true', 'yes', '1', 't', 'y') THEN true
		WHEN lower(scann_internal.option(opts, 'auto_maintenance')) IN ('off', 'false', 'no', '0', 'f', 'n') THEN false
		ELSE scann_internal.is_auto(opts) END
$$;

-- live_rows is an index's table's live rows, as the statistics count them.
CREATE FUNCTION scann_internal.live_rows(idx regclass) RETURNS bigint
	LANGUAGE sql STABLE AS $$
	SELECT greatest(coalesce(ts.n_live_tup, 0), coalesce(t.reltuples, 0)::bigint)
	FROM pg_index i JOIN pg_class t ON t.oid = i.indrelid
	LEFT JOIN pg_stat_all_tables ts ON ts.relid = i.indrelid
	WHERE i.indexrelid = idx
$$;

-- maintenance_leaves is the partitions a maintenance rebuilds idx with, 0
-- for its own: an automatically-tuned index's are the square root of its
-- rows again; a manually-tuned one's, built, grow with its table, so that
-- its partitions keep their size ("splits large outlier partitions").
CREATE FUNCTION scann_internal.maintenance_leaves(idx regclass) RETURNS int
	LANGUAGE sql STABLE AS $$
	SELECT CASE WHEN scann_internal.is_auto(c.reloptions) OR coalesce(cr.deferred, true) THEN 0
		ELSE least(32768, greatest(scann_internal.live_rows(idx) - 1, 1),
			greatest(scann_internal.num_leaves(idx),
				ceil(scann_internal.num_leaves(idx)::numeric * scann_internal.live_rows(idx) / greatest(cr.rows, 1))))::int END
	FROM pg_class c LEFT JOIN scann_internal.index_creation cr ON cr.indexrelid = c.oid
	WHERE c.oid = idx
$$;

-- maintenance_due are the indexes automatic maintenance rebuilds now, with
-- their partitions: a deferred index once its table has the rows a build
-- needs (10,000 in AUTO mode, more than num_leaves in MANUAL mode), a
-- built one once its table's inserts, updates and deletes since its build
-- reach a tenth of its rows then.
CREATE FUNCTION scann_internal.maintenance_due() RETURNS TABLE (index regclass, leaves int)
	LANGUAGE sql STABLE AS $$
	SELECT i.indexrelid::regclass, scann_internal.maintenance_leaves(i.indexrelid)
	FROM pg_index i
	JOIN pg_class c ON c.oid = i.indexrelid
	JOIN pg_am am ON am.oid = c.relam AND am.amname = 'scann'
	JOIN scann_internal.index_creation cr ON cr.indexrelid = i.indexrelid
	LEFT JOIN pg_stat_all_tables ts ON ts.relid = i.indrelid
	WHERE i.indisvalid AND i.indisready AND scann_internal.maintained(c.reloptions)
		AND CASE WHEN cr.deferred THEN
			scann_internal.live_rows(i.indexrelid) >= CASE WHEN scann_internal.is_auto(c.reloptions) THEN 10000
				ELSE coalesce(scann_internal.option(c.reloptions, 'num_leaves')::bigint, 0) + 1 END
		ELSE
			greatest(coalesce(ts.n_tup_ins, 0) - cr.ins, 0) + greatest(coalesce(ts.n_tup_upd - ts.n_tup_hot_upd, 0) - cr.upd, 0)
				+ greatest(coalesce(ts.n_tup_del, 0) - cr.del, 0) >= greatest(ceil(cr.rows / 10.0), 1)
		END
	ORDER BY i.indexrelid
$$;

-- scann_index_maintenance runs an index's maintenance now: its centroids
-- recomputed from the table's rows and, as the table grew, its partitions
-- split (maintain-vector-indexes). The caller must own the index, as
-- REINDEX requires.
CREATE FUNCTION scann_index_maintenance(index_name text) RETURNS void
	LANGUAGE plpgsql AS $$
DECLARE
	idx regclass := index_name::regclass;
BEGIN
	IF NOT EXISTS (SELECT 1 FROM pg_class c JOIN pg_am am ON am.oid = c.relam WHERE c.oid = idx AND am.amname = 'scann') THEN
		RAISE EXCEPTION '"%" is not a ScaNN index', index_name USING ERRCODE = 'wrong_object_type';
	END IF;
	PERFORM scann_internal.set_build_leaves(scann_internal.maintenance_leaves(idx));
	BEGIN
		EXECUTE format('REINDEX INDEX %s', idx);
	EXCEPTION WHEN OTHERS THEN
		PERFORM scann_internal.set_build_leaves(0);
		RAISE;
	END;
	PERFORM scann_internal.set_build_leaves(0);
END
$$;
