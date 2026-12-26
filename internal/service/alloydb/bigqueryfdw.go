package alloydb

// bigquery_fdw's queries (#2317). Google's bigquery_fdw reads "data
// residing in BigQuery in real time" (configure-access-real-time-data,
// read 2026-12-01); CloudBurrow's (components' alloydbgoogle/
// bigquery_fdw.c) sends each scan's GoogleSQL to this gateway, which runs
// it on the instance's own BigQuery (never Google's) through its REST API
// (jobs.query, then jobs.getQueryResults for the rest of the rows) and
// answers the rows in PostgreSQL's COPY text format, each value written as
// the foreign table's column's type reads it: BigQuery's mapping
// (TIMESTAMP as a timestamptz, BYTES as bytea's hex, ARRAY as a vector or
// an array).

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// BigQueryFDWQuery is a scan's request: the project its job runs in, the
// query, and its result's columns' PostgreSQL types, in order (a type name
// as format_type gives it, "vector" for a vector). The server scanning, as
// whose cluster's service account BigQuery is called, is in the request's
// path (mlServerOf): the extension is part of the servers' image, whose tag
// a field here would change (#3432).
type BigQueryFDWQuery struct {
	Project string   `json:"project"`
	Query   string   `json:"query"`
	Types   []string `json:"types"`
}

type bqField struct {
	Name   string    `json:"name"`
	Type   string    `json:"type"`
	Mode   string    `json:"mode"`
	Fields []bqField `json:"fields"`
}

type bqQueryResponse struct {
	JobComplete bool `json:"jobComplete"`
	JobRef      struct {
		ProjectID string `json:"projectId"`
		JobID     string `json:"jobId"`
		Location  string `json:"location"`
	} `json:"jobReference"`
	Schema struct {
		Fields []bqField `json:"fields"`
	} `json:"schema"`
	Rows      []map[string]any `json:"rows"`
	PageToken string           `json:"pageToken"`
}

// noFDWServer is the answer to a scan whose request names no server of this
// instance.
const noFDWServer = "bigquery_fdw: this request does not name the AlloyDB server it comes from, " +
	"so there is no service account to query BigQuery as: a server started by an earlier CloudBurrow release " +
	"names itself once `cloudburrow up` has started it again"

// bigQueryFDW serves POST {prefix}/servers/{server}/bigquery. A request
// that names no server of this instance, at {prefix}/bigquery or with
// another name, is refused and nothing is sent (#3432): BigQuery answers no
// call without a credential, and any the gateway could choose, another
// cluster's agent's or the instance's owner's, would let the scan read what
// its own cluster's account may not. Only a server an earlier release
// started, before `up` starts it again with its new gateway URL, asks so.
func (g *mlGateway) bigQueryFDW(s *Server, w http.ResponseWriter, r *http.Request) {
	server := mlServerOf(r.Context())
	if !s.knownServer(server) {
		http.Error(w, noFDWServer, http.StatusForbidden)
		return
	}
	var q BigQueryFDWQuery
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&q); err != nil || q.Project == "" || q.Query == "" {
		http.Error(w, "malformed bigquery_fdw query", http.StatusBadRequest)
		return
	}
	g.mu.Lock()
	base, b := "", g.backends
	if g.backends.BigQuery != nil {
		base = strings.TrimRight(g.backends.BigQuery(), "/")
	}
	g.mu.Unlock()
	if base == "" {
		http.Error(w, "BigQuery is not served by this instance", http.StatusServiceUnavailable)
		return
	}
	var out bytes.Buffer
	if err := g.runBigQuery(r.Context(), base, b.agentAuth(server), q, &out); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write(out.Bytes())
}

// runBigQuery runs q on BigQuery at base, as auth, and writes its rows to
// out.
func (g *mlGateway) runBigQuery(ctx context.Context, base, auth string, q BigQueryFDWQuery, out *bytes.Buffer) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	body, _ := json.Marshal(map[string]any{"query": q.Query, "useLegacySql": false, "timeoutMs": 60000, "maxResults": 10000})
	var resp bqQueryResponse
	if err := g.bigQueryCall(ctx, auth, http.MethodPost, base+"/bigquery/v2/projects/"+url.PathEscape(q.Project)+"/queries", body, &resp); err != nil {
		return err
	}
	for {
		if resp.JobComplete {
			for _, row := range resp.Rows {
				if err := writeBigQueryRow(out, resp.Schema.Fields, row, q.Types); err != nil {
					return err
				}
			}
			if resp.PageToken == "" {
				return nil
			}
		}
		v := url.Values{"timeoutMs": {"60000"}, "maxResults": {"10000"}}
		if resp.PageToken != "" {
			v.Set("pageToken", resp.PageToken)
		}
		if resp.JobRef.Location != "" {
			v.Set("location", resp.JobRef.Location)
		}
		project, job := resp.JobRef.ProjectID, resp.JobRef.JobID
		if job == "" {
			return fmt.Errorf("BigQuery answered no job for the query")
		}
		fields := resp.Schema.Fields
		resp = bqQueryResponse{}
		if err := g.bigQueryCall(ctx, auth, http.MethodGet, base+"/bigquery/v2/projects/"+url.PathEscape(project)+"/queries/"+url.PathEscape(job)+"?"+v.Encode(), nil, &resp); err != nil {
			return err
		}
		if len(resp.Schema.Fields) == 0 {
			resp.Schema.Fields = fields
		}
		resp.JobRef.ProjectID, resp.JobRef.JobID = project, job
	}
}

// bigQueryCall calls BigQuery's REST API and decodes its answer into v,
// or answers its error's message.
func (g *mlGateway) bigQueryCall(ctx context.Context, auth, method, u string, body []byte, v any) error {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return fmt.Errorf("BigQuery: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<30))
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil && e.Error.Message != "" {
			return fmt.Errorf("%s", e.Error.Message)
		}
		return fmt.Errorf("BigQuery: %s", resp.Status)
	}
	return json.Unmarshal(b, v)
}

// writeBigQueryRow writes one row of BigQuery's REST form ({"f": [{"v":
// ...}]}) as a COPY text line.
func writeBigQueryRow(out *bytes.Buffer, fields []bqField, row map[string]any, types []string) error {
	cells, _ := row["f"].([]any)
	for i, f := range fields {
		if i > 0 {
			out.WriteByte('\t')
		}
		var v any
		if i < len(cells) {
			if c, ok := cells[i].(map[string]any); ok {
				v = c["v"]
			}
		}
		typ := ""
		if i < len(types) {
			typ = types[i]
		}
		s, null, err := bigQueryText(f, v, typ)
		if err != nil {
			return fmt.Errorf("column %s: %v", f.Name, err)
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

// copyEscape writes s escaped as COPY's text format escapes a value.
func copyEscape(out *bytes.Buffer, s string) {
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\\':
			out.WriteString(`\\`)
		case '\t':
			out.WriteString(`\t`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		default:
			out.WriteByte(c)
		}
	}
}

// bigQueryText is BigQuery value v of field f as PostgreSQL's type typ
// reads it.
func bigQueryText(f bqField, v any, typ string) (string, bool, error) {
	if v == nil {
		return "", true, nil
	}
	if f.Mode == "REPEATED" {
		items, _ := v.([]any)
		elem := f
		elem.Mode = ""
		var parts []string
		for _, it := range items {
			var iv any
			if m, ok := it.(map[string]any); ok {
				iv = m["v"]
			}
			s, null, err := bigQueryText(elem, iv, "")
			if err != nil {
				return "", false, err
			}
			if null {
				parts = append(parts, "NULL")
				continue
			}
			parts = append(parts, s)
		}
		if strings.HasPrefix(typ, "vector") || strings.HasPrefix(typ, "halfvec") {
			// ARRAY<FLOAT64> as VECTOR(N) (bigquery_fdw.enable_vector_downcasting).
			return "[" + strings.Join(parts, ",") + "]", false, nil
		}
		for i, p := range parts {
			if p != "NULL" && (elem.Type == "STRING" || elem.Type == "BYTES" || elem.Type == "JSON" || strings.ContainsAny(p, `{},"\ `) || p == "") {
				parts[i] = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(p) + `"`
			}
		}
		return "{" + strings.Join(parts, ",") + "}", false, nil
	}
	if f.Type == "RECORD" || f.Type == "STRUCT" {
		obj, err := bigQueryJSON(f, v)
		if err != nil {
			return "", false, err
		}
		b, _ := json.Marshal(obj)
		return string(b), false, nil
	}
	s, ok := v.(string)
	if !ok {
		b, _ := json.Marshal(v)
		s = string(b)
	}
	switch f.Type {
	case "TIMESTAMP":
		return bigQueryTimestamp(s)
	case "BYTES":
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return "", false, err
		}
		return `\x` + hex.EncodeToString(b), false, nil
	case "BOOLEAN", "BOOL":
		return strings.ToLower(s), false, nil
	}
	return s, false, nil
}

// bigQueryTimestamp is a TIMESTAMP's REST form, seconds since the epoch
// with a fraction, as a timestamptz in UTC.
func bigQueryTimestamp(s string) (string, bool, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().Format("2006-01-02 15:04:05.999999") + "+00", false, nil
	}
	sec, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return "", false, fmt.Errorf("timestamp %q: %v", s, err)
	}
	whole, frac := math.Modf(sec)
	t := time.Unix(int64(whole), int64(math.Round(frac*1e6))*1000).UTC()
	return t.Format("2006-01-02 15:04:05.999999") + "+00", false, nil
}

// bigQueryJSON is a RECORD's value as a JSON object of its fields.
func bigQueryJSON(f bqField, v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	if f.Mode == "REPEATED" {
		items, _ := v.([]any)
		elem := f
		elem.Mode = ""
		out := []any{}
		for _, it := range items {
			var iv any
			if m, ok := it.(map[string]any); ok {
				iv = m["v"]
			}
			x, err := bigQueryJSON(elem, iv)
			if err != nil {
				return nil, err
			}
			out = append(out, x)
		}
		return out, nil
	}
	if f.Type == "RECORD" || f.Type == "STRUCT" {
		m, _ := v.(map[string]any)
		cells, _ := m["f"].([]any)
		obj := map[string]any{}
		for i, sub := range f.Fields {
			var cv any
			if i < len(cells) {
				if c, ok := cells[i].(map[string]any); ok {
					cv = c["v"]
				}
			}
			x, err := bigQueryJSON(sub, cv)
			if err != nil {
				return nil, err
			}
			obj[sub.Name] = x
		}
		return obj, nil
	}
	s, null, err := bigQueryText(f, v, "")
	if err != nil || null {
		return nil, err
	}
	switch f.Type {
	case "INTEGER", "INT64", "FLOAT", "FLOAT64", "NUMERIC", "BIGNUMERIC":
		return json.Number(s), nil
	case "BOOLEAN", "BOOL":
		return s == "true", nil
	case "JSON":
		return json.RawMessage(s), nil
	}
	return s, nil
}
