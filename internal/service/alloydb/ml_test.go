package alloydb

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
)

// mlTestServer is a Server with one instance, whose server is
// serverName(name).
func mlTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	s, err := NewServer("", "", Options{})
	if err != nil {
		t.Fatal(err)
	}
	name := "projects/p/locations/us-central1/clusters/c/instances/i"
	s.instances[name] = &alloydbpb.Instance{Name: name, InstanceType: alloydbpb.Instance_PRIMARY}
	return s, serverName(name)
}

func mlPost(t *testing.T, h http.Handler, path string, v any) mlReply {
	t.Helper()
	b, _ := json.Marshal(v)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(b))))
	if rr.Code != http.StatusOK {
		t.Fatalf("%s: %d %s", path, rr.Code, rr.Body)
	}
	var r mlReply
	_ = json.Unmarshal(rr.Body.Bytes(), &r)
	return r
}

// TestMLGatewayVertexAIIsTheLocalEndpoint2285: a Vertex AI URL, regional
// or global, is sent to the local Agent Platform endpoint (generation
// under v1beta1, which it serves it under) as the AlloyDB service agent
// of the server's project (#3413), never with the Authorization the
// extension sent; with no local endpoint it is refused and nothing is counted as
// sent; any other Google host is refused.
func TestMLGatewayVertexAIIsTheLocalEndpoint2285(t *testing.T) {
	s, server := mlTestServer(t)
	var paths []string
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if got := r.Header.Get("Authorization"); got != "Bearer agent-of-"+server {
			t.Errorf("the local endpoint was sent %q", got)
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer local.Close()
	h := s.MLHandler("/tok")
	call := map[string]any{"server": server, "database": "postgres", "function": "text_embedding", "count_function": true,
		"model_id": "e", "provider": "google", "model_type": "text_embedding", "model_qualified_name": "embeddinggemma-300m-onnx-community",
		"url":     "https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/us-central1/publishers/google/models/embeddinggemma-300m-onnx-community:predict",
		"headers": map[string]any{"Authorization": "Bearer agent"}, "body": map[string]any{"instances": []any{}}}
	if r := mlPost(t, h, "/tok/call", call); !strings.Contains(r.Error, "local Agent Platform endpoint, which is not running") {
		t.Errorf("no local endpoint: %+v", r)
	}
	if st := s.MLTelemetry(server); len(st.Calls) != 0 || st.Functions["text_embedding"] != 1 {
		t.Errorf("a refused call: %+v", st)
	}
	s.SetMLBackends(MLBackends{LocalAI: func() string { return strings.TrimPrefix(local.URL, "http://") },
		AgentToken: func(server string) string { return "agent-of-" + server }})
	if p := s.ServerProject(server); p != "p" {
		t.Errorf("the server's project = %q", p)
	}
	if p := s.ServerProject("other"); p != "" {
		t.Errorf("another server's project = %q", p)
	}
	if r := mlPost(t, h, "/tok/call", call); r.Status != 200 || r.Body != `{"ok":true}` || r.Error != "" {
		t.Errorf("embedding: %+v", r)
	}
	call["url"] = "https://aiplatform.googleapis.com/v1/projects/p/locations/global/publishers/google/models/gemma:generateContent"
	call["function"] = "llm_generate"
	if r := mlPost(t, h, "/tok/call", call); r.Status != 200 {
		t.Errorf("generation: %+v", r)
	}
	want := []string{"/v1/projects/p/locations/us-central1/publishers/google/models/embeddinggemma-300m-onnx-community:predict",
		"/v1beta1/projects/p/locations/global/publishers/google/models/gemma:generateContent"}
	if strings.Join(paths, " ") != strings.Join(want, " ") {
		t.Errorf("the local endpoint was sent %v", paths)
	}
	call["url"] = "https://discoveryengine.googleapis.com/v1/projects/p/locations/global/rankingConfigs/default_ranking_config:rank"
	if r := mlPost(t, h, "/tok/call", call); !strings.Contains(r.Error, "never calls Google") {
		t.Errorf("the Ranking API: %+v", r)
	}
	if len(paths) != 2 {
		t.Errorf("sent %v", paths)
	}
	st := s.MLTelemetry(server)
	if st.Calls[MLCallKey{"google", "text_embedding", "embeddinggemma-300m-onnx-community"}] != 2 || len(st.Errors) != 0 ||
		st.Latencies[MLLatencyKey{"llm_generate", "embeddinggemma-300m-onnx-community"}].Count != 2 {
		t.Errorf("counts: %+v", st)
	}
}

// TestMLGatewayPrivateEndpointsOnly2285: a custom endpoint on this
// machine is called, with the secret's value as Authorization: Bearer
// (x-api-key for Anthropic) and the header function's headers; a host on
// the internet is refused before anything is sent; a provider's 429, 500
// and 404 are counted as ERROR_QUOTA, ERROR_5XX and ERROR_4XX; another
// instance's server is refused.
func TestMLGatewayPrivateEndpointsOnly2285(t *testing.T) {
	s, server := mlTestServer(t)
	status := http.StatusOK
	var got http.Header
	ep := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{}`)
	}))
	defer ep.Close()
	// The agent's token goes to no endpoint but the instance's own.
	s.SetMLBackends(MLBackends{AgentToken: func(string) string {
		t.Error("a private endpoint's call asked for the service agent's token")
		return "agent"
	}, Secret: func(_ context.Context, v string) ([]byte, error) {
		if v != "projects/p/secrets/k/versions/1" {
			return nil, errors.New("no such version")
		}
		return []byte("sk-1\n"), nil
	}})
	g := s.gateway()
	g.lookup = func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host == "api.example.com" {
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		}
		return []net.IPAddr{{IP: net.ParseIP("10.1.2.3")}}, nil
	}
	h := s.MLHandler("/tok")
	call := map[string]any{"server": server, "database": "postgres", "function": "predict_row", "count_function": true, "model_id": "m",
		"provider": "custom", "model_type": "generic", "model_qualified_name": "q", "url": ep.URL + "/x", "auth_type": "secret_manager",
		"secret_path": "projects/p/secrets/k/versions/1", "headers": map[string]any{"X-Tenant": "b"}, "body": map[string]any{}}
	if r := mlPost(t, h, "/tok/call", call); r.Status != 200 || got.Get("Authorization") != "Bearer sk-1" || got.Get("X-Tenant") != "b" {
		t.Errorf("custom: %+v %v", r, got)
	}
	call["provider"] = "anthropic"
	if mlPost(t, h, "/tok/call", call); got.Get("x-api-key") != "sk-1" || got.Get("Authorization") != "" {
		t.Errorf("anthropic: %v", got)
	}
	call["provider"] = "custom"
	for code, want := range map[int]string{429: "ERROR_QUOTA", 500: "ERROR_5XX", 404: "ERROR_4XX"} {
		status = code
		if r := mlPost(t, h, "/tok/call", call); r.Status != code {
			t.Errorf("%d: %+v", code, r)
		}
		if n := s.MLTelemetry(server).Errors[MLErrorKey{want, MLCallKey{"custom", "generic", "q"}}]; n != 1 {
			t.Errorf("%s = %d", want, n)
		}
	}
	got = nil
	for _, u := range []string{"https://api.example.com/v1/embeddings", "https://203.0.113.7/v1"} {
		call["url"] = u
		if r := mlPost(t, h, "/tok/call", call); !strings.Contains(r.Error, "not on this machine or a private network") || got != nil {
			t.Errorf("%s: %+v", u, r)
		}
	}
	call["server"] = "alloydb-elsewhere"
	if r := mlPost(t, h, "/tok/call", call); !strings.Contains(r.Error, "not \"alloydb-elsewhere\"") {
		t.Errorf("another server: %+v", r)
	}
	if st := s.MLTelemetry(server); st.Calls[MLCallKey{"custom", "generic", "q"}] != 4 || st.Calls[MLCallKey{"anthropic", "generic", "q"}] != 1 || st.Functions["predict_row"] != 7 {
		t.Errorf("counts: calls %v, functions %v", st.Calls, st.Functions)
	}
}

// TestMLGatewayRegisteredModels2285: a database's models, as the
// extension reports them after each change, are its server's until the
// list is empty or the instance is gone.
func TestMLGatewayRegisteredModels2285(t *testing.T) {
	s, server := mlTestServer(t)
	h := s.MLHandler("/tok")
	m := []map[string]any{{"model_id": "a", "provider": "custom", "model_type": "llm", "model_qualified_name": "qa"}}
	mlPost(t, h, "/tok/models", map[string]any{"server": server, "database": "db1", "models": m})
	mlPost(t, h, "/tok/models", map[string]any{"server": server, "database": "db2", "models": m})
	if got := s.MLTelemetry(server).Models; len(got) != 2 || got[0].Database != "db1" || got[1].ModelID != "a" {
		t.Errorf("models = %+v", got)
	}
	mlPost(t, h, "/tok/models", map[string]any{"server": server, "database": "db1", "models": []any{}})
	if got := s.MLTelemetry(server).Models; len(got) != 1 || got[0].Database != "db2" {
		t.Errorf("after db1's last drop: %+v", got)
	}
	s.mu.Lock()
	for k := range s.instances {
		delete(s.instances, k)
	}
	s.pruneMLModelsLocked()
	s.mu.Unlock()
	if got := s.MLTelemetry(server).Models; len(got) != 0 {
		t.Errorf("after the instance's deletion: %+v", got)
	}
}
