//go:build compat

package compat

// #2317's fourth round: AlloyDB's vector search tooling.
//   - vector 0.8.5.google-1 (and 0.8.0.google-3) with evaluate_query_recall
//     (ai/measure-vector-query-recall);
//   - ScaNN's filtered vector search: inline filtering's "Custom Scan
//     (vector scan)" over the filter's Bitmap Index Scan
//     (ai/filtered-vector-search-overview), and adaptive filtering's switch
//     to pre-filtering (ai/activate-adaptive-filtering), which
//     alloyDBExtensionsPrimary's scann.enable_preview_features turns on;
//     scann.enable_pca (reference/ai/scann-index-reference);
//   - vector_assist on 17 and 18 (ai/use-vector-assist,
//     reference/ai/vector-assist), and its vector_assist.enabled flag set
//     with the official AlloyDB client.

import (
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// alloyDBCheckVectorRecall: the vector extension's version and Google's
// evaluate_query_recall example, as alloydbsuperuser's member.
func alloyDBCheckVectorRecall(ctx context.Context, t *testing.T, pg *pgx.Conn) {
	if v := alloyDBScalar(ctx, t, pg, "SELECT extversion FROM pg_extension WHERE extname = 'vector'"); v != "0.8.5.google-1" {
		t.Errorf("vector %s, want 0.8.5.google-1", v)
	}
	if v := alloyDBScalar(ctx, t, pg, "SELECT string_agg(version, ',' ORDER BY version) FROM pg_available_extension_versions WHERE name = 'vector' AND version LIKE '%google%'"); v != "0.8.0.google-3,0.8.5.google-1" {
		t.Errorf("vector's Google versions: %s", v)
	}
	alloyDBExec(ctx, t, pg, "CREATE TABLE t1 (id int, val vector(3))",
		"INSERT INTO t1 SELECT i, ARRAY[(i % 97) / 97.0, (i % 89) / 89.0, (i % 83) / 83.0]::vector FROM generate_series(1, 20000) i",
		"CREATE INDEX t1_scann ON t1 USING scann (val cosine) WITH (mode = 'AUTO')",
		"CREATE INDEX t1_hnsw ON t1 USING hnsw (val vector_cosine_ops)", "ANALYZE t1")
	// The new index's build counts the session's own 20,000 inserts, which
	// it has not yet reported: counted as changes since the build, they
	// made it due at once, and automatic maintenance rebuilt it
	// concurrently with this ANALYZE (run 47181621262: "deadlock detected").
	if v := alloyDBScalar(ctx, t, pg, "SELECT ins::text FROM scann_internal.index_creation WHERE indexrelid = 't1_scann'::regclass"); v != "20000" {
		t.Errorf("t1_scann's build recorded %s inserts, want the table's 20000", v)
	}
	q := `SELECT * FROM evaluate_query_recall( $$ SELECT id FROM t1 ORDER BY val <=> '[1000,1000,49000]' LIMIT 10 $$, ` +
		`'{"scann.num_leaves_to_search":1, "scann.pre_reordering_num_neighbors":10, "hnsw.ef_search": 1}', ARRAY['scann', 'hnsw', 'ivfflat'])`
	rows, err := pg.Query(ctx, q)
	if err != nil {
		t.Fatalf("evaluate_query_recall: %v", err)
	}
	if names := rows.FieldDescriptions(); len(names) != 7 || names[0].Name != "id" || names[3].Name != "recall" || names[6].Name != "index_type" {
		t.Errorf("evaluate_query_recall's columns: %v", names)
	}
	type result struct {
		ID                 int
		Query              string
		Configurations     map[string]any
		Recall, ANN, Truth float64
		IndexType          string
	}
	var got []result
	for rows.Next() {
		var r result
		if err := rows.Scan(&r.ID, &r.Query, &r.Configurations, &r.Recall, &r.ANN, &r.Truth, &r.IndexType); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].IndexType != "scann" || got[1].IndexType != "hnsw" || got[2].IndexType != "ivfflat" || got[0].ID != 1 || got[2].ID != 3 {
		t.Fatalf("evaluate_query_recall: %+v", got)
	}
	for _, r := range got {
		if r.Recall < 0 || r.Recall > 1 || r.ANN < 0 || r.Truth <= 0 || r.Configurations["hnsw.ef_search"] != float64(1) ||
			!strings.Contains(r.Query, "ORDER BY val <=> '[1000,1000,49000]' LIMIT 10") {
			t.Errorf("evaluate_query_recall row: %+v", r)
		}
	}
	// The same ground truth for each method; no ivfflat index: recall 1.
	if got[0].Truth != got[1].Truth || got[2].Recall != 1 {
		t.Errorf("the ground truth time or ivfflat's recall: %+v", got)
	}
	// HNSW with ef_search 1 finds less than all ten; searching every leaf finds them.
	if got[1].Recall >= 1 {
		t.Errorf("HNSW with ef_search 1 has recall %v", got[1].Recall)
	}
	if r := alloyDBScalar(ctx, t, pg, `SELECT recall::text FROM evaluate_query_recall($$SELECT id FROM t1 ORDER BY val <=> '[1000,1000,49000]' LIMIT 10$$, '{"scann.num_leaves_to_search": 1000}')`); r != "1" {
		t.Errorf("recall with every leaf searched: %s", r)
	}
	// The settings were the function's alone.
	if v := alloyDBScalar(ctx, t, pg, "SELECT current_setting('scann.num_leaves_to_search') || ' ' || current_setting('hnsw.ef_search')"); v != "0 40" {
		t.Errorf("the session's settings after evaluate_query_recall: %s", v)
	}
	if e := alloyDBExecErr(ctx, pg, "SELECT * FROM evaluate_query_recall('SELECT 1', NULL, ARRAY['diskann'])"); !strings.Contains(e, `invalid index method "diskann"`) {
		t.Errorf("an unknown index method: %s", e)
	}
	// enable_indexscan off: no index is chosen, so every recall is 1.
	alloyDBExec(ctx, t, pg, "SET enable_indexscan = off")
	if r := alloyDBScalar(ctx, t, pg, `SELECT string_agg(recall::text, ',') FROM evaluate_query_recall($$SELECT id FROM t1 ORDER BY val <=> '[1,2,3]' LIMIT 10$$, NULL, ARRAY['scann','hnsw'])`); r != "1,1" {
		t.Errorf("recall with enable_indexscan off: %s", r)
	}
	alloyDBExec(ctx, t, pg, "RESET enable_indexscan", "SET scann.enable_pca = off", "RESET scann.enable_pca")
	if v := alloyDBScalar(ctx, t, pg, "SHOW scann.enable_pca"); v != "on" {
		t.Errorf("scann.enable_pca %s, want on by default", v)
	}
}

// alloyDBCheckFilteredVectorSearch: the three strategies of
// filtered-vector-search-overview on a table whose filter column has a
// B-tree index: a filter keeping 1% of the rows is searched inline (or,
// as few rows match as the search reads, pre-filtered by adaptive
// filtering), one keeping 5% is post-filtered, one keeping none
// pre-filtered; the answers are the exact ones.
func alloyDBCheckFilteredVectorSearch(ctx context.Context, t *testing.T, pg *pgx.Conn) {
	alloyDBExec(ctx, t, pg, "CREATE TABLE products (id int, color text, embedding vector(3))",
		`INSERT INTO products SELECT i, CASE WHEN i % 100 = 3 THEN 'black' WHEN i % 20 = 1 THEN 'red' ELSE 'white' END,
			ARRAY[(i % 97) / 97.0, (i % 89) / 89.0, (i % 83) / 83.0]::vector FROM generate_series(1, 50000) i`,
		"CREATE INDEX color_index ON products (color)",
		"CREATE INDEX products_embedding_index ON products USING scann (embedding cosine) WITH (mode = 'AUTO')", "ANALYZE products")
	search := func(color string) string {
		return "SELECT id FROM products WHERE color = '" + color + "' ORDER BY embedding <=> '[0.3,0.5,0.7]' LIMIT 10"
	}
	p := alloyDBExplain(ctx, t, pg, "EXPLAIN (COSTS OFF) "+search("black"))
	for _, want := range []string{"Custom Scan (vector scan) on products", "Execution Strategy: Bitmap assisted vector Scan on products_embedding_index",
		"Order By: (embedding <=> '[0.3,0.5,0.7]'::vector)", "Limit: 10", "->  Bitmap Index Scan on color_index", "Index Cond: (color = 'black'::text)"} {
		if !strings.Contains(p, want) {
			t.Errorf("the inline filtered search's plan lacks %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "Filter:") {
		t.Errorf("the inline filtered search filters again:\n%s", p)
	}
	// Adaptive filtering (scann.enable_preview_features is on): 500 rows
	// match, no more than the ~670 one search reads, so they are
	// pre-filtered, and the answer is the exact one.
	p = alloyDBExplain(ctx, t, pg, "EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF, SUMMARY OFF) "+search("black"))
	if !strings.Contains(p, "Execution Strategy: Pre-filtering on products") || !strings.Contains(p, "Custom Scan (vector scan) on products (actual rows=10") {
		t.Errorf("adaptive filtering did not pre-filter:\n%s", p)
	}
	exact := "{43403,17503,7703,33603,27303,1403,23903,43303,11203,23803}"
	if got := alloyDBScalar(ctx, t, pg, "SELECT array_agg(id)::text FROM ("+search("black")+") x"); got != exact {
		t.Errorf("the pre-filtered answer %s, want %s", got, exact)
	}
	// Reading one leaf (~224 rows), the 500 rows are more: inline filtering
	// runs, and answers the nearest of the black rows in its leaf.
	alloyDBExec(ctx, t, pg, "SET scann.num_leaves_to_search = 1")
	p = alloyDBExplain(ctx, t, pg, "EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF, SUMMARY OFF) "+search("black"))
	if !strings.Contains(p, "Execution Strategy: Bitmap assisted vector Scan on products_embedding_index") || !strings.Contains(p, "Bitmap Rows: 500") {
		t.Errorf("the inline search under ANALYZE:\n%s", p)
	}
	if got := alloyDBScalar(ctx, t, pg, "SELECT count(*) FILTER (WHERE p.color <> 'black')::text FROM ("+search("black")+") x JOIN products p USING (id)"); got != "0" {
		t.Errorf("the inline search answered %s rows of another color", got)
	}
	alloyDBExec(ctx, t, pg, "RESET scann.num_leaves_to_search")
	// 5%: post-filtering, the ScaNN Index Scan with its Filter.
	if p := alloyDBExplain(ctx, t, pg, "EXPLAIN (COSTS OFF) "+search("red")); !strings.Contains(p, "Index Scan using products_embedding_index on products") ||
		!strings.Contains(p, "Filter: (color = 'red'::text)") {
		t.Errorf("the 5%% filter is not post-filtered:\n%s", p)
	}
	// No row: pre-filtering, PostgreSQL's own.
	if p := alloyDBExplain(ctx, t, pg, "EXPLAIN (COSTS OFF) "+search("nope")); strings.Contains(p, "vector scan") || !strings.Contains(p, "Sort Key") {
		t.Errorf("the empty filter is not pre-filtered:\n%s", p)
	}
	// evaluate_query_recall sees the vector scan's ScaNN index.
	if r := alloyDBScalar(ctx, t, pg, `SELECT index_type || ' ' || (recall = 1)::text FROM evaluate_query_recall($$`+search("black")+`$$, '{"scann.num_leaves_to_search": 300}')`); r != "scann true" {
		t.Errorf("the filtered search's recall: %s", r)
	}
}

// alloyDBCheckVectorAssist: use-vector-assist's steps on a table of 5000
// 8-dimensional vectors, as alloydbsuperuser's member: define_spec with
// a target recall and index tuning, list_specs, apply_spec (the HNSW
// index, the prefilter column's B-tree, ef_search), generate_query,
// evaluate_query_recall, modify_spec, modify_recommendation; Google's
// limits (ScaNN unsupported); and the vector_assist.enabled flag off,
// set with the official AlloyDB client, refusing it.
func alloyDBCheckVectorAssist(ctx context.Context, t *testing.T, h *Harness, pg *pgx.Conn, primary string) {
	alloyDBExec(ctx, t, pg, "CREATE EXTENSION vector_assist CASCADE",
		"CREATE TABLE va_docs (id int PRIMARY KEY, category text, body text, embedding vector(8))",
		"INSERT INTO va_docs SELECT i, 'c' || (i % 20), 'doc ' || i, ARRAY(SELECT sin(i * j * 0.37 + j) FROM generate_series(1, 8) j)::vector FROM generate_series(1, 5000) i",
		"ANALYZE va_docs")
	rows, err := pg.Query(ctx, `SELECT recommendation_id, REGEXP_REPLACE(query, 'SET hnsw.ef_search TO \d+', 'SET hnsw.ef_search TO') AS query_1,
		recommendation, vector_spec_id, table_name, applied, modified
		FROM vector_assist.define_spec(table_name => 'va_docs', vector_column_name => 'embedding', target_recall => 0.95, tune_vector_index => true,
			prefilter_column_names => ARRAY['category'])`)
	if err != nil {
		t.Fatalf("define_spec: %v", err)
	}
	var queries, ids []string
	for rows.Next() {
		var id, q, why, spec, table string
		var applied, modified bool
		if err := rows.Scan(&id, &q, &why, &spec, &table, &applied, &modified); err != nil {
			t.Fatal(err)
		}
		if spec != "va_docs_embedding_spec" || table != "va_docs" || applied || modified || why == "" {
			t.Errorf("recommendation %s: spec %s table %s applied %v modified %v %q", id, spec, table, applied, modified, why)
		}
		queries, ids = append(queries, q), append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(queries) != 3 || !strings.HasPrefix(queries[0], "CREATE INDEX va_docs_embedding_hnsw_idx ON goog.va_docs USING hnsw (embedding vector_cosine_ops) WITH (m = ") ||
		!strings.Contains(queries[1], "ON goog.va_docs (category)") || queries[2] != "SET hnsw.ef_search TO" {
		t.Fatalf("define_spec's recommendations: %q", queries)
	}
	if s := alloyDBScalar(ctx, t, pg, "SELECT spec_id || ' ' || vector_index_type || ' ' || num_vectors || ' ' || dimensionality || ' ' || distance_func || ' ' || quantization || ' ' || target_top_k FROM vector_assist.list_specs(table_name => 'va_docs', column_name => 'embedding')"); s != "va_docs_embedding_spec hnsw 5000 8 cosine none 10" {
		t.Errorf("list_specs: %s", s)
	}
	ef := alloyDBScalar(ctx, t, pg, "SELECT substring(query FROM 'TO ([0-9]+)$') FROM vector_assist.get_recommendations(spec_id => 'va_docs_embedding_spec') WHERE query LIKE 'SET hnsw.ef_search%'")
	if v := alloyDBScalar(ctx, t, pg, "SELECT vector_assist.apply_spec(spec_id => 'va_docs_embedding_spec')::text"); v != "true" {
		t.Errorf("apply_spec: %s", v)
	}
	if v := alloyDBScalar(ctx, t, pg, "SELECT count(*) FILTER (WHERE applied)::text || '/' || count(*) FROM vector_assist.get_recommendations(spec_id => 'va_docs_embedding_spec')"); v != "3/3" {
		t.Errorf("applied: %s", v)
	}
	if v := alloyDBScalar(ctx, t, pg, "SHOW hnsw.ef_search"); v != ef {
		t.Errorf("hnsw.ef_search %s after apply_spec, want the recommended %s", v, ef)
	}
	if v := alloyDBScalar(ctx, t, pg, "SELECT string_agg(indexname, ',' ORDER BY indexname) FROM pg_indexes WHERE tablename = 'va_docs'"); v != "va_docs_category_idx,va_docs_embedding_hnsw_idx,va_docs_pkey" {
		t.Errorf("the table's indexes after apply_spec: %s", v)
	}
	// The recall the spec targeted, measured on its index.
	r := alloyDBScalar(ctx, t, pg, `SELECT recall::text || ' ' || index_type FROM vector_assist.evaluate_query_recall(ann_query => $$SELECT id FROM va_docs ORDER BY embedding <=> (SELECT embedding FROM va_docs WHERE id = 77) LIMIT 10$$, vector_search_configurations => '{"hnsw.ef_search": `+ef+`}')`)
	if !strings.HasSuffix(r, " HNSW") {
		t.Errorf("vector_assist.evaluate_query_recall: %s", r)
	}
	q := alloyDBScalar(ctx, t, pg, `SELECT vector_assist.generate_query(spec_id => 'va_docs_embedding_spec', search_vector => '[0.1,0.2,0.3,0.4,0.5,0.6,0.7,0.8]',
		top_k => 5, filter_expressions => ARRAY['category = ''c3'''])`)
	if !strings.HasPrefix(q, "SET hnsw.ef_search TO "+ef+"; SELECT * FROM goog.va_docs WHERE (category = 'c3') ORDER BY embedding <=> '[0.1,0.2,0.3,0.4,0.5,0.6,0.7,0.8]'::") ||
		!strings.HasSuffix(q, " LIMIT 5;") {
		t.Errorf("generate_query: %s", q)
	}
	// The generated query runs.
	alloyDBExec(ctx, t, pg, q)
	// modify_spec regenerates them: an IVFFlat index with L2 distance.
	if v := alloyDBScalar(ctx, t, pg, "SELECT string_agg(query, ' | ' ORDER BY recommendation_id) FROM vector_assist.modify_spec(spec_id => 'va_docs_embedding_spec', vector_index_type => 'ivfflat', distance_func => 'l2')"); !strings.HasPrefix(v, "CREATE INDEX va_docs_embedding_ivfflat_idx ON goog.va_docs USING ivfflat (embedding vector_l2_ops) WITH (lists = 5)") ||
		!strings.Contains(v, "SET ivfflat.probes TO ") {
		t.Errorf("modify_spec: %s", v)
	}
	if v := alloyDBScalar(ctx, t, pg, "SELECT vector_assist.modify_recommendation(recommendation_id => '"+ids[0]+"', modified_query => 'SELECT 1')::text"); v != "true" {
		t.Errorf("modify_recommendation: %s", v)
	}
	if v := alloyDBScalar(ctx, t, pg, "SELECT modified || ' ' || query FROM vector_assist.recommendations WHERE recommendation_id = '"+ids[0]+"'"); v != "true SELECT 1" {
		t.Errorf("modify_recommendation: %s", v)
	}
	// A text column: the embeddings first, with google_ml_integration.
	if v := alloyDBScalar(ctx, t, pg, "SELECT string_agg(query, ' | ' ORDER BY recommendation_id) FROM vector_assist.define_spec(table_name => 'va_docs', text_column_name => 'body')"); !strings.HasPrefix(v, "ALTER TABLE goog.va_docs ADD COLUMN IF NOT EXISTS body_embedding ") ||
		!strings.Contains(v, "SELECT ai.initialize_embeddings(model_id => 'text-embedding-005'") {
		t.Errorf("a text column's spec: %s", v)
	}
	if e := alloyDBExecErr(ctx, pg, "SELECT * FROM vector_assist.define_spec(table_name => 'va_docs', vector_column_name => 'embedding', vector_index_type => 'scann')"); !strings.Contains(e, `unsupported vector_index_type "scann"`) {
		t.Errorf("a ScaNN spec: %s", e)
	}

	// vector_assist.enabled off, with the official client: refused.
	c := alloyDBClients(t, h)["grpc"]
	inst, err := c.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: primary})
	if err != nil {
		t.Fatal(err)
	}
	flags := map[string]string{}
	for k, v := range inst.GetDatabaseFlags() {
		flags[k] = v
	}
	flags["vector_assist.enabled"] = "off"
	op, err := c.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: primary, DatabaseFlags: flags},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"database_flags"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	after := alloyDBConn(ctx, t, alloyDBDialer(t, h), primary, "goog", "goog-pw")
	defer after.Close(ctx)
	if v := alloyDBScalar(ctx, t, after, "SHOW vector_assist.enabled"); v != "off" {
		t.Errorf("vector_assist.enabled %s after UpdateInstance", v)
	}
	if e := alloyDBExecErr(ctx, after, "SELECT vector_assist.generate_query(spec_id => 'va_docs_embedding_spec', search_vector => '[1,2,3,4,5,6,7,8]')"); !strings.Contains(e, "vector assist is disabled") {
		t.Errorf("generate_query with vector_assist.enabled off: %s", e)
	}
}
