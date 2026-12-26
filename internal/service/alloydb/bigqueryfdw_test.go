package alloydb

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestBigQueryFDWRows2317: BigQuery's REST rows as COPY text lines, each
// value as the foreign column's type reads it.
func TestBigQueryFDWRows2317(t *testing.T) {
	fields := []bqField{
		{Name: "id", Type: "INTEGER"}, {Name: "name", Type: "STRING"}, {Name: "at", Type: "TIMESTAMP"},
		{Name: "ok", Type: "BOOLEAN"}, {Name: "b", Type: "BYTES"}, {Name: "v", Type: "FLOAT", Mode: "REPEATED"},
		{Name: "tags", Type: "STRING", Mode: "REPEATED"},
		{Name: "r", Type: "RECORD", Fields: []bqField{{Name: "x", Type: "INTEGER"}, {Name: "y", Type: "STRING"}}},
	}
	var row map[string]any
	if err := json.Unmarshal([]byte(`{"f": [{"v": "7"}, {"v": "a\tb\\c\nd"}, {"v": "1.7040672E9"}, {"v": "true"}, {"v": "AAH/"},
		{"v": [{"v": "1.5"}, {"v": "2"}]}, {"v": [{"v": "x y"}, {"v": "z"}]}, {"v": {"f": [{"v": "3"}, {"v": null}]}}]}`), &row); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := writeBigQueryRow(&out, fields, row, []string{"bigint", "text", "timestamp with time zone", "boolean", "bytea", "vector(2)", "text[]", "jsonb"}); err != nil {
		t.Fatal(err)
	}
	want := "7\ta\\tb\\\\c\\nd\t2024-01-01 00:00:00+00\ttrue\t\\\\x0001ff\t[1.5,2]\t{\"x y\",\"z\"}\t{\"x\":3,\"y\":null}\n"
	if out.String() != want {
		t.Errorf("row\n got %q\nwant %q", out.String(), want)
	}
	out.Reset()
	if err := json.Unmarshal([]byte(`{"f": [{"v": null}, {"v": "x"}]}`), &row); err != nil {
		t.Fatal(err)
	}
	if err := writeBigQueryRow(&out, fields[:2], row, []string{"bigint", "text"}); err != nil || out.String() != "\\N\tx\n" {
		t.Errorf("a NULL: %q, %v", out.String(), err)
	}
	if s, _, _ := bigQueryTimestamp("1.5"); s != "1970-01-01 00:00:01.5+00" {
		t.Errorf("a fractional timestamp %s", s)
	}
}

// TestBigQueryFDWGateway2317: the gateway runs a scan's query on the
// instance's BigQuery (jobs.query, then getQueryResults' pages) and
// answers BigQuery's error message for a bad one.
func TestBigQueryFDWGateway2317(t *testing.T) {
	s, server := mlTestServer(t)
	var calls, auths []string
	bq := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		calls = append(calls, r.Method+" "+r.URL.Path+"?"+r.URL.Query().Get("pageToken"))
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			var q map[string]any
			_ = json.NewDecoder(r.Body).Decode(&q)
			if strings.Contains(q["query"].(string), "missing") {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error": {"code": 404, "message": "Not found: Table p:d.missing was not found in location US"}}`)
				return
			}
			if q["useLegacySql"] != false {
				t.Errorf("useLegacySql %v", q["useLegacySql"])
			}
			_, _ = io.WriteString(w, `{"jobComplete": true, "jobReference": {"projectId": "rp", "jobId": "j1", "location": "US"},
				"schema": {"fields": [{"name": "id", "type": "INTEGER"}]}, "rows": [{"f": [{"v": "1"}]}], "pageToken": "p2"}`)
			return
		}
		_, _ = io.WriteString(w, `{"jobComplete": true, "rows": [{"f": [{"v": "2"}]}]}`)
	}))
	defer bq.Close()
	h := s.MLHandler("/tok")
	postAt := func(path string, q BigQueryFDWQuery) (int, string) {
		b, _ := json.Marshal(q)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b)))
		return rec.Code, rec.Body.String()
	}
	post := func(q BigQueryFDWQuery) (int, string) { return postAt("/tok/servers/"+server+"/bigquery", q) }
	if code, body := post(BigQueryFDWQuery{Project: "rp", Query: "SELECT 1", Types: []string{"bigint"}}); code != http.StatusServiceUnavailable {
		t.Errorf("no BigQuery: %d %s", code, body)
	}
	s.SetMLBackends(MLBackends{BigQuery: func() string { return bq.URL },
		AgentToken: func(server string) string { return "agent-of-" + server }})
	if code, body := post(BigQueryFDWQuery{Project: "rp", Query: "SELECT `id` FROM `p.d.t`", Types: []string{"bigint"}}); code != 200 || body != "1\n2\n" {
		t.Errorf("a query: %d %q", code, body)
	}
	if strings.Join(calls, ",") != "POST /bigquery/v2/projects/rp/queries?,GET /bigquery/v2/projects/rp/queries/j1?p2" {
		t.Errorf("BigQuery's calls %v", calls)
	}
	// Each page as the cluster's service agent (#3413).
	if want := "Bearer agent-of-" + server; len(auths) != 2 || auths[0] != want || auths[1] != want {
		t.Errorf("BigQuery was called with %q", auths)
	}
	if code, body := post(BigQueryFDWQuery{Project: "rp", Query: "SELECT `a` FROM `p.d.missing`"}); code != 400 || !strings.HasPrefix(body, "Not found: Table p:d.missing") {
		t.Errorf("a missing table: %d %q", code, body)
	}
	if code, _ := post(BigQueryFDWQuery{Query: "SELECT 1"}); code != 400 {
		t.Errorf("no project: %d", code)
	}
	// A server an earlier release started names itself nowhere, and one
	// this instance does not have is no server of its: each is refused, and
	// BigQuery is not called as anyone (#3432).
	calls = nil
	for _, path := range []string{"/tok/bigquery", "/tok/servers/alloydb-other/bigquery"} {
		if code, body := postAt(path, BigQueryFDWQuery{Project: "rp", Query: "SELECT 1"}); code != http.StatusForbidden || !strings.Contains(body, "cloudburrow up") {
			t.Errorf("%s: %d %q", path, code, body)
		}
	}
	if len(calls) != 0 {
		t.Errorf("a scan of no known server called BigQuery: %v", calls)
	}
	if code, _ := postAt("/other/servers/"+server+"/bigquery", BigQueryFDWQuery{Project: "rp", Query: "SELECT 1"}); code != http.StatusNotFound {
		t.Errorf("another prefix: %d", code)
	}
}

// TestMLGatewayPathsWithAndWithoutServer3432: every other call of the
// gateway is answered the same at the URL a server is given and at the one
// an earlier release gave it, which names no server.
func TestMLGatewayPathsWithAndWithoutServer3432(t *testing.T) {
	s, server := mlTestServer(t)
	h := s.MLHandler("/tok")
	bodies := map[string]string{
		"/call":            `{"server":"` + server + `","url":"https://example.googleapis.com/x"}`,
		"/models":          `{"server":"` + server + `","database":"postgres","models":[]}`,
		"/event":           `{"server":"` + server + `","kind":"auto_embedding","status":"OK"}`,
		"/proxy/models":    `{"server":"` + server + `","database":"postgres"}`,
		"/proxy/usage":     `{"server":"` + server + `","function_type":"IF","rows":1,"tokens":1}`,
		"/proxy/train":     `{"server":"` + server + `"}`,
		"/external_search": `{}`,
	}
	for path, body := range bodies {
		answer := func(prefix string) (int, string) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, prefix+path, strings.NewReader(body)))
			return rec.Code, rec.Body.String()
		}
		oldCode, oldBody := answer("/tok")
		newCode, newBody := answer("/tok/servers/" + server)
		if oldCode == http.StatusNotFound || oldCode != newCode || oldBody != newBody {
			t.Errorf("%s: %d %q without the server, %d %q with it", path, oldCode, oldBody, newCode, newBody)
		}
	}
}
