package modelgarden

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestTimesFMWorkload (#2293): BigQuery's TimesFM is the timesfm runtime
// in its dynamic mode, at the pinned checkpoint, anonymous, and labelled
// BigQuery's.
func TestTimesFMWorkload(t *testing.T) {
	w := TimesFMWorkload()
	if w.Name != TimesFMServiceName || w.Image != PythonImage || w.HealthRoute != "/health" {
		t.Fatalf("workload = %+v", w)
	}
	for k, v := range map[string]string{"RUNTIME": EngineTimesFM, "MODEL_ID": TimesFMModel, "HF_REVISION": TimesFMRevision,
		"TIMESFM_DYNAMIC": "1", "TIMESFM_HORIZON": "10000", "TIMESFM_CONTEXT": "15360", "HF_HUB_DISABLE_IMPLICIT_TOKEN": "1",
		"MODEL_FILES": "config.json\nmodel.safetensors"} {
		if w.Env[k] != v {
			t.Errorf("env %s = %q, want %q", k, w.Env[k], v)
		}
	}
	if w.Labels["cloudburrow.dev/service"] != "bigquery" {
		t.Errorf("labels = %v", w.Labels)
	}
	if !strings.Contains(w.Files["timesfm_server.py"], "TIMESFM_DYNAMIC") || !strings.Contains(w.Files["requirements.txt"], "timesfm==3.0.2") {
		t.Error("the runtime's files are not the timesfm runtime's with its dynamic mode")
	}
	if len(TimesFMRevision) != 40 {
		t.Errorf("revision %q is not a commit", TimesFMRevision)
	}
}

// TestTimesFMServiceStartsOnFirstUse (#2293): the first forecast applies
// the workload, waits for it and proxies to it; later ones reuse its
// tunnel; a failed workload is applied again.
func TestTimesFMServiceStartsOnFirstUse(t *testing.T) {
	var predicts atomic.Int32
	var body []byte
	c := &fakeCluster{engine: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
		case "/predict":
			predicts.Add(1)
			body, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"predictions":[{"point_forecast":[1]}]}`)
		default:
			http.NotFound(w, r)
		}
	})}
	s := &TimesFMService{Cluster: c, ReadyTimeout: time.Minute}
	h := httptest.NewServer(s)
	defer h.Close()
	post := func() (int, string) {
		resp, err := http.Post(h.URL+TimesFMForecastPath, "application/json", strings.NewReader(`{"instances":[{"input":[1,2,3],"horizon":1}]}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	code, out := post()
	if code != 200 || !strings.Contains(out, "point_forecast") {
		t.Fatalf("first forecast = %d %s", code, out)
	}
	if string(body) != `{"instances":[{"input":[1,2,3],"horizon":1}]}` {
		t.Errorf("TimesFM got %s", body)
	}
	if w, ok := c.applied[TimesFMServiceName]; !ok || w.Env["TIMESFM_DYNAMIC"] != "1" {
		t.Fatalf("applied = %v", c.applied)
	}
	seen := c.seen[TimesFMServiceName]
	if code, _ := post(); code != 200 || c.seen[TimesFMServiceName] != seen {
		t.Errorf("a second forecast = %d, observed the workload again (%d, was %d)", code, c.seen[TimesFMServiceName], seen)
	}
	if predicts.Load() != 2 {
		t.Errorf("%d predicts, want 2", predicts.Load())
	}
	// Only POST of the one route.
	resp, err := http.Get(h.URL + TimesFMForecastPath)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d", resp.StatusCode)
	}
	if resp, err := http.Post(h.URL+"/other", "application/json", nil); err == nil {
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("another path = %d", resp.StatusCode)
		}
	}

	// The tunnel gone and the workload failed: it is applied again.
	s.Close()
	c.failWith = "CrashLoopBackOff"
	code, out = post()
	if code != http.StatusServiceUnavailable || !strings.Contains(out, "CrashLoopBackOff") {
		t.Errorf("with the workload failing = %d %s", code, out)
	}
	c.failWith = ""
	if code, out := post(); code != 200 {
		t.Errorf("after the failure = %d %s", code, out)
	}
}

// TestTimesFMServiceWithoutCluster: no cluster, a 503 naming it.
func TestTimesFMServiceWithoutCluster(t *testing.T) {
	h := httptest.NewServer(&TimesFMService{})
	defer h.Close()
	resp, err := http.Post(h.URL+TimesFMForecastPath, "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var e struct{ Error string }
	_ = json.NewDecoder(resp.Body).Decode(&e)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(e.Error, "no cluster") {
		t.Errorf("= %d %q", resp.StatusCode, e.Error)
	}
}
