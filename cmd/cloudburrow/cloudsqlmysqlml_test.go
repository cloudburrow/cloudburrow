package main

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// TestMySQLModelPath2428: a MySQL model argument's Vertex AI URL.
func TestMySQLModelPath2428(t *testing.T) {
	for model, want := range map[string]string{
		"text-embedding-005": "https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/us-central1/publishers/google/models/text-embedding-005:predict",
		"publishers/google/models/gemini-2.0-flash:generateContent":             "https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/us-central1/publishers/google/models/gemini-2.0-flash:generateContent",
		"projects/q/locations/europe-west4/publishers/google/models/text-bison": "https://europe-west4-aiplatform.googleapis.com/v1/projects/q/locations/europe-west4/publishers/google/models/text-bison:predict",
		"endpoints/123": "https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/us-central1/endpoints/123:predict",
		"projects/q/locations/global/publishers/google/models/x": "https://aiplatform.googleapis.com/v1/projects/q/locations/global/publishers/google/models/x:predict",
	} {
		if got := mysqlModelURL(mysqlModelPath(model, "p", "us-central1")); got != want {
			t.Errorf("%s: %s, want %s", model, got, want)
		}
	}
}

// TestMySQLMLHandler2428: the route refuses a server whose flag is off
// with Google's message, sends ml_embedding as a :predict of the content
// and answers its first embedding as float32 values, sends
// ml_predict_row's request as given and answers its JSON, and answers a
// model's error with its message.
func TestMySQLMLHandler2428(t *testing.T) {
	var calls []alloydb.MLCall
	gw := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var c alloydb.MLCall
		if r.URL.Path != "/tok/call" || json.NewDecoder(r.Body).Decode(&c) != nil {
			http.Error(w, "bad call", http.StatusBadRequest)
			return
		}
		calls = append(calls, c)
		switch {
		case strings.Contains(c.URL, "missing"):
			_ = json.NewEncoder(w).Encode(map[string]any{"status": 404, "body": `{"error":{"code":404,"message":"Publisher Model ` + "`x`" + ` not found."}}`})
		case c.Function == "ml_embedding":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "body": `{"predictions":[{"embeddings":{"values":[0.5,-1,2]}}]}`})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "body": `{"candidates":[]}`})
		}
	})
	h := mysqlMLHandler("/tok", gw, func(s string) bool { return s == "on" })
	do := func(query, body string) (int, string) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/tok/mysql?project=p&region=us-central1&"+query, strings.NewReader(body)))
		b, _ := io.ReadAll(rec.Body)
		return rec.Code, string(b)
	}
	if code, msg := do("server=off&function=ml_predict_row&model=x", "{}"); code != http.StatusForbidden ||
		msg != "Cannot invoke ml_predict_row if 'cloudsql.enable_google_ml_integration' is off." {
		t.Errorf("flag off: %d %q", code, msg)
	}
	if len(calls) != 0 {
		t.Fatalf("flag off: the model was called: %+v", calls)
	}
	code, vec := do("server=on&function=ml_embedding&model=text-embedding-005", "hello burrow")
	if code != http.StatusOK || len(vec) != 12 {
		t.Fatalf("ml_embedding: %d %q", code, vec)
	}
	for i, want := range []float32{0.5, -1, 2} {
		if got := math.Float32frombits(binary.LittleEndian.Uint32([]byte(vec[4*i:]))); got != want {
			t.Errorf("value %d = %v, want %v", i, got, want)
		}
	}
	if c := calls[0]; c.Server != "on" || c.ModelType != "text_embedding" || string(c.Body) != `{"instances":[{"content":"hello burrow"}]}` ||
		!strings.HasSuffix(c.URL, "/publishers/google/models/text-embedding-005:predict") {
		t.Errorf("ml_embedding's call: %+v %s", c, c.Body)
	}
	if code, out := do("server=on&function=ml_predict_row&model=publishers/google/models/gemini-2.0-flash:generateContent", `{"contents":[]}`); code != http.StatusOK || out != `{"candidates":[]}` {
		t.Errorf("ml_predict_row: %d %q", code, out)
	}
	if string(calls[1].Body) != `{"contents":[]}` {
		t.Errorf("ml_predict_row's body: %s", calls[1].Body)
	}
	if code, msg := do("server=on&function=ml_predict_row&model=missing", "{}"); code != http.StatusNotFound || msg != "Publisher Model `x` not found." {
		t.Errorf("a missing model: %d %q", code, msg)
	}
	if code, _ := do("server=on&function=ml_predict_row&model=x", "not json"); code != http.StatusBadRequest {
		t.Errorf("a request that is not JSON: %d", code)
	}
}

// TestMySQLMLRegionAndQuota2454: a model in another region than the
// instance's is refused with Google's troubleshooting message and never
// called, and the 1,501st call of a base model in a minute, per project,
// region and model, is refused with Vertex AI's quota message; an
// endpoint has no base model quota, and the next minute starts again.
func TestMySQLMLRegionAndQuota2454(t *testing.T) {
	calls := 0
	gw := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "body": `{"predictions":[{"embeddings":{"values":[1]}}]}`})
	})
	now := time.Unix(6000, 0)
	saved := mysqlModelQuota
	mysqlModelQuota = &mysqlQuota{limit: 3, now: func() time.Time { return now }}
	t.Cleanup(func() { mysqlModelQuota = saved })
	h := mysqlMLHandler("/tok", gw, func(string) bool { return true })
	do := func(model string) (int, string) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/tok/mysql?server=s&project=p&region=us-central1&function=ml_embedding&model="+model, strings.NewReader("x")))
		return rec.Code, rec.Body.String()
	}
	want := "Cloud SQL attempts to send a request to Vertex AI. However, the instance is in the us-central1 region, but the Vertex AI endpoint is in the europe-west4 region. Make sure the instance and endpoint are in the same region."
	if code, msg := do("projects/p/locations/europe-west4/publishers/google/models/text-embedding-005"); code != http.StatusBadRequest || msg != want || calls != 0 {
		t.Errorf("another region: %d %q, %d calls", code, msg, calls)
	}
	for i := 0; i < 3; i++ {
		if code, msg := do("text-embedding-005@002"); code != http.StatusOK {
			t.Fatalf("call %d: %d %q", i, code, msg)
		}
	}
	if code, msg := do("text-embedding-005"); code != http.StatusTooManyRequests ||
		msg != "Quota exceeded for aiplatform.googleapis.com/online_prediction_requests_per_base_model with base model: text-embedding-005." {
		t.Errorf("past the quota: %d %q", code, msg)
	}
	if code, _ := do("gemini-embedding-001"); code != http.StatusOK {
		t.Errorf("another model past the first's quota: %d", code)
	}
	for i := 0; i < 5; i++ {
		if code, _ := do("endpoints/123"); code != http.StatusOK {
			t.Errorf("an endpoint, call %d: %d", i, code)
		}
	}
	now = now.Add(time.Minute)
	if code, _ := do("text-embedding-005"); code != http.StatusOK {
		t.Errorf("the next minute: %d", code)
	}
}
