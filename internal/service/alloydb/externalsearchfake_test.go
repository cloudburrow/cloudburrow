package alloydb

// fakeSearch is a small in-process Elasticsearch, OpenSearch and Solr for
// external_search_fdw's tests (#2317): an index of documents, the
// _search, Scroll and clear-scroll APIs, Solr's JSON Request API with
// cursorMark, Lucene's field:term, field:"phrase", field:(a AND b) and
// ranges, and the Query DSL's query_string, match, match_phrase, term,
// range, bool and match_all. It records each request.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type fakeSearchRequest struct {
	Method, Path, Query, Auth string
	Body                      map[string]any
}

type fakeSearch struct {
	mu       sync.Mutex
	docs     []map[string]any
	requests []fakeSearchRequest
	scrolls  map[string][]map[string]any
	cleared  []string
	next     int
	// auth, when set, is the Authorization header every request needs.
	auth string
}

func newFakeSearch(t *testing.T, docs []map[string]any) (*fakeSearch, *httptest.Server) {
	f := &fakeSearch{docs: docs, scrolls: map[string][]map[string]any{}}
	srv := httptest.NewServer(f)
	if t != nil {
		t.Cleanup(srv.Close)
	}
	return f, srv
}

func (f *fakeSearch) reqs() []fakeSearchRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeSearchRequest(nil), f.requests...)
}

func (f *fakeSearch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	b, _ := io.ReadAll(r.Body)
	if len(b) > 0 {
		dec := json.NewDecoder(strings.NewReader(string(b)))
		dec.UseNumber()
		_ = dec.Decode(&body)
	}
	f.mu.Lock()
	f.requests = append(f.requests, fakeSearchRequest{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), body})
	auth := f.auth
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if auth != "" && r.Header.Get("Authorization") != auth {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"type":"security_exception","reason":"unable to authenticate"},"status":401}`)
		return
	}
	switch {
	case r.URL.Path == "/_search/scroll" && r.Method == http.MethodDelete:
		ids, _ := body["scroll_id"].([]any)
		f.mu.Lock()
		for _, id := range ids {
			f.cleared = append(f.cleared, fmt.Sprint(id))
			delete(f.scrolls, fmt.Sprint(id))
		}
		f.mu.Unlock()
		_, _ = io.WriteString(w, `{"succeeded":true,"num_freed":1}`)
	case r.URL.Path == "/_search/scroll":
		id := fmt.Sprint(body["scroll_id"])
		f.mu.Lock()
		rest := f.scrolls[id]
		page := rest
		if len(page) > 2 {
			page = page[:2]
		}
		f.scrolls[id] = rest[len(page):]
		f.mu.Unlock()
		f.writeHits(w, page, id)
	case strings.HasSuffix(r.URL.Path, "/_search"):
		hits := f.esSearch(body)
		size := len(hits)
		if s, ok := body["size"].(json.Number); ok {
			n, _ := s.Int64()
			size = int(n)
		}
		if r.URL.Query().Get("scroll") != "" {
			f.mu.Lock()
			f.next++
			id := "scroll-" + strconv.Itoa(f.next)
			if size > len(hits) {
				size = len(hits)
			}
			f.scrolls[id] = hits[size:]
			f.mu.Unlock()
			f.writeHits(w, hits[:size], id)
			return
		}
		if size < len(hits) {
			hits = hits[:size]
		}
		f.writeHits(w, hits, "")
	case strings.HasPrefix(r.URL.Path, "/solr/") && strings.HasSuffix(r.URL.Path, "/query"):
		f.solr(w, body)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"no handler"}`)
	}
}

func (f *fakeSearch) writeHits(w http.ResponseWriter, hits []map[string]any, scroll string) {
	out := map[string]any{"hits": map[string]any{"hits": hits}}
	if scroll != "" {
		out["_scroll_id"] = scroll
	}
	_ = json.NewEncoder(w).Encode(out)
}

// esSearch answers the hits of an _search body, best first.
func (f *fakeSearch) esSearch(body map[string]any) []map[string]any {
	type scored struct {
		doc   map[string]any
		score float64
	}
	var all []scored
	for _, d := range f.docs {
		s, ok := esMatch(body["query"], d)
		if ok {
			all = append(all, scored{d, s})
		}
	}
	sortField := ""
	desc := true
	if sl, ok := body["sort"].([]any); ok && len(sl) > 0 {
		if m, ok := sl[0].(map[string]any); ok {
			for k, v := range m {
				sortField = k
				if o, ok := v.(map[string]any); ok && o["order"] == "asc" {
					desc = false
				}
			}
		}
	}
	sort.SliceStable(all, func(i, j int) bool {
		if sortField != "" && sortField != "_score" {
			a, b := num(all[i].doc[sortField]), num(all[j].doc[sortField])
			if desc {
				return a > b
			}
			return a < b
		}
		return all[i].score > all[j].score
	})
	src, _ := body["_source"].([]any)
	var hits []map[string]any
	for _, s := range all {
		source := map[string]any{}
		for _, k := range src {
			if v, ok := s.doc[fmt.Sprint(k)]; ok {
				source[fmt.Sprint(k)] = v
			}
		}
		hits = append(hits, map[string]any{"_index": "docs", "_id": fmt.Sprint(s.doc["id"]), "_score": s.score, "_source": source})
	}
	return hits
}

func num(v any) float64 {
	switch x := v.(type) {
	case json.Number:
		f, _ := x.Float64()
		return f
	case float64:
		return x
	case int:
		return float64(x)
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	}
	return 0
}

func words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	})
}

func hasWord(text any, w string) bool {
	for _, x := range words(fmt.Sprint(text)) {
		if x == strings.ToLower(w) {
			return true
		}
	}
	return false
}

func hasPhrase(text any, p string) bool {
	return strings.Contains(" "+strings.Join(words(fmt.Sprint(text)), " ")+" ", " "+strings.Join(words(p), " ")+" ")
}

// esMatch is whether query q matches d, and its score.
func esMatch(q any, d map[string]any) (float64, bool) {
	m, _ := q.(map[string]any)
	if m == nil {
		return 1, true
	}
	for k, v := range m {
		arg, _ := v.(map[string]any)
		switch k {
		case "match_all":
			return 1, true
		case "query_string":
			return luceneMatch(fmt.Sprint(arg["query"]), d)
		case "match", "match_phrase":
			for field, val := range arg {
				if o, ok := val.(map[string]any); ok {
					val = o["query"]
				}
				if k == "match_phrase" && hasPhrase(d[field], fmt.Sprint(val)) || k == "match" && hasWord(d[field], fmt.Sprint(val)) {
					return 1, true
				}
			}
			return 0, false
		case "term":
			for field, val := range arg {
				if o, ok := val.(map[string]any); ok {
					val = o["value"]
				}
				if fmt.Sprint(d[field]) == fmt.Sprint(val) || strings.EqualFold(fmt.Sprint(d[field]), fmt.Sprint(val)) {
					return 0, true
				}
			}
			return 0, false
		case "range":
			for field, val := range arg {
				o, _ := val.(map[string]any)
				x := d[field]
				for op, bound := range o {
					if !rangeOK(x, op, bound) {
						return 0, false
					}
				}
			}
			return 0, true
		case "bool":
			score := 0.0
			for _, part := range []string{"must", "filter"} {
				for _, c := range list(arg[part]) {
					s, ok := esMatch(c, d)
					if !ok {
						return 0, false
					}
					if part == "must" {
						score += s
					}
				}
			}
			for _, c := range list(arg["must_not"]) {
				if _, ok := esMatch(c, d); ok {
					return 0, false
				}
			}
			if score == 0 {
				score = 1
			}
			return score, true
		}
	}
	return 0, false
}

func list(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case nil:
		return nil
	}
	return []any{v}
}

func rangeOK(x any, op string, bound any) bool {
	var c int
	if s, ok := x.(string); ok {
		c = strings.Compare(s, fmt.Sprint(bound))
	} else {
		a, b := num(x), num(bound)
		switch {
		case a < b:
			c = -1
		case a > b:
			c = 1
		}
	}
	switch op {
	case "gt":
		return c > 0
	case "gte":
		return c >= 0
	case "lt":
		return c < 0
	case "lte":
		return c <= 0
	}
	return false
}

// luceneMatch evaluates the subset of Lucene syntax the tests use:
// clauses field:term, field:"phrase", field:(a AND b), field:[a TO b} or
// a bare term, joined by AND or (by default) OR.
func luceneMatch(q string, d map[string]any) (float64, bool) {
	clauses, and := luceneClauses(q)
	score, any := 0.0, false
	for _, c := range clauses {
		ok := clauseMatch(c, d)
		if and && !ok {
			return 0, false
		}
		if ok {
			score++
			any = true
		}
	}
	if q == "*:*" {
		return 1, true
	}
	return score, any
}

func luceneClauses(q string) ([]string, bool) {
	var out []string
	var cur strings.Builder
	depth, quoted := 0, false
	and := false
	flush := func() {
		s := strings.TrimSpace(cur.String())
		cur.Reset()
		switch s {
		case "":
		case "AND":
			and = true
		case "OR":
		default:
			out = append(out, s)
		}
	}
	for _, r := range q {
		switch {
		case r == '"':
			quoted = !quoted
		case !quoted && (r == '(' || r == '['):
			depth++
		case !quoted && (r == ')' || r == ']' || r == '}'):
			depth--
		}
		if r == ' ' && depth == 0 && !quoted {
			flush()
			continue
		}
		cur.WriteRune(r)
	}
	flush()
	return out, and
}

func clauseMatch(c string, d map[string]any) bool {
	field, val, ok := strings.Cut(c, ":")
	if !ok {
		for _, v := range d {
			if hasWord(v, c) {
				return true
			}
		}
		return false
	}
	switch {
	case strings.HasPrefix(val, `"`):
		return hasPhrase(d[field], strings.Trim(val, `"`))
	case strings.HasPrefix(val, "("):
		inner := strings.TrimSuffix(strings.TrimPrefix(val, "("), ")")
		clauses, and := luceneClauses(inner)
		hit := 0
		for _, w := range clauses {
			if hasWord(d[field], w) {
				hit++
			}
		}
		if and {
			return hit == len(clauses)
		}
		return hit > 0
	case strings.HasPrefix(val, "[") || strings.HasPrefix(val, "{"):
		lo, hi, _ := strings.Cut(val[1:len(val)-1], " TO ")
		x := num(d[field])
		if lo != "*" && (val[0] == '[' && x < num(lo) || val[0] == '{' && x <= num(lo)) {
			return false
		}
		last := val[len(val)-1]
		if hi != "*" && (last == ']' && x > num(hi) || last == '}' && x >= num(hi)) {
			return false
		}
		return true
	}
	return hasWord(d[field], strings.ReplaceAll(val, `\`, ""))
}

// solr answers Solr's JSON Request API, paged by cursorMark (an offset).
func (f *fakeSearch) solr(w http.ResponseWriter, body map[string]any) {
	q := fmt.Sprint(body["query"])
	type scored struct {
		doc   map[string]any
		score float64
	}
	var all []scored
	for _, d := range f.docs {
		s, ok := luceneMatch(q, d)
		if !ok {
			continue
		}
		pass := true
		for _, fq := range list(body["filter"]) {
			s := fmt.Sprint(fq)
			neg := strings.HasPrefix(s, "-")
			if clauseMatch(strings.TrimPrefix(s, "-"), d) == neg {
				pass = false
			}
		}
		if pass {
			all = append(all, scored{d, s})
		}
	}
	sortSpec := fmt.Sprint(body["sort"])
	sort.SliceStable(all, func(i, j int) bool {
		if strings.HasPrefix(sortSpec, "score desc") && all[i].score != all[j].score {
			return all[i].score > all[j].score
		}
		return num(all[i].doc["id"]) < num(all[j].doc["id"])
	})
	limit := len(all)
	if n, ok := body["limit"].(json.Number); ok {
		x, _ := n.Int64()
		limit = int(x)
	}
	start := 0
	out := map[string]any{}
	if p, ok := body["params"].(map[string]any); ok {
		if mark, ok := p["cursorMark"].(string); ok {
			if mark != "*" {
				start, _ = strconv.Atoi(mark)
			}
			next := start + limit
			if next > len(all) {
				next = len(all)
			}
			out["nextCursorMark"] = strconv.Itoa(next)
			if next == start {
				out["nextCursorMark"] = mark
			}
		}
	}
	if start > len(all) {
		start = len(all)
	}
	end := start + limit
	if end > len(all) {
		end = len(all)
	}
	fl := list(body["fields"])
	var docs []map[string]any
	for _, s := range all[start:end] {
		doc := map[string]any{}
		for _, k := range fl {
			key := fmt.Sprint(k)
			if key == "score" {
				doc["score"] = s.score
			} else if v, ok := s.doc[key]; ok {
				doc[key] = v
			}
		}
		docs = append(docs, doc)
	}
	out["response"] = map[string]any{"numFound": len(all), "docs": docs}
	_ = json.NewEncoder(w).Encode(out)
}
