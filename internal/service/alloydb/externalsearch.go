package alloydb

// external_search_fdw's searches (#2317). Google's external_search_fdw
// reads Elasticsearch, OpenSearch and Solr (elastic-search, opensearch,
// solr-search, read 2026-12-01); CloudBurrow's (components'
// alloydbgoogle/external_search_fdw.c) sends each scan here: the server's
// options, the index, the fields to read with their PostgreSQL types, the
// filters, sort and LIMIT it pushed down, and the search (Lucene syntax or
// Query DSL). The gateway
//
//   - reads the credentials from the instance's Secret Manager
//     (auth_mode secret_manager) and sends them as the REST authorization
//     header: Elasticsearch's API key as "ApiKey <key>"; Elasticsearch's
//     and OpenSearch's "username:password" base64-encoded as Basic; Solr's
//     secret, already base64 "username:password", as Basic;
//   - calls only a server on this machine or a private network, never one
//     on the internet and never Google;
//   - speaks the backends' REST APIs: Elasticsearch's and OpenSearch's
//     _search, and their Scroll API when the scan has no LIMIT or one
//     larger than pagination_num_results (pagination_context_timeout_ms
//     keeping the context, then clear scroll); Solr's JSON Request API,
//     paged by cursorMark sorted by the table's unique key
//     (unique_key_sort_suffix, id by default);
//   - answers the rows in COPY's text format, the metadata first (the
//     document's id, index, score and the search), then each field as
//     Google's type mapping reads it (date as timestamptz, object as jsonb,
//     binary as bytea, ...).

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ExternalSearchField is a column the scan reads: its remote name and its
// PostgreSQL type (format_type's name).
type ExternalSearchField struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// ExternalSearchFilter is a pushed-down WHERE comparison of a field with a
// constant, the value as PostgreSQL's output function writes it.
type ExternalSearchFilter struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value string `json:"value"`
	Type  string `json:"type"`
}

// ExternalSearchRequest is a scan's request (external_search_fdw.c).
type ExternalSearchRequest struct {
	Provider      string                 `json:"provider"`
	Server        string                 `json:"server"`
	AuthMode      string                 `json:"auth_mode"`
	AuthMethod    string                 `json:"auth_method"`
	SecretPath    string                 `json:"secret_path"`
	DeadlineMS    int                    `json:"deadline_ms"`
	PageSize      int                    `json:"page_size"`
	ContextMS     int                    `json:"context_ms"`
	Index         string                 `json:"index"`
	UniqueKeySort string                 `json:"unique_key_sort"`
	Fields        []ExternalSearchField  `json:"fields"`
	Filters       []ExternalSearchFilter `json:"filters"`
	SortScoreDesc bool                   `json:"sort_score_desc"`
	Limit         int64                  `json:"limit"`
	Query         *string                `json:"query"`
}

// searchError is an error and the HTTP status the gateway answers it with.
type searchError struct {
	status int
	msg    string
}

func (e *searchError) Error() string { return e.msg }

// externalSearch serves POST {prefix}/external_search.
func (g *mlGateway) externalSearch(w http.ResponseWriter, r *http.Request) {
	var q ExternalSearchRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<20)).Decode(&q); err != nil || q.Server == "" || q.Index == "" {
		http.Error(w, "malformed external_search_fdw request", http.StatusBadRequest)
		return
	}
	var out bytes.Buffer
	if err := g.runExternalSearch(r.Context(), &q, &out); err != nil {
		status := http.StatusBadGateway
		var se *searchError
		if errors.As(err, &se) {
			status = se.status
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write(out.Bytes())
}

// providerName is the backend's name in messages.
func providerName(p string) string {
	switch strings.ToLower(p) {
	case "opensearch":
		return "OpenSearch"
	case "solr":
		return "Solr"
	}
	return "Elasticsearch"
}

func (g *mlGateway) runExternalSearch(ctx context.Context, q *ExternalSearchRequest, out *bytes.Buffer) error {
	if q.DeadlineMS <= 0 {
		q.DeadlineMS = 10000
	}
	if q.PageSize <= 0 {
		q.PageSize = 32
	}
	if q.ContextMS <= 0 {
		q.ContextMS = 30000
	}
	if q.UniqueKeySort == "" {
		q.UniqueKeySort = "id"
	}
	u, err := url.Parse(q.Server)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return &searchError{http.StatusBadRequest, fmt.Sprintf("server %q is not an http or https URL", q.Server)}
	}
	if err := g.searchHostAllowed(ctx, u.Hostname()); err != nil {
		return &searchError{http.StatusForbidden, err.Error()}
	}
	auth, err := g.searchAuth(ctx, q)
	if err != nil {
		return err
	}
	c := &searchClient{g: g, q: q, base: strings.TrimRight(q.Server, "/"), auth: auth}
	if strings.EqualFold(q.Provider, "solr") {
		return c.solr(ctx, out)
	}
	return c.elastic(ctx, out)
}

// searchHostAllowed refuses a host that is not this machine or a private
// network: CloudBurrow calls no search service on the internet.
func (g *mlGateway) searchHostAllowed(ctx context.Context, host string) error {
	lower := strings.ToLower(host)
	if strings.HasSuffix(lower, ".googleapis.com") || strings.HasSuffix(lower, ".google.com") {
		return fmt.Errorf("search server %s is Google's: CloudBurrow never calls Google", host)
	}
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = append(ips, ip)
	} else {
		addrs, err := g.lookup(ctx, host)
		if err != nil {
			return fmt.Errorf("search server host %s: %v", host, err)
		}
		for _, a := range addrs {
			ips = append(ips, a.IP)
		}
	}
	if len(ips) == 0 {
		return fmt.Errorf("search server host %s has no address", host)
	}
	for _, ip := range ips {
		if !(ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()) {
			return fmt.Errorf("search server %s (%s) is not on this machine or a private network: CloudBurrow calls no search service on the internet", host, ip)
		}
	}
	return nil
}

// searchAuth is the Authorization header the server's options make.
func (g *mlGateway) searchAuth(ctx context.Context, q *ExternalSearchRequest) (string, error) {
	if q.AuthMethod == "" {
		return "", nil
	}
	if q.AuthMode != "" && q.AuthMode != "secret_manager" {
		return "", &searchError{http.StatusBadRequest, fmt.Sprintf("auth_mode %q is not supported: use secret_manager", q.AuthMode)}
	}
	g.mu.Lock()
	secret := g.backends.Secret
	g.mu.Unlock()
	if secret == nil {
		return "", &searchError{http.StatusServiceUnavailable, "auth_mode secret_manager needs Secret Manager, which this instance does not serve"}
	}
	v, err := secret(ctx, q.SecretPath)
	if err != nil {
		return "", &searchError{http.StatusForbidden, fmt.Sprintf("the secret %s: %v", q.SecretPath, err)}
	}
	key := strings.TrimSpace(string(v))
	switch {
	case strings.EqualFold(q.AuthMethod, "ApiKey"):
		return "ApiKey " + key, nil
	case strings.EqualFold(q.AuthMethod, "Basic"):
		if strings.EqualFold(q.Provider, "solr") {
			// Solr's secret is base64 "username:password" already.
			return "Basic " + key, nil
		}
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(key)), nil
	}
	return "", &searchError{http.StatusBadRequest, fmt.Sprintf("auth_method %q is not supported: use ApiKey or Basic", q.AuthMethod)}
}

type searchClient struct {
	g    *mlGateway
	q    *ExternalSearchRequest
	base string
	auth string
}

// call sends one request and decodes the JSON answer into v.
func (c *searchClient) call(ctx context.Context, method, u string, body any, v any) error {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(c.q.DeadlineMS)*time.Millisecond)
	defer cancel()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.auth != "" {
		req.Header.Set("Authorization", c.auth)
	}
	name := providerName(c.q.Provider)
	resp, err := c.g.client.Do(req)
	if err != nil {
		var ne net.Error
		if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout() {
			return &searchError{http.StatusGatewayTimeout, fmt.Sprintf("%s at %s did not answer within max_deadline_ms (%d ms)", name, c.q.Server, c.q.DeadlineMS)}
		}
		return &searchError{http.StatusBadGateway, fmt.Sprintf("%s at %s could not be reached: %v", name, c.q.Server, err)}
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<30))
	if resp.StatusCode/100 != 2 {
		detail := strings.TrimSpace(string(b))
		if len(detail) > 500 {
			detail = detail[:500] + "..."
		}
		msg := fmt.Sprintf("%s answered HTTP %s", name, resp.Status)
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			msg += ": check that the secret holds valid credentials for auth_method " + strconv.Quote(c.q.AuthMethod)
		}
		if detail != "" {
			msg += ": " + detail
		}
		return &searchError{http.StatusBadGateway, msg}
	}
	if v == nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return &searchError{http.StatusBadGateway, fmt.Sprintf("%s's answer: %v", name, err)}
	}
	return nil
}

// dsl is a Query DSL search's query, filter and sort, the only parts
// propagated, as Google's pages say.
type dsl struct {
	query, filter, sort any
	has                 bool
}

func parseSearch(q *string) (string, dsl, error) {
	if q == nil {
		return "", dsl{}, nil
	}
	s := strings.TrimSpace(*q)
	if !strings.HasPrefix(s, "{") {
		return *q, dsl{}, nil
	}
	var m map[string]any
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return "", dsl{}, &searchError{http.StatusBadRequest, fmt.Sprintf("the Query DSL is not a JSON object: %v", err)}
	}
	return "", dsl{query: m["query"], filter: m["filter"], sort: m["sort"], has: true}, nil
}

// searchMetadata is a row's opaque metadata: its id, index, score and search.
func searchMetadata(id, index string, score any, q *string) string {
	m := map[string]any{"id": id, "index": index, "score": score}
	if q != nil {
		m["query"] = *q
	} else {
		m["query"] = nil
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// writeRow writes one document as a COPY text line.
func (c *searchClient) writeRow(out *bytes.Buffer, meta string, doc map[string]any) error {
	copyEscape(out, meta)
	for _, f := range c.q.Fields {
		out.WriteByte('\t')
		s, null, err := searchText(fieldValue(doc, f.Name), f.Type)
		if err != nil {
			return &searchError{http.StatusBadGateway, fmt.Sprintf("field %s: %v", f.Name, err)}
		}
		if null {
			out.WriteString(`\N`)
			continue
		}
		copyEscape(out, s)
	}
	out.WriteByte('\n')
	return nil
}

// fieldValue is a document's field: a key of its own, else a dotted path
// through its objects.
func fieldValue(doc map[string]any, name string) any {
	if v, ok := doc[name]; ok {
		return v
	}
	var cur any = doc
	for _, part := range strings.Split(name, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[part]
	}
	return cur
}

// searchText is a JSON value as PostgreSQL's type typ reads it.
func searchText(v any, typ string) (string, bool, error) {
	if v == nil {
		return "", true, nil
	}
	if strings.HasSuffix(typ, "[]") {
		items, ok := v.([]any)
		if !ok {
			items = []any{v}
		}
		elem := strings.TrimSuffix(typ, "[]")
		parts := make([]string, 0, len(items))
		for _, it := range items {
			s, null, err := searchText(it, elem)
			if err != nil {
				return "", false, err
			}
			if null {
				parts = append(parts, "NULL")
				continue
			}
			parts = append(parts, `"`+strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s)+`"`)
		}
		return "{" + strings.Join(parts, ",") + "}", false, nil
	}
	switch typ {
	case "jsonb", "json", "external_search_fdw_schema.opaquemetadata":
		b, err := json.Marshal(v)
		return string(b), false, err
	}
	// A multi-valued field read into a scalar column: its one value.
	if items, ok := v.([]any); ok {
		if len(items) == 1 {
			return searchText(items[0], typ)
		}
		if typ == "text" || strings.HasPrefix(typ, "character") {
			b, err := json.Marshal(v)
			return string(b), false, err
		}
		return "", false, fmt.Errorf("%d values for a %s column", len(items), typ)
	}
	switch typ {
	case "bytea":
		s, ok := v.(string)
		if !ok {
			return "", false, fmt.Errorf("binary value %v is not base64 text", v)
		}
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return "", false, err
		}
		return `\x` + hex.EncodeToString(b), false, nil
	case "timestamp with time zone", "timestamp without time zone", "date":
		return searchTime(v, typ)
	case "boolean":
		switch x := v.(type) {
		case bool:
			return strconv.FormatBool(x), false, nil
		case string:
			return x, false, nil
		}
	}
	switch x := v.(type) {
	case string:
		return x, false, nil
	case json.Number:
		return x.String(), false, nil
	case bool:
		return strconv.FormatBool(x), false, nil
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64), false, nil
	}
	b, err := json.Marshal(v)
	return string(b), false, err
}

// searchTime is a date field (an ISO 8601 string, or milliseconds since
// the epoch, Elasticsearch's two default formats) as typ reads it.
func searchTime(v any, typ string) (string, bool, error) {
	var t time.Time
	switch x := v.(type) {
	case json.Number:
		ms, err := x.Int64()
		if err != nil {
			f, ferr := x.Float64()
			if ferr != nil {
				return "", false, err
			}
			ms = int64(f)
		}
		t = time.UnixMilli(ms).UTC()
	case float64:
		t = time.UnixMilli(int64(x)).UTC()
	case string:
		if ms, err := strconv.ParseInt(x, 10, 64); err == nil && len(x) > 8 {
			t = time.UnixMilli(ms).UTC()
			break
		}
		// PostgreSQL reads ISO 8601 itself, with or without a zone.
		return x, false, nil
	default:
		return "", false, fmt.Errorf("date value %v", v)
	}
	switch typ {
	case "date":
		return t.Format("2006-01-02"), false, nil
	case "timestamp without time zone":
		return t.Format("2006-01-02 15:04:05.999"), false, nil
	}
	return t.Format("2006-01-02 15:04:05.999") + "+00", false, nil
}

// numericType is whether a PostgreSQL type is a number.
func numericType(typ string) bool {
	switch typ {
	case "smallint", "integer", "bigint", "real", "double precision", "numeric":
		return true
	}
	return strings.HasPrefix(typ, "numeric(")
}

func textType(typ string) bool {
	return typ == "text" || strings.HasPrefix(typ, "character")
}

// filterValue is a filter's constant as the backend reads it.
func filterValue(f ExternalSearchFilter) any {
	switch {
	case numericType(f.Type):
		return json.Number(f.Value)
	case f.Type == "boolean":
		return f.Value == "t" || f.Value == "true"
	case strings.HasPrefix(f.Type, "timestamp") || f.Type == "date":
		return isoTime(f.Value)
	}
	return f.Value
}

// isoTime is PostgreSQL's output of a timestamp or date as ISO 8601.
func isoTime(s string) string {
	for _, layout := range []string{"2006-01-02 15:04:05.999999-07", "2006-01-02 15:04:05.999999-07:00", "2006-01-02 15:04:05.999999"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Format("2006-01-02T15:04:05.999999Z")
		}
	}
	return s
}

// ---- Elasticsearch and OpenSearch ----

type esHit struct {
	Index  string         `json:"_index"`
	ID     string         `json:"_id"`
	Score  any            `json:"_score"`
	Source map[string]any `json:"_source"`
}

type esResponse struct {
	ScrollID string `json:"_scroll_id"`
	Hits     struct {
		Hits []esHit `json:"hits"`
	} `json:"hits"`
}

// esQuery is the scan's query: the search (query_string for Lucene
// syntax, the DSL's query) and filters, as a bool query.
func (c *searchClient) esQuery(lucene string, d dsl) any {
	var must, filter, mustNot []any
	switch {
	case d.has && d.query != nil:
		must = append(must, d.query)
	case lucene != "":
		must = append(must, map[string]any{"query_string": map[string]any{"query": lucene}})
	}
	switch f := d.filter.(type) {
	case []any:
		filter = append(filter, f...)
	case nil:
	default:
		filter = append(filter, f)
	}
	for _, f := range c.q.Filters {
		val := filterValue(f)
		var clause any
		switch f.Op {
		case "=", "<>":
			if textType(f.Type) {
				clause = map[string]any{"match_phrase": map[string]any{f.Field: val}}
			} else {
				clause = map[string]any{"term": map[string]any{f.Field: val}}
			}
		case "<":
			clause = map[string]any{"range": map[string]any{f.Field: map[string]any{"lt": val}}}
		case "<=":
			clause = map[string]any{"range": map[string]any{f.Field: map[string]any{"lte": val}}}
		case ">":
			clause = map[string]any{"range": map[string]any{f.Field: map[string]any{"gt": val}}}
		case ">=":
			clause = map[string]any{"range": map[string]any{f.Field: map[string]any{"gte": val}}}
		default:
			continue
		}
		if f.Op == "<>" {
			mustNot = append(mustNot, clause)
		} else {
			filter = append(filter, clause)
		}
	}
	if len(filter) == 0 && len(mustNot) == 0 {
		if len(must) == 1 {
			return must[0]
		}
		return map[string]any{"match_all": map[string]any{}}
	}
	b := map[string]any{}
	if len(must) > 0 {
		b["must"] = must
	}
	if len(filter) > 0 {
		b["filter"] = filter
	}
	if len(mustNot) > 0 {
		b["must_not"] = mustNot
	}
	return map[string]any{"bool": b}
}

func (c *searchClient) elastic(ctx context.Context, out *bytes.Buffer) error {
	lucene, d, err := parseSearch(c.q.Query)
	if err != nil {
		return err
	}
	body := map[string]any{"query": c.esQuery(lucene, d), "track_scores": true}
	src := make([]string, 0, len(c.q.Fields))
	for _, f := range c.q.Fields {
		src = append(src, f.Name)
	}
	body["_source"] = src
	switch {
	case d.has && d.sort != nil:
		body["sort"] = d.sort
	case c.q.SortScoreDesc:
		body["sort"] = []any{map[string]any{"_score": map[string]any{"order": "desc"}}}
	}
	index := c.base + "/" + url.PathEscape(c.q.Index)
	emit := func(hits []esHit) error {
		for _, h := range hits {
			if err := c.writeRow(out, searchMetadata(h.ID, h.Index, h.Score, c.q.Query), h.Source); err != nil {
				return err
			}
		}
		return nil
	}
	// One _search when LIMIT fits a page; else the Scroll API.
	if c.q.Limit >= 0 && c.q.Limit <= int64(c.q.PageSize) {
		body["size"] = c.q.Limit
		var resp esResponse
		if err := c.call(ctx, http.MethodPost, index+"/_search", body, &resp); err != nil {
			return err
		}
		return emit(resp.Hits.Hits)
	}
	keep := strconv.Itoa(c.q.ContextMS) + "ms"
	body["size"] = c.q.PageSize
	var resp esResponse
	if err := c.call(ctx, http.MethodPost, index+"/_search?scroll="+keep, body, &resp); err != nil {
		return err
	}
	scrollID := resp.ScrollID
	defer func() {
		if scrollID != "" {
			_ = c.call(context.WithoutCancel(ctx), http.MethodDelete, c.base+"/_search/scroll", map[string]any{"scroll_id": []string{scrollID}}, nil)
		}
	}()
	var n int64
	for {
		hits := resp.Hits.Hits
		if c.q.Limit >= 0 && n+int64(len(hits)) > c.q.Limit {
			hits = hits[:c.q.Limit-n]
		}
		if err := emit(hits); err != nil {
			return err
		}
		n += int64(len(hits))
		if len(resp.Hits.Hits) == 0 || (c.q.Limit >= 0 && n >= c.q.Limit) || resp.ScrollID == "" {
			return nil
		}
		scrollID = resp.ScrollID
		resp = esResponse{}
		if err := c.call(ctx, http.MethodPost, c.base+"/_search/scroll", map[string]any{"scroll": keep, "scroll_id": scrollID}, &resp); err != nil {
			return err
		}
		if resp.ScrollID != "" {
			scrollID = resp.ScrollID
		}
	}
}

// ---- Solr ----

type solrResponse struct {
	Response struct {
		NumFound int64            `json:"numFound"`
		Docs     []map[string]any `json:"docs"`
	} `json:"response"`
	NextCursorMark string `json:"nextCursorMark"`
}

// solrEscape escapes a value for Solr's standard query parser.
func solrEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(`+-&|!(){}[]^"~*?:\/ `, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// solrFilters are the pushed filters as Solr filter queries.
func (c *searchClient) solrFilters() []string {
	var fq []string
	for _, f := range c.q.Filters {
		v := fmt.Sprint(filterValue(f))
		term := solrEscape(v)
		if textType(f.Type) {
			term = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(v) + `"`
		}
		field := solrEscape(f.Field)
		switch f.Op {
		case "=":
			fq = append(fq, field+":"+term)
		case "<>":
			fq = append(fq, "-"+field+":"+term)
		case "<":
			fq = append(fq, field+":[* TO "+term+"}")
		case "<=":
			fq = append(fq, field+":[* TO "+term+"]")
		case ">":
			fq = append(fq, field+":{"+term+" TO *]")
		case ">=":
			fq = append(fq, field+":["+term+" TO *]")
		}
	}
	return fq
}

// uniqueSort is unique_key_sort_suffix with each field's direction ("id"
// is "id asc"), and its fields.
func uniqueSort(s string) (string, []string) {
	var parts, fields []string
	for _, p := range strings.Split(s, ",") {
		f := strings.Fields(p)
		if len(f) == 0 {
			continue
		}
		dir := "asc"
		if len(f) > 1 {
			dir = strings.ToLower(f[1])
		}
		parts = append(parts, f[0]+" "+dir)
		fields = append(fields, f[0])
	}
	return strings.Join(parts, ", "), fields
}

func (c *searchClient) solr(ctx context.Context, out *bytes.Buffer) error {
	lucene, d, err := parseSearch(c.q.Query)
	if err != nil {
		return err
	}
	body := map[string]any{}
	switch {
	case d.has && d.query != nil:
		body["query"] = d.query
	case lucene != "":
		body["query"] = lucene
	default:
		body["query"] = "*:*"
	}
	var filters []any
	switch f := d.filter.(type) {
	case []any:
		filters = append(filters, f...)
	case nil:
	default:
		filters = append(filters, f)
	}
	for _, f := range c.solrFilters() {
		filters = append(filters, f)
	}
	if len(filters) > 0 {
		body["filter"] = filters
	}
	keySort, keys := uniqueSort(c.q.UniqueKeySort)
	fl := []string{}
	for _, f := range c.q.Fields {
		fl = append(fl, f.Name)
	}
	fl = append(append(fl, keys...), "score")
	body["fields"] = fl
	sort := ""
	switch {
	case d.has && d.sort != nil:
		sort = fmt.Sprint(d.sort)
	case c.q.SortScoreDesc:
		sort = "score desc"
	}
	base := c.base
	if !strings.HasSuffix(base, "/solr") {
		base += "/solr"
	}
	u := base + "/" + url.PathEscape(c.q.Index) + "/query"
	id := func(doc map[string]any) string {
		if len(keys) == 0 {
			return ""
		}
		s, _, _ := searchText(doc[keys[0]], "text")
		return s
	}
	emit := func(docs []map[string]any) error {
		for _, doc := range docs {
			if err := c.writeRow(out, searchMetadata(id(doc), c.q.Index, doc["score"], c.q.Query), doc); err != nil {
				return err
			}
		}
		return nil
	}
	if c.q.Limit >= 0 && c.q.Limit <= int64(c.q.PageSize) {
		body["limit"] = c.q.Limit
		if sort != "" {
			body["sort"] = sort
		}
		var resp solrResponse
		if err := c.call(ctx, http.MethodPost, u, body, &resp); err != nil {
			return err
		}
		return emit(resp.Response.Docs)
	}
	// cursorMark paging needs the unique key in the sort.
	if sort == "" && c.q.Query != nil {
		sort = "score desc"
	}
	if sort != "" {
		sort += ", "
	}
	body["sort"] = sort + keySort
	body["limit"] = c.q.PageSize
	mark := "*"
	var n int64
	for {
		body["params"] = map[string]any{"cursorMark": mark}
		var resp solrResponse
		if err := c.call(ctx, http.MethodPost, u, body, &resp); err != nil {
			return err
		}
		docs := resp.Response.Docs
		if c.q.Limit >= 0 && n+int64(len(docs)) > c.q.Limit {
			docs = docs[:c.q.Limit-n]
		}
		if err := emit(docs); err != nil {
			return err
		}
		n += int64(len(docs))
		if len(resp.Response.Docs) == 0 || resp.NextCursorMark == "" || resp.NextCursorMark == mark || (c.q.Limit >= 0 && n >= c.q.Limit) {
			return nil
		}
		mark = resp.NextCursorMark
	}
}
