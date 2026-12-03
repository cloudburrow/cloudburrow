package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/asset/apiv1/assetpb"
	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/assetinv"
)

// exportAssets (#2361): the scope's assets at readTime, of the content
// type and asset types asked, to the instance's Cloud Storage (one
// newline-delimited JSON Asset a line, at uri, or at
// {uriPrefix}/{assetType}/0 for each type) or its BigQuery (the
// documented columns, snake_case; a table per asset type with
// separateTablesPerAssetType, whose RESOURCE tables are camelCase and
// expand resource.data into records), as a long-running operation named
// {parent}/operations/ExportAssets/{CONTENT_TYPE}/{id}. The references
// read 2026-12-01: https://docs.cloud.google.com/asset-inventory/docs/reference/rest/v1/TopLevel/exportAssets,
// https://docs.cloud.google.com/asset-inventory/docs/exporting-to-bigquery.

// bqTableName is a BigQuery table ID.
var bqTableName = regexp.MustCompile(`^[\p{L}\p{M}\p{N}\p{Pc}\p{Pd} ]+$`)

// assetTypeTable is a type's table: every non-alphanumeric character is _.
func assetTypeTable(table, assetType string) string {
	var b strings.Builder
	for _, r := range assetType {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return table + "_" + b.String()
}

type exportJob struct {
	a        iamAnalysis
	req      *assetpb.ExportAssetsRequest
	scope    assetScope
	want     *assetinv.TypeFilter
	rels     map[string]bool
	readTime time.Time
	now      time.Time
	// gcs is bucket and object (or prefix) for Cloud Storage.
	bucket, object string
	prefix         bool
	bq             *analysisBigQuery
	table          string
}

func (a iamAnalysis) exportAssets(r *http.Request, parent string) (any, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return nil, apierror.InvalidArgument("The request body could not be read: %v", err)
	}
	req := &assetpb.ExportAssetsRequest{}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := protojson.Unmarshal(body, req); err != nil {
			return nil, apierror.InvalidArgument("Invalid JSON payload received. %v", err)
		}
	}
	s, err := a.scope(parent)
	if err != nil {
		return nil, err
	}
	req.Parent = s.canon
	j := &exportJob{a: a, req: req, scope: s, now: time.Now().UTC()}
	if j.want, err = assetinv.ParseTypes(req.GetAssetTypes(), a.out.inventory().reg.Types()); err != nil {
		return nil, apierror.InvalidArgument("%v", err)
	}
	if err := checkContent(req.GetContentType(), s.canon, req.GetRelationshipTypes()); err != nil {
		return nil, err
	}
	if j.rels, err = checkRelationships(req.GetContentType(), req.GetRelationshipTypes(), req.GetAssetTypes(), j.want); err != nil {
		return nil, err
	}
	if t := req.GetReadTime(); t != nil {
		if j.readTime, err = parseReadTime(t.AsTime().UTC().Format(time.RFC3339Nano), j.now); err != nil {
			return nil, err
		}
	}
	oc := req.GetOutputConfig()
	switch {
	case oc.GetGcsDestination() != nil:
		if err := j.checkGCS(r.Context(), oc.GetGcsDestination()); err != nil {
			return nil, err
		}
	case oc.GetBigqueryDestination() != nil:
		if err := j.checkBigQuery(r.Context(), oc.GetBigqueryDestination()); err != nil {
			return nil, err
		}
	default:
		return nil, apierror.InvalidArgument("output_config is required: set output_config.gcs_destination or output_config.bigquery_destination.")
	}
	st, err := a.store()
	if err != nil {
		return nil, err
	}
	n, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	ct := req.GetContentType().String()
	name := s.canon + exportOpMarker + ct + "/" + n.String()
	meta, _ := anypb.New(req)
	op := &longrunningpb.Operation{Name: name, Metadata: meta}
	if err := putOp(st, op); err != nil {
		return nil, err
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		done := proto.Clone(op).(*longrunningpb.Operation)
		done.Done = true
		resp, err := j.run(ctx)
		if err != nil {
			done.Result = &longrunningpb.Operation_Error{Error: status.Convert(apierror.Wrap(err)).Proto()}
		} else {
			r, _ := anypb.New(resp)
			done.Result = &longrunningpb.Operation_Response{Response: r}
		}
		_ = putOp(st, done)
	}()
	return op, nil
}

// checkGCS checks a Cloud Storage destination before the export starts:
// a uri overwrites its object; a uriPrefix whose objects exist is refused.
func (j *exportJob) checkGCS(ctx context.Context, g *assetpb.GcsDestination) error {
	u := g.GetUri()
	if u == "" {
		u, j.prefix = g.GetUriPrefix(), true
	}
	bucket, object, ok := strings.Cut(strings.TrimPrefix(u, "gs://"), "/")
	if !strings.HasPrefix(u, "gs://") || !ok || bucket == "" || object == "" {
		field := "uri"
		if j.prefix {
			field = "uri_prefix"
		}
		return apierror.InvalidArgument("Invalid output_config.gcs_destination.%s %q: it must be a Cloud Storage URI such as gs://bucket_name/object_name.", field, u)
	}
	if j.a.out == nil || j.a.out.storage == nil || j.a.out.storage() == "" {
		return apierror.InvalidArgument("Cloud Storage is not served on this instance, so gs://%s cannot be written.", bucket)
	}
	j.bucket, j.object = bucket, strings.TrimSuffix(object, "/")
	var b struct {
		RetentionPolicy any `json:"retentionPolicy"`
	}
	if !assetGetJSON(ctx, j.a.out.storage()+"/storage/v1/b/"+url.PathEscape(bucket), &b) {
		return apierror.InvalidArgument("The bucket gs://%s does not exist.", bucket)
	}
	if b.RetentionPolicy != nil {
		return apierror.InvalidArgument("The bucket gs://%s has a retention policy; Cloud Asset Inventory does not export to it.", bucket)
	}
	if j.prefix {
		var page struct {
			Items []struct{ Name string } `json:"items"`
		}
		if assetGetJSON(ctx, j.a.out.storage()+"/storage/v1/b/"+url.PathEscape(bucket)+"/o?maxResults=1&prefix="+url.QueryEscape(j.object+"/"), &page) && len(page.Items) > 0 {
			return apierror.InvalidArgument("Objects already exist under %s; uri_prefix must name a new prefix.", u)
		}
	}
	return nil
}

func (j *exportJob) checkBigQuery(ctx context.Context, bd *assetpb.BigQueryDestination) error {
	f := strings.Split(bd.GetDataset(), "/")
	if len(f) != 4 || f[0] != "projects" || f[2] != "datasets" || f[1] == "" || f[3] == "" {
		return apierror.InvalidArgument("Invalid output_config.bigquery_destination.dataset %q: it must be projects/projectId/datasets/datasetId.", bd.GetDataset())
	}
	if len(bd.GetTable()) > 1024 || !bqTableName.MatchString(bd.GetTable()) {
		return apierror.InvalidArgument("Invalid output_config.bigquery_destination.table %q.", bd.GetTable())
	}
	if j.a.out == nil || j.a.out.bigquery == nil {
		return apierror.InvalidArgument("BigQuery is not served on this instance, so %s cannot be written.", bd.GetDataset())
	}
	j.table = bd.GetTable()
	j.bq = &analysisBigQuery{tunnel: j.a.out.bigquery, project: registrySource{reg: j.a.reg}.projectID(j.a.registry(), f[1]), dataset: f[3]}
	c, err := j.bq.client(ctx)
	if err != nil {
		return apierror.InvalidArgument("%v", err)
	}
	defer c.Close()
	if _, err := c.Dataset(j.bq.dataset).Metadata(ctx); err != nil {
		return apierror.InvalidArgument("The dataset %s does not exist.", bd.GetDataset())
	}
	partitioned := bd.GetPartitionSpec().GetPartitionKey() != assetpb.PartitionSpec_PARTITION_KEY_UNSPECIFIED
	if !bd.GetForce() && !partitioned && !bd.GetSeparateTablesPerAssetType() {
		if _, err := c.Dataset(j.bq.dataset).Table(j.table).Metadata(ctx); err == nil {
			return apierror.InvalidArgument("The table %s.%s already exists; set force to overwrite it.", j.bq.dataset, j.table)
		}
	}
	return nil
}

func (j *exportJob) run(ctx context.Context) (*assetpb.ExportAssetsResponse, error) {
	full, err := j.a.assetsAt(ctx, j.scope, j.want, j.readTime)
	if err != nil {
		return nil, err
	}
	ct := j.req.GetContentType()
	var recs []*assetpb.Asset
	for _, x := range full {
		if !assetinv.Exported(x.GetAssetType()) {
			continue
		}
		recs = append(recs, assetinv.Content(x, ct, j.rels)...)
	}
	readTime := j.now
	if !j.readTime.IsZero() {
		readTime = j.readTime
	}
	resp := &assetpb.ExportAssetsResponse{ReadTime: timestamppb.New(readTime), OutputConfig: j.req.GetOutputConfig()}
	if j.bucket != "" {
		uris, err := j.writeGCS(ctx, recs)
		if err != nil {
			return nil, err
		}
		resp.OutputResult = &assetpb.OutputResult{Result: &assetpb.OutputResult_GcsResult{GcsResult: &assetpb.GcsOutputResult{Uris: uris}}}
		return resp, nil
	}
	if err := j.writeBigQuery(ctx, recs, readTime); err != nil {
		return nil, err
	}
	return resp, nil
}

func assetLine(a *assetpb.Asset) ([]byte, error) {
	b, err := protojson.Marshal(a)
	if err != nil {
		return nil, err
	}
	return []byte(assetinv.Canonical(b) + "\n"), nil
}

func (j *exportJob) writeGCS(ctx context.Context, recs []*assetpb.Asset) ([]string, error) {
	w := storageObjectWriter{src: storageSourceFetcher{addr: func() string { return "" }}, client: &http.Client{Timeout: 2 * time.Minute}}
	if !j.prefix {
		var buf bytes.Buffer
		for _, a := range recs {
			l, err := assetLine(a)
			if err != nil {
				return nil, err
			}
			buf.Write(l)
		}
		if err := w.writeAt(ctx, j.a.out.storage(), j.bucket, j.object, "application/json", buf.Bytes()); err != nil {
			return nil, err
		}
		return []string{"gs://" + j.bucket + "/" + j.object}, nil
	}
	byType := map[string]*bytes.Buffer{}
	for _, a := range recs {
		l, err := assetLine(a)
		if err != nil {
			return nil, err
		}
		if byType[a.GetAssetType()] == nil {
			byType[a.GetAssetType()] = &bytes.Buffer{}
		}
		byType[a.GetAssetType()].Write(l)
	}
	types := make([]string, 0, len(byType))
	for t := range byType {
		types = append(types, t)
	}
	sort.Strings(types)
	var uris []string
	for _, t := range types {
		obj := j.object + "/" + t + "/0"
		if err := w.writeAt(ctx, j.a.out.storage(), j.bucket, obj, "application/json", byType[t].Bytes()); err != nil {
			return nil, err
		}
		uris = append(uris, "gs://"+j.bucket+"/"+obj)
	}
	return uris, nil
}

// ---- BigQuery ----

func bqTimestamp(name string) *bigquery.FieldSchema {
	return &bigquery.FieldSchema{Name: name, Type: bigquery.TimestampFieldType}
}

func bqInteger(name string) *bigquery.FieldSchema {
	return &bigquery.FieldSchema{Name: name, Type: bigquery.IntegerFieldType}
}

// exportSchema is a content type's table, as the export page documents
// it (snake_case).
func exportSchema(ct assetpb.ContentType) bigquery.Schema {
	s := bigquery.Schema{{Name: "name", Type: bigquery.StringFieldType}, {Name: "asset_type", Type: bigquery.StringFieldType}}
	switch ct {
	case assetpb.ContentType_RESOURCE:
		s = append(s, bqRecord("resource", false, bqStrings("version", "discovery_document_uri", "discovery_name", "resource_url", "parent", "data", "location")))
	case assetpb.ContentType_IAM_POLICY:
		s = append(s, bqRecord("iam_policy", false, bigquery.Schema{
			bqInteger("version"),
			bqRecord("bindings", true, bigquery.Schema{
				{Name: "role", Type: bigquery.StringFieldType}, bqRepeatedString("members"),
				bqRecord("condition", false, bqStrings("expression", "title", "description", "location")),
			}),
			bqRecord("audit_configs", true, bigquery.Schema{
				{Name: "service", Type: bigquery.StringFieldType},
				bqRecord("audit_log_configs", true, bigquery.Schema{{Name: "log_type", Type: bigquery.StringFieldType},
					bqRepeatedString("exempted_members"), bqBool("ignore_child_exemptions")}),
			}),
			{Name: "etag", Type: bigquery.StringFieldType},
		}))
	case assetpb.ContentType_ORG_POLICY:
		s = append(s, bqRecord("org_policy", true, bigquery.Schema{
			bqInteger("version"), {Name: "constraint", Type: bigquery.StringFieldType}, {Name: "etag", Type: bigquery.StringFieldType},
			bqTimestamp("update_time"),
			bqRecord("list_policy", false, bigquery.Schema{bqRepeatedString("allowed_values"), bqRepeatedString("denied_values"),
				{Name: "all_values", Type: bigquery.StringFieldType}, {Name: "suggested_value", Type: bigquery.StringFieldType},
				bqBool("inherit_from_parent")}),
			bqRecord("boolean_policy", false, bigquery.Schema{bqBool("enforced")}),
		}))
	case assetpb.ContentType_RELATIONSHIP:
		s = append(s, bqRecord("related_asset", false, bigquery.Schema{{Name: "asset", Type: bigquery.StringFieldType},
			{Name: "asset_type", Type: bigquery.StringFieldType}, {Name: "relationship_type", Type: bigquery.StringFieldType},
			bqRepeatedString("ancestors")}))
	}
	return append(s, bqRepeatedString("ancestors"), bqTimestamp("update_time"))
}

// exportRow is a record as a row of exportSchema.
func exportRow(a *assetpb.Asset, ct assetpb.ContentType) bqRow {
	row := bqRow{"name": a.GetName(), "asset_type": a.GetAssetType(), "ancestors": strList(a.GetAncestors())}
	if a.GetUpdateTime() != nil {
		row["update_time"] = a.GetUpdateTime().AsTime()
	}
	switch ct {
	case assetpb.ContentType_RESOURCE:
		r := a.GetResource()
		data, _ := protojson.Marshal(r.GetData())
		row["resource"] = map[string]bigquery.Value{"version": r.GetVersion(), "discovery_document_uri": r.GetDiscoveryDocumentUri(),
			"discovery_name": r.GetDiscoveryName(), "resource_url": r.GetResourceUrl(), "parent": r.GetParent(),
			"data": assetinv.Canonical(data), "location": r.GetLocation()}
	case assetpb.ContentType_IAM_POLICY:
		p := a.GetIamPolicy()
		var bindings []bigquery.Value
		for _, b := range p.GetBindings() {
			m := map[string]bigquery.Value{"role": b.GetRole(), "members": strList(b.GetMembers())}
			if c := b.GetCondition(); c != nil {
				m["condition"] = map[string]bigquery.Value{"expression": c.GetExpression(), "title": c.GetTitle(),
					"description": c.GetDescription(), "location": c.GetLocation()}
			}
			bindings = append(bindings, m)
		}
		var audits []bigquery.Value
		for _, ac := range p.GetAuditConfigs() {
			var ls []bigquery.Value
			for _, l := range ac.GetAuditLogConfigs() {
				ls = append(ls, map[string]bigquery.Value{"log_type": l.GetLogType().String(), "exempted_members": strList(l.GetExemptedMembers())})
			}
			audits = append(audits, map[string]bigquery.Value{"service": ac.GetService(), "audit_log_configs": ls})
		}
		row["iam_policy"] = map[string]bigquery.Value{"version": int64(p.GetVersion()), "bindings": bindings, "audit_configs": audits,
			"etag": fmt.Sprintf("%x", p.GetEtag())}
	case assetpb.ContentType_ORG_POLICY:
		var ps []bigquery.Value
		for _, p := range a.GetOrgPolicy() {
			m := map[string]bigquery.Value{"version": int64(p.GetVersion()), "constraint": p.GetConstraint(), "etag": fmt.Sprintf("%x", p.GetEtag())}
			if p.GetUpdateTime() != nil {
				m["update_time"] = p.GetUpdateTime().AsTime()
			}
			if lp := p.GetListPolicy(); lp != nil {
				m["list_policy"] = map[string]bigquery.Value{"allowed_values": strList(lp.GetAllowedValues()), "denied_values": strList(lp.GetDeniedValues()),
					"all_values": lp.GetAllValues().String(), "suggested_value": lp.GetSuggestedValue(), "inherit_from_parent": lp.GetInheritFromParent()}
			}
			if bp := p.GetBooleanPolicy(); bp != nil {
				m["boolean_policy"] = map[string]bigquery.Value{"enforced": bp.GetEnforced()}
			}
			ps = append(ps, m)
		}
		row["org_policy"] = ps
	case assetpb.ContentType_RELATIONSHIP:
		ra := a.GetRelatedAsset()
		row["related_asset"] = map[string]bigquery.Value{"asset": ra.GetAsset(), "asset_type": ra.GetAssetType(),
			"relationship_type": ra.GetRelationshipType(), "ancestors": strList(ra.GetAncestors())}
	}
	return row
}

func strList(s []string) []bigquery.Value {
	out := make([]bigquery.Value, 0, len(s))
	for _, x := range s {
		out = append(out, x)
	}
	return out
}

// partitionFields are the columns a partitioned export adds.
func partitionFields() bigquery.Schema {
	return bigquery.Schema{bqTimestamp("readTime"), bqTimestamp("requestTime")}
}

// tableFor makes, replaces or extends one table: a partitioned table gets
// the columns the schema adds, and force overwrites (a partitioned
// table's partition of the day only).
func (j *exportJob) tableFor(ctx context.Context, c *bigquery.Client, name string, schema bigquery.Schema, partCol string, day time.Time) (*bigquery.Table, error) {
	bd := j.req.GetOutputConfig().GetBigqueryDestination()
	t := c.Dataset(j.bq.dataset).Table(name)
	md, err := t.Metadata(ctx)
	exists := err == nil
	if exists && bd.GetForce() && partCol == "" {
		if err := t.Delete(ctx); err != nil {
			return nil, err
		}
		exists = false
	}
	if !exists {
		tm := &bigquery.TableMetadata{Schema: schema}
		if partCol != "" {
			tm.TimePartitioning = &bigquery.TimePartitioning{Type: bigquery.DayPartitioningType, Field: partCol}
		}
		if err := t.Create(ctx, tm); err != nil {
			var ge *googleapi.Error
			if !errors.As(err, &ge) || ge.Code != http.StatusConflict {
				return nil, err
			}
		}
		return t, nil
	}
	if partCol == "" && !bd.GetForce() && bd.GetSeparateTablesPerAssetType() {
		return nil, apierror.InvalidArgument("The table %s.%s already exists; set force to overwrite it.", j.bq.dataset, name)
	}
	// An existing table gets any column it lacks.
	have := map[string]bool{}
	for _, f := range md.Schema {
		have[f.Name] = true
	}
	next := append(bigquery.Schema(nil), md.Schema...)
	for _, f := range schema {
		if !have[f.Name] {
			next = append(next, f)
		}
	}
	if len(next) != len(md.Schema) {
		if _, err := t.Update(ctx, bigquery.TableMetadataToUpdate{Schema: next}, md.ETag); err != nil {
			return nil, err
		}
	}
	if partCol != "" && bd.GetForce() {
		q := c.Query(fmt.Sprintf("DELETE FROM `%s.%s.%s` WHERE DATE(%s) = DATE(TIMESTAMP(%q))", j.bq.project, j.bq.dataset, name,
			partCol, day.UTC().Format(time.RFC3339)))
		job, err := q.Run(ctx)
		if err == nil {
			_, err = job.Wait(ctx)
		}
		if err != nil {
			return nil, err
		}
	}
	return t, nil
}

func (j *exportJob) writeBigQuery(ctx context.Context, recs []*assetpb.Asset, readTime time.Time) error {
	bd := j.req.GetOutputConfig().GetBigqueryDestination()
	c, err := j.bq.client(ctx)
	if err != nil {
		return apierror.FailedPrecondition("%v", err)
	}
	defer c.Close()
	ct := j.req.GetContentType()
	partCol := ""
	switch bd.GetPartitionSpec().GetPartitionKey() {
	case assetpb.PartitionSpec_READ_TIME:
		partCol = "readTime"
	case assetpb.PartitionSpec_REQUEST_TIME:
		partCol = "requestTime"
	}
	day := readTime
	if partCol == "requestTime" {
		day = j.now
	}
	put := func(t *bigquery.Table, rows []bigquery.ValueSaver) error {
		for i := 0; i < len(rows); i += 500 {
			if err := t.Inserter().Put(ctx, rows[i:min(i+500, len(rows))]); err != nil {
				return apierror.Internal(err, "write %s", t.TableID)
			}
		}
		return nil
	}
	stamp := func(row bqRow) bqRow {
		if partCol != "" {
			row["readTime"], row["requestTime"] = readTime, j.now
		}
		return row
	}
	if !bd.GetSeparateTablesPerAssetType() {
		schema := exportSchema(ct)
		if partCol != "" {
			schema = append(schema, partitionFields()...)
		}
		t, err := j.tableFor(ctx, c, j.table, schema, partCol, day)
		if err != nil {
			return err
		}
		rows := make([]bigquery.ValueSaver, 0, len(recs))
		for _, a := range recs {
			rows = append(rows, stamp(exportRow(a, ct)))
		}
		return put(t, rows)
	}
	byType := map[string][]*assetpb.Asset{}
	for _, a := range recs {
		byType[a.GetAssetType()] = append(byType[a.GetAssetType()], a)
	}
	types := make([]string, 0, len(byType))
	for t := range byType {
		types = append(types, t)
	}
	sort.Strings(types)
	for _, typ := range types {
		name := assetTypeTable(j.table, typ)
		var schema bigquery.Schema
		var rows []bigquery.ValueSaver
		if ct == assetpb.ContentType_RESOURCE {
			schema, rows = expandedResourceRows(byType[typ])
		} else {
			schema = exportSchema(ct)
			for _, a := range byType[typ] {
				rows = append(rows, exportRow(a, ct))
			}
		}
		if partCol != "" {
			schema = append(schema, partitionFields()...)
			for _, r := range rows {
				stamp(r.(bqRow))
			}
		}
		t, err := j.tableFor(ctx, c, name, schema, partCol, day)
		if err != nil {
			return err
		}
		if err := put(t, rows); err != nil {
			return err
		}
	}
	return nil
}

// ---- a RESOURCE table per asset type ----

// maxBQDepth is BigQuery's nesting limit: deeper fields are a JSON string.
const maxBQDepth = 15

// expandedResourceRows are one asset type's RESOURCE rows with
// resource.data expanded into records, camelCase as Google's are: the
// schema is inferred from the data (a JSON number integral in every row
// is INTEGER, else FLOAT; a field whose rows disagree, or nested past
// BigQuery's 15 levels, is its JSON as a STRING).
func expandedResourceRows(recs []*assetpb.Asset) (bigquery.Schema, []bigquery.ValueSaver) {
	inf := &inferred{}
	datas := make([]map[string]any, len(recs))
	for i, a := range recs {
		datas[i] = a.GetResource().GetData().AsMap()
		inf.add(datas[i], 4)
	}
	dataSchema := inf.schema()
	resource := bigquery.Schema{}
	for _, n := range []string{"version", "discoveryDocumentUri", "discoveryName", "resourceUrl", "parent"} {
		resource = append(resource, &bigquery.FieldSchema{Name: n, Type: bigquery.StringFieldType})
	}
	if len(dataSchema) > 0 {
		resource = append(resource, bqRecord("data", false, dataSchema))
	}
	resource = append(resource, &bigquery.FieldSchema{Name: "location", Type: bigquery.StringFieldType})
	schema := bigquery.Schema{{Name: "name", Type: bigquery.StringFieldType}, {Name: "assetType", Type: bigquery.StringFieldType},
		bqRecord("resource", false, resource), bqRepeatedString("ancestors"), bqTimestamp("updateTime")}
	rows := make([]bigquery.ValueSaver, 0, len(recs))
	for i, a := range recs {
		r := a.GetResource()
		res := map[string]bigquery.Value{"version": r.GetVersion(), "discoveryDocumentUri": r.GetDiscoveryDocumentUri(),
			"discoveryName": r.GetDiscoveryName(), "resourceUrl": r.GetResourceUrl(), "parent": r.GetParent(), "location": r.GetLocation()}
		if len(dataSchema) > 0 {
			res["data"] = conform(datas[i], dataSchema)
		}
		row := bqRow{"name": a.GetName(), "assetType": a.GetAssetType(), "resource": res, "ancestors": strList(a.GetAncestors())}
		if a.GetUpdateTime() != nil {
			row["updateTime"] = a.GetUpdateTime().AsTime()
		}
		rows = append(rows, row)
	}
	return schema, rows
}

// inferred is a JSON object's inferred fields.
type inferred struct {
	order  []string
	fields map[string]*inferredField
}

type inferredField struct {
	kind     string // STRING, INTEGER, FLOAT, BOOLEAN, RECORD, JSON
	repeated bool
	sub      *inferred
}

func (n *inferred) add(m map[string]any, depth int) {
	if n.fields == nil {
		n.fields = map[string]*inferredField{}
	}
	for _, k := range jsonKeys(m) {
		v := m[k]
		if v == nil || !bqFieldName.MatchString(k) {
			continue
		}
		f := n.fields[k]
		if f == nil {
			f = &inferredField{}
			n.fields[k] = f
			n.order = append(n.order, k)
		}
		f.merge(v, depth)
	}
}

var bqFieldName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,299}$`)

func jsonKeys(m map[string]any) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func kindOf(v any) string {
	switch x := v.(type) {
	case string:
		return "STRING"
	case bool:
		return "BOOLEAN"
	case float64:
		if x == float64(int64(x)) {
			return "INTEGER"
		}
		return "FLOAT"
	case map[string]any:
		return "RECORD"
	}
	return "JSON"
}

func (f *inferredField) merge(v any, depth int) {
	list, isList := v.([]any)
	if isList {
		if f.kind != "" && !f.repeated {
			f.kind = "JSON"
			return
		}
		f.repeated = true
		for _, e := range list {
			if _, nested := e.([]any); nested {
				f.kind = "JSON"
				return
			}
			f.mergeOne(e, depth)
		}
		return
	}
	if f.repeated {
		f.kind = "JSON"
		return
	}
	f.mergeOne(v, depth)
}

func (f *inferredField) mergeOne(v any, depth int) {
	if v == nil || f.kind == "JSON" {
		return
	}
	k := kindOf(v)
	if k == "RECORD" && depth >= maxBQDepth {
		k = "JSON"
	}
	switch {
	case f.kind == "":
		f.kind = k
	case f.kind == k:
	case (f.kind == "INTEGER" && k == "FLOAT") || (f.kind == "FLOAT" && k == "INTEGER"):
		f.kind = "FLOAT"
	default:
		f.kind = "JSON"
		return
	}
	if k == "RECORD" {
		if f.sub == nil {
			f.sub = &inferred{}
		}
		f.sub.add(v.(map[string]any), depth+1)
	}
}

func (n *inferred) schema() bigquery.Schema {
	var s bigquery.Schema
	for _, k := range n.order {
		f := n.fields[k]
		fs := &bigquery.FieldSchema{Name: k, Repeated: f.repeated}
		switch f.kind {
		case "INTEGER":
			fs.Type = bigquery.IntegerFieldType
		case "FLOAT":
			fs.Type = bigquery.FloatFieldType
		case "BOOLEAN":
			fs.Type = bigquery.BooleanFieldType
		case "RECORD":
			sub := f.sub.schema()
			if len(sub) == 0 {
				continue // an object that was always empty
			}
			fs.Type, fs.Schema = bigquery.RecordFieldType, sub
		case "":
			continue // only nulls or empty lists
		default:
			fs.Type = bigquery.StringFieldType
		}
		s = append(s, fs)
	}
	return s
}

// conform is a data object as a row of its inferred schema.
func conform(m map[string]any, schema bigquery.Schema) map[string]bigquery.Value {
	out := map[string]bigquery.Value{}
	for _, f := range schema {
		v, ok := m[f.Name]
		if !ok || v == nil {
			continue
		}
		if f.Repeated {
			list, _ := v.([]any)
			vals := make([]bigquery.Value, 0, len(list))
			for _, e := range list {
				vals = append(vals, conformOne(e, f))
			}
			out[f.Name] = vals
			continue
		}
		out[f.Name] = conformOne(v, f)
	}
	return out
}

func conformOne(v any, f *bigquery.FieldSchema) bigquery.Value {
	switch f.Type {
	case bigquery.RecordFieldType:
		m, _ := v.(map[string]any)
		return conform(m, f.Schema)
	case bigquery.IntegerFieldType:
		x, _ := v.(float64)
		return int64(x)
	case bigquery.FloatFieldType, bigquery.BooleanFieldType:
		return v
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}
