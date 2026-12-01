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

-- Each index's row count at creation, and its table's counters then.
CREATE SCHEMA scann_internal;
CREATE TABLE scann_internal.index_creation (
	indexrelid oid PRIMARY KEY,
	rows bigint NOT NULL,
	ins bigint NOT NULL,
	upd bigint NOT NULL,
	del bigint NOT NULL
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

-- scann_index_maintenance runs an index's maintenance now: its centroids
-- recomputed from the table's rows (maintain-vector-indexes). The caller
-- must own the index, as REINDEX requires.
CREATE FUNCTION scann_index_maintenance(index_name text) RETURNS void
	LANGUAGE plpgsql AS $$
DECLARE
	idx regclass := index_name::regclass;
BEGIN
	IF NOT EXISTS (SELECT 1 FROM pg_class c JOIN pg_am am ON am.oid = c.relam WHERE c.oid = idx AND am.amname = 'scann') THEN
		RAISE EXCEPTION '"%" is not a ScaNN index', index_name USING ERRCODE = 'wrong_object_type';
	END IF;
	EXECUTE format('REINDEX INDEX %s', idx);
END
$$;
