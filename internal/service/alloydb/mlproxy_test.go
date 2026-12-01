package alloydb

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestMLGatewayAutoEmbeddingsAndProxies2286: the gateway counts auto
// embeddings' calls and redirections by kind and status, refusing kinds
// and statuses Google's metrics do not have; it keeps each database's
// proxy models' function types (Google's six only) and sums their rows
// and tokens; and it fits a proxy model that separates its training set.
func TestMLGatewayAutoEmbeddingsAndProxies2286(t *testing.T) {
	s, server := mlTestServer(t)
	h := s.MLHandler("/tok")
	for _, e := range []map[string]string{{"kind": "incremental_bulk", "status": "success"}, {"kind": "incremental_bulk", "status": "success"},
		{"kind": "refresh_bulk", "status": "total"}, {"kind": "refresh_bulk", "status": "failure"}, {"kind": "redirected_to_llm"}} {
		e["server"] = server
		mlPost(t, h, "/tok/event", e)
	}
	for _, bad := range []map[string]string{{"server": server, "kind": "incremental_bulk", "status": "total"},
		{"server": server, "kind": "other", "status": "success"}, {"server": "alloydb-nope", "kind": "refresh_bulk", "status": "total"}} {
		b, _ := json.Marshal(bad)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/tok/event", strings.NewReader(string(b))))
		if rr.Code != http.StatusBadRequest {
			t.Errorf("event %v: %d, want 400", bad, rr.Code)
		}
	}
	st := s.MLTelemetry(server)
	if st.Events[MLEventKey{"incremental_bulk", "success"}] != 2 || st.Events[MLEventKey{"refresh_bulk", "total"}] != 1 ||
		st.Events[MLEventKey{"refresh_bulk", "failure"}] != 1 || st.Events[MLEventKey{"redirected_to_llm", ""}] != 1 || len(st.Events) != 4 {
		t.Errorf("events = %v", st.Events)
	}

	mlPost(t, h, "/tok/proxy/models", map[string]any{"server": server, "database": "a", "function_types": []string{"IF", "IF", "Bogus"}})
	mlPost(t, h, "/tok/proxy/models", map[string]any{"server": server, "database": "b", "function_types": []string{"IF"}})
	mlPost(t, h, "/tok/proxy/usage", map[string]any{"server": server, "function_type": "IF", "rows": 20, "tokens": 700.5})
	mlPost(t, h, "/tok/proxy/usage", map[string]any{"server": server, "function_type": "IF", "rows": 1, "tokens": 35})
	st = s.MLTelemetry(server)
	if st.ProxyModels["IF"] != 3 || len(st.ProxyModels) != 1 || st.ProxyRows["IF"] != 21 || st.ProxyTokens["IF"] != 735.5 {
		t.Errorf("proxies = %v %v %v", st.ProxyModels, st.ProxyRows, st.ProxyTokens)
	}
	mlPost(t, h, "/tok/proxy/models", map[string]any{"server": server, "database": "a", "function_types": []string{}})
	if got := s.MLTelemetry(server).ProxyModels["IF"]; got != 1 {
		t.Errorf("after a's deletions: %d IF models, want 1", got)
	}

	x := [][]float64{{1, 0.1}, {0.9, 0}, {0.8, 0.2}, {0.1, 1}, {0, 0.9}, {0.2, 0.7}}
	y := []bool{true, true, true, false, false, false}
	var fit struct {
		Weights []float64
		Bias    float64
		Error   string
	}
	b, _ := json.Marshal(map[string]any{"server": server, "embeddings": x, "labels": y})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/tok/proxy/train", strings.NewReader(string(b))))
	if err := json.Unmarshal(rr.Body.Bytes(), &fit); err != nil || fit.Error != "" || len(fit.Weights) != 2 {
		t.Fatalf("train = %d %s", rr.Code, rr.Body)
	}
	for i, v := range x {
		if z := fit.Bias + fit.Weights[0]*v[0] + fit.Weights[1]*v[1]; (z >= 0) != y[i] {
			t.Errorf("the proxy model answers %v for %v, trained on %v", z >= 0, v, y[i])
		}
	}
	if _, _, err := trainLogistic(x, []bool{true, true, true, true, true, true}); err == nil {
		t.Error("training on one answer succeeded")
	}
	if _, _, err := trainLogistic([][]float64{{1}, {1, 2}}, []bool{true, false}); err == nil {
		t.Error("training on ragged embeddings succeeded")
	}
}
