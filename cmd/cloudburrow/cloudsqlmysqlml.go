package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// Cloud SQL for MySQL's Vertex AI integration (#2428): the model gateway's
// route for mysql.ml_embedding and mysql.ml_predict_row, which the servers'
// loadable function (internal/components/cloudsqlmysqlml/cloudsql_ml.c)
// calls as POST {prefix}/mysql?server=&project=&region=&function=&model=,
// the content or the request JSON its body. It makes the Vertex AI request
// those functions make (docs.cloud.google.com/sql/docs/mysql/
// invoke-online-predictions, read 2026-12-03) and sends it through the
// gateway's own /call, which answers it from the local Agent Platform
// endpoint and never calls Google. A 200's body is the function's value:
// the embedding as float32 values, little-endian (the binary that a
// Cloud SQL vector column stores), or the prediction's JSON; any other
// status's body is the statement's error.

// mysqlMLOff is Cloud SQL's refusal with the flag off
// (integrate-cloud-sql-with-vertex-ai's troubleshooting table).
func mysqlMLOff(function string) string {
	return fmt.Sprintf("Cannot invoke %s if 'cloudsql.enable_google_ml_integration' is off.", function)
}

// mysqlModelPath is the resource path a MySQL model argument names, in
// project and region: a bare model ID ("text-embedding-005") is a Google
// publisher model; "publishers/..." and "endpoints/..." are the instance's
// project and region's; "projects/..." is as given. A call without a
// method is a :predict.
func mysqlModelPath(model, project, region string) string {
	p := strings.TrimPrefix(model, "/")
	switch {
	case strings.HasPrefix(p, "projects/"):
	case strings.HasPrefix(p, "publishers/"), strings.HasPrefix(p, "endpoints/"):
		p = "projects/" + project + "/locations/" + region + "/" + p
	default:
		p = "projects/" + project + "/locations/" + region + "/publishers/google/models/" + p
	}
	if i := strings.LastIndex(p, "/"); !strings.Contains(p[i+1:], ":") {
		p += ":predict"
	}
	return p
}

// mysqlRegionMismatch is Cloud SQL's refusal of a model in another region
// than the instance's (integrate-cloud-sql-with-vertex-ai's troubleshooting
// table, re-read 2026-12-12, #2454): "both the instance and endpoint must
// be in the same region".
func mysqlRegionMismatch(instance, endpoint string) string {
	return fmt.Sprintf("Cloud SQL attempts to send a request to Vertex AI. However, the instance is in the %s region, "+
		"but the Vertex AI endpoint is in the %s region. Make sure the instance and endpoint are in the same region.", instance, endpoint)
}

// mysqlBaseModelQuota is Vertex AI's online prediction quota Cloud SQL's
// troubleshooting table names (re-read 2026-12-12, #2454): "the limit of
// 1,500 requests per minute per region per model per project", for a
// Google base model, refused "Quota exceeded for
// aiplatform.googleapis.com/online_prediction_requests_per_base_model
// with base model: textembedding-gecko.".
const mysqlBaseModelQuota = 1500

// mysqlQuota counts each minute's calls of a base model, by project,
// region and model.
type mysqlQuota struct {
	mu     sync.Mutex
	limit  int
	now    func() time.Time
	minute int64
	counts map[string]int
}

// mysqlModelQuota is the instance's.
var mysqlModelQuota = &mysqlQuota{limit: mysqlBaseModelQuota, now: time.Now}

// take counts a call of path's model and reports the base model whose
// quota it exceeds, "" when it is within it or path names no Google
// base model (an endpoint's quota is not this one).
func (q *mysqlQuota) take(path string) string {
	parts := strings.Split(path, "/")
	if len(parts) < 8 || parts[0] != "projects" || parts[2] != "locations" || parts[4] != "publishers" || parts[6] != "models" {
		return ""
	}
	base, _, _ := strings.Cut(parts[7], ":")
	base, _, _ = strings.Cut(base, "@")
	q.mu.Lock()
	defer q.mu.Unlock()
	if m := q.now().Unix() / 60; m != q.minute || q.counts == nil {
		q.minute, q.counts = m, map[string]int{}
	}
	key := parts[1] + "/" + parts[3] + "/" + base
	if q.counts[key] >= q.limit {
		return base
	}
	q.counts[key]++
	return ""
}

// mysqlModelURL is the Vertex AI URL of path: its location's regional
// host, or the global one.
func mysqlModelURL(path string) string {
	loc := ""
	if parts := strings.Split(path, "/"); len(parts) > 3 && parts[2] == "locations" {
		loc = parts[3]
	}
	if loc == "" || loc == "global" {
		return "https://aiplatform.googleapis.com/v1/" + path
	}
	return "https://" + loc + "-aiplatform.googleapis.com/v1/" + path
}

// mysqlMLHandler serves POST {prefix}/mysql over gw, the gateway's handler
// (whose {prefix}/call it calls in process), for the servers known
// reports.
func mysqlMLHandler(prefix string, gw http.Handler, known func(server string) bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		server, function, model := q.Get("server"), q.Get("function"), q.Get("model")
		fail := func(status int, msg string) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, msg)
		}
		if function != "ml_embedding" && function != "ml_predict_row" {
			fail(http.StatusBadRequest, "unknown function "+function)
			return
		}
		if !known(server) {
			fail(http.StatusForbidden, mysqlMLOff(function))
			return
		}
		payload, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
		if err != nil {
			fail(http.StatusBadRequest, err.Error())
			return
		}
		if strings.TrimSpace(model) == "" {
			fail(http.StatusBadRequest, "Invalid model: the model ID is empty.")
			return
		}
		region := q.Get("region")
		path := mysqlModelPath(model, q.Get("project"), region)
		if parts := strings.Split(path, "/"); len(parts) > 3 && parts[2] == "locations" && region != "" && parts[3] != region {
			fail(http.StatusBadRequest, mysqlRegionMismatch(region, parts[3]))
			return
		}
		if base := mysqlModelQuota.take(path); base != "" {
			fail(http.StatusTooManyRequests, "Quota exceeded for aiplatform.googleapis.com/online_prediction_requests_per_base_model with base model: "+base+".")
			return
		}
		call := alloydb.MLCall{Server: server, Function: function, CountFunction: true, ModelID: model, Provider: "google",
			QualifiedName: model, URL: mysqlModelURL(path)}
		if function == "ml_embedding" {
			call.ModelType = "text_embedding"
			call.Body, _ = json.Marshal(map[string]any{"instances": []map[string]string{{"content": string(payload)}}})
		} else {
			call.ModelType = "generic"
			if !json.Valid(payload) {
				fail(http.StatusBadRequest, "Invalid JSON payload for ml_predict_row.")
				return
			}
			call.Body = json.RawMessage(payload)
		}
		body, _ := json.Marshal(call)
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, httptest.NewRequestWithContext(r.Context(), http.MethodPost, prefix+"/call", bytes.NewReader(body)))
		var reply struct {
			Status int    `json:"status"`
			Body   string `json:"body"`
			Error  string `json:"error"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &reply) != nil {
			fail(http.StatusBadGateway, strings.TrimSpace(rec.Body.String()))
			return
		}
		if reply.Error != "" {
			fail(http.StatusBadGateway, reply.Error)
			return
		}
		if reply.Status >= 300 {
			var e struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			msg := strings.TrimSpace(reply.Body)
			if json.Unmarshal([]byte(reply.Body), &e) == nil && e.Error.Message != "" {
				msg = e.Error.Message
			}
			fail(reply.Status, msg)
			return
		}
		if function == "ml_predict_row" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, reply.Body)
			return
		}
		vec, err := mysqlEmbedding(reply.Body)
		if err != nil {
			fail(http.StatusBadGateway, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(vec)
	}
}

// mysqlEmbedding is a :predict response's first embedding as float32
// values, little-endian.
func mysqlEmbedding(body string) ([]byte, error) {
	var resp struct {
		Predictions []struct {
			Embeddings struct {
				Values []float64 `json:"values"`
			} `json:"embeddings"`
		} `json:"predictions"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		return nil, fmt.Errorf("the model's response is not an embedding: %v", err)
	}
	if len(resp.Predictions) == 0 || len(resp.Predictions[0].Embeddings.Values) == 0 {
		return nil, fmt.Errorf("the model's response has no embedding")
	}
	vals := resp.Predictions[0].Embeddings.Values
	out := make([]byte, 4*len(vals))
	for i, v := range vals {
		binary.LittleEndian.PutUint32(out[4*i:], math.Float32bits(float32(v)))
	}
	return out, nil
}
