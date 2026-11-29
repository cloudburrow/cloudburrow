package monitoring

import (
	"testing"
	"time"
)

// TestAlloyDBMLIntegration2285: a node's model calls, errors and
// prediction function calls are DELTAs between samples (the first sample
// after the gateway starts counts from zero); the latencies are a
// distribution per function and model; registered_models is a GAUGE of 1
// per model; all on InstanceNode.
func TestAlloyDBMLIntegration2285(t *testing.T) {
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	now := t0
	hist := func(i int, n int64, sum float64) AlloyDBHistogram {
		h := AlloyDBHistogram{Buckets: make([]int64, AlloyDBLatencyBuckets.Count+2), Sum: sum, Count: n}
		h.Buckets[i] = n
		return h
	}
	base := AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "primary", VCPUs: 2, Nodes: 1, Up: true,
		NodeID: "alloydb-x-1-2", HasML: true, ML: AlloyDBML{
			Models: []AlloyDBMLModel{{ModelID: "m", Provider: "custom", ModelType: "llm", QualifiedName: "q", Database: "shop"}}}}
	src := &fakeAlloyDB{instances: []AlloyDBInstance{base}}
	b := NewAlloyDBBuiltin(src, func() time.Time { return now })
	b.Sample()
	next := base
	next.ML.Calls = []AlloyDBMLCount{{Provider: "custom", ModelType: "llm", QualifiedName: "q", Count: 3}}
	next.ML.Errors = []AlloyDBMLCount{{Provider: "custom", ModelType: "llm", QualifiedName: "q", ErrorCode: "ERROR_5XX", Count: 1}}
	next.ML.Functions = []AlloyDBMLFunction{{Function: "llm_if", Calls: 3}}
	next.ML.Latencies = []AlloyDBMLFunction{{Function: "llm_if", Model: "q", Hist: hist(10, 3, 30)}}
	src.instances = []AlloyDBInstance{next}
	now = t0.Add(time.Minute)
	b.Sample()
	again := next
	again.ML.Calls = []AlloyDBMLCount{{Provider: "custom", ModelType: "llm", QualifiedName: "q", Count: 5}}
	again.ML.Functions = []AlloyDBMLFunction{{Function: "llm_if", Calls: 5}}
	again.ML.Latencies = []AlloyDBMLFunction{{Function: "llm_if", Model: "q", Hist: hist(10, 5, 50)}}
	src.instances = []AlloyDBInstance{again}
	now = t0.Add(2 * time.Minute)
	b.Sample()

	sum := func(metric string) (n int64) {
		t.Helper()
		ts, err := b.Series("p1", metric, t0.Add(-time.Hour), now)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range ts {
			if s.GetResource().GetType() != "alloydb.googleapis.com/InstanceNode" || s.GetResource().GetLabels()["node_id"] != "alloydb-x-1-2" {
				t.Errorf("%s's resource = %v", metric, s.GetResource())
			}
			for _, p := range s.GetPoints() {
				if d := p.GetValue().GetDistributionValue(); d != nil {
					n += d.GetCount()
				} else {
					n += p.GetValue().GetInt64Value()
				}
			}
		}
		return n
	}
	if n := sum(AlloyDBMLModelCalls); n != 5 {
		t.Errorf("model_call_count = %d, want 5", n)
	}
	if n := sum(AlloyDBMLModelErrors); n != 1 {
		t.Errorf("model_error_count = %d, want 1", n)
	}
	if n := sum(AlloyDBMLFunctionCalls); n != 5 {
		t.Errorf("prediction_function_call_count = %d, want 5", n)
	}
	if n := sum(AlloyDBMLFunctionLatency); n != 5 {
		t.Errorf("prediction_function_latencies count = %d, want 5", n)
	}
	ts, _ := b.Series("p1", AlloyDBMLRegisteredModels, t0.Add(-time.Hour), now)
	if len(ts) != 1 || ts[0].GetMetric().GetLabels()["model_id"] != "m" || ts[0].GetMetric().GetLabels()["database"] != "shop" ||
		ts[0].GetPoints()[0].GetValue().GetInt64Value() != 1 {
		t.Errorf("registered_models = %v", ts)
	}
	ts, _ = b.Series("p1", AlloyDBMLModelErrors, t0.Add(-time.Hour), now)
	if len(ts) != 1 || ts[0].GetMetric().GetLabels()["error_code"] != "ERROR_5XX" || ts[0].GetMetric().GetLabels()["provider"] != "custom" {
		t.Errorf("model_error_count = %v", ts)
	}
}

// TestAlloyDBAutoEmbeddingsAndProxies2286: auto embeddings' calls,
// proxy models' rows and token savings and the redirections to the LLM
// are DELTAs (token savings DOUBLE); optimized_models is a GAUGE per
// function type; all on InstanceNode.
func TestAlloyDBAutoEmbeddingsAndProxies2286(t *testing.T) {
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	now := t0
	base := AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "primary", VCPUs: 2, Nodes: 1, Up: true,
		NodeID: "alloydb-x-1-2", HasML: true, ML: AlloyDBML{Proxies: []AlloyDBMLProxy{{FunctionType: "IF", Models: 2}}}}
	src := &fakeAlloyDB{instances: []AlloyDBInstance{base}}
	b := NewAlloyDBBuiltin(src, func() time.Time { return now })
	b.Sample()
	next := base
	next.ML.Events = []AlloyDBMLEvent{{Kind: "incremental_bulk", Status: "success", Count: 2}, {Kind: "refresh_bulk", Status: "total", Count: 1},
		{Kind: "refresh_bulk", Status: "success", Count: 1}, {Kind: "redirected_to_llm", Count: 3}}
	next.ML.Proxies = []AlloyDBMLProxy{{FunctionType: "IF", Models: 2, Rows: 20, Tokens: 700.5}}
	src.instances = []AlloyDBInstance{next}
	now = t0.Add(time.Minute)
	b.Sample()
	again := next
	again.ML.Events = append([]AlloyDBMLEvent{}, next.ML.Events...)
	again.ML.Events[0].Count = 3
	again.ML.Proxies = []AlloyDBMLProxy{{FunctionType: "IF", Models: 1, Rows: 21, Tokens: 735.5}}
	src.instances = []AlloyDBInstance{again}
	now = t0.Add(2 * time.Minute)
	b.Sample()

	sum := func(metric string, labels map[string]string) (n float64) {
		t.Helper()
		ts, err := b.Series("p1", metric, t0.Add(-time.Hour), now)
		if err != nil {
			t.Fatal(err)
		}
		if len(ts) == 0 {
			t.Errorf("no %s", metric)
		}
	series:
		for _, s := range ts {
			if s.GetResource().GetType() != "alloydb.googleapis.com/InstanceNode" {
				t.Errorf("%s's resource = %v", metric, s.GetResource())
			}
			for k, v := range labels {
				if s.GetMetric().GetLabels()[k] != v {
					continue series
				}
			}
			for _, p := range s.GetPoints() {
				n += float64(p.GetValue().GetInt64Value()) + p.GetValue().GetDoubleValue()
			}
		}
		return n
	}
	if n := sum(AlloyDBMLIncrementalBulk, map[string]string{"status": "success"}); n != 3 {
		t.Errorf("incremental_bulk_embedding_call_count = %v, want 3", n)
	}
	if n := sum(AlloyDBMLRefreshBulk, map[string]string{"status": "total"}); n != 1 {
		t.Errorf("refresh_bulk_embedding_call_count total = %v, want 1", n)
	}
	if n := sum(AlloyDBMLRedirected, nil); n != 3 {
		t.Errorf("queries_redirected_to_llm_count = %v, want 3", n)
	}
	if n := sum(AlloyDBMLProxyRows, map[string]string{"function_type": "IF"}); n != 21 {
		t.Errorf("proxy_model_rows_evaluated_count = %v, want 21", n)
	}
	if n := sum(AlloyDBMLProxyTokens, map[string]string{"function_type": "IF"}); n != 735.5 {
		t.Errorf("proxy_model_estimated_token_savings_count = %v, want 735.5", n)
	}
	ts, _ := b.Series("p1", AlloyDBMLOptimizedModels, t0.Add(-time.Hour), now)
	if len(ts) != 1 || ts[0].GetMetric().GetLabels()["function_type"] != "IF" || len(ts[0].GetPoints()) != 3 ||
		ts[0].GetPoints()[2].GetValue().GetInt64Value() != 1 || ts[0].GetPoints()[0].GetValue().GetInt64Value() != 2 {
		t.Errorf("optimized_models = %v", ts)
	}
}
