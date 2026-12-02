package alloydb

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
)

// AlloyDB AI's auto embeddings and optimized functions (#2286): what the
// servers' google_ml_integration tells the model gateway beside its model
// calls, for node/mlintegration/incremental_bulk_embedding_call_count,
// refresh_bulk_embedding_call_count, optimized_models,
// proxy_model_rows_evaluated_count, proxy_model_estimated_token_savings_count
// and queries_redirected_to_llm_count, and the proxy models' training.

// MLEventKey is one counted event: an auto embeddings call
// ("incremental_bulk", ai.initialize_embeddings, or "refresh_bulk",
// ai.refresh_embeddings) and its status (success, failure, and total for
// refresh_bulk), or an optimized function's redirection to the LLM
// ("redirected_to_llm", no status).
type MLEventKey struct{ Kind, Status string }

// mlEventStatuses are the statuses each kind is counted with.
var mlEventStatuses = map[string][]string{
	"incremental_bulk":  {"success", "failure"},
	"refresh_bulk":      {"total", "success", "failure"},
	"redirected_to_llm": {""},
}

// proxyFunctionTypes are node/mlintegration/optimized_models'
// function_type values (metrics_gcp_a_b).
var proxyFunctionTypes = map[string]bool{"Classify": true, "Summarize": true, "Generate": true, "IF": true, "Rank": true, "Sentiment": true}

func (s *Server) proxyRoutes(mux *http.ServeMux, prefix string, g *mlGateway) {
	decode := func(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
		if err := json.NewDecoder(io.LimitReader(r.Body, limit)).Decode(v); err != nil {
			http.Error(w, "malformed request: "+err.Error(), http.StatusBadRequest)
			return false
		}
		return true
	}
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("POST "+prefix+"/event", func(w http.ResponseWriter, r *http.Request) {
		var e struct{ Server, Kind, Status string }
		if !decode(w, r, &e, 1<<16) {
			return
		}
		if err := g.event(s, e.Server, MLEventKey{Kind: e.Kind, Status: e.Status}); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		reply(w, struct{}{})
	})
	mux.HandleFunc("POST "+prefix+"/proxy/models", func(w http.ResponseWriter, r *http.Request) {
		var m struct {
			Server, Database string
			FunctionTypes    []string `json:"function_types"`
		}
		if !decode(w, r, &m, 16<<20) {
			return
		}
		if !s.knownServer(m.Server) {
			http.Error(w, fmt.Sprintf("unknown server %q", m.Server), http.StatusBadRequest)
			return
		}
		s.setMLProxies(m.Server, m.Database, m.FunctionTypes)
		reply(w, struct{}{})
	})
	mux.HandleFunc("POST "+prefix+"/proxy/usage", func(w http.ResponseWriter, r *http.Request) {
		var u struct {
			Server       string
			FunctionType string `json:"function_type"`
			Rows         int64
			Tokens       float64
		}
		if !decode(w, r, &u, 1<<16) {
			return
		}
		if !s.knownServer(u.Server) || !proxyFunctionTypes[u.FunctionType] || u.Rows < 0 || u.Tokens < 0 {
			http.Error(w, "malformed proxy model usage", http.StatusBadRequest)
			return
		}
		g.mu.Lock()
		st := g.state(u.Server)
		st.rows[u.FunctionType] += u.Rows
		st.tokens[u.FunctionType] += u.Tokens
		g.mu.Unlock()
		reply(w, struct{}{})
	})
	mux.HandleFunc("POST "+prefix+"/proxy/train", func(w http.ResponseWriter, r *http.Request) {
		var t struct {
			Server     string
			Embeddings [][]float64
			Labels     []bool
		}
		if !decode(w, r, &t, 256<<20) {
			return
		}
		if !s.knownServer(t.Server) {
			http.Error(w, fmt.Sprintf("unknown server %q", t.Server), http.StatusBadRequest)
			return
		}
		weights, bias, err := trainLogistic(t.Embeddings, t.Labels)
		if err != nil {
			reply(w, map[string]string{"error": err.Error()})
			return
		}
		reply(w, map[string]any{"weights": weights, "bias": bias})
	})
}

// event counts one event of a server's.
func (g *mlGateway) event(s *Server, server string, k MLEventKey) error {
	if !s.knownServer(server) {
		return fmt.Errorf("unknown server %q", server)
	}
	ok := false
	for _, st := range mlEventStatuses[k.Kind] {
		ok = ok || st == k.Status
	}
	if !ok {
		return fmt.Errorf("unknown event %q %q", k.Kind, k.Status)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.state(server).events[k]++
	return nil
}

// setMLProxies records a database's proxy models' function types, kept
// with the instance's state so the gauge survives a restart.
func (s *Server) setMLProxies(server, database string, types []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mlProxies == nil {
		s.mlProxies = map[string]map[string][]string{}
	}
	if s.mlProxies[server] == nil {
		s.mlProxies[server] = map[string][]string{}
	}
	var keep []string
	for _, t := range types {
		if proxyFunctionTypes[t] {
			keep = append(keep, t)
		}
	}
	sort.Strings(keep)
	if len(keep) == 0 {
		delete(s.mlProxies[server], database)
	} else {
		s.mlProxies[server][database] = keep
	}
	_ = s.save()
}

// trainLogistic fits an L2-regularized logistic regression to the
// embeddings and the baseline LLM's answers by gradient descent, with the
// step its loss's smoothness bounds: the proxy model's weights and bias.
func trainLogistic(x [][]float64, y []bool) ([]float64, float64, error) {
	if len(x) == 0 || len(x) != len(y) {
		return nil, 0, fmt.Errorf("training needs one answer for each of the %d embeddings, not %d", len(x), len(y))
	}
	d := len(x[0])
	if d == 0 {
		return nil, 0, errors.New("the embeddings are empty")
	}
	pos := 0
	maxNorm := 0.0
	for i, v := range x {
		if len(v) != d {
			return nil, 0, fmt.Errorf("embedding %d has %d dimensions, the first %d", i+1, len(v), d)
		}
		n := 1.0 // the bias's feature
		for _, f := range v {
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, 0, fmt.Errorf("embedding %d is not finite", i+1)
			}
			n += f * f
		}
		maxNorm = math.Max(maxNorm, n)
		if y[i] {
			pos++
		}
	}
	if pos == 0 || pos == len(y) {
		return nil, 0, fmt.Errorf("the baseline LLM answered %v for every one of the %d sampled rows: a proxy model needs both answers", pos > 0, len(y))
	}
	const lambda = 1e-4
	step := 1 / (0.25*maxNorm + lambda)
	w := make([]float64, d)
	b := 0.0
	grad := make([]float64, d)
	n := float64(len(x))
	for iter := 0; iter < 2000; iter++ {
		for j := range grad {
			grad[j] = lambda * w[j]
		}
		gb := 0.0
		for i, v := range x {
			z := b
			for j, f := range v {
				z += w[j] * f
			}
			t := 0.0
			if y[i] {
				t = 1
			}
			e := (1/(1+math.Exp(-z)) - t) / n
			for j, f := range v {
				grad[j] += e * f
			}
			gb += e
		}
		norm := gb * gb
		for j := range w {
			w[j] -= step * grad[j]
			norm += grad[j] * grad[j]
		}
		b -= step * gb
		if norm < 1e-14 {
			break
		}
	}
	return w, b, nil
}
