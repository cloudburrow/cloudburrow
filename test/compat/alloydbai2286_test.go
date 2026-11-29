//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/alloydbconn"
	"github.com/jackc/pgx/v5"
)

// TestAlloyDBAIRemainder2286 (#2286): the rest of AlloyDB AI's
// google_ml_integration, on a POSTGRES_18 cluster whose primary the
// official AlloyDB client creates with Google's flags
// (enable_faster_embedding_generation, enable_preview_ai_functions,
// enable_cost_optimized_ai_functions, enable_ai_function_acceleration,
// enable_forecasting, proxy_models_sampling_percentage), every model call
// answered by CloudBurrow's local Agent Platform endpoint (EmbeddingGemma
// and the local Gemma generation model). Through the official Go
// connector:
//
//   - auto embeddings (ai/generate-manage-auto-embeddings-for-tables):
//     ai.initialize_embeddings fills a table's embedding column in
//     batches, each vector the one ai.embedding answers for the row;
//     ai.embedding_progress_view reports it; in manual mode an insert and
//     an update mark their rows stale until ai.refresh_embeddings, which
//     transactional mode refuses, embedding each insert in its
//     transaction; ai.drop_embedding_config removes the configuration;
//   - the cursor forms of ai.if and ai.generate return a cursor of
//     (input, output) rows (evaluate-semantic-queries-ai-operators);
//   - ai.extract and ai.classify (PostgreSQL 18, Preview) answer in the
//     schema and the categories asked for;
//   - optimized ai.if (accelerate-queries-optimized-functions): the first
//     query schedules a proxy model, a "Cost Optimized AI Function
//     Worker" trains it on the LLM's answers to the sampled rows, and
//     ai.optimized_functions_view reports it READY; with
//     proxy_models_enable_llm_fallback off, so that no row can reach the
//     LLM, the proxy model gives the LLM's answer for every row; with
//     proxy_models_enable_accuracy_check on, a statement over rows whose
//     text no longer matches their (stale) embeddings fails the check and
//     goes to the LLM; ai.retrain_optimized_model retrains it, and
//     ai.delete_optimized_model deletes it;
//   - ai.forecast refuses an endpoint the local Agent Platform does not
//     serve, and a horizon past 128;
//
// and the official Cloud Monitoring client reads the node's
// node/mlintegration/incremental_bulk_embedding_call_count,
// refresh_bulk_embedding_call_count, optimized_models,
// proxy_model_rows_evaluated_count,
// proxy_model_estimated_token_savings_count and
// queries_redirected_to_llm_count.
//
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.monitoring.v3.MetricService/ListTimeSeries
func TestAlloyDBAIRemainder2286(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvLocalAI)
	c := alloyDBClients(t, h)["grpc"]
	mc := alloyDBMonitoring(t, h)
	project := h.Project()
	// Longer than alloyDBWait's 6 minutes: on a fresh instance the
	// primary's first start builds its PostgreSQL 18 image, and the
	// local models answer a few dozen prompts on the CPU.
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)

	loc := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("ai18-%d", time.Now().UnixNano()%1e6)
	name := loc + "/clusters/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteCluster(context.Background(), &alloydbpb.DeleteClusterRequest{Name: name, Force: true}); err == nil {
			_ = op.Wait(alloyDBWait(t))
		}
	})
	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &alloydbpb.Cluster{
		DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_18,
		PscConfig:       &alloydbpb.Cluster_PscConfig{PscEnabled: true},
		InitialUser:     &alloydbpb.UserPassword{User: "postgres", Password: "burrow-pw"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatal(err)
	}
	flags := map[string]string{}
	for _, f := range []string{"enable_faster_embedding_generation", "enable_preview_ai_functions", "enable_cost_optimized_ai_functions",
		"enable_ai_function_acceleration", "enable_forecasting"} {
		flags["google_ml_integration."+f] = "on"
	}
	// Every row in the proxy model's sample, so its training set is the
	// table.
	flags["google_ml_integration.proxy_models_sampling_percentage"] = "100"
	iop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: name, InstanceId: "primary", Instance: &alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}, DatabaseFlags: flags}})
	if err != nil {
		t.Fatal(err)
	}
	primary, err := waitLRO(ctx, iop)
	if err != nil {
		t.Fatal(err)
	}
	d := alloyDBDialer(t, h)
	pg := alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw", alloydbconn.WithPSC())
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pg.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	refused := func(q, want string) {
		t.Helper()
		if _, err := pg.Exec(ctx, q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error saying %q", q, err, want)
		}
	}
	var version int
	if err := pg.QueryRow(ctx, "SELECT current_setting('server_version_num')::int").Scan(&version); err != nil || version < 180000 {
		t.Fatalf("server_version_num = %d, %v", version, err)
	}
	exec("CREATE EXTENSION IF NOT EXISTS google_ml_integration")
	exec(fmt.Sprintf(`CALL google_ml.create_model(model_id => 'local-embed', model_request_url => 'publishers/google/models/%[1]s',
		model_provider => 'google', model_qualified_name => '%[1]s', model_type => 'text_embedding',
		model_auth_type => 'alloydb_service_agent_iam')`, embeddingModel))
	exec(fmt.Sprintf(`CALL google_ml.create_model(model_id => 'local-llm',
		model_request_url => 'https://aiplatform.googleapis.com/v1/projects/%s/locations/global/publishers/google/models/%s:generateContent',
		model_qualified_name => '%[2]s', model_provider => 'google', model_type => 'llm', model_auth_type => 'alloydb_service_agent_iam')`,
		project, localModel))

	// Auto embeddings, manual refresh: a table of reviews, half praise and
	// half complaint, embedded three rows a batch.
	good := []string{"The food was delicious and the staff were wonderful.", "Absolutely loved this place, the best meal I have had all year.",
		"Fantastic service, friendly waiters and perfect desserts.", "A delightful evening, everything was excellent."}
	bad := []string{"The food was cold and the staff were rude.", "Terrible experience, the worst meal I have had all year.",
		"Awful service, we waited an hour and the soup was spoiled.", "A miserable evening, everything was disappointing."}
	exec("CREATE TABLE reviews (id int PRIMARY KEY, review text, emb real[])")
	for i := range good {
		exec("INSERT INTO reviews VALUES ($1, $2), ($3, $4)", 2*i+1, good[i], 2*i+2, bad[i])
	}
	exec(`CALL ai.initialize_embeddings(model_id => 'local-embed', table_name => 'reviews', content_column => 'review',
		embedding_column => 'emb', batch_size => 3)`)
	var rows int64
	var status string
	if err := pg.QueryRow(ctx, "SELECT rows_processed, status FROM ai.embedding_progress_view WHERE table_name = 'reviews'").Scan(&rows, &status); err != nil ||
		rows != 8 || status != "success" {
		t.Errorf("embedding_progress_view = %d %q, %v; want 8 success", rows, status, err)
	}
	sameEmbedding := func(id int) {
		t.Helper()
		var got, want []float32
		if err := pg.QueryRow(ctx, "SELECT emb, ai.embedding('local-embed', review)::real[] FROM reviews WHERE id = $1", id).Scan(&got, &want); err != nil ||
			len(got) != 768 || len(want) != 768 {
			t.Fatalf("row %d's embedding: %d values, ai.embedding's %d, %v", id, len(got), len(want), err)
		}
		for i := range got {
			if math.Abs(float64(got[i]-want[i])) > 1e-5 {
				t.Fatalf("row %d's emb[%d] = %v, ai.embedding's %v", id, i, got[i], want[i])
			}
		}
	}
	sameEmbedding(1)
	sameEmbedding(8)
	exec("INSERT INTO reviews VALUES (9, 'Lovely staff and a superb wine list.')")
	exec("UPDATE reviews SET review = 'The food was delicious and the staff were wonderful!' WHERE id = 1")
	var stale []int32
	if err := pg.QueryRow(ctx, "SELECT array_agg(id ORDER BY id) FROM reviews WHERE emb IS NULL OR emb_ai_stale").Scan(&stale); err != nil ||
		!slices.Equal(stale, []int32{1, 9}) {
		t.Errorf("stale rows = %v, %v; want [1 9]", stale, err)
	}
	exec("CALL ai.refresh_embeddings(table_name => 'reviews', embedding_column => 'emb')")
	var left int
	if err := pg.QueryRow(ctx, "SELECT count(*) FROM reviews WHERE emb IS NULL OR emb_ai_stale").Scan(&left); err != nil || left != 0 {
		t.Errorf("after refresh_embeddings: %d stale rows, %v", left, err)
	}
	sameEmbedding(1)
	sameEmbedding(9)
	exec("DELETE FROM reviews WHERE id = 9")

	// Transactional: an insert is embedded in its own transaction, and
	// refresh_embeddings is disabled.
	exec("CREATE TABLE notes (id int PRIMARY KEY, body text, emb real[])")
	exec("INSERT INTO notes VALUES (1, 'Burrows keep a colony warm.')")
	exec(`CALL ai.initialize_embeddings(model_id => 'local-embed', table_name => 'notes', content_column => 'body',
		embedding_column => 'emb', incremental_refresh_mode => 'transactional')`)
	exec("INSERT INTO notes VALUES (2, 'Rabbits dig long tunnels.')")
	var dims int
	if err := pg.QueryRow(ctx, "SELECT cardinality(emb) FROM notes WHERE id = 2").Scan(&dims); err != nil || dims != 768 {
		t.Errorf("the inserted note's embedding: %d values, %v", dims, err)
	}
	refused("CALL ai.refresh_embeddings(table_name => 'notes', embedding_column => 'emb')", "transactional")

	// A partitioned table, and a table made its partition with
	// ai.embedding_prepare_partition.
	exec("CREATE TABLE parts (id int, region text, body text, emb real[]) PARTITION BY LIST (region)")
	exec("CREATE TABLE parts_eu PARTITION OF parts FOR VALUES IN ('eu')")
	exec("INSERT INTO parts VALUES (1, 'eu', 'Badgers dig setts.'), (2, 'eu', 'Moles dig runs.')")
	exec(`CALL ai.initialize_embeddings(model_id => 'local-embed', table_name => 'parts', content_column => 'body', embedding_column => 'emb')`)
	exec("CREATE TABLE parts_us (id int, region text, body text, emb real[])")
	exec("INSERT INTO parts_us VALUES (3, 'us', 'Prairie dogs dig towns.')")
	exec("CALL ai.embedding_prepare_partition(parent_table => 'parts', child_table => 'parts_us')")
	exec("ALTER TABLE parts ATTACH PARTITION parts_us FOR VALUES IN ('us')")
	exec("CALL ai.refresh_embeddings(table_name => 'parts_us', embedding_column => 'emb')")
	var embedded int
	if err := pg.QueryRow(ctx, "SELECT count(*) FROM parts WHERE cardinality(emb) = 768").Scan(&embedded); err != nil || embedded != 3 {
		t.Errorf("the partitioned table's embedded rows = %d, %v; want 3", embedded, err)
	}
	exec("CALL ai.drop_embedding_config(table_name => 'parts')")
	exec("CALL ai.drop_embedding_config(table_name => 'notes', embedding_column => 'emb')")
	if err := pg.QueryRow(ctx, "SELECT count(*) FROM ai.embedding_progress_view WHERE table_name = 'notes'").Scan(&left); err != nil || left != 0 {
		t.Errorf("notes' configuration after drop_embedding_config: %d rows, %v", left, err)
	}

	// The cursor forms, in a transaction (a cursor's lifetime).
	cursorRows := func(q string) (in []string, out []string) {
		t.Helper()
		tx, err := pg.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, "DECLARE src CURSOR FOR SELECT review FROM reviews WHERE id IN (2, 3) ORDER BY id"); err != nil {
			t.Fatal(err)
		}
		var result string
		if err := tx.QueryRow(ctx, q).Scan(&result); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		rs, err := tx.Query(ctx, "FETCH ALL FROM "+pgx.Identifier{result}.Sanitize())
		if err != nil {
			t.Fatal(err)
		}
		for rs.Next() {
			v, err := rs.Values()
			if err != nil || len(v) != 2 {
				t.Fatalf("a row of the result cursor: %v, %v", v, err)
			}
			in, out = append(in, fmt.Sprint(v[0])), append(out, fmt.Sprint(v[1]))
		}
		return in, out
	}
	in, out := cursorRows("SELECT ai.if('Is the following restaurant review positive?', 'src'::refcursor, 1, 'local-llm')")
	if !slices.Equal(in, []string{bad[0], good[1]}) || !slices.Equal(out, []string{"false", "true"}) {
		t.Errorf("ai.if's cursor = %q -> %q; want the bad review false, the good one true", in, out)
	}
	in, out = cursorRows("SELECT ai.generate('Reply to this review in one short sentence:', 'src'::refcursor, model_id => 'local-llm')")
	if len(in) != 2 || len(out) != 2 || strings.TrimSpace(out[0]) == "" || strings.TrimSpace(out[1]) == "" {
		t.Errorf("ai.generate's cursor = %q -> %q", in, out)
	}
	in, out = cursorRows("SELECT ai.rank('Score how positive this review is', 'src'::refcursor, model_id => 'local-llm')")
	if len(out) != 2 {
		t.Errorf("ai.rank's cursor = %q -> %q", in, out)
	} else {
		var lo, hi float64
		if _, err := fmt.Sscan(out[0], &lo); err != nil {
			t.Errorf("ai.rank's score %q: %v", out[0], err)
		}
		if _, err := fmt.Sscan(out[1], &hi); err != nil || hi <= lo {
			t.Errorf("ai.rank scored the bad review %v and the good one %q (%v)", lo, out[1], err)
		}
	}
	in, out = cursorRows("SELECT ai.analyze_sentiment(input_cursor => 'src'::refcursor, model_id => 'local-llm')")
	if !slices.Equal(out, []string{"negative", "positive"}) {
		t.Errorf("ai.analyze_sentiment's cursor = %q -> %q; want negative, positive", in, out)
	}
	in, out = cursorRows("SELECT ai.summarize(input_cursor => 'src'::refcursor, model_id => 'local-llm')")
	if len(out) != 2 || strings.TrimSpace(out[0]) == "" || strings.TrimSpace(out[1]) == "" {
		t.Errorf("ai.summarize's cursor = %q -> %q", in, out)
	}
	in, out = cursorRows("SELECT ai.classify(input_cursor => 'src'::refcursor, categories => ARRAY['positive', 'negative'], model_id => 'local-llm')")
	if !slices.Equal(out, []string{"negative", "positive"}) {
		t.Errorf("ai.classify's cursor = %q -> %q; want negative, positive", in, out)
	}
	in, out = cursorRows(`SELECT ai.extract(input_cursor => 'src'::refcursor, output_schema => '{"sentiment": "string"}', model_id => 'local-llm')`)
	for i, o := range out {
		var v map[string]any
		if err := json.Unmarshal([]byte(o), &v); err != nil || v["sentiment"] == nil {
			t.Errorf("ai.extract's cursor row %d = %q -> %q, %v", i, in[i], o, err)
		}
	}
	if len(out) != 2 {
		t.Errorf("ai.extract's cursor: %d rows", len(out))
	}

	// ai.extract and ai.classify.
	var extracted string
	if err := pg.QueryRow(ctx, `SELECT ai.extract(input => 'Hi, my name is Alex Carter and I live in Boston.',
		output_schema => '{"name": "string", "city": "string"}', model_id => 'local-llm')`).Scan(&extracted); err != nil {
		t.Errorf("ai.extract: %v", err)
	} else {
		var v map[string]any
		if err := json.Unmarshal([]byte(extracted), &v); err != nil || !strings.Contains(fmt.Sprint(v["name"]), "Alex") ||
			!strings.Contains(fmt.Sprint(v["city"]), "Boston") {
			t.Errorf("ai.extract = %s, %v; want Alex Carter of Boston", extracted, err)
		}
	}
	var classes []string
	if err := pg.QueryRow(ctx, `SELECT ai.classify(inputs => ARRAY[$1, $2], categories => ARRAY['positive', 'negative'], model_id => 'local-llm')`,
		good[0], bad[0]).Scan(&classes); err != nil || !slices.Equal(classes, []string{"positive", "negative"}) {
		t.Errorf("ai.classify = %q, %v; want positive, negative", classes, err)
	}

	// Optimized ai.if. The LLM's answer for each row, to compare the proxy
	// model's with.
	const prompt = "'Is the following restaurant review positive? Review: ' || r.review"
	llmAnswers := map[int32]bool{}
	rs, err := pg.Query(ctx, "SELECT id, ai.if(prompt => 'Is the following restaurant review positive? Review: ' || review, model_id => 'local-llm') FROM reviews")
	if err != nil {
		t.Fatal(err)
	}
	for rs.Next() {
		var id int32
		var v bool
		if err := rs.Scan(&id, &v); err != nil {
			t.Fatal(err)
		}
		llmAnswers[id] = v
	}
	if rs.Err() != nil || len(llmAnswers) != 8 {
		t.Fatalf("the LLM's answers: %v, %v", llmAnswers, rs.Err())
	}
	optimized := "SELECT r.id, ai.if(" + prompt + ", r.emb, 'local-llm') FROM reviews r ORDER BY r.id"
	// The first query schedules the training; its rows go to the LLM.
	exec(optimized)
	var modelID, contentExpr string
	for deadline := time.Now().Add(5 * time.Minute); ; {
		if err := pg.QueryRow(ctx, `SELECT status, content_expr FROM ai.optimized_functions_view WHERE table_name = 'reviews'
			AND embedding_column = 'emb' AND llm_model_id = 'local-llm'`).Scan(&status, &contentExpr); err == nil && status == "READY" {
			break
		}
		if time.Now().After(deadline) {
			var jobs int
			_ = pg.QueryRow(ctx, "SELECT count(*) FROM google_ml.proxy_training_jobs").Scan(&jobs)
			t.Fatalf("the proxy model is %q after 5 minutes (%d training jobs)", status, jobs)
		}
		time.Sleep(3 * time.Second)
	}
	if err := pg.QueryRow(ctx, "SELECT model_id FROM google_ml.proxy_models_expr_mapping WHERE content_expr = $1", contentExpr).Scan(&modelID); err != nil ||
		!strings.HasPrefix(modelID, "com_if_") {
		t.Errorf("the proxy model's id = %q, %v", modelID, err)
	}
	proxyAnswers := func() map[int32]bool {
		t.Helper()
		got := map[int32]bool{}
		rs, err := pg.Query(ctx, optimized)
		if err != nil {
			t.Fatalf("%s: %v", optimized, err)
		}
		for rs.Next() {
			var id int32
			var v bool
			if err := rs.Scan(&id, &v); err != nil {
				t.Fatal(err)
			}
			got[id] = v
		}
		if err := rs.Err(); err != nil {
			t.Fatalf("%s: %v", optimized, err)
		}
		return got
	}
	// No fallback: the query fails if any row would reach the LLM.
	exec("SET google_ml_integration.proxy_models_enable_llm_fallback = off")
	if got := proxyAnswers(); fmt.Sprint(got) != fmt.Sprint(llmAnswers) {
		t.Errorf("the proxy model answered %v, the LLM %v", got, llmAnswers)
	}
	refused("SELECT count(*) FROM reviews r WHERE ai.if('Is this a complaint? ' || r.review, r.emb, 'local-llm')",
		"Optimized model fallback to LLM prevented by GUC google_ml_integration.proxy_models_enable_llm_fallback")
	exec("SET google_ml_integration.proxy_models_enable_llm_fallback = on")
	// The accuracy check: the texts flipped, the embeddings stale, so the
	// proxy model's answers miss the LLM's and the statement goes to it.
	exec("SET google_ml_integration.proxy_models_enable_accuracy_check = on")
	exec("UPDATE reviews SET review = CASE WHEN id % 2 = 1 THEN $1 ELSE $2 END", bad[0], good[0])
	if got := proxyAnswers(); len(got) != 8 || got[1] || !got[2] {
		t.Errorf("after the accuracy check failed: %v; want the LLM's answers for the new texts", got)
	}
	exec("RESET google_ml_integration.proxy_models_enable_accuracy_check")
	exec("CALL ai.refresh_embeddings(table_name => 'reviews', embedding_column => 'emb')")
	var trained int
	exec("SELECT ai.retrain_optimized_model(model_id => $1)", modelID)
	if err := pg.QueryRow(ctx, "SELECT times_trained FROM ai.optimized_functions_view WHERE content_expr = $1", contentExpr).Scan(&trained); err != nil || trained != 2 {
		t.Errorf("times_trained after ai.retrain_optimized_model = %d, %v", trained, err)
	}
	// Online training: the query trains its model and answers with it, no
	// row reaching the LLM.
	exec("SET google_ml_integration.proxy_models_enable_online_training = on")
	exec("SET google_ml_integration.proxy_models_enable_llm_fallback = off")
	var praised int
	if err := pg.QueryRow(ctx, "SELECT count(*) FROM reviews r WHERE ai.if('Does this review praise the restaurant? Review: ' || r.review, r.emb, 'local-llm')").
		Scan(&praised); err != nil || praised != 4 {
		t.Errorf("online training: %d praising reviews, %v; want 4", praised, err)
	}
	exec("RESET google_ml_integration.proxy_models_enable_llm_fallback")
	exec("RESET google_ml_integration.proxy_models_enable_online_training")
	var before, after int
	_ = pg.QueryRow(ctx, "SELECT sum(times_trained) FROM ai.optimized_functions_view WHERE table_name = 'reviews' AND status = 'READY'").Scan(&before)
	exec("SELECT ai.retrain_optimized_models(table_name => 'reviews')")
	if err := pg.QueryRow(ctx, "SELECT sum(times_trained) FROM ai.optimized_functions_view WHERE table_name = 'reviews' AND status = 'READY'").Scan(&after); err != nil ||
		after <= before {
		t.Errorf("times_trained after ai.retrain_optimized_models: %d, before %d, %v", after, before, err)
	}

	// ai.forecast of an endpoint that does not exist (TimesFM deployed
	// from Model Garden is TestAlloyDBAIForecast2288's). The request
	// reaches the local endpoint, which answers it as it answers the
	// official client for an endpoint it does not serve, and the call
	// fails with that answer.
	exec(fmt.Sprintf(`CALL google_ml.create_model(model_id => 'timesfm',
		model_request_url => 'https://us-central1-aiplatform.googleapis.com/v1/projects/%s/locations/us-central1/endpoints/2286:predict',
		model_qualified_name => 'timesfm_v2', model_provider => 'google', model_type => 'ts_forecasting', model_auth_type => 'alloydb_service_agent_iam')`, project))
	refused(`SELECT * FROM ai.forecast(model_id => 'timesfm', source_query => 'SELECT d, v FROM (VALUES (date ''2026-01-01'', 10.0), (date ''2026-01-02'', 12.0), (date ''2026-01-03'', 11.0)) x(d, v)',
		data_col => 'v', timestamp_col => 'd', horizon => 2, conf_level => 0.8)`, `model "timesfm" request failed with status`)
	refused(`SELECT * FROM ai.forecast(model_id => 'timesfm', source_table => 'reviews', data_col => 'id', timestamp_col => 'id',
		horizon => 200, conf_level => 0.8)`, "horizon")

	// The node's metrics, read before the deletions empty the gauge.
	node := fmt.Sprintf(`resource.labels.cluster_id = %q AND resource.labels.instance_id = "primary"`, id)
	type check struct {
		metric, filter string
		atLeast        float64
	}
	checks := []check{
		// reviews, notes and parts initialized; reviews refreshed twice,
		// parts_us once.
		{"incremental_bulk_embedding_call_count", `metric.labels.status = "success"`, 3},
		{"refresh_bulk_embedding_call_count", `metric.labels.status = "total"`, 3},
		{"refresh_bulk_embedding_call_count", `metric.labels.status = "success"`, 3},
		// Three models: the reviews', the refused query's and the online
		// one.
		{"optimized_models", `metric.labels.function_type = "IF"`, 3},
		{"proxy_model_rows_evaluated_count", `metric.labels.function_type = "IF"`, 8},
		{"proxy_model_estimated_token_savings_count", `metric.labels.function_type = "IF"`, 1},
		{"queries_redirected_to_llm_count", "", 1},
	}
	for deadline := time.Now().Add(4 * time.Minute); ; {
		var missing []string
		for _, ck := range checks {
			f := node
			if ck.filter != "" {
				f += " AND " + ck.filter
			}
			ts := alloyDBSeries(ctx, t, mc, project, "node/mlintegration/"+ck.metric, f)
			n := 0.0
			for _, s := range ts {
				if r := s.GetResource(); r.GetType() != "alloydb.googleapis.com/InstanceNode" || r.GetLabels()["node_id"] == "" {
					t.Errorf("%s's resource = %v", ck.metric, r)
				}
				if ck.metric == "optimized_models" {
					n = math.Max(n, float64(s.GetPoints()[0].GetValue().GetInt64Value()))
					continue
				}
				for _, p := range s.GetPoints() {
					n += float64(p.GetValue().GetInt64Value()) + p.GetValue().GetDoubleValue()
				}
			}
			if n < ck.atLeast {
				missing = append(missing, fmt.Sprintf("%s %s = %v, want at least %v", ck.metric, ck.filter, n, ck.atLeast))
			}
		}
		if len(missing) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("node/mlintegration series: %s", strings.Join(missing, "; "))
		}
		time.Sleep(10 * time.Second)
	}

	exec("SELECT ai.delete_optimized_model(model_id => $1)", modelID)
	exec("CALL ai.delete_all_optimized_models()")
	if err := pg.QueryRow(ctx, "SELECT count(*) FROM ai.optimized_functions_view").Scan(&left); err != nil || left != 0 {
		t.Errorf("after the deletions: %d proxy models, %v", left, err)
	}
	refused("SELECT ai.delete_optimized_model(model_id => 'com_if_0_0')", "does not exist")
}
