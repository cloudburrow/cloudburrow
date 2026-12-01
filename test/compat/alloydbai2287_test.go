//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/alloydbconn"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// TestAlloyDBAgentPlatformModels2287 (#2287): AlloyDB AI's
// google_ml_integration calling Agent Platform (Vertex AI) models, which
// CloudBurrow answers from the instance's local Agent Platform endpoint:
// EmbeddingGemma (--local-ai-embeddings) and the local Gemma generation
// model (--local-ai-model), the ones the localai shard's Agent Platform
// tests call. The official AlloyDB client creates a cluster and a primary
// on the PostgreSQL engine; through the official Go connector, CREATE
// EXTENSION google_ml_integration, then
//
//   - google_ml.create_model of a google text_embedding model by its
//     relative path and qualified name (register-model-endpoint's
//     example), with no request URL, whose google_ml.embedding,
//     ai.embedding and the unregistered public.embedding are each the
//     vector the official aiplatform PredictionClient's Predict answers on
//     the same endpoint for the same model;
//   - google_ml.create_model of a google llm model at its documented
//     global :generateContent URL, whose google_ml.predict_row with a
//     greedy generationConfig answers the text and modelVersion the
//     PredictionClient's GenerateContent answers for the same request,
//     ai.generate answers text, and ai.if decides an obvious fact and its
//     opposite;
//   - a Vertex AI model the endpoint does not serve (text-embedding-005)
//     is refused in the endpoint's words, the PredictionClient's NOT_FOUND
//     message, never substituted;
//
// and the official Cloud Monitoring client reads the node's
// node/mlintegration/model_call_count (provider google, each model),
// model_error_count (ERROR_4XX), prediction_function_call_count,
// prediction_function_latencies and registered_models.
//
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.aiplatform.v1.PredictionService/Predict, google.cloud.aiplatform.v1.PredictionService/GenerateContent, google.monitoring.v3.MetricService/ListTimeSeries
func TestAlloyDBAgentPlatformModels2287(t *testing.T) {
	h := New(t)
	// Both local models: the embedding runtime and the generation model,
	// on the one local Agent Platform endpoint.
	h.Endpoint(EnvLocalAI)
	pc := predictionClientAt(t, h, EnvEmbeddings)
	c := alloyDBClients(t, h)["grpc"]
	mc := alloyDBMonitoring(t, h)
	project := h.Project()
	ctx := alloyDBWait(t)

	loc := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("ai-%d", time.Now().UnixNano()%1e6)
	name := loc + "/clusters/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteCluster(context.Background(), &alloydbpb.DeleteClusterRequest{Name: name, Force: true}); err == nil {
			_ = op.Wait(alloyDBWait(t))
		}
	})
	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &alloydbpb.Cluster{
		PscConfig:   &alloydbpb.Cluster_PscConfig{PscEnabled: true},
		InitialUser: &alloydbpb.UserPassword{User: "postgres", Password: "burrow-pw"}}})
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
	exec("CREATE EXTENSION IF NOT EXISTS google_ml_integration")

	// The embedding model, registered as Google's example registers
	// gemini-embedding-001: a relative path, no URL.
	exec(fmt.Sprintf(`CALL google_ml.create_model(model_id => 'local-embed', model_request_url => 'publishers/google/models/%[1]s',
		model_provider => 'google', model_qualified_name => '%[1]s', model_type => 'text_embedding',
		model_auth_type => 'alloydb_service_agent_iam')`, embeddingModel))
	var url string
	if err := pg.QueryRow(ctx, "SELECT model_request_url FROM google_ml.model_info_view WHERE model_id = 'local-embed'").Scan(&url); err != nil ||
		url != "https://us-central1-aiplatform.googleapis.com/v1/projects/"+project+"/locations/us-central1/publishers/google/models/"+embeddingModel+":predict" {
		t.Errorf("local-embed's request URL = %q, %v", url, err)
	}

	// The official client's vector for a text, on the same endpoint.
	const text = "A burrow keeps the colony dry through the winter."
	sdkVector := func(model, content string) ([]float64, error) {
		in, _ := structpb.NewValue(map[string]any{"content": content})
		resp, err := pc.Predict(ctx, &aiplatformpb.PredictRequest{
			Endpoint:  loc + "/publishers/google/models/" + model,
			Instances: []*structpb.Value{in}})
		if err != nil {
			return nil, err
		}
		vals := resp.GetPredictions()[0].GetStructValue().GetFields()["embeddings"].GetStructValue().GetFields()["values"].GetListValue().GetValues()
		out := make([]float64, len(vals))
		for i, v := range vals {
			out[i] = v.GetNumberValue()
		}
		return out, nil
	}
	want, err := sdkVector(embeddingModel, text)
	if err != nil || len(want) != 768 {
		t.Fatalf("the PredictionClient's embedding: %d values, %v", len(want), err)
	}
	same := func(what string, got []float32) {
		t.Helper()
		if len(got) != len(want) {
			t.Errorf("%s: %d values, the PredictionClient's %d", what, len(got), len(want))
			return
		}
		for i := range got {
			if math.Abs(float64(got[i])-want[i]) > 1e-6 {
				t.Errorf("%s[%d] = %v, the PredictionClient's %v", what, i, got[i], want[i])
				return
			}
		}
	}
	for _, q := range []struct{ what, sql string }{
		{"google_ml.embedding", "SELECT google_ml.embedding(model_id => 'local-embed', content => $1)"},
		{"ai.embedding", "SELECT ai.embedding('local-embed', $1)"},
		// Unregistered: public.embedding takes a Vertex AI model's name.
		{"public.embedding", fmt.Sprintf("SELECT embedding('%s', $1)", embeddingModel)},
	} {
		var vec []float32
		if err := pg.QueryRow(ctx, q.sql, text).Scan(&vec); err != nil {
			t.Errorf("%s: %v", q.what, err)
			continue
		}
		same(q.what, vec)
	}

	// A Vertex AI model the endpoint does not serve: its refusal, in the
	// endpoint's words, and no other model's vector.
	_, sdkErr := sdkVector("text-embedding-005", text)
	if sdkErr == nil {
		t.Fatal("the PredictionClient embedded with text-embedding-005, which this endpoint does not serve")
	}
	// The error carries the endpoint's response body, so the message is
	// JSON-escaped there.
	sdkMsg, _ := json.Marshal(status.Convert(sdkErr).Message())
	if _, err := pg.Exec(ctx, "SELECT embedding('text-embedding-005', 'burrow')"); err == nil ||
		!strings.Contains(err.Error(), "status 404") || !strings.Contains(err.Error(), `"status":"NOT_FOUND"`) ||
		!strings.Contains(err.Error(), strings.Trim(string(sdkMsg), `"`)) {
		t.Errorf("embedding('text-embedding-005'): %v, want the endpoint's 404 saying %s", err, sdkMsg)
	}

	// The generation model at its documented global :generateContent URL.
	exec(fmt.Sprintf(`CALL google_ml.create_model(model_id => 'local-llm',
		model_request_url => 'https://aiplatform.googleapis.com/v1/projects/%s/locations/global/publishers/google/models/%s:generateContent',
		model_qualified_name => '%[2]s', model_provider => 'google', model_type => 'llm', model_auth_type => 'alloydb_service_agent_iam')`,
		project, localModel))
	// Greedy decoding (temperature 0, top-k 1), so the two answers can be
	// compared word for word.
	const prompt = "Name one animal that lives in a burrow. Answer with the animal's name alone."
	body := map[string]any{
		"contents":         []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": prompt}}}},
		"generationConfig": map[string]any{"temperature": 0, "topK": 1, "maxOutputTokens": 16},
	}
	raw, _ := json.Marshal(body)
	var predicted string
	if err := pg.QueryRow(ctx, "SELECT google_ml.predict_row('local-llm', $1::json)::text", string(raw)).Scan(&predicted); err != nil {
		t.Fatalf("google_ml.predict_row: %v", err)
	}
	var row struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
			FinishReason string `json:"finishReason"`
		} `json:"candidates"`
		ModelVersion string `json:"modelVersion"`
	}
	if err := json.Unmarshal([]byte(predicted), &row); err != nil || len(row.Candidates) != 1 || len(row.Candidates[0].Content.Parts) == 0 {
		t.Fatalf("google_ml.predict_row = %s, %v", predicted, err)
	}
	topK := float32(1)
	temp := float32(0)
	maxTokens := int32(16)
	gc, err := pc.GenerateContent(ctx, &aiplatformpb.GenerateContentRequest{
		Model:            "projects/" + project + "/locations/global/publishers/google/models/" + localModel,
		Contents:         []*aiplatformpb.Content{{Role: "user", Parts: []*aiplatformpb.Part{{Data: &aiplatformpb.Part_Text{Text: prompt}}}}},
		GenerationConfig: &aiplatformpb.GenerationConfig{Temperature: &temp, TopK: &topK, MaxOutputTokens: &maxTokens}})
	if err != nil {
		t.Fatalf("the PredictionClient's GenerateContent: %v", err)
	}
	var sdkText strings.Builder
	for _, p := range gc.GetCandidates()[0].GetContent().GetParts() {
		sdkText.WriteString(p.GetText())
	}
	var rowText strings.Builder
	for _, p := range row.Candidates[0].Content.Parts {
		rowText.WriteString(p.Text)
	}
	if rowText.String() != sdkText.String() || strings.TrimSpace(rowText.String()) == "" {
		t.Errorf("google_ml.predict_row answered %q, the PredictionClient %q", rowText.String(), sdkText.String())
	}
	if row.ModelVersion != gc.GetModelVersion() || row.ModelVersion != localModel {
		t.Errorf("modelVersion: google_ml.predict_row %q, the PredictionClient %q, want %q", row.ModelVersion, gc.GetModelVersion(), localModel)
	}
	if row.Candidates[0].FinishReason != gc.GetCandidates()[0].GetFinishReason().String() {
		t.Errorf("finishReason: google_ml.predict_row %q, the PredictionClient %v", row.Candidates[0].FinishReason, gc.GetCandidates()[0].GetFinishReason())
	}

	var generated string
	if err := pg.QueryRow(ctx, "SELECT ai.generate(prompt => 'Name a burrowing animal.', model_id => 'local-llm')").Scan(&generated); err != nil ||
		strings.TrimSpace(generated) == "" {
		t.Errorf("ai.generate = %q, %v", generated, err)
	}
	t.Logf("predict_row and GenerateContent answered %q (%s); ai.generate %q", rowText.String(), row.Candidates[0].FinishReason, generated)
	var yes, no bool
	if err := pg.QueryRow(ctx, "SELECT ai.if(prompt => 'Paris is the capital of France.', model_id => 'local-llm'), "+
		"ai.if(prompt => 'The Moon is larger than the Earth.', model_id => 'local-llm')").Scan(&yes, &no); err != nil || !yes || no {
		t.Errorf("ai.if = %v, %v, %v; want true, false", yes, no, err)
	}

	// The node's metrics: every call above was the local endpoint's.
	node := fmt.Sprintf(`resource.labels.cluster_id = %q AND resource.labels.instance_id = "primary"`, id)
	type check struct {
		metric, filter string
		min            int64
	}
	checks := []check{
		// Only the database's calls are counted, not the
		// PredictionClient's: three embeddings of EmbeddingGemma, and
		// predict_row, ai.generate and two ai.if of the generation model;
		// the refused text-embedding-005 is a call and an error.
		{"model_call_count", fmt.Sprintf(`metric.labels.provider = "google" AND metric.labels.model_type = "text_embedding" AND metric.labels.model_qualified_name = %q`, embeddingModel), 3},
		{"model_call_count", fmt.Sprintf(`metric.labels.provider = "google" AND metric.labels.model_type = "llm" AND metric.labels.model_qualified_name = %q`, localModel), 4},
		{"model_error_count", `metric.labels.error_code = "ERROR_4XX" AND metric.labels.provider = "google" AND metric.labels.model_qualified_name = "text-embedding-005"`, 1},
		{"prediction_function_call_count", `metric.labels.function_name = "text_embedding"`, 4},
		{"prediction_function_call_count", `metric.labels.function_name = "predict_row"`, 1},
		{"prediction_function_call_count", `metric.labels.function_name = "llm_generate"`, 1},
		{"prediction_function_call_count", `metric.labels.function_name = "llm_if"`, 2},
		{"prediction_function_latencies", fmt.Sprintf(`metric.labels.function_name = "predict_row" AND metric.labels.model_name = %q`, localModel), 0},
		{"prediction_function_latencies", fmt.Sprintf(`metric.labels.function_name = "text_embedding" AND metric.labels.model_name = %q`, embeddingModel), 0},
		{"registered_models", fmt.Sprintf(`metric.labels.model_id = "local-embed" AND metric.labels.provider = "google" AND metric.labels.model_qualified_name = %q`, embeddingModel), 0},
		{"registered_models", `metric.labels.model_id = "local-llm" AND metric.labels.model_type = "llm"`, 0},
	}
	for deadline := time.Now().Add(4 * time.Minute); ; {
		var missing []string
		for _, ck := range checks {
			ts := alloyDBSeries(ctx, t, mc, project, "node/mlintegration/"+ck.metric, node+" AND "+ck.filter)
			switch {
			case len(ts) == 0:
				missing = append(missing, ck.metric+" "+ck.filter)
			case ck.metric == "prediction_function_latencies":
				if ts[0].GetPoints()[0].GetValue().GetDistributionValue().GetCount() < 1 {
					missing = append(missing, ck.metric+" "+ck.filter+": no latency")
				}
			case ck.metric == "registered_models":
				if v := ts[0].GetPoints()[0].GetValue().GetInt64Value(); v != 1 {
					missing = append(missing, fmt.Sprintf("%s %s = %d", ck.metric, ck.filter, v))
				}
			default:
				if n := pointSum(ts); n != ck.min {
					missing = append(missing, fmt.Sprintf("%s %s = %d, want %d", ck.metric, ck.filter, n, ck.min))
				}
			}
			if len(ts) > 0 {
				if r := ts[0].GetResource(); r.GetType() != "alloydb.googleapis.com/InstanceNode" || r.GetLabels()["node_id"] == "" {
					t.Errorf("%s's resource = %v", ck.metric, r)
				}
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
}
