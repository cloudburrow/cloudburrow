package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/asset/apiv1/assetpb"
	"cloud.google.com/go/bigquery"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/assetinv"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

// queryAssets (#2366): Cloud Asset Inventory's SQL over the inventory,
// run on the instance's BigQuery engine, as Google runs it on BigQuery
// (https://docs.cloud.google.com/asset-inventory/docs/reference/rest/v1/TopLevel/queryAssets
// and https://docs.cloud.google.com/asset-inventory/docs/query-assets,
// read 2026-12-01).
//
// The statement is a GoogleSQL SELECT over Google's tables:
//   - one per asset type, named by the type with "." and "/" as "_"
//     (compute_googleapis_com_Instance), with name, assetType, resource
//     (resource.data expanded into columns, camelCase, as an export's
//     separateTablesPerAssetType has it), ancestors and updateTime;
//   - STANDARD_METADATA, every asset with every field but resource.data;
//   - IAM_POLICY, every asset's allow policy.
//
// The tables the statement names are loaded with the scope's assets, now,
// at readTime, or in readTimeWindow, into a dataset of their own in a
// project of the scope (named _cloudasset_query_..., hidden as BigQuery
// hides a dataset whose name starts with _, and dropped when the query
// ends), and the statement runs there with the names rewritten to it. The
// result is kept under its jobReference, so a later call pages through
// it, and is written to outputConfig's BigQuery table when one is given.
// The query runs to the end before the call answers, so done is always
// true. Google publishes no column list beyond the names its examples
// use (UNVERIFIED, docs re-read 2026-12-01), nor the wording of its
// errors for a statement that is not a SELECT or that BigQuery refuses
// (UNVERIFIED, re-read 2026-12-01): here INVALID_ARGUMENT with
// BigQuery's own message.

const (
	querySuffix          = ":queryAssets"
	queryJobKey          = "cloudasset/queries/"
	queryDatasetPrefix   = "_cloudasset_query_"
	defaultQueryPageSize = 1000
	maxQueryPageSize     = 1000
	// maxQueryPageBytes is the 10 MB a page holds at most.
	maxQueryPageBytes = 10 << 20
	// maxQueryResultBytes bounds what one query keeps: Google's is 10 GB
	// of BigQuery results; an instance keeps far less in its state.
	maxQueryResultBytes = 256 << 20
	// maxReadTimeWindow is readTimeWindow's longest range.
	maxReadTimeWindow = 7 * 24 * time.Hour
	// queryJobRetention is how long a job's results answer its reference.
	queryJobRetention = 24 * time.Hour
)

// queryJob is a query's kept result.
type queryJob struct {
	Parent  string            `json:"parent"`
	Created time.Time         `json:"created"`
	Schema  []map[string]any  `json:"schema"`
	Rows    []json.RawMessage `json:"rows"`
	// Output is the outputConfig the result was written to, if any.
	Output json.RawMessage `json:"output,omitempty"`
}

// queryTableName is an asset type's table: "." and "/" as "_".
func queryTableName(assetType string) string {
	return strings.NewReplacer(".", "_", "/", "_").Replace(assetType)
}

var sqlIdent = regexp.MustCompile("`[^`]*`|'(?:[^'\\\\]|\\\\.)*'|\"(?:[^\"\\\\]|\\\\.)*\"|--[^\n]*|#[^\n]*|/\\*(?:.|\n)*?\\*/|[A-Za-z_][A-Za-z0-9_]*|[^A-Za-z_`'\"#/-]+|.")

// sqlTokens splits a statement into identifiers, quoted strings,
// comments and the rest, so names are rewritten only where they are
// identifiers.
func sqlTokens(s string) []string { return sqlIdent.FindAllString(s, -1) }

// firstKeyword is a statement's first word, past comments.
func firstKeyword(s string) string {
	for _, t := range sqlTokens(s) {
		switch {
		case strings.TrimSpace(t) == "", strings.HasPrefix(t, "--"), strings.HasPrefix(t, "#"), strings.HasPrefix(t, "/*"), t == "(":
			continue
		}
		return strings.ToUpper(t)
	}
	return ""
}

// queryTables are the statement's table names that are the inventory's,
// and the statement with each written as dataset.table of ds.
func queryTables(stmt string, known map[string]bool, project, ds string) (map[string]bool, string) {
	used := map[string]bool{}
	var b strings.Builder
	toks := sqlTokens(stmt)
	for i, t := range toks {
		name := t
		quoted := strings.HasPrefix(t, "`") && strings.HasSuffix(t, "`") && len(t) > 1
		if quoted {
			name = t[1 : len(t)-1]
		}
		prevDot := i > 0 && toks[i-1] == "."
		if known[name] && !prevDot {
			used[name] = true
			b.WriteString("`" + project + "." + ds + "." + name + "`")
			continue
		}
		b.WriteString(t)
	}
	return used, b.String()
}

func newJobReference() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (a iamAnalysis) queryAssets(r *http.Request, parent string) (any, error) {
	if r.Method != http.MethodPost {
		return nil, apierror.NotFound("%s %s is not served", r.Method, r.URL.Path)
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		return nil, apierror.InvalidArgument("read the request: %v", err)
	}
	req := &assetpb.QueryAssetsRequest{}
	if len(strings.TrimSpace(string(b))) > 0 {
		if err := (protojson.UnmarshalOptions{}).Unmarshal(b, req); err != nil {
			return nil, apierror.InvalidArgument("Invalid JSON payload received. %v", err)
		}
	}
	s, err := a.scope(parent)
	if err != nil {
		return nil, err
	}
	if req.GetPageSize() < 0 {
		return nil, apierror.InvalidArgument("page_size must not be negative.")
	}
	size := int(req.GetPageSize())
	if size == 0 {
		size = defaultQueryPageSize
	}
	if size > maxQueryPageSize {
		size = maxQueryPageSize
	}
	if t := req.GetTimeout(); t != nil && t.AsDuration() < 0 {
		return nil, apierror.InvalidArgument("timeout must not be negative.")
	}
	st, err := a.store()
	if err != nil {
		return nil, err
	}
	switch {
	case req.GetJobReference() != "":
		off, err := parsePageToken(req.GetPageToken())
		if err != nil {
			return nil, err
		}
		job, err := loadQueryJob(st, req.GetJobReference())
		if err != nil {
			return nil, err
		}
		if job.Parent != s.canon {
			return nil, apierror.NotFound("Job reference %s was not found under %s.", req.GetJobReference(), parent)
		}
		return queryResponse(req.GetJobReference(), job, off, size), nil
	case strings.TrimSpace(req.GetStatement()) == "":
		return nil, apierror.InvalidArgument("Either statement or job_reference must be set.")
	}
	if req.GetPageToken() != "" {
		return nil, apierror.InvalidArgument("page_token is only valid with a job_reference.")
	}
	if k := firstKeyword(req.GetStatement()); k != "SELECT" && k != "WITH" {
		return nil, apierror.InvalidArgument("The statement must be a SELECT query; %s statements are not supported.", k)
	}
	now := time.Now().UTC()
	var at, start, end time.Time
	switch {
	case req.GetReadTime() != nil:
		at = req.GetReadTime().AsTime()
		if at.After(now.Add(time.Minute)) {
			return nil, apierror.InvalidArgument("read_time %s is in the future.", at.Format(time.RFC3339))
		}
		if at.Before(now.Add(-assetinv.Retention)) {
			return nil, apierror.InvalidArgument("read_time %s is more than 35 days ago.", at.Format(time.RFC3339))
		}
	case req.GetReadTimeWindow() != nil:
		w := req.GetReadTimeWindow()
		if w.GetStartTime() == nil {
			return nil, apierror.InvalidArgument("read_time_window.start_time is required.")
		}
		start, end = w.GetStartTime().AsTime(), now
		if w.GetEndTime() != nil {
			end = w.GetEndTime().AsTime()
		}
		if !start.Before(end) {
			return nil, apierror.InvalidArgument("read_time_window.start_time must be before its end_time.")
		}
		if end.Sub(start) > maxReadTimeWindow {
			return nil, apierror.InvalidArgument("read_time_window spans more than 7 days.")
		}
		if start.Before(now.Add(-assetinv.Retention)) {
			return nil, apierror.InvalidArgument("read_time_window.start_time is more than 35 days ago.")
		}
	}
	var out *assetpb.QueryAssetsOutputConfig_BigQueryDestination
	if oc := req.GetOutputConfig(); oc != nil {
		out = oc.GetBigqueryDestination()
		if out == nil || out.GetDataset() == "" || out.GetTable() == "" {
			return nil, apierror.InvalidArgument("output_config.bigquery_destination needs dataset and table.")
		}
		if out.GetWriteDisposition() == "" {
			out.WriteDisposition = "WRITE_EMPTY"
		}
		switch out.GetWriteDisposition() {
		case "WRITE_EMPTY", "WRITE_TRUNCATE", "WRITE_APPEND":
		default:
			return nil, apierror.InvalidArgument("Invalid write_disposition %q: it must be WRITE_TRUNCATE, WRITE_APPEND or WRITE_EMPTY.", out.GetWriteDisposition())
		}
	}
	// The tables of the products CloudBurrow does not serve.
	for _, unserved := range []string{"ACCESS_POLICY", "OS_INVENTORY"} {
		if used, _ := queryTables(req.GetStatement(), map[string]bool{unserved: true}, "", ""); used[unserved] {
			return nil, checkContent(assetpb.ContentType(assetpb.ContentType_value[unserved]), "organizations/", nil)
		}
	}
	addr := a.out.remoteAddr("bigquery")
	if addr == "" {
		return nil, apierror.FailedPrecondition("queryAssets runs its SQL on the instance's BigQuery, which this instance does not serve: start it with BigQuery among --services.")
	}
	// The tables a statement can name.
	inv := a.out.inventory()
	known := map[string]bool{"STANDARD_METADATA": true, "IAM_POLICY": true}
	for _, t := range append(append([]string{}, inv.reg.Types()...), assetinv.GoogleTypes...) {
		known[queryTableName(t)] = true
	}
	project := a.queryProject(s)
	if project == "" {
		return nil, apierror.FailedPrecondition("The scope %s holds no ACTIVE project to run the query in.", parent)
	}
	jobRef := newJobReference()
	ds := queryDatasetPrefix + jobRef[:16]
	used, stmt := queryTables(req.GetStatement(), known, project, ds)
	assets, err := a.queryAssetsAt(r.Context(), s, at, start, end)
	if err != nil {
		return nil, err
	}
	// The query tables are the export's: a type Google keeps out of the
	// export is in none of them.
	kept := assets[:0]
	for _, x := range assets {
		if assetinv.Exported(x.GetAssetType()) {
			kept = append(kept, x)
		}
	}
	assets = kept
	ctx := r.Context()
	c, err := a.out.bigqueryClient(ctx, addr, project)
	if err != nil {
		return nil, apierror.FailedPrecondition("reach the instance's BigQuery: %v", err)
	}
	defer c.Close()
	if err := c.Dataset(ds).Create(ctx, &bigquery.DatasetMetadata{Location: "US"}); err != nil {
		return nil, apierror.Internal(err, "create the query's dataset")
	}
	defer func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_ = c.Dataset(ds).DeleteWithContents(dctx)
	}()
	names := make([]string, 0, len(used))
	for n := range used {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		schema, rows := queryTable(n, assets)
		t := c.Dataset(ds).Table(n)
		if err := t.Create(ctx, &bigquery.TableMetadata{Schema: schema}); err != nil {
			return nil, apierror.Internal(err, "create the query's table %s", n)
		}
		for i := 0; i < len(rows); i += 500 {
			if err := t.Inserter().Put(ctx, rows[i:min(i+500, len(rows))]); err != nil {
				return nil, apierror.Internal(err, "load the query's table %s", n)
			}
		}
	}
	schema, rows, err := runBigQuery(ctx, addr, project, stmt)
	if err != nil {
		return nil, err
	}
	job := &queryJob{Parent: s.canon, Created: now, Schema: schema, Rows: rows}
	if out != nil {
		if err := a.writeQueryOutput(ctx, addr, out, schema, rows); err != nil {
			return nil, err
		}
		ob, _ := protojson.Marshal(req.GetOutputConfig())
		job.Output = ob
	}
	if err := putQueryJob(st, jobRef, job); err != nil {
		return nil, err
	}
	return queryResponse(jobRef, job, 0, size), nil
}

// queryProject is the project a query of the scope runs in: the scope's
// first, by ID.
func (a iamAnalysis) queryProject(s assetScope) string {
	if len(s.projects) > 0 {
		return s.projects[0]
	}
	return ""
}

// queryAssetsAt are the scope's assets now, at a past time, or in a
// window: each asset's latest version that existed in it.
func (a iamAnalysis) queryAssetsAt(ctx context.Context, s assetScope, at, start, end time.Time) ([]*assetpb.Asset, error) {
	if start.IsZero() {
		return a.assetsAt(ctx, s, nil, at)
	}
	if _, err := a.snapshot(ctx, s, nil); err != nil {
		return nil, err
	}
	hist, err := a.history()
	if err != nil {
		return nil, err
	}
	names, err := hist.Names()
	if err != nil {
		return nil, apierror.Internal(err, "read the asset history")
	}
	var out []*assetpb.Asset
	for _, n := range names {
		vs, err := hist.Versions(n)
		if err != nil {
			continue
		}
		var last *assetinv.Version
		for i := range vs {
			v := vs[i]
			if v.Start.After(end) || (!v.Open() && v.End.Before(start)) || v.Deleted {
				continue
			}
			last = &vs[i]
		}
		if last == nil {
			continue
		}
		x, err := last.Decode()
		if err != nil || !inScope(x.GetAncestors(), s) {
			continue
		}
		out = append(out, x)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetName() < out[j].GetName() })
	return out, nil
}

// queryTable is one of the statement's tables, loaded with assets.
func queryTable(name string, assets []*assetpb.Asset) (bigquery.Schema, []bigquery.ValueSaver) {
	switch name {
	case "STANDARD_METADATA":
		return standardMetadataRows(assets, false)
	case "IAM_POLICY":
		return standardMetadataRows(assets, true)
	}
	var recs []*assetpb.Asset
	for _, x := range assets {
		if queryTableName(x.GetAssetType()) == name {
			recs = append(recs, x)
		}
	}
	return expandedResourceRows(recs)
}

func iamPolicySchema() *bigquery.FieldSchema {
	return bqRecord("iamPolicy", false, bigquery.Schema{bqInteger("version"), {Name: "etag", Type: bigquery.StringFieldType},
		bqRecord("bindings", true, bigquery.Schema{{Name: "role", Type: bigquery.StringFieldType}, bqRepeatedString("members"),
			bqRecord("condition", false, bqStrings("title", "description", "expression"))}),
		bqRecord("auditConfigs", true, bigquery.Schema{{Name: "service", Type: bigquery.StringFieldType},
			bqRecord("auditLogConfigs", true, bigquery.Schema{{Name: "logType", Type: bigquery.StringFieldType}, bqRepeatedString("exemptedMembers")})}),
	})
}

// standardMetadataRows are STANDARD_METADATA's rows (every asset, every
// field but resource.data) or IAM_POLICY's (each asset with a policy).
func standardMetadataRows(assets []*assetpb.Asset, policiesOnly bool) (bigquery.Schema, []bigquery.ValueSaver) {
	resource := bigquery.Schema{}
	for _, n := range []string{"version", "discoveryDocumentUri", "discoveryName", "resourceUrl", "parent", "location"} {
		resource = append(resource, &bigquery.FieldSchema{Name: n, Type: bigquery.StringFieldType})
	}
	schema := bigquery.Schema{{Name: "name", Type: bigquery.StringFieldType}, {Name: "assetType", Type: bigquery.StringFieldType}}
	if !policiesOnly {
		schema = append(schema, bqRecord("resource", false, resource))
	}
	schema = append(schema, iamPolicySchema(), bqRepeatedString("ancestors"), bqTimestamp("updateTime"))
	var rows []bigquery.ValueSaver
	for _, x := range assets {
		p := x.GetIamPolicy()
		if policiesOnly && p == nil {
			continue
		}
		row := bqRow{"name": x.GetName(), "assetType": x.GetAssetType(), "ancestors": strList(x.GetAncestors())}
		if !policiesOnly {
			r := x.GetResource()
			row["resource"] = map[string]bigquery.Value{"version": r.GetVersion(), "discoveryDocumentUri": r.GetDiscoveryDocumentUri(),
				"discoveryName": r.GetDiscoveryName(), "resourceUrl": r.GetResourceUrl(), "parent": r.GetParent(), "location": r.GetLocation()}
		}
		if p != nil {
			var bindings []bigquery.Value
			for _, b := range p.GetBindings() {
				bm := map[string]bigquery.Value{"role": b.GetRole(), "members": strList(b.GetMembers())}
				if c := b.GetCondition(); c != nil {
					bm["condition"] = map[string]bigquery.Value{"title": c.GetTitle(), "description": c.GetDescription(), "expression": c.GetExpression()}
				}
				bindings = append(bindings, bm)
			}
			var audits []bigquery.Value
			for _, ac := range p.GetAuditConfigs() {
				var logs []bigquery.Value
				for _, l := range ac.GetAuditLogConfigs() {
					logs = append(logs, map[string]bigquery.Value{"logType": l.GetLogType().String(), "exemptedMembers": strList(l.GetExemptedMembers())})
				}
				audits = append(audits, map[string]bigquery.Value{"service": ac.GetService(), "auditLogConfigs": logs})
			}
			row["iamPolicy"] = map[string]bigquery.Value{"version": int64(p.GetVersion()), "etag": string(p.GetEtag()),
				"bindings": bindings, "auditConfigs": audits}
		}
		if x.GetUpdateTime() != nil {
			row["updateTime"] = x.GetUpdateTime().AsTime()
		}
		rows = append(rows, row)
	}
	return schema, rows
}

// runBigQuery runs stmt in project and reads every row, in BigQuery's
// REST form ({"f":[{"v":...}]}), with the schema as Cloud Asset's
// TableFieldSchema (field, type, mode, fields).
func runBigQuery(ctx context.Context, addr, project, stmt string) ([]map[string]any, []json.RawMessage, error) {
	type queryResp struct {
		JobReference struct {
			JobID    string `json:"jobId"`
			Location string `json:"location"`
		} `json:"jobReference"`
		JobComplete bool              `json:"jobComplete"`
		Schema      json.RawMessage   `json:"schema"`
		Rows        []json.RawMessage `json:"rows"`
		PageToken   string            `json:"pageToken"`
	}
	var resp queryResp
	body := map[string]any{"query": stmt, "useLegacySql": false, "timeoutMs": 120000, "maxResults": 10000}
	if err := bigqueryQueryREST(ctx, addr, http.MethodPost, "projects/"+url.PathEscape(project)+"/queries", body, &resp); err != nil {
		return nil, nil, err
	}
	rows := resp.Rows
	size := 0
	for _, r := range rows {
		size += len(r)
	}
	jobPath := "projects/" + url.PathEscape(project) + "/queries/" + url.PathEscape(resp.JobReference.JobID)
	for i := 0; (!resp.JobComplete || resp.PageToken != "") && i < 100000; i++ {
		q := url.Values{"timeoutMs": {"120000"}, "maxResults": {"10000"}}
		if resp.JobReference.Location != "" {
			q.Set("location", resp.JobReference.Location)
		}
		if resp.PageToken != "" {
			q.Set("pageToken", resp.PageToken)
		}
		complete := resp.JobComplete
		var next queryResp
		if err := bigqueryQueryREST(ctx, addr, http.MethodGet, jobPath+"?"+q.Encode(), nil, &next); err != nil {
			return nil, nil, err
		}
		next.JobReference = resp.JobReference
		if complete || next.JobComplete {
			rows = append(rows, next.Rows...)
			for _, r := range next.Rows {
				size += len(r)
			}
		}
		if size > maxQueryResultBytes {
			return nil, nil, apierror.InvalidArgument("The query's results are larger than the %d MB an instance keeps for a query.", maxQueryResultBytes>>20)
		}
		if len(next.Schema) > 0 {
			resp.Schema = next.Schema
		}
		resp.JobComplete, resp.PageToken = next.JobComplete, next.PageToken
	}
	var sch struct {
		Fields []bqRESTField `json:"fields"`
	}
	_ = json.Unmarshal(resp.Schema, &sch)
	return assetSchema(sch.Fields), rows, nil
}

// bqRESTField is BigQuery's TableFieldSchema.
type bqRESTField struct {
	Name   string        `json:"name"`
	Type   string        `json:"type"`
	Mode   string        `json:"mode"`
	Fields []bqRESTField `json:"fields"`
}

// assetSchema is BigQuery's schema as Cloud Asset's TableFieldSchema.
func assetSchema(fs []bqRESTField) []map[string]any {
	out := []map[string]any{}
	for _, f := range fs {
		typ := strings.ToUpper(f.Type)
		switch typ {
		case "STRUCT":
			typ = "RECORD"
		case "INT64":
			typ = "INTEGER"
		case "FLOAT64":
			typ = "FLOAT"
		case "BOOL":
			typ = "BOOLEAN"
		}
		mode := f.Mode
		if mode == "" {
			mode = "NULLABLE"
		}
		m := map[string]any{"field": f.Name, "type": typ, "mode": mode}
		if len(f.Fields) > 0 {
			m["fields"] = assetSchema(f.Fields)
		}
		out = append(out, m)
	}
	return out
}

// bigqueryQueryREST is bigqueryREST with BigQuery's own error message.
func bigqueryQueryREST(ctx context.Context, addr, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+addr+"/bigquery/v2/"+path, rd)
	if err != nil {
		return apierror.Internal(err, "query BigQuery")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return assetUnavailable("reach the instance's BigQuery: %v", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxQueryResultBytes))
	if err != nil {
		return apierror.Internal(err, "read BigQuery's answer")
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		msg := e.Error.Message
		if msg == "" {
			msg = strings.TrimSpace(string(b))
		}
		return apierror.InvalidArgument("The query failed: %s", msg)
	}
	return json.Unmarshal(b, out)
}

// queryResponse is a page of a kept result.
func queryResponse(ref string, job *queryJob, off, size int) map[string]any {
	resp := map[string]any{"jobReference": ref, "done": true}
	if len(job.Output) > 0 {
		var oc any
		_ = json.Unmarshal(job.Output, &oc)
		resp["outputConfig"] = oc
		return resp
	}
	if off > len(job.Rows) {
		off = len(job.Rows)
	}
	end, bytes := off, 0
	for end < len(job.Rows) && end-off < size {
		if bytes+len(job.Rows[end]) > maxQueryPageBytes && end > off {
			break
		}
		bytes += len(job.Rows[end])
		end++
	}
	rows := job.Rows[off:end]
	if rows == nil {
		rows = []json.RawMessage{}
	}
	result := map[string]any{"rows": rows, "schema": map[string]any{"fields": job.Schema},
		"totalRows": strconv.Itoa(len(job.Rows))}
	if end < len(job.Rows) {
		result["nextPageToken"] = pageTokenAt(end)
	}
	resp["queryResult"] = result
	return resp
}

func putQueryJob(st store.Store, ref string, job *queryJob) error {
	b, err := json.Marshal(job)
	if err != nil {
		return apierror.Internal(err, "encode the query's result")
	}
	// Results past their retention are dropped as new ones are kept.
	if keys, err := st.List(queryJobKey); err == nil {
		for _, k := range keys {
			old, err := st.Get(k)
			if err != nil {
				continue
			}
			var j struct {
				Created time.Time `json:"created"`
			}
			if json.Unmarshal(old, &j) == nil && time.Since(j.Created) > queryJobRetention {
				_ = st.Delete(k)
			}
		}
	}
	if err := st.Put(queryJobKey+ref, b); err != nil {
		return apierror.Internal(err, "keep the query's result")
	}
	return nil
}

func loadQueryJob(st store.Store, ref string) (*queryJob, error) {
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(ref) {
		return nil, apierror.InvalidArgument("Invalid job_reference %q.", ref)
	}
	b, err := st.Get(queryJobKey + ref)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, apierror.NotFound("Job reference %s was not found.", ref)
		}
		return nil, apierror.Internal(err, "read the query's result")
	}
	var job queryJob
	if err := json.Unmarshal(b, &job); err != nil {
		return nil, apierror.Internal(err, "decode the query's result")
	}
	if time.Since(job.Created) > queryJobRetention {
		return nil, apierror.NotFound("Job reference %s was not found.", ref)
	}
	return &job, nil
}

// writeQueryOutput writes a result to outputConfig's table, by its
// writeDisposition: WRITE_EMPTY refuses a table that holds rows,
// WRITE_TRUNCATE replaces it, WRITE_APPEND adds to it.
func (a iamAnalysis) writeQueryOutput(ctx context.Context, addr string, out *assetpb.QueryAssetsOutputConfig_BigQueryDestination,
	schema []map[string]any, rows []json.RawMessage) error {
	project, dataset, ok := strings.Cut(strings.TrimPrefix(out.GetDataset(), "projects/"), "/datasets/")
	if !ok || project == "" || dataset == "" || strings.Contains(dataset, "/") {
		return apierror.InvalidArgument("Invalid dataset %q: it must be projects/{projectId}/datasets/{datasetId}.", out.GetDataset())
	}
	table := out.GetTable()
	if i := strings.LastIndex(table, "/tables/"); i >= 0 {
		table = table[i+len("/tables/"):]
	}
	c, err := a.out.bigqueryClient(ctx, addr, project)
	if err != nil {
		return apierror.FailedPrecondition("reach the instance's BigQuery: %v", err)
	}
	defer c.Close()
	if _, err := c.Dataset(dataset).Metadata(ctx); err != nil {
		return apierror.InvalidArgument("The BigQuery dataset %s does not exist.", out.GetDataset())
	}
	bs := bqSchemaOf(schema)
	t := c.Dataset(dataset).Table(table)
	md, err := t.Metadata(ctx)
	switch {
	case err != nil:
		if err := t.Create(ctx, &bigquery.TableMetadata{Schema: bs}); err != nil {
			return apierror.Internal(err, "create %s", table)
		}
	case out.GetWriteDisposition() == "WRITE_TRUNCATE":
		if err := t.Delete(ctx); err != nil {
			return apierror.Internal(err, "replace %s", table)
		}
		if err := t.Create(ctx, &bigquery.TableMetadata{Schema: bs}); err != nil {
			return apierror.Internal(err, "replace %s", table)
		}
	case out.GetWriteDisposition() == "WRITE_EMPTY":
		if md.NumRows > 0 || tableHasRows(ctx, c, t) {
			return apierror.FailedPrecondition("The table %s already holds rows, and write_disposition is WRITE_EMPTY.", table)
		}
	}
	vals := make([]bigquery.ValueSaver, 0, len(rows))
	for _, r := range rows {
		var fv map[string]any
		if json.Unmarshal(r, &fv) != nil {
			continue
		}
		vals = append(vals, bqRow(fvRecord(fv, bs)))
	}
	for i := 0; i < len(vals); i += 500 {
		if err := t.Inserter().Put(ctx, vals[i:min(i+500, len(vals))]); err != nil {
			return apierror.Internal(err, "write %s", table)
		}
	}
	return nil
}

func tableHasRows(ctx context.Context, c *bigquery.Client, t *bigquery.Table) bool {
	it := t.Read(ctx)
	var row []bigquery.Value
	return it.Next(&row) == nil
}

// bqSchemaOf is Cloud Asset's TableFieldSchema as a BigQuery schema.
func bqSchemaOf(fs []map[string]any) bigquery.Schema {
	var out bigquery.Schema
	for _, f := range fs {
		s := &bigquery.FieldSchema{Name: astr(f["field"]), Type: bigquery.FieldType(astr(f["type"])), Repeated: f["mode"] == "REPEATED"}
		switch sub := f["fields"].(type) {
		case []map[string]any:
			s.Schema = bqSchemaOf(sub)
		case []any:
			var ms []map[string]any
			for _, x := range sub {
				if m, ok := x.(map[string]any); ok {
					ms = append(ms, m)
				}
			}
			s.Schema = bqSchemaOf(ms)
		}
		out = append(out, s)
	}
	return out
}

// fvRecord is a {"f":[{"v":...}]} row as values of schema.
func fvRecord(row map[string]any, schema bigquery.Schema) map[string]bigquery.Value {
	out := map[string]bigquery.Value{}
	cells, _ := row["f"].([]any)
	for i, f := range schema {
		if i >= len(cells) {
			break
		}
		cell, _ := cells[i].(map[string]any)
		v := cell["v"]
		if v == nil {
			continue
		}
		if f.Repeated {
			list, _ := v.([]any)
			vals := make([]bigquery.Value, 0, len(list))
			for _, e := range list {
				em, _ := e.(map[string]any)
				vals = append(vals, fvValue(em["v"], f))
			}
			out[f.Name] = vals
			continue
		}
		out[f.Name] = fvValue(v, f)
	}
	return out
}

func fvValue(v any, f *bigquery.FieldSchema) bigquery.Value {
	switch f.Type {
	case bigquery.RecordFieldType:
		m, _ := v.(map[string]any)
		return fvRecord(m, f.Schema)
	case bigquery.IntegerFieldType:
		n, _ := strconv.ParseInt(fmt.Sprint(v), 10, 64)
		return n
	case bigquery.FloatFieldType:
		x, _ := strconv.ParseFloat(fmt.Sprint(v), 64)
		return x
	case bigquery.BooleanFieldType:
		return fmt.Sprint(v) == "true"
	case bigquery.TimestampFieldType:
		if x, err := strconv.ParseFloat(fmt.Sprint(v), 64); err == nil {
			return time.Unix(0, int64(x*1e9)).UTC()
		}
	}
	return fmt.Sprint(v)
}
