package alloydb

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func searchDocs() []map[string]any {
	return []map[string]any{
		{"id": json.Number("1"), "body": "quantum computing with qubits", "qubits": json.Number("50"), "created": "2024-01-02T03:04:05Z",
			"obj": map[string]any{"a": json.Number("1")}, "bin": "AAH/", "tags": []any{"x"}},
		{"id": json.Number("2"), "body": "classical computing", "qubits": json.Number("0"), "created": json.Number("1704164645000")},
		{"id": json.Number("3"), "body": "quantum physics", "qubits": json.Number("120")},
		{"id": json.Number("4"), "body": "quantum computing at scale", "qubits": json.Number("105")},
		{"id": json.Number("5"), "body": "databases", "qubits": json.Number("7")},
	}
}

func searchPost(t *testing.T, h http.Handler, q ExternalSearchRequest) (int, string) {
	t.Helper()
	b, _ := json.Marshal(q)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/tok/external_search", bytes.NewReader(b)))
	return rec.Code, rec.Body.String()
}

func str(s string) *string { return &s }

// lines are the rows' ids, from their metadata.
func searchIDs(t *testing.T, body string) []string {
	t.Helper()
	var ids []string
	for _, line := range strings.Split(strings.TrimSuffix(body, "\n"), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		meta := strings.ReplaceAll(strings.SplitN(line, "\t", 2)[0], `\\`, `\`)
		if err := json.Unmarshal([]byte(meta), &m); err != nil {
			t.Fatalf("metadata of %q: %v", line, err)
		}
		ids = append(ids, m["id"].(string))
	}
	return ids
}

// TestExternalSearchElastic2317: a Lucene search with pushed filters and
// LIMIT is one _search with Elasticsearch's API key; without LIMIT it
// pages by the Scroll API and clears the scroll; values follow Google's
// type mapping.
func TestExternalSearchElastic2317(t *testing.T) {
	s, _ := mlTestServer(t)
	fake, srv := newFakeSearch(t, searchDocs())
	s.SetMLBackends(MLBackends{Secret: func(_ context.Context, v string) ([]byte, error) {
		if v != "projects/p/secrets/es/versions/1" {
			return nil, errors.New("not found")
		}
		return []byte("es-key\n"), nil
	}})
	h := s.MLHandler("/tok")
	q := ExternalSearchRequest{Provider: "elastic", Server: srv.URL, AuthMode: "secret_manager", AuthMethod: "ApiKey",
		SecretPath: "projects/p/secrets/es/versions/1", PageSize: 2, Index: "docs",
		Fields:  []ExternalSearchField{{"id", "bigint"}, {"body", "text"}},
		Filters: []ExternalSearchFilter{{Field: "qubits", Op: "<", Value: "105", Type: "integer"}},
		Limit:   2, SortScoreDesc: true, Query: str("body:quantum body:computing")}
	code, body := searchPost(t, h, q)
	if code != 200 {
		t.Fatalf("search: %d %s", code, body)
	}
	if ids := strings.Join(searchIDs(t, body), ","); ids != "1,2" {
		t.Errorf("ids %s, want 1,2 (rows %q)", ids, body)
	}
	r := fake.reqs()
	if len(r) != 1 || r[0].Path != "/docs/_search" || r[0].Auth != "ApiKey es-key" || r[0].Body["size"] != json.Number("2") {
		t.Fatalf("requests %+v", r)
	}
	if b, _ := json.Marshal(r[0].Body["query"]); string(b) != `{"bool":{"filter":[{"range":{"qubits":{"lt":105}}}],"must":[{"query_string":{"query":"body:quantum body:computing"}}]}}` {
		t.Errorf("query %s", b)
	}
	if !strings.HasPrefix(body, `{"id":"1","index":"docs","query":"body:quantum body:computing","score":2}`+"\t1\tquantum computing with qubits\n") {
		t.Errorf("first row %q", body)
	}

	// No LIMIT: the Scroll API, two at a time, then clear scroll.
	q.Limit, q.Filters, q.SortScoreDesc = -1, nil, false
	q.Fields = []ExternalSearchField{{"id", "bigint"}, {"created", "timestamp with time zone"}, {"obj", "jsonb"}, {"bin", "bytea"}, {"tags", "text"}}
	q.ContextMS = 30000
	code, body = searchPost(t, h, q)
	if code != 200 || strings.Join(searchIDs(t, body), ",") != "1,4,2,3" {
		t.Fatalf("scroll: %d %q", code, body)
	}
	r = fake.reqs()[1:]
	var calls []string
	for _, x := range r {
		calls = append(calls, x.Method+" "+x.Path+"?"+x.Query)
	}
	if strings.Join(calls, ",") != "POST /docs/_search?scroll=30000ms,POST /_search/scroll?,POST /_search/scroll?,DELETE /_search/scroll?" {
		t.Errorf("scroll calls %v", calls)
	}
	if r[1].Body["scroll"] != "30000ms" || r[1].Body["scroll_id"] != "scroll-1" {
		t.Errorf("scroll body %v", r[1].Body)
	}
	if first := strings.SplitN(body, "\n", 2)[0]; !strings.HasSuffix(first, "\t1\t2024-01-02T03:04:05Z\t{\"a\":1}\t\\\\x0001ff\tx") {
		t.Errorf("types %q", first)
	}
	if second := strings.Split(body, "\n")[2]; !strings.HasSuffix(second, "\t2\t2024-01-02 03:04:05+00\t\\N\t\\N\t\\N") {
		t.Errorf("epoch millis and nulls %q", second)
	}

	// The Query DSL: its query, filter and sort only.
	fake.requests = nil
	q.Limit = 1
	q.Fields = []ExternalSearchField{{"id", "bigint"}}
	q.Query = str(`{"query": {"bool": {"must": [{"query_string": {"query": "quantum"}}], "filter": [{"range": {"id": {"lt": "10"}}}]}}, "sort": [{"id": {"order": "desc"}}], "size": 99, "aggs": {}}`)
	code, body = searchPost(t, h, q)
	if code != 200 || strings.Join(searchIDs(t, body), ",") != "4" {
		t.Fatalf("DSL: %d %q", code, body)
	}
	r = fake.reqs()
	if _, ok := r[0].Body["aggs"]; ok || r[0].Body["size"] != json.Number("1") {
		t.Errorf("DSL body %v", r[0].Body)
	}

	// Basic: "username:password", base64.
	fake.requests = nil
	q.AuthMethod = "Basic"
	if code, body := searchPost(t, h, q); code != 200 {
		t.Fatalf("basic: %d %s", code, body)
	}
	if got := fake.reqs()[0].Auth; got != "Basic "+base64.StdEncoding.EncodeToString([]byte("es-key")) {
		t.Errorf("Basic header %q", got)
	}
}

// TestExternalSearchErrors2317: the backend's 401, a missing secret, a
// host on the internet and Google's are refused with what to check.
func TestExternalSearchErrors2317(t *testing.T) {
	s, _ := mlTestServer(t)
	fake, srv := newFakeSearch(t, searchDocs())
	fake.auth = "ApiKey right"
	s.SetMLBackends(MLBackends{Secret: func(_ context.Context, v string) ([]byte, error) {
		if strings.Contains(v, "missing") {
			return nil, errors.New("NotFound")
		}
		return []byte("wrong"), nil
	}})
	h := s.MLHandler("/tok")
	q := ExternalSearchRequest{Provider: "elastic", Server: srv.URL, AuthMode: "secret_manager", AuthMethod: "ApiKey",
		SecretPath: "projects/p/secrets/k/versions/1", Index: "docs", Limit: 1, Fields: []ExternalSearchField{{"id", "bigint"}}}
	if code, body := searchPost(t, h, q); code != http.StatusBadGateway || !strings.Contains(body, "Elasticsearch answered HTTP 401 Unauthorized: check that the secret holds valid credentials") {
		t.Errorf("401: %d %s", code, body)
	}
	q.SecretPath = "projects/p/secrets/missing/versions/1"
	if code, body := searchPost(t, h, q); code != http.StatusForbidden || !strings.Contains(body, "the secret projects/p/secrets/missing/versions/1") {
		t.Errorf("missing secret: %d %s", code, body)
	}
	g := s.gateway()
	g.lookup = func(_ context.Context, host string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
	}
	q.AuthMethod = ""
	q.Server = "https://node1.elastic.test.com:9200"
	if code, body := searchPost(t, h, q); code != http.StatusForbidden || !strings.Contains(body, "is not on this machine or a private network") {
		t.Errorf("public host: %d %s", code, body)
	}
	q.Server = "https://search.googleapis.com"
	if code, body := searchPost(t, h, q); code != http.StatusForbidden || !strings.Contains(body, "never calls Google") {
		t.Errorf("Google: %d %s", code, body)
	}
}

// TestExternalSearchSolr2317: Solr's JSON Request API: one page for a
// small LIMIT, else cursorMark pages sorted by the unique key; Solr's
// secret is already base64.
func TestExternalSearchSolr2317(t *testing.T) {
	s, _ := mlTestServer(t)
	fake, srv := newFakeSearch(t, searchDocs())
	s.SetMLBackends(MLBackends{Secret: func(context.Context, string) ([]byte, error) { return []byte("dTpw"), nil }})
	h := s.MLHandler("/tok")
	q := ExternalSearchRequest{Provider: "solr", Server: srv.URL, AuthMode: "secret_manager", AuthMethod: "Basic",
		SecretPath: "projects/p/secrets/solr/versions/1", PageSize: 2, Index: "coll", Limit: -1,
		Fields:  []ExternalSearchField{{"id", "integer"}, {"body", "text"}},
		Filters: []ExternalSearchFilter{{Field: "qubits", Op: "<", Value: "200", Type: "integer"}, {Field: "body", Op: "<>", Value: "classical computing", Type: "text"}},
		Query:   str("body:quantum")}
	code, body := searchPost(t, h, q)
	if code != 200 || strings.Join(searchIDs(t, body), ",") != "1,3,4" {
		t.Fatalf("solr: %d %q", code, body)
	}
	r := fake.reqs()
	if r[0].Path != "/solr/coll/query" || r[0].Auth != "Basic dTpw" {
		t.Errorf("request %+v", r[0])
	}
	if r[0].Body["sort"] != "score desc, id asc" || r[0].Body["params"].(map[string]any)["cursorMark"] != "*" {
		t.Errorf("cursor body %v", r[0].Body)
	}
	if b, _ := json.Marshal(r[0].Body["filter"]); string(b) != `["qubits:[* TO 200}","-body:\"classical computing\""]` {
		t.Errorf("filters %s", b)
	}
	if len(r) < 2 || r[1].Body["params"].(map[string]any)["cursorMark"] != "2" {
		t.Errorf("second page %+v", r)
	}
	if !strings.HasPrefix(body, `{"id":"1","index":"coll","query":"body:quantum","score":1}`+"\t1\tquantum computing with qubits\n") {
		t.Errorf("rows %q", body)
	}

	fake.requests = nil
	q.Limit, q.Filters, q.UniqueKeySort = 1, nil, "id DESC"
	q.Query = str(`{"query": "body:computing", "filter": ["qubits:[1 TO *]"], "sort": "qubits desc"}`)
	code, body = searchPost(t, h, q)
	r = fake.reqs()
	if code != 200 || len(r) != 1 || r[0].Body["sort"] != "qubits desc" || r[0].Body["limit"] != json.Number("1") {
		t.Errorf("DSL page: %d %q %+v", code, body, r)
	}
	if _, ok := r[0].Body["params"]; ok {
		t.Errorf("one page has no cursor: %v", r[0].Body)
	}
}

// TestExternalSearchText2317: Google's type mapping.
func TestExternalSearchText2317(t *testing.T) {
	for _, c := range []struct {
		v    any
		typ  string
		want string
		null bool
	}{
		{json.Number("18446744073709551615"), "numeric", "18446744073709551615", false},
		{true, "boolean", "true", false},
		{"2024-01-02", "timestamp with time zone", "2024-01-02", false},
		{json.Number("0"), "timestamp with time zone", "1970-01-01 00:00:00+00", false},
		{[]any{"a", "b"}, "text[]", `{"a","b"}`, false},
		{map[string]any{"k": "v"}, "jsonb", `{"k":"v"}`, false},
		{nil, "text", "", true},
		{json.Number("1.5"), "real", "1.5", false},
	} {
		got, null, err := searchText(c.v, c.typ)
		if err != nil || got != c.want || null != c.null {
			t.Errorf("%v as %s: %q %v %v, want %q", c.v, c.typ, got, null, err, c.want)
		}
	}
	if _, _, err := searchText([]any{json.Number("1"), json.Number("2")}, "integer"); err == nil {
		t.Errorf("two values in an integer column")
	}
	if s, keys := uniqueSort("myid0 ASC, myid1 DESC"); s != "myid0 asc, myid1 desc" || len(keys) != 2 {
		t.Errorf("uniqueSort %q %v", s, keys)
	}
	if v := isoTime("2024-01-02 03:04:05+00"); v != "2024-01-02T03:04:05Z" {
		t.Errorf("isoTime %s", v)
	}
}
