package dataplex

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	pb "cloud.google.com/go/dataplex/apiv1/dataplexpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/store"
)

// fakeWarehouse is a BigQuery whose tables are given and whose queries
// answer is asked; it records what the scans create, insert and query.
type fakeWarehouse struct {
	mu      sync.Mutex
	tables  map[string]*Table // "project.dataset.table"
	answer  func(sql string) (*Rows, error)
	queries []string
	created map[string][]Column
	rows    map[string][]map[string]any
	// block, when set, holds every query until it is closed.
	block chan struct{}
}

func newFakeWarehouse() *fakeWarehouse {
	return &fakeWarehouse{tables: map[string]*Table{}, created: map[string][]Column{}, rows: map[string][]map[string]any{}}
}

func (f *fakeWarehouse) Table(_ context.Context, project, dataset, table string) (*Table, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.tables[project+"."+dataset+"."+table]
	if t == nil {
		return nil, status.Errorf(codes.NotFound, "Not found: Table %s:%s.%s", project, dataset, table)
	}
	return t, nil
}

func (f *fakeWarehouse) Query(ctx context.Context, _, sql string) (*Rows, error) {
	f.mu.Lock()
	f.queries = append(f.queries, sql)
	block, answer := f.block, f.answer
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if answer == nil {
		return &Rows{Values: [][]any{{int64(0), int64(0), int64(0)}}}, nil
	}
	return answer(sql)
}

func (f *fakeWarehouse) EnsureTable(_ context.Context, project, dataset, table string, schema []Column, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if dataset == "missing" {
		return status.Errorf(codes.NotFound, "Not found: Dataset %s:%s", project, dataset)
	}
	if _, ok := f.created[project+"."+dataset+"."+table]; !ok {
		f.created[project+"."+dataset+"."+table] = schema
	}
	return nil
}

func (f *fakeWarehouse) Insert(_ context.Context, project, dataset, table string, rows []map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[project+"."+dataset+"."+table] = append(f.rows[project+"."+dataset+"."+table], rows...)
	return nil
}

func (f *fakeWarehouse) queried(re string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	rx := regexp.MustCompile(re)
	for _, q := range f.queries {
		if rx.MatchString(q) {
			out = append(out, q)
		}
	}
	return out
}

type sentMail struct {
	source, from string
	to           []string
	subject      string
	text         string
}

type fakeMailer struct {
	mu   sync.Mutex
	sent []sentMail
}

func (m *fakeMailer) Send(_ context.Context, source, from string, to []string, subject, text string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, sentMail{source, from, to, subject, text})
	return nil
}

const scanTable = "//bigquery.googleapis.com/projects/proj-a/datasets/sales/tables/orders"

func ordersTable() *Table {
	return &Table{Kind: "TABLE", Location: "US", Columns: []Column{
		{Name: "id", Type: "INTEGER", Mode: "REQUIRED"},
		{Name: "status", Type: "STRING", Mode: "NULLABLE"},
		{Name: "amount", Type: "FLOAT", Mode: "NULLABLE"},
		{Name: "created", Type: "TIMESTAMP", Mode: "NULLABLE"},
		{Name: "tags", Type: "STRING", Mode: "REPEATED"},
	}}
}

func newScanServer(t *testing.T) (*Server, *fakeWarehouse, *fakeMailer) {
	t.Helper()
	s := newTestServer(t)
	wh := newFakeWarehouse()
	wh.tables["proj-a.sales.orders"] = ordersTable()
	wh.tables["proj-a.sales.orders_view"] = &Table{Kind: "VIEW", Columns: ordersTable().Columns}
	m := &fakeMailer{}
	s.SetWarehouse(wh)
	s.SetMailer(m)
	t.Cleanup(s.Close)
	return s, wh, m
}

func qualityScan(rules ...*pb.DataQualityRule) *pb.DataScan {
	return &pb.DataScan{Data: &pb.DataSource{Source: &pb.DataSource_Resource{Resource: scanTable}},
		Spec: &pb.DataScan_DataQualitySpec{DataQualitySpec: &pb.DataQualitySpec{Rules: rules}}}
}

func nonNull(col string) *pb.DataQualityRule {
	return &pb.DataQualityRule{Column: col, Dimension: "COMPLETENESS", Name: "nonnull-" + col,
		RuleType: &pb.DataQualityRule_NonNullExpectation_{NonNullExpectation: &pb.DataQualityRule_NonNullExpectation{}}}
}

func mkScan(t *testing.T, s *Server, id string, d *pb.DataScan) *pb.DataScan {
	t.Helper()
	op, err := s.DataScans().CreateDataScan(context.Background(), &pb.CreateDataScanRequest{Parent: parent, DataScanId: id, DataScan: d})
	if err != nil {
		t.Fatalf("CreateDataScan(%s): %v", id, err)
	}
	done(t, s, op)
	got, err := s.DataScans().GetDataScan(context.Background(), &pb.GetDataScanRequest{Name: parent + "/dataScans/" + id, View: pb.GetDataScanRequest_FULL})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestDataScanCreateRefusals(t *testing.T) {
	ctx := context.Background()
	bare := newTestServer(t)
	if _, err := bare.DataScans().CreateDataScan(ctx, &pb.CreateDataScanRequest{Parent: parent, DataScanId: "a", DataScan: qualityScan(nonNull("id"))}); code(err) != codes.FailedPrecondition {
		t.Errorf("CreateDataScan without BigQuery = %v; want FAILED_PRECONDITION", err)
	}
	s, _, _ := newScanServer(t)
	withSpec := func(f func(*pb.DataScan)) *pb.DataScan {
		d := qualityScan(nonNull("id"))
		f(d)
		return d
	}
	rule := func(f func(*pb.DataQualityRule)) *pb.DataScan {
		r := nonNull("id")
		f(r)
		return qualityScan(r)
	}
	for _, tt := range []struct {
		name string
		id   string
		d    *pb.DataScan
		want codes.Code
	}{
		{"bad id", "Bad_ID", qualityScan(nonNull("id")), codes.InvalidArgument},
		{"id ends with hyphen", "a-", qualityScan(nonNull("id")), codes.InvalidArgument},
		{"no data", "a", withSpec(func(d *pb.DataScan) { d.Data = nil }), codes.InvalidArgument},
		{"bucket source", "a", withSpec(func(d *pb.DataScan) {
			d.Data = &pb.DataSource{Source: &pb.DataSource_Resource{Resource: "//storage.googleapis.com/projects/proj-a/buckets/b"}}
		}), codes.InvalidArgument},
		{"no spec", "a", withSpec(func(d *pb.DataScan) { d.Spec = nil }), codes.InvalidArgument},
		{"no rules", "a", qualityScan(), codes.InvalidArgument},
		{"discovery", "a", withSpec(func(d *pb.DataScan) {
			d.Spec = &pb.DataScan_DataDiscoverySpec{DataDiscoverySpec: &pb.DataDiscoverySpec{}}
		}), codes.Unimplemented},
		{"catalog publishing", "a", withSpec(func(d *pb.DataScan) { d.GetDataQualitySpec().CatalogPublishingEnabled = true }), codes.Unimplemented},
		{"sampling over 100", "a", withSpec(func(d *pb.DataScan) { d.GetDataQualitySpec().SamplingPercent = 100.5 }), codes.InvalidArgument},
		{"sampling four decimals", "a", withSpec(func(d *pb.DataScan) { d.GetDataQualitySpec().SamplingPercent = 10.0005 }), codes.InvalidArgument},
		{"no dimension", "a", rule(func(r *pb.DataQualityRule) { r.Dimension = "" }), codes.InvalidArgument},
		{"lower-case dimension", "a", rule(func(r *pb.DataQualityRule) { r.Dimension = "custom" }), codes.InvalidArgument},
		{"bad rule name", "a", rule(func(r *pb.DataQualityRule) { r.Name = "1st" }), codes.InvalidArgument},
		{"threshold over 1", "a", rule(func(r *pb.DataQualityRule) { r.Threshold = 1.5 }), codes.InvalidArgument},
		{"ignore_null on a null check", "a", rule(func(r *pb.DataQualityRule) { r.IgnoreNull = true }), codes.InvalidArgument},
		{"no column", "a", rule(func(r *pb.DataQualityRule) { r.Column = "" }), codes.InvalidArgument},
		{"range without bounds", "a", rule(func(r *pb.DataQualityRule) {
			r.RuleType = &pb.DataQualityRule_RangeExpectation_{RangeExpectation: &pb.DataQualityRule_RangeExpectation{}}
		}), codes.InvalidArgument},
		{"threshold on an aggregate rule", "a", qualityScan(&pb.DataQualityRule{Dimension: "VALIDITY", Threshold: 0.5,
			RuleType: &pb.DataQualityRule_TableConditionExpectation_{TableConditionExpectation: &pb.DataQualityRule_TableConditionExpectation{SqlExpression: "COUNT(*) > 0"}}}), codes.InvalidArgument},
		{"two debug queries", "a", rule(func(r *pb.DataQualityRule) {
			r.DebugQueries = []*pb.DataQualityRule_DebugQuery{{SqlStatement: "SELECT 1"}, {SqlStatement: "SELECT 2"}}
		}), codes.InvalidArgument},
		{"template", "a", qualityScan(&pb.DataQualityRule{Dimension: "VALIDITY",
			RuleType: &pb.DataQualityRule_TemplateReference_{TemplateReference: &pb.DataQualityRule_TemplateReference{Name: "x"}}}), codes.Unimplemented},
		{"six recipients", "a", withSpec(func(d *pb.DataScan) {
			d.GetDataQualitySpec().PostScanActions = &pb.DataQualitySpec_PostScanActions{NotificationReport: &pb.DataQualitySpec_PostScanActions_NotificationReport{
				Recipients:    &pb.DataQualitySpec_PostScanActions_Recipients{Emails: []string{"a@x.test", "b@x.test", "c@x.test", "d@x.test", "e@x.test", "f@x.test"}},
				JobEndTrigger: &pb.DataQualitySpec_PostScanActions_JobEndTrigger{}}}
		}), codes.InvalidArgument},
		{"bad cron", "a", withSpec(func(d *pb.DataScan) {
			d.ExecutionSpec = &pb.DataScan_ExecutionSpec{Trigger: &pb.Trigger{Mode: &pb.Trigger_Schedule_{Schedule: &pb.Trigger_Schedule{Cron: "every day"}}}}
		}), codes.InvalidArgument},
		{"user credential not one-time", "a", withSpec(func(d *pb.DataScan) {
			d.ExecutionIdentity = &pb.ExecutionIdentity{Identity: &pb.ExecutionIdentity_UserCredential_{UserCredential: &pb.ExecutionIdentity_UserCredential{}}}
		}), codes.InvalidArgument},
		{"missing table", "a", withSpec(func(d *pb.DataScan) {
			d.Data = &pb.DataSource{Source: &pb.DataSource_Resource{Resource: "//bigquery.googleapis.com/projects/proj-a/datasets/sales/tables/nope"}}
		}), codes.InvalidArgument},
		{"view", "a", withSpec(func(d *pb.DataScan) {
			d.Data = &pb.DataSource{Source: &pb.DataSource_Resource{Resource: "//bigquery.googleapis.com/projects/proj-a/datasets/sales/tables/orders_view"}}
		}), codes.InvalidArgument},
		{"incremental string field", "a", withSpec(func(d *pb.DataScan) {
			d.ExecutionSpec = &pb.DataScan_ExecutionSpec{Incremental: &pb.DataScan_ExecutionSpec_Field{Field: "status"}}
		}), codes.InvalidArgument},
		{"results table in a missing dataset", "a", withSpec(func(d *pb.DataScan) {
			d.GetDataQualitySpec().PostScanActions = &pb.DataQualitySpec_PostScanActions{BigqueryExport: &pb.DataQualitySpec_PostScanActions_BigQueryExport{
				ResultsTable: "//bigquery.googleapis.com/projects/proj-a/datasets/missing/tables/r"}}
		}), codes.InvalidArgument},
		{"lightweight profile with sampling", "a", &pb.DataScan{Data: &pb.DataSource{Source: &pb.DataSource_Resource{Resource: scanTable}},
			Spec: &pb.DataScan_DataProfileSpec{DataProfileSpec: &pb.DataProfileSpec{Mode: pb.DataProfileSpec_LIGHTWEIGHT, SamplingPercent: 10}}}, codes.InvalidArgument},
	} {
		_, err := s.DataScans().CreateDataScan(ctx, &pb.CreateDataScanRequest{Parent: parent, DataScanId: tt.id, DataScan: tt.d})
		if code(err) != tt.want {
			t.Errorf("%s: CreateDataScan = %v; want %v", tt.name, err, tt.want)
		}
	}
	if _, err := s.DataScans().ListDataScans(ctx, &pb.ListDataScansRequest{Parent: parent}); err != nil {
		t.Fatal(err)
	}
	mkScan(t, s, "taken", qualityScan(nonNull("id")))
	if _, err := s.DataScans().CreateDataScan(ctx, &pb.CreateDataScanRequest{Parent: parent, DataScanId: "taken", DataScan: qualityScan(nonNull("id"))}); code(err) != codes.AlreadyExists {
		t.Errorf("CreateDataScan(taken) = %v; want ALREADY_EXISTS", err)
	}
}

func TestDataScanLifecycle(t *testing.T) {
	ctx := context.Background()
	s, wh, _ := newScanServer(t)
	d := qualityScan(nonNull("id"))
	d.DisplayName, d.Labels = "Orders", map[string]string{"team": "sales"}
	d.GetDataQualitySpec().PostScanActions = &pb.DataQualitySpec_PostScanActions{BigqueryExport: &pb.DataQualitySpec_PostScanActions_BigQueryExport{
		ResultsTable: "//bigquery.googleapis.com/projects/proj-a/datasets/sales/tables/dq_results"}}
	got := mkScan(t, s, "orders-dq", d)
	if got.GetType() != pb.DataScanType_DATA_QUALITY || got.GetState() != pb.State_ACTIVE || got.GetUid() == "" ||
		got.GetExecutionSpec().GetTrigger().GetOnDemand() == nil || got.GetDataQualitySpec() == nil {
		t.Errorf("created scan = %v", got)
	}
	// "If the table doesn't exist, it is created when the scan is created."
	if _, ok := wh.created["proj-a.sales.dq_results"]; !ok {
		t.Errorf("the results table was not created: %v", wh.created)
	}
	basic, err := s.DataScans().GetDataScan(ctx, &pb.GetDataScanRequest{Name: got.GetName()})
	if err != nil || basic.GetDataQualitySpec() != nil || basic.GetDisplayName() != "Orders" {
		t.Errorf("GetDataScan(BASIC) = %v, %v; want no spec", basic, err)
	}
	// A generated ID.
	op, err := s.DataScans().CreateDataScan(ctx, &pb.CreateDataScanRequest{Parent: parent, DataScan: qualityScan(nonNull("status"))})
	if err != nil {
		t.Fatal(err)
	}
	done(t, s, op)
	list, err := s.DataScans().ListDataScans(ctx, &pb.ListDataScansRequest{Parent: "projects/1234/locations/us-central1"})
	if err != nil || len(list.GetDataScans()) != 2 {
		t.Fatalf("ListDataScans = %v, %v; want 2", list, err)
	}
	var generated string
	for _, sc := range list.GetDataScans() {
		if sc.GetDataQualitySpec() != nil {
			t.Errorf("listed scan has its spec: %v", sc)
		}
		if id := sc.GetName()[strings.LastIndex(sc.GetName(), "/")+1:]; strings.HasPrefix(id, "data-scan-") {
			generated = sc.GetName()
		}
	}
	if generated == "" {
		t.Errorf("no scan with a generated data-scan- ID: %v", list)
	}
	page, err := s.DataScans().ListDataScans(ctx, &pb.ListDataScansRequest{Parent: parent, PageSize: 1})
	if err != nil || len(page.GetDataScans()) != 1 || page.GetNextPageToken() == "" {
		t.Errorf("ListDataScans(page 1) = %v, %v", page, err)
	}
	f, err := s.DataScans().ListDataScans(ctx, &pb.ListDataScansRequest{Parent: parent, Filter: `display_name = "Orders"`})
	if err != nil || len(f.GetDataScans()) != 1 {
		t.Errorf("ListDataScans(filter) = %v, %v", f, err)
	}

	// Update by mask: description and the rules.
	upd := &pb.DataScan{Name: got.GetName(), Description: "orders checks",
		Spec: &pb.DataScan_DataQualitySpec{DataQualitySpec: &pb.DataQualitySpec{Rules: []*pb.DataQualityRule{nonNull("id"), nonNull("status")}}}}
	uop, err := s.DataScans().UpdateDataScan(ctx, &pb.UpdateDataScanRequest{DataScan: upd, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description", "data_quality_spec"}}})
	if err != nil {
		t.Fatal(err)
	}
	done(t, s, uop)
	after, _ := s.DataScans().GetDataScan(ctx, &pb.GetDataScanRequest{Name: got.GetName(), View: pb.GetDataScanRequest_FULL})
	if after.GetDescription() != "orders checks" || len(after.GetDataQualitySpec().GetRules()) != 2 || after.GetDisplayName() != "Orders" {
		t.Errorf("updated scan = %v", after)
	}
	for _, tt := range []struct {
		name string
		req  *pb.UpdateDataScanRequest
	}{
		{"data", &pb.UpdateDataScanRequest{DataScan: &pb.DataScan{Name: got.GetName(), Data: &pb.DataSource{Source: &pb.DataSource_Resource{
			Resource: "//bigquery.googleapis.com/projects/proj-a/datasets/sales/tables/other"}}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}}},
		{"unknown path", &pb.UpdateDataScanRequest{DataScan: &pb.DataScan{Name: got.GetName()}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"uid"}}}},
		{"type", &pb.UpdateDataScanRequest{DataScan: &pb.DataScan{Name: got.GetName(), Spec: &pb.DataScan_DataProfileSpec{DataProfileSpec: &pb.DataProfileSpec{}}},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"data_profile_spec"}}}},
		{"no rules", &pb.UpdateDataScanRequest{DataScan: &pb.DataScan{Name: got.GetName(), Spec: &pb.DataScan_DataQualitySpec{DataQualitySpec: &pb.DataQualitySpec{}}},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"data_quality_spec"}}}},
	} {
		if _, err := s.DataScans().UpdateDataScan(ctx, tt.req); code(err) != codes.InvalidArgument {
			t.Errorf("UpdateDataScan(%s) = %v; want INVALID_ARGUMENT", tt.name, err)
		}
	}
	// validate_only changes nothing.
	vop, err := s.DataScans().UpdateDataScan(ctx, &pb.UpdateDataScanRequest{DataScan: &pb.DataScan{Name: got.GetName(), Description: "x"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}, ValidateOnly: true})
	if err != nil || !vop.GetDone() {
		t.Errorf("UpdateDataScan(validate_only) = %v, %v", vop, err)
	}
	if g, _ := s.DataScans().GetDataScan(ctx, &pb.GetDataScanRequest{Name: got.GetName()}); g.GetDescription() != "orders checks" {
		t.Errorf("validate_only changed the scan: %v", g)
	}

	dop, err := s.DataScans().DeleteDataScan(ctx, &pb.DeleteDataScanRequest{Name: got.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	done(t, s, dop)
	if _, err := s.DataScans().GetDataScan(ctx, &pb.GetDataScanRequest{Name: got.GetName()}); code(err) != codes.NotFound {
		t.Errorf("GetDataScan(deleted) = %v; want NOT_FOUND", err)
	}
	if _, err := s.DataScans().DeleteDataScan(ctx, &pb.DeleteDataScanRequest{Name: got.GetName()}); code(err) != codes.NotFound {
		t.Errorf("DeleteDataScan(deleted) = %v; want NOT_FOUND", err)
	}
}

// qualityAnswers answers a data quality job's queries over a 10-row
// table: id never null and unique, status null in 2 rows, amount in
// [0, 100] in 7 of 10.
func qualityAnswers(sql string) (*Rows, error) {
	one := func(v ...any) (*Rows, error) { return &Rows{Values: [][]any{v}}, nil }
	switch {
	case strings.HasPrefix(sql, "SELECT COUNT(*) FROM ("):
		if strings.Contains(sql, "amount < 0") {
			return one(int64(3)) // the assertion's rows
		}
		return one(int64(10))
	case strings.Contains(sql, "HAVING COUNT(*) = 1"):
		return one(int64(10), int64(0), int64(10))
	case strings.Contains(sql, "`status` IS NOT NULL) IS TRUE"):
		return one(int64(10), int64(2), int64(8))
	case strings.Contains(sql, "`amount` >= 0 AND `amount` <= 100"):
		return one(int64(10), int64(1), int64(7))
	case strings.Contains(sql, "AVG(`amount`)"):
		return one(true, int64(1))
	case strings.HasPrefix(sql, "SELECT 'debug'"):
		return &Rows{Columns: []Column{{Name: "label", Type: "STRING"}, {Name: "f1_", Type: "INTEGER"}}, Values: [][]any{{"debug", int64(42)}}}, nil
	}
	return one(int64(10), int64(0), int64(10))
}

func TestDataQualityJob(t *testing.T) {
	ctx := context.Background()
	s, wh, mail := newScanServer(t)
	wh.answer = qualityAnswers
	rangeRule := &pb.DataQualityRule{Name: "amount-range", Column: "amount", Dimension: "VALIDITY", Threshold: 0.8, IgnoreNull: true,
		RuleType: &pb.DataQualityRule_RangeExpectation_{RangeExpectation: &pb.DataQualityRule_RangeExpectation{MinValue: "0", MaxValue: "100"}}}
	d := qualityScan(
		&pb.DataQualityRule{Name: "id-unique", Column: "id", Dimension: "UNIQUENESS",
			RuleType:     &pb.DataQualityRule_UniquenessExpectation_{UniquenessExpectation: &pb.DataQualityRule_UniquenessExpectation{}},
			DebugQueries: []*pb.DataQualityRule_DebugQuery{{SqlStatement: "SELECT 'debug' AS label, 42"}}},
		nonNull("status"),
		rangeRule,
		&pb.DataQualityRule{Name: "mean-amount", Column: "amount", Dimension: "ACCURACY",
			RuleType: &pb.DataQualityRule_StatisticRangeExpectation_{StatisticRangeExpectation: &pb.DataQualityRule_StatisticRangeExpectation{
				Statistic: pb.DataQualityRule_StatisticRangeExpectation_MEAN, MinValue: "1"}}},
		&pb.DataQualityRule{Name: "no-negative", Dimension: "VALIDITY",
			RuleType: &pb.DataQualityRule_SqlAssertion_{SqlAssertion: &pb.DataQualityRule_SqlAssertion{SqlStatement: "SELECT * FROM ${data()} WHERE amount < 0"}}},
		&pb.DataQualityRule{Name: "paused", Column: "id", Dimension: "VALIDITY", Suspended: true,
			RuleType: &pb.DataQualityRule_NonNullExpectation_{NonNullExpectation: &pb.DataQualityRule_NonNullExpectation{}}},
	)
	d.GetDataQualitySpec().RowFilter = "status != 'test'"
	d.GetDataQualitySpec().PostScanActions = &pb.DataQualitySpec_PostScanActions{
		BigqueryExport: &pb.DataQualitySpec_PostScanActions_BigQueryExport{ResultsTable: "projects/proj-a/datasets/sales/tables/dq_results"},
		NotificationReport: &pb.DataQualitySpec_PostScanActions_NotificationReport{
			Recipients:            &pb.DataQualitySpec_PostScanActions_Recipients{Emails: []string{"owner@example.test"}},
			ScoreThresholdTrigger: &pb.DataQualitySpec_PostScanActions_ScoreThresholdTrigger{ScoreThreshold: 90}}}
	sc := mkScan(t, s, "orders-dq", d)

	run, err := s.DataScans().RunDataScan(ctx, &pb.RunDataScanRequest{Name: sc.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	if j := run.GetJob(); j.GetState() != pb.DataScanJob_PENDING || !strings.HasPrefix(j.GetName(), sc.GetName()+"/jobs/") || j.GetType() != pb.DataScanType_DATA_QUALITY {
		t.Errorf("RunDataScan's job = %v", j)
	}
	s.WaitJobs()
	j, err := s.DataScans().GetDataScanJob(ctx, &pb.GetDataScanJobRequest{Name: run.GetJob().GetName(), View: pb.GetDataScanJobRequest_FULL})
	if err != nil {
		t.Fatal(err)
	}
	if j.GetState() != pb.DataScanJob_SUCCEEDED {
		t.Fatalf("job = %v; want SUCCEEDED", j)
	}
	res := j.GetDataQualityResult()
	if res.GetRowCount() != 10 || len(res.GetRules()) != 5 {
		t.Fatalf("result = %v; want 10 rows and 5 rules (the suspended one not run)", res)
	}
	byName := map[string]*pb.DataQualityRuleResult{}
	for _, rr := range res.GetRules() {
		byName[rr.GetRule().GetName()] = rr
	}
	if u := byName["id-unique"]; !u.GetPassed() || u.GetEvaluatedCount() != 10 || u.GetPassRatio() != 1 ||
		len(u.GetDebugQueriesResultSets()) != 1 || len(u.GetDebugQueriesResultSets()[0].GetResults()) != 2 ||
		u.GetDebugQueriesResultSets()[0].GetResults()[0].GetName() != "label" || u.GetDebugQueriesResultSets()[0].GetResults()[1].GetValue() != "42" {
		t.Errorf("uniqueness = %v", u)
	}
	nn := byName["nonnull-status"]
	if nn.GetPassed() || nn.GetEvaluatedCount() != 10 || nn.GetPassedCount() != 8 || nn.GetNullCount() != 2 || nn.GetPassRatio() != 0.8 ||
		!strings.Contains(nn.GetFailingRowsQuery(), "(NOT((`status` IS NOT NULL) IS TRUE))") || !strings.Contains(nn.GetFailingRowsQuery(), "(status != 'test')") {
		t.Errorf("null check = %v", nn)
	}
	// ignore_null leaves the null row out: 7 of 9 is under 0.8.
	if rg := byName["amount-range"]; rg.GetPassed() || rg.GetEvaluatedCount() != 9 || rg.GetPassedCount() != 7 ||
		!strings.Contains(rg.GetFailingRowsQuery(), "`amount` IS NOT NULL") {
		t.Errorf("range check = %v", rg)
	}
	if m := byName["mean-amount"]; !m.GetPassed() || m.GetNullCount() != 1 {
		t.Errorf("statistic check = %v", m)
	}
	if a := byName["no-negative"]; a.GetPassed() || a.GetAssertionRowCount() != 3 {
		t.Errorf("assertion = %v", a)
	}
	if res.GetPassed() || res.GetScore() != 40 {
		t.Errorf("job pass and score = %v, %v; want false, 40", res.GetPassed(), res.GetScore())
	}
	dims := map[string]*pb.DataQualityDimensionResult{}
	for _, dr := range res.GetDimensions() {
		dims[dr.GetDimension().GetName()] = dr
	}
	if len(dims) != 4 || !dims["UNIQUENESS"].GetPassed() || dims["VALIDITY"].GetPassed() || dims["VALIDITY"].GetScore() != 0 || dims["ACCURACY"].GetScore() != 100 {
		t.Errorf("dimensions = %v", res.GetDimensions())
	}
	for _, c := range res.GetColumns() {
		if c.GetColumn() == "amount" && (c.GetPassed() || c.GetScore() != 50) {
			t.Errorf("amount column = %v; want 50", c)
		}
	}
	// ${data()} is the filtered rows; the row filter reaches every query.
	if q := wh.queried(`amount < 0`); len(q) != 1 || !strings.Contains(q[0], "FROM (SELECT * FROM `proj-a.sales.orders` AS t WHERE (status != 'test'))") {
		t.Errorf("assertion queries = %q", q)
	}
	if er := res.GetPostScanActionsResult().GetBigqueryExportResult(); er.GetState() != pb.DataQualityResult_PostScanActionsResult_BigQueryExportResult_SUCCEEDED {
		t.Errorf("export result = %v", er)
	}
	rows := wh.rows["proj-a.sales.dq_results"]
	if len(rows) != 5 {
		t.Fatalf("exported %d rows; want one per rule run", len(rows))
	}
	if r := rows[0]; r["data_quality_job_id"] != run.GetJob().GetName()[strings.LastIndex(run.GetJob().GetName(), "/")+1:] || r["job_rows_scanned"] != int64(10) {
		t.Errorf("exported row = %v", r)
	}
	if len(mail.sent) != 1 || mail.sent[0].to[0] != "owner@example.test" || !strings.Contains(mail.sent[0].text, "Score: 40.00") ||
		mail.sent[0].source != NotificationSource {
		t.Errorf("notification = %+v; want one report for the score under 90", mail.sent)
	}
	// The scan carries its latest result and execution status.
	after, _ := s.DataScans().GetDataScan(ctx, &pb.GetDataScanRequest{Name: sc.GetName(), View: pb.GetDataScanRequest_FULL})
	if after.GetDataQualityResult().GetScore() != 40 || after.GetExecutionStatus().GetLatestJobEndTime() == nil {
		t.Errorf("scan after its job = %v", after)
	}
	jobs, err := s.DataScans().ListDataScanJobs(ctx, &pb.ListDataScanJobsRequest{Parent: sc.GetName()})
	if err != nil || len(jobs.GetDataScanJobs()) != 1 || jobs.GetDataScanJobs()[0].GetDataQualityResult() != nil {
		t.Errorf("ListDataScanJobs = %v, %v; want one job in its BASIC view", jobs, err)
	}
	basic, _ := s.DataScans().GetDataScanJob(ctx, &pb.GetDataScanJobRequest{Name: run.GetJob().GetName()})
	if basic.GetDataQualityResult() != nil || basic.GetState() != pb.DataScanJob_SUCCEEDED {
		t.Errorf("GetDataScanJob(BASIC) = %v", basic)
	}
	// A failing job: BigQuery refuses a rule's SQL.
	wh.answer = func(sql string) (*Rows, error) {
		if strings.Contains(sql, "HAVING COUNT(*) = 1") {
			return nil, status.Error(codes.InvalidArgument, "Unrecognized name: idd")
		}
		return qualityAnswers(sql)
	}
	run2, err := s.DataScans().RunDataScan(ctx, &pb.RunDataScanRequest{Name: sc.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	s.WaitJobs()
	j2, _ := s.DataScans().GetDataScanJob(ctx, &pb.GetDataScanJobRequest{Name: run2.GetJob().GetName()})
	if j2.GetState() != pb.DataScanJob_FAILED || !strings.Contains(j2.GetMessage(), "Unrecognized name: idd") {
		t.Errorf("failed job = %v", j2)
	}
}

func TestDataScanJobCancelAndSchedule(t *testing.T) {
	ctx := context.Background()
	s, wh, _ := newScanServer(t)
	wh.block = make(chan struct{})
	sc := mkScan(t, s, "orders-dq", qualityScan(nonNull("id")))
	first, err := s.DataScans().RunDataScan(ctx, &pb.RunDataScanRequest{Name: sc.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.DataScans().RunDataScan(ctx, &pb.RunDataScanRequest{Name: sc.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	// The second waits for the first, PENDING; cancelling it ends it.
	if _, err := s.DataScans().CancelDataScanJob(ctx, &pb.CancelDataScanJobRequest{Name: second.GetJob().GetName()}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		j, _ := s.DataScans().GetDataScanJob(ctx, &pb.GetDataScanJobRequest{Name: first.GetJob().GetName()})
		if j.GetState() == pb.DataScanJob_RUNNING {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("first job = %v; want RUNNING", j)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := s.DataScans().CancelDataScanJob(ctx, &pb.CancelDataScanJobRequest{Name: first.GetJob().GetName()}); err != nil {
		t.Fatal(err)
	}
	s.WaitJobs()
	for _, n := range []string{first.GetJob().GetName(), second.GetJob().GetName()} {
		if j, _ := s.DataScans().GetDataScanJob(ctx, &pb.GetDataScanJobRequest{Name: n}); j.GetState() != pb.DataScanJob_CANCELLED || j.GetEndTime() == nil {
			t.Errorf("cancelled job = %v", j)
		}
	}
	// Cancelling a finished job is a no-op.
	if _, err := s.DataScans().CancelDataScanJob(ctx, &pb.CancelDataScanJobRequest{Name: first.GetJob().GetName()}); err != nil {
		t.Errorf("CancelDataScanJob(finished) = %v", err)
	}
	close(wh.block)
	wh.mu.Lock()
	wh.block = nil
	wh.mu.Unlock()

	// A scheduled scan: not run on demand; Tick runs it when due.
	sched := qualityScan(nonNull("id"))
	sched.ExecutionSpec = &pb.DataScan_ExecutionSpec{Trigger: &pb.Trigger{Mode: &pb.Trigger_Schedule_{Schedule: &pb.Trigger_Schedule{Cron: "TZ=America/New_York 0 * * * *"}}}}
	ssc := mkScan(t, s, "hourly", sched)
	if _, err := s.DataScans().RunDataScan(ctx, &pb.RunDataScanRequest{Name: ssc.GetName()}); code(err) != codes.FailedPrecondition {
		t.Errorf("RunDataScan(scheduled) = %v; want FAILED_PRECONDITION", err)
	}
	s.Tick()
	s.WaitJobs()
	if l, _ := s.DataScans().ListDataScanJobs(ctx, &pb.ListDataScanJobsRequest{Parent: ssc.GetName()}); len(l.GetDataScanJobs()) != 0 {
		t.Errorf("jobs before the hour = %v", l)
	}
	base := s.now()
	s.now = func() time.Time { return base.Add(61 * time.Minute) }
	s.Tick()
	s.WaitJobs()
	s.Tick() // not again within the same hour
	s.WaitJobs()
	l, _ := s.DataScans().ListDataScanJobs(ctx, &pb.ListDataScanJobsRequest{Parent: ssc.GetName()})
	if len(l.GetDataScanJobs()) != 1 || l.GetDataScanJobs()[0].GetState() != pb.DataScanJob_SUCCEEDED {
		t.Errorf("jobs after the hour = %v; want one SUCCEEDED", l)
	}

	// A one-time scan runs once when created, has no job, and is deleted
	// its TTL after it completes.
	ot := qualityScan(nonNull("id"))
	ot.ExecutionSpec = &pb.DataScan_ExecutionSpec{Trigger: &pb.Trigger{Mode: &pb.Trigger_OneTime_{OneTime: &pb.Trigger_OneTime{TtlAfterScanCompletion: durationpb.New(time.Hour)}}}}
	osc := mkScan(t, s, "once", ot)
	// The run is queued when the create operation finishes.
	s.WaitJobs()
	got, err := s.DataScans().GetDataScan(ctx, &pb.GetDataScanRequest{Name: osc.GetName(), View: pb.GetDataScanRequest_FULL})
	if err != nil || got.GetDataQualityResult() == nil || got.GetExecutionStatus().GetLatestJobEndTime() == nil {
		t.Fatalf("one-time scan after its run = %v, %v", got, err)
	}
	if _, err := s.DataScans().RunDataScan(ctx, &pb.RunDataScanRequest{Name: osc.GetName()}); code(err) != codes.FailedPrecondition {
		t.Errorf("RunDataScan(one-time) = %v; want FAILED_PRECONDITION", err)
	}
	if l, _ := s.DataScans().ListDataScanJobs(ctx, &pb.ListDataScanJobsRequest{Parent: osc.GetName()}); len(l.GetDataScanJobs()) != 0 {
		t.Errorf("one-time scan's jobs = %v; want none", l)
	}
	end := got.GetExecutionStatus().GetLatestJobEndTime().AsTime()
	s.now = func() time.Time { return end.Add(time.Hour + time.Second) }
	s.Tick()
	if _, err := s.DataScans().GetDataScan(ctx, &pb.GetDataScanRequest{Name: osc.GetName()}); code(err) != codes.NotFound {
		t.Errorf("one-time scan past its TTL = %v; want NOT_FOUND", err)
	}
}

func TestDataProfileJobAndRecommendedRules(t *testing.T) {
	ctx := context.Background()
	s, wh, _ := newScanServer(t)
	wh.answer = func(sql string) (*Rows, error) {
		one := func(v ...any) (*Rows, error) { return &Rows{Values: [][]any{v}}, nil }
		switch {
		case strings.HasPrefix(sql, "SELECT COUNT(*) FROM ("):
			return one(int64(4))
		case strings.Contains(sql, "ARRAY_LENGTH(`tags`)"):
			return one(int64(1))
		case strings.Contains(sql, "GROUP BY v"):
			switch {
			case strings.Contains(sql, "CAST(`status` AS STRING)"):
				return &Rows{Values: [][]any{{"open", int64(3)}, {"closed", int64(1)}}}, nil
			case strings.Contains(sql, "CAST(`id` AS STRING)"):
				return &Rows{Values: [][]any{{"1", int64(1)}, {"2", int64(1)}, {"3", int64(1)}, {"4", int64(1)}}}, nil
			}
			return &Rows{}, nil
		case strings.Contains(sql, "LENGTH(`status`)"):
			return one(int64(0), int64(2), int64(4), int64(6), 5.0)
		case strings.Contains(sql, "APPROX_QUANTILES(`id`, 4)"):
			return one(int64(0), int64(4), 2.5, 1.29, int64(1), int64(4), []any{int64(1), int64(1), int64(2), int64(3), int64(4)})
		case strings.Contains(sql, "APPROX_QUANTILES(CAST(`amount` AS FLOAT64), 4)"):
			return one(int64(2), int64(2), 7.5, 3.5, 5.0, 10.0, []any{5.0, 5.0, 5.0, 10.0, 10.0})
		case strings.Contains(sql, "COUNTIF(`created` IS NULL)"):
			return one(int64(0), int64(4))
		}
		return one(int64(0), int64(0))
	}
	d := &pb.DataScan{Data: &pb.DataSource{Source: &pb.DataSource_Resource{Resource: scanTable}},
		Spec: &pb.DataScan_DataProfileSpec{DataProfileSpec: &pb.DataProfileSpec{ExcludeFields: &pb.DataProfileSpec_SelectedFields{FieldNames: []string{"created"}},
			PostScanActions: &pb.DataProfileSpec_PostScanActions{BigqueryExport: &pb.DataProfileSpec_PostScanActions_BigQueryExport{
				ResultsTable: "//bigquery.googleapis.com/projects/proj-a/datasets/sales/tables/profiles"}}}}}
	sc := mkScan(t, s, "orders-profile", d)
	if sc.GetType() != pb.DataScanType_DATA_PROFILE {
		t.Errorf("type = %v", sc.GetType())
	}
	if _, err := s.DataScans().GenerateDataQualityRules(ctx, &pb.GenerateDataQualityRulesRequest{Name: sc.GetName()}); code(err) != codes.FailedPrecondition {
		t.Errorf("GenerateDataQualityRules before a job = %v; want FAILED_PRECONDITION", err)
	}
	run, err := s.DataScans().RunDataScan(ctx, &pb.RunDataScanRequest{Name: sc.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	s.WaitJobs()
	j, _ := s.DataScans().GetDataScanJob(ctx, &pb.GetDataScanJobRequest{Name: run.GetJob().GetName(), View: pb.GetDataScanJobRequest_FULL})
	if j.GetState() != pb.DataScanJob_SUCCEEDED {
		t.Fatalf("profile job = %v", j)
	}
	p := j.GetDataProfileResult()
	fields := map[string]*pb.DataProfileResult_Profile_Field{}
	for _, f := range p.GetProfile().GetFields() {
		fields[f.GetName()] = f
	}
	if p.GetRowCount() != 4 || len(fields) != 4 || fields["created"] != nil {
		t.Fatalf("profile = %v; want id, status, amount and tags (created excluded)", p)
	}
	id := fields["id"].GetProfile()
	if id.GetNullRatio() != 0 || id.GetDistinctRatio() != 1 || id.GetIntegerProfile().GetMin() != 1 || id.GetIntegerProfile().GetMax() != 4 ||
		len(id.GetIntegerProfile().GetQuartiles()) != 3 || id.GetIntegerProfile().GetQuartiles()[1] != 2 || len(id.GetTopNValues()) != 4 {
		t.Errorf("id's profile = %v", id)
	}
	st := fields["status"].GetProfile()
	if st.GetStringProfile().GetMaxLength() != 6 || st.GetTopNValues()[0].GetValue() != "open" || st.GetTopNValues()[0].GetRatio() != 0.75 {
		t.Errorf("status's profile = %v", st)
	}
	if am := fields["amount"].GetProfile(); am.GetNullRatio() != 0.5 || am.GetDoubleProfile().GetMax() != 10 || len(am.GetDoubleProfile().GetQuartiles()) != 3 {
		t.Errorf("amount's profile = %v", am)
	}
	if tg := fields["tags"]; tg.GetMode() != "REPEATED" || tg.GetProfile().GetNullRatio() != 0.25 || tg.GetProfile().GetFieldInfo() != nil {
		t.Errorf("tags's profile = %v", tg)
	}
	if rows := wh.rows["proj-a.sales.profiles"]; len(rows) != 4 {
		t.Errorf("exported %d profile rows; want one per field", len(rows))
	}
	gen, err := s.DataScans().GenerateDataQualityRules(ctx, &pb.GenerateDataQualityRulesRequest{Name: sc.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, r := range gen.GetRule() {
		k, _ := kindOf(r)
		kinds = append(kinds, r.GetColumn()+":"+k.name)
	}
	want := "id:Null Check,id:Uniqueness Check,id:Range Check,status:Null Check,status:Set Check,amount:Range Check"
	if strings.Join(kinds, ",") != want {
		t.Errorf("recommended rules = %s; want %s", strings.Join(kinds, ","), want)
	}
	byJob, err := s.DataScans().GenerateDataQualityRules(ctx, &pb.GenerateDataQualityRulesRequest{Name: run.GetJob().GetName()})
	if err != nil || len(byJob.GetRule()) != len(gen.GetRule()) {
		t.Errorf("GenerateDataQualityRules(job) = %v, %v", byJob, err)
	}
	// A sampled profile of under 100 rows fails.
	upd := proto2(d)
	upd.Name = sc.GetName()
	upd.GetDataProfileSpec().SamplingPercent = 50
	op, err := s.DataScans().UpdateDataScan(ctx, &pb.UpdateDataScanRequest{DataScan: upd, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"data_profile_spec"}}})
	if err != nil {
		t.Fatal(err)
	}
	done(t, s, op)
	run2, _ := s.DataScans().RunDataScan(ctx, &pb.RunDataScanRequest{Name: sc.GetName()})
	s.WaitJobs()
	j2, _ := s.DataScans().GetDataScanJob(ctx, &pb.GetDataScanJobRequest{Name: run2.GetJob().GetName()})
	if j2.GetState() != pb.DataScanJob_FAILED || !strings.Contains(j2.GetMessage(), "at least 100 records") {
		t.Errorf("sampled job of 4 rows = %v", j2)
	}
	if q := wh.queried("FARM_FINGERPRINT"); len(q) == 0 || !strings.Contains(q[0], "< 50000") {
		t.Errorf("sampled queries = %q", q)
	}
}

func TestDataScanReset(t *testing.T) {
	s, _, _ := newScanServer(t)
	sc := mkScan(t, s, "orders-dq", qualityScan(nonNull("id")))
	if _, err := s.DataScans().RunDataScan(context.Background(), &pb.RunDataScanRequest{Name: sc.GetName()}); err != nil {
		t.Fatal(err)
	}
	s.WaitJobs()
	if err := s.ResetProject("proj-a"); err != nil {
		t.Fatal(err)
	}
	if l, err := s.DataScans().ListDataScans(context.Background(), &pb.ListDataScansRequest{Parent: parent}); err != nil || len(l.GetDataScans()) != 0 {
		t.Errorf("ListDataScans after reset = %v, %v", l, err)
	}
}

func proto2(d *pb.DataScan) *pb.DataScan {
	return &pb.DataScan{Data: d.GetData(), Spec: &pb.DataScan_DataProfileSpec{DataProfileSpec: &pb.DataProfileSpec{
		ExcludeFields: d.GetDataProfileSpec().GetExcludeFields(), PostScanActions: d.GetDataProfileSpec().GetPostScanActions()}}}
}

// TestDataScanJobsRecoveredAfterRestart: a job left RUNNING by a stopped
// instance ends FAILED; a PENDING one runs.
func TestDataScanJobsRecoveredAfterRestart(t *testing.T) {
	st := store.NewMemory()
	s := NewServer(st, fakeProjects{"proj-a": 1234})
	wh := newFakeWarehouse()
	wh.tables["proj-a.sales.orders"] = ordersTable()
	s.SetWarehouse(wh)
	sc := mkScan(t, s, "orders-dq", qualityScan(nonNull("id")))
	r := scanRef{project: "proj-a", location: "us-central1", id: "orders-dq"}
	now := s.ts()
	for id, state := range map[string]pb.DataScanJob_State{"lost": pb.DataScanJob_RUNNING, "queued": pb.DataScanJob_PENDING} {
		j := &pb.DataScanJob{Name: sc.GetName() + "/jobs/" + id, CreateTime: now, StartTime: now, State: state, Type: pb.DataScanType_DATA_QUALITY}
		if err := s.save(r.jobKey(id), j); err != nil {
			t.Fatal(err)
		}
	}
	// A new server over the same store, as `up` makes after a stop.
	s2 := NewServer(st, fakeProjects{"proj-a": 1234})
	s2.SetWarehouse(wh)
	t.Cleanup(s2.Close)
	s2.RecoverJobs()
	s2.WaitJobs()
	for id, want := range map[string]pb.DataScanJob_State{"lost": pb.DataScanJob_FAILED, "queued": pb.DataScanJob_SUCCEEDED} {
		j, err := s2.DataScans().GetDataScanJob(context.Background(), &pb.GetDataScanJobRequest{Name: sc.GetName() + "/jobs/" + id})
		if err != nil || j.GetState() != want {
			t.Errorf("job %s after a restart = %v, %v; want %v", id, j, err, want)
		}
	}
}
