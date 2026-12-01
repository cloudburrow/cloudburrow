//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/alloydbconn"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// mlStub is a model endpoint on this machine (register-model-endpoint's
// custom provider), over HTTPS on a port of CloudBurrow's test range: an
// embedding model, a Gemini-format LLM, a Cohere-format reranker and two
// that fail. It records the requests it is sent.
type mlStub struct {
	srv  *httptest.Server
	mu   sync.Mutex
	seen []mlStubRequest
}

type mlStubRequest struct {
	Path   string
	Header http.Header
	Body   map[string]any
}

func newMLStub(t *testing.T) *mlStub {
	t.Helper()
	s := &mlStub{}
	s.srv = httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	var lis net.Listener
	for i := 0; i < 50 && lis == nil; i++ {
		l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(20000+rand.Intn(11900)))
		if err == nil {
			lis = l
		}
	}
	if lis == nil {
		t.Fatal("no free port in 20000-31900 for the model endpoint")
	}
	s.srv.Listener = lis
	s.srv.StartTLS()
	t.Cleanup(s.srv.Close)
	return s
}

func (s *mlStub) url(path string) string { return s.srv.URL + path }

func (s *mlStub) requests(path string) []mlStubRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []mlStubRequest
	for _, r := range s.seen {
		if r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

func (s *mlStub) serve(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(b, &body)
	s.mu.Lock()
	s.seen = append(s.seen, mlStubRequest{Path: r.URL.Path, Header: r.Header.Clone(), Body: body})
	s.mu.Unlock()
	reply := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	switch r.URL.Path {
	case "/embed":
		// The embedding is the text's length, then 1 and 2.
		text, _ := body["text"].(string)
		reply(map[string]any{"vector": []float64{float64(len(text)), 1, 2}})
	case "/v1/generate":
		parts, _ := body["contents"].([]any)
		prompt := ""
		if len(parts) > 0 {
			p, _ := parts[0].(map[string]any)["parts"].([]any)
			if len(p) > 0 {
				prompt, _ = p[0].(map[string]any)["text"].(string)
			}
		}
		answer := "ECHO " + prompt[max(0, len(prompt)-24):]
		switch {
		case strings.Contains(prompt, "true or false"):
			answer = strconv.FormatBool(strings.Contains(prompt, "Paris"))
		case strings.Contains(prompt, "scale from 0 to 10"):
			answer = "8"
		case strings.Contains(prompt, "sentiment"):
			answer = "Negative."
		}
		reply(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"role": "model",
			"parts": []any{map[string]any{"text": answer}}}}}})
	case "/rerank":
		docs, _ := body["documents"].([]any)
		var results []any
		for i := range docs {
			results = append(results, map[string]any{"index": i, "relevance_score": float64(i+1) / 10})
		}
		reply(map[string]any{"results": results})
	case "/fail":
		http.Error(w, `{"error":"overloaded"}`, http.StatusInternalServerError)
	case "/quota":
		http.Error(w, `{"error":"rate limited"}`, http.StatusTooManyRequests)
	default:
		http.NotFound(w, r)
	}
}

// TestAlloyDBMLIntegration2285 (#2285): AlloyDB AI's google_ml_integration
// on the PostgreSQL engine, as Google documents it
// (docs.cloud.google.com/alloydb/docs/reference/model-endpoint,
// ai/register-model-endpoint, ai/invoke-predictions,
// ai/evaluate-semantic-queries-ai-operators, ai/analyze-sentiment,
// ai/summarize-content), against model endpoints on this machine. The
// official AlloyDB client creates a primary with no flag; through the
// official Go connector, CREATE EXTENSION google_ml_integration makes
// 1.6.5 with model_info_view's pre-registered models. A Secret Manager
// secret (the official client) is google_ml.create_sm_secret's; a custom
// text_embedding model registered with it, transform functions and a
// header function embeds through google_ml.embedding, its request
// carrying Authorization: Bearer and the header; a custom llm model
// answers ai.if, ai.rank, ai.generate (scalar and array forms),
// ai.analyze_sentiment, google_ml.predict_row and, with
// enable_preview_ai_functions set in the session, ai.summarize and
// ai.agg_summarize, and refuses ai.extract and ai.classify, which need
// PostgreSQL 18 (#2286); a reranking model with Cohere's transforms answers
// ai.rank's rows; alter_model, list_model and drop_model, and the
// refusals: a duplicate, a generic model with transforms, an http URL, a
// secret in use, a Vertex AI model with no local endpoint, a host on the
// internet. ExecuteSql (the official client, AlloyDB Studio's path) reads
// model_info_view. The instance's enable_ai_query_engine off refuses
// ai.if. The official Cloud Monitoring client reads the node's
// node/mlintegration/model_call_count, model_error_count (ERROR_5XX,
// ERROR_QUOTA), prediction_function_call_count,
// prediction_function_latencies and registered_models.
//
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/UpdateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/ExecuteSql, google.monitoring.v3.MetricService/ListTimeSeries, google.cloud.secretmanager.v1.SecretManagerService/AddSecretVersion
func TestAlloyDBMLIntegration2285(t *testing.T) {
	h := New(t)
	shardEndpoint(h, envCloudSQLSecrets, EnvSecrets)
	c := alloyDBClients(t, h)["grpc"]
	mc := alloyDBMonitoring(t, h)
	sm := secretsClient(t, h)
	stub := newMLStub(t)
	project := h.Project()
	ctx := alloyDBWait(t)

	secretID := fmt.Sprintf("ml-key-%d", time.Now().UnixNano()%1e6)
	parent := "projects/" + project
	if _, err := sm.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: parent, SecretId: secretID,
		Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{
			Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = sm.DeleteSecret(context.Background(), &secretmanagerpb.DeleteSecretRequest{Name: parent + "/secrets/" + secretID})
	})
	ver, err := sm.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: parent + "/secrets/" + secretID,
		Payload: &secretmanagerpb.SecretPayload{Data: []byte("sk-local-2285")}})
	if err != nil {
		t.Fatal(err)
	}

	loc := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("ml-%d", time.Now().UnixNano()%1e6)
	name := loc + "/clusters/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteCluster(context.Background(), &alloydbpb.DeleteClusterRequest{Name: name, Force: true}); err == nil {
			_ = op.Wait(alloyDBWait(t))
		}
	})
	// POSTGRES_16, named (#2291): the refusal of ai.extract and
	// ai.classify below is that of a version before 18, the default.
	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &alloydbpb.Cluster{
		DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_16,
		PscConfig:       &alloydbpb.Cluster_PscConfig{PscEnabled: true},
		InitialUser:     &alloydbpb.UserPassword{User: "postgres", Password: "burrow-pw"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatal(err)
	}
	iop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: name, InstanceId: "primary", Instance: &alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}}})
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

	exec("CREATE EXTENSION IF NOT EXISTS google_ml_integration")
	var extVersion string
	if err := pg.QueryRow(ctx, "SELECT extversion FROM pg_extension WHERE extname = 'google_ml_integration'").Scan(&extVersion); err != nil || extVersion != "1.6.5" {
		t.Fatalf("google_ml_integration's version = %q, %v", extVersion, err)
	}
	var pre int
	if err := pg.QueryRow(ctx, `SELECT count(*) FROM google_ml.model_info_view WHERE model_id IN ('text-embedding-005', 'gemini-embedding-001', 'gemini-3.5-flash-lite')
		AND model_provider = 'google'`).Scan(&pre); err != nil || pre != 3 {
		t.Errorf("pre-registered models = %d, %v", pre, err)
	}

	// The secret, and the transform and header functions of a custom
	// embedding model (reference/model-endpoint's signatures).
	exec(fmt.Sprintf("CALL google_ml.create_sm_secret(secret_id => 'stub-key', secret_path => '%s')", ver.GetName()))
	exec(`CREATE SCHEMA app`)
	exec(`CREATE FUNCTION app.embed_in(model_id varchar(100), input_text text) RETURNS json LANGUAGE sql
		AS $$ SELECT json_build_object('text', input_text) $$`)
	exec(`CREATE FUNCTION app.embed_out(model_id varchar(100), response_json json) RETURNS real[] LANGUAGE sql
		AS $$ SELECT array_agg(v::real ORDER BY o) FROM json_array_elements_text(response_json->'vector') WITH ORDINALITY AS e(v, o) $$`)
	exec(`CREATE FUNCTION app.headers(model_id varchar(100), input_text text) RETURNS json LANGUAGE sql
		AS $$ SELECT json_build_object('X-Tenant', 'burrow') $$`)
	exec(fmt.Sprintf(`CALL google_ml.create_model(model_id => 'stub-embed', model_request_url => '%s', model_provider => 'custom',
		model_type => 'text_embedding', model_qualified_name => 'stub-embedder', model_auth_type => 'secret_manager',
		model_auth_id => 'stub-key', generate_headers_fn => 'app.headers', model_in_transform_fn => 'app.embed_in',
		model_out_transform_fn => 'app.embed_out')`, stub.url("/embed")))
	var vec []float32
	if err := pg.QueryRow(ctx, "SELECT google_ml.embedding(model_id => 'stub-embed', content => 'hello burrow')").Scan(&vec); err != nil ||
		len(vec) != 3 || vec[0] != 12 || vec[1] != 1 || vec[2] != 2 {
		t.Fatalf("google_ml.embedding = %v, %v", vec, err)
	}
	if rs := stub.requests("/embed"); len(rs) != 1 || rs[0].Header.Get("Authorization") != "Bearer sk-local-2285" ||
		rs[0].Header.Get("X-Tenant") != "burrow" || rs[0].Body["text"] != "hello burrow" {
		t.Errorf("the embedding request = %+v", rs)
	}
	// ai.embedding is google_ml.embedding (reference/model-endpoint).
	if err := pg.QueryRow(ctx, "SELECT ai.embedding('stub-embed', 'abc')").Scan(&vec); err != nil || len(vec) != 3 || vec[0] != 3 {
		t.Errorf("ai.embedding = %v, %v", vec, err)
	}

	// A custom llm model answers the AI query engine's functions.
	exec(fmt.Sprintf(`CALL google_ml.create_model(model_id => 'stub-llm', model_request_url => '%s', model_provider => 'custom',
		model_type => 'llm', model_qualified_name => 'stub-gemini')`, stub.url("/v1/generate")))
	var yes, no bool
	if err := pg.QueryRow(ctx, "SELECT ai.if(prompt => 'Paris is the capital of France', model_id => 'stub-llm'), "+
		"ai.if(prompt => 'Berlin is the capital of France', model_id => 'stub-llm')").Scan(&yes, &no); err != nil || !yes || no {
		t.Errorf("ai.if = %v, %v, %v", yes, no, err)
	}
	var many []bool
	if err := pg.QueryRow(ctx, "SELECT ai.if(prompts => ARRAY['Paris is in France', 'Rome is in France'], model_id => 'stub-llm')").Scan(&many); err != nil ||
		len(many) != 2 || !many[0] || many[1] {
		t.Errorf("ai.if over an array = %v, %v", many, err)
	}
	var score float32
	if err := pg.QueryRow(ctx, "SELECT ai.rank(prompt => 'How well does a burrow keep out the rain?', model_id => 'stub-llm')").Scan(&score); err != nil || score != 8 {
		t.Errorf("ai.rank = %v, %v", score, err)
	}
	var text string
	if err := pg.QueryRow(ctx, "SELECT ai.generate(prompt => 'Name a burrowing animal', model_id => 'stub-llm')").Scan(&text); err != nil ||
		!strings.HasPrefix(text, "ECHO ") || !strings.Contains(text, "burrowing animal") {
		t.Errorf("ai.generate = %q, %v", text, err)
	}
	var texts []string
	if err := pg.QueryRow(ctx, "SELECT ai.generate(prompts => ARRAY['one', 'two'], model_id => 'stub-llm')").Scan(&texts); err != nil ||
		len(texts) != 2 || texts[1] != "ECHO two" {
		t.Errorf("ai.generate over an array = %q, %v", texts, err)
	}
	if err := pg.QueryRow(ctx, "SELECT ai.analyze_sentiment(input => 'The tunnel flooded again.', model_id => 'stub-llm')").Scan(&text); err != nil || text != "negative" {
		t.Errorf("ai.analyze_sentiment = %q, %v", text, err)
	}
	refused("SELECT ai.analyze_sentiment(input => '  ', model_id => 'stub-llm')", "Invalid input: input cannot be null or empty.")
	var raw string
	if err := pg.QueryRow(ctx, `SELECT google_ml.predict_row('stub-llm', '{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}')::text`).Scan(&raw); err != nil ||
		!strings.Contains(raw, `"candidates"`) || !strings.Contains(raw, "ECHO hi") {
		t.Errorf("google_ml.predict_row = %s, %v", raw, err)
	}
	// ai.summarize is Preview, behind enable_preview_ai_functions, which a
	// session may set (reference/model-endpoint).
	refused("SELECT ai.summarize(input => 'Burrows keep a colony warm.', model_id => 'stub-llm')", "enable_preview_ai_functions")
	exec("SET google_ml_integration.enable_preview_ai_functions = on")
	if err := pg.QueryRow(ctx, "SELECT ai.summarize(input => 'Burrows keep a colony warm.', model_id => 'stub-llm')").Scan(&text); err != nil ||
		!strings.Contains(text, "colony warm.") {
		t.Errorf("ai.summarize = %q, %v", text, err)
	}
	if err := pg.QueryRow(ctx, "SELECT ai.agg_summarize(t, 'stub-llm'::varchar) FROM (VALUES ('first row'), ('second row')) v(t)").Scan(&text); err != nil ||
		!strings.Contains(text, "second row") {
		t.Errorf("ai.agg_summarize = %q, %v", text, err)
	}
	// ai.extract and ai.classify are PostgreSQL 18's (#2286): this
	// cluster's default version refuses them, Preview flag or not.
	refused(`SELECT ai.extract(input => 'Spoke with Alex.', output_schema => '{"name": "string"}', model_id => 'stub-llm')`,
		"supported on PostgreSQL version 18 and later")
	refused("SELECT ai.classify(input => 'A burrow.', categories => ARRAY['animals', 'tools'], model_id => 'stub-llm')",
		"supported on PostgreSQL version 18 and later")

	// A reranking model with Cohere's transforms (register-model-endpoint).
	exec(`CREATE FUNCTION app.rank_in(model_id varchar(100), search_string text, documents text[], top_n int DEFAULT NULL) RETURNS json
		LANGUAGE sql AS $$ SELECT json_build_object('model', 'rerank-v3.5', 'query', search_string, 'documents', documents, 'top_n', top_n) $$`)
	exec(`CREATE FUNCTION app.rank_out(model_id varchar(100), response_json json) RETURNS TABLE (index int, score real)
		LANGUAGE sql AS $$ SELECT (r->>'index')::int + 1, (r->>'relevance_score')::real FROM json_array_elements(response_json->'results') r $$`)
	exec(fmt.Sprintf(`CALL google_ml.create_model(model_id => 'stub-rank', model_request_url => '%s', model_provider => 'custom',
		model_type => 'reranking', model_qualified_name => 'rerank-v3.5', model_in_transform_fn => 'app.rank_in',
		model_out_transform_fn => 'app.rank_out')`, stub.url("/rerank")))
	rows, err := pg.Query(ctx, "SELECT index, score FROM ai.rank(model_id => 'stub-rank', search_string => 'dry burrow', documents => ARRAY['a', 'b', 'c']) ORDER BY index")
	if err != nil {
		t.Fatal(err)
	}
	var ranked []string
	for rows.Next() {
		var i int
		var s float32
		if err := rows.Scan(&i, &s); err != nil {
			t.Fatal(err)
		}
		ranked = append(ranked, fmt.Sprintf("%d:%.1f", i, s))
	}
	rows.Close()
	if strings.Join(ranked, " ") != "1:0.1 2:0.2 3:0.3" {
		t.Errorf("ai.rank of a reranking model = %v", ranked)
	}

	// Errors from the provider, which the error counts count.
	for _, p := range []string{"fail", "quota"} {
		exec(fmt.Sprintf(`CALL google_ml.create_model(model_id => 'stub-%s', model_request_url => '%s', model_qualified_name => 'stub-%s')`, p, stub.url("/"+p), p))
	}
	refused(`SELECT google_ml.predict_row('stub-fail', '{}')`, "status 500")
	refused(`SELECT google_ml.predict_row('stub-quota', '{}')`, "status 429")

	// The registry: alter_model, list_model, and what Google refuses.
	exec(`CALL google_ml.alter_model('stub-fail', NULL, NULL, NULL, 'stub-fail-2', NULL, NULL, NULL, NULL, NULL, NULL, NULL)`)
	if err := pg.QueryRow(ctx, "SELECT (google_ml.list_model('stub-fail')).model_qualified_name").Scan(&text); err != nil || text != "stub-fail-2" {
		t.Errorf("list_model after alter_model = %q, %v", text, err)
	}
	refused(fmt.Sprintf(`CALL google_ml.create_model(model_id => 'stub-llm', model_request_url => '%s')`, stub.url("/x")), "already exists")
	refused(fmt.Sprintf(`CALL google_ml.create_model(model_id => 'generic-t', model_request_url => '%s', model_in_transform_fn => 'app.embed_in')`,
		stub.url("/x")), "generic model")
	refused(`CALL google_ml.create_model(model_id => 'plain-http', model_request_url => 'http://127.0.0.1:1/x')`, "https")
	refused(`CALL google_ml.drop_sm_secret('stub-key')`, "is used by model")
	refused(`CALL google_ml.drop_model('text-embedding-005')`, "pre-registered")
	// No local Agent Platform endpoint in this instance: a Vertex AI model
	// is refused, and never sent to Google.
	refused(`SELECT embedding('text-embedding-005', 'burrow')`, "local Agent Platform endpoint")
	// A host on the internet (TEST-NET-3) is never called.
	exec(`CALL google_ml.create_model(model_id => 'far', model_request_url => 'https://203.0.113.7/v1/embeddings', model_provider => 'open_ai',
		model_type => 'text_embedding', model_qualified_name => 'text-embedding-3-small', model_auth_type => 'secret_manager', model_auth_id => 'stub-key')`)
	refused(`SELECT google_ml.embedding('far', 'burrow')`, "not on this machine or a private network")

	// AlloyDB Studio's path: ExecuteSql through the official client.
	res, err := c.ExecuteSql(ctx, &alloydbpb.ExecuteSqlRequest{Instance: primary.GetName(), Database: "postgres", User: "postgres",
		UserCredential: &alloydbpb.ExecuteSqlRequest_Password{Password: "burrow-pw"},
		SqlStatement:   "SELECT model_id, model_provider, model_type FROM google_ml.model_info_view WHERE model_id LIKE 'stub-%' ORDER BY model_id"})
	if err != nil || len(res.GetSqlResults()) != 1 || len(res.GetSqlResults()[0].GetRows()) != 5 ||
		res.GetSqlResults()[0].GetRows()[0].GetValues()[0].GetValue() != "stub-embed" {
		t.Errorf("ExecuteSql of model_info_view: %v, %v", res, err)
	}
	exec(`CALL google_ml.drop_model('far')`)

	// The node's metrics.
	node := fmt.Sprintf(`resource.labels.cluster_id = %q AND resource.labels.instance_id = "primary"`, id)
	want := map[string]string{
		"model_call_count":               `metric.labels.provider = "custom" AND metric.labels.model_qualified_name = "stub-embedder"`,
		"model_error_count":              `metric.labels.error_code = "ERROR_5XX"`,
		"prediction_function_call_count": `metric.labels.function_name = "llm_if"`,
		"prediction_function_latencies":  `metric.labels.function_name = "text_embedding" AND metric.labels.model_name = "stub-embedder"`,
		"registered_models":              `metric.labels.model_id = "stub-embed" AND metric.labels.database = "postgres" AND metric.labels.model_type = "text_embedding"`,
	}
	for deadline := time.Now().Add(4 * time.Minute); ; {
		missing := []string{}
		for m, f := range want {
			ts := alloyDBSeries(ctx, t, mc, project, "node/mlintegration/"+m, node+" AND "+f)
			if len(ts) == 0 {
				missing = append(missing, m)
				continue
			}
			if r := ts[0].GetResource(); r.GetType() != "alloydb.googleapis.com/InstanceNode" || r.GetLabels()["node_id"] == "" {
				t.Errorf("%s's resource = %v", m, r)
			}
			switch m {
			case "model_call_count":
				if n := pointSum(ts); n != 2 {
					t.Errorf("model_call_count of stub-embedder = %d, want 2", n)
				}
			case "prediction_function_latencies":
				if ts[0].GetPoints()[0].GetValue().GetDistributionValue().GetCount() < 1 {
					t.Errorf("prediction_function_latencies = %v", ts[0].GetPoints())
				}
			case "registered_models":
				if v := ts[0].GetPoints()[0].GetValue().GetInt64Value(); v != 1 {
					t.Errorf("registered_models = %d", v)
				}
			}
		}
		if len(missing) == 0 {
			if q := alloyDBSeries(ctx, t, mc, project, "node/mlintegration/model_error_count", node+` AND metric.labels.error_code = "ERROR_QUOTA"`); pointSum(q) != 1 {
				t.Errorf("model_error_count ERROR_QUOTA = %d, want 1", pointSum(q))
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("node/mlintegration metrics missing: %v", missing)
		}
		time.Sleep(10 * time.Second)
	}

	// enable_ai_query_engine off refuses the AI query engine's functions.
	uop, err := c.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: primary.GetName(),
		DatabaseFlags: map[string]string{"google_ml_integration.enable_ai_query_engine": "off"}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"database_flags"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, uop); err != nil {
		t.Fatal(err)
	}
	pg2 := alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw", alloydbconn.WithPSC())
	if _, err := pg2.Exec(ctx, "SELECT ai.if(prompt => 'Paris is in France', model_id => 'stub-llm')"); err == nil ||
		!strings.Contains(err.Error(), "enable_ai_query_engine") {
		t.Errorf("ai.if with enable_ai_query_engine off: %v", err)
	}
	// The models stay registered, and model management still works.
	if _, err := pg2.Exec(ctx, "CALL google_ml.drop_model('stub-quota')"); err != nil {
		t.Errorf("drop_model: %v", err)
	}
}
