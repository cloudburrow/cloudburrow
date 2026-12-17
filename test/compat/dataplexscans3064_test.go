//go:build compat

package compat

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	pb "cloud.google.com/go/dataplex/apiv1/dataplexpb"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// The Dataplex data scans' tests (#3064) need BigQuery and the Resource
// Manager port beside it: the emulators shard's BIGQUERY and
// BIGQUERY_RESOURCEMANAGER, or a developer's instance's RESOURCEMANAGER.

// scanOrder is a row of the scanned table: 200 of them, ids 1 to 200;
// status "closed" for every third, "open" otherwise, null for every 50th;
// amount id mod 100, -1 for every 40th; created an hour per id.
type scanOrder struct {
	ID      int64               `bigquery:"id"`
	Status  bigquery.NullString `bigquery:"status"`
	Amount  float64             `bigquery:"amount"`
	Created time.Time           `bigquery:"created"`
	Tags    []string            `bigquery:"tags"`
}

var scanBase = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func scanOrders(from, to int64) []*scanOrder {
	var out []*scanOrder
	for id := from; id <= to; id++ {
		o := &scanOrder{ID: id, Amount: float64(id % 100), Created: scanBase.Add(time.Duration(id) * time.Hour)}
		switch {
		case id%50 == 0:
		case id%3 == 0:
			o.Status = bigquery.NullString{StringVal: "closed", Valid: true}
		default:
			o.Status = bigquery.NullString{StringVal: "open", Valid: true}
		}
		if id%40 == 0 {
			o.Amount = -1
		}
		if id%2 == 0 {
			o.Tags = []string{"even"}
		}
		out = append(out, o)
	}
	return out
}

// seedScanTable makes a dataset of its own with the orders table.
func seedScanTable(t *testing.T, h *Harness, c *bigquery.Client, name string) (*bigquery.Dataset, *bigquery.Table) {
	t.Helper()
	ds := c.Dataset(name)
	if err := ds.Create(h.Context(), &bigquery.DatasetMetadata{Location: "US"}); err != nil {
		t.Fatalf("create dataset: %v", err)
	}
	t.Cleanup(func() { _ = ds.DeleteWithContents(context.WithoutCancel(h.Context())) })
	schema, err := bigquery.InferSchema(scanOrder{})
	if err != nil {
		t.Fatal(err)
	}
	schema[0].Required = true
	tbl := ds.Table("orders")
	if err := tbl.Create(h.Context(), &bigquery.TableMetadata{Schema: schema}); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if err := tbl.Inserter().Put(h.Context(), scanOrders(1, 200)); err != nil {
		t.Fatalf("insert: %v", err)
	}
	return ds, tbl
}

// dataScanFixture is the clients and the table a data scan test needs.
type dataScanFixture struct {
	bq       *bigquery.Client
	project  string
	dataset  string
	resource string
	clients  map[string]dataplexClients
}

func newDataScanFixture(t *testing.T, h *Harness, tag string) dataScanFixture {
	t.Helper()
	bq, project := bigqueryClient(t, h)
	ep := shardEndpoint(h, "CLOUDBURROW_TEST_BIGQUERY_RESOURCEMANAGER", EnvResourceManager)
	dataset := fmt.Sprintf("dp3064_%s_%d", tag, time.Now().UnixNano()%1e9)
	seedScanTable(t, h, bq, dataset)
	return dataScanFixture{bq: bq, project: project, dataset: dataset,
		resource: "//bigquery.googleapis.com/projects/" + project + "/datasets/" + dataset + "/tables/orders",
		clients:  newDataplexClientsAt(t, h, ep)}
}

func (f dataScanFixture) count(t *testing.T, ctx context.Context, sql string) int64 {
	t.Helper()
	it, err := f.bq.Query(sql).Read(ctx)
	if err != nil {
		t.Fatalf("query %s: %v", sql, err)
	}
	var row []bigquery.Value
	if err := it.Next(&row); err != nil {
		t.Fatalf("query %s: %v", sql, err)
	}
	n, _ := row[0].(int64)
	return n
}

// runScan runs an on-demand scan and waits for its job to end.
func runScan(t *testing.T, ctx context.Context, c dataplexClients, name string) *pb.DataScanJob {
	t.Helper()
	r, err := c.scans.RunDataScan(ctx, &pb.RunDataScanRequest{Name: name})
	if err != nil {
		t.Fatalf("RunDataScan(%s): %v", name, err)
	}
	if r.GetJob().GetState() != pb.DataScanJob_PENDING && r.GetJob().GetState() != pb.DataScanJob_RUNNING {
		t.Errorf("RunDataScan's job = %v; want PENDING", r.GetJob())
	}
	return waitScanJob(t, ctx, c, r.GetJob().GetName())
}

func waitScanJob(t *testing.T, ctx context.Context, c dataplexClients, name string) *pb.DataScanJob {
	t.Helper()
	deadline := time.Now().Add(4 * time.Minute)
	for {
		j, err := c.scans.GetDataScanJob(ctx, &pb.GetDataScanJobRequest{Name: name, View: pb.GetDataScanJobRequest_FULL})
		if err != nil {
			t.Fatalf("GetDataScanJob(%s): %v", name, err)
		}
		switch j.GetState() {
		case pb.DataScanJob_SUCCEEDED, pb.DataScanJob_FAILED, pb.DataScanJob_CANCELLED:
			return j
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s still %v after 4 minutes", name, j.GetState())
		}
		time.Sleep(time.Second)
	}
}

func createScan(t *testing.T, ctx context.Context, c dataplexClients, parent, id string, d *pb.DataScan) *pb.DataScan {
	t.Helper()
	op, err := c.scans.CreateDataScan(ctx, &pb.CreateDataScanRequest{Parent: parent, DataScanId: id, DataScan: d})
	if err != nil {
		t.Fatalf("CreateDataScan(%s): %v", id, err)
	}
	got, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateDataScan(%s)'s operation: %v", id, err)
	}
	t.Cleanup(func() {
		if op, err := c.scans.DeleteDataScan(context.WithoutCancel(ctx), &pb.DeleteDataScanRequest{Name: got.GetName()}); err == nil {
			_ = op.Wait(context.WithoutCancel(ctx))
		}
	})
	return got
}

// covers: google.cloud.dataplex.v1.DataScanService/CreateDataScan, google.cloud.dataplex.v1.DataScanService/GetDataScan, google.cloud.dataplex.v1.DataScanService/ListDataScans, google.cloud.dataplex.v1.DataScanService/UpdateDataScan, google.cloud.dataplex.v1.DataScanService/DeleteDataScan, google.cloud.dataplex.v1.DataScanService/RunDataScan, google.cloud.dataplex.v1.DataScanService/GetDataScanJob, google.cloud.dataplex.v1.DataScanService/ListDataScanJobs, google.cloud.dataplex.v1.DataScanService/CancelDataScanJob
//
// TestDataplexDataQualityScans (#3064), with cloud.google.com/go/dataplex
// over gRPC and JSON and cloud.google.com/go/bigquery: a data quality scan
// of a 200-row BigQuery table with one rule of each kind (null, range
// with a threshold, set and regex ignoring nulls, uniqueness, statistic,
// SQL row, SQL aggregate and SQL assertion with a debug query) and a row
// filter, run on demand: each rule's counts and verdict, the failing rows
// query BigQuery runs to the failing rows, the score and dimensions, and
// the results exported to a BigQuery table it created and the
// notification report of a score under its threshold mailed; jobs run
// one at a time, and a pending one cancelled ends CANCELLED; a sampled scan
// scans a stable sample; an incremental scan scans only the rows newer
// than its last job's; created, read in both views, listed, updated by
// mask and deleted, with Google's refusals: a taken ID, a missing table,
// no rules, a threshold on an aggregate rule, a sampling percentage with
// four decimals, a change of the data source, and RunDataScan of a
// scheduled scan; and a scheduled scan runs on its own.
func TestDataplexDataQualityScans(t *testing.T) {
	h := New(t)
	ctx := h.ContextWithin(4 * time.Minute) // the scheduled scan runs within a minute and five seconds
	f := newDataScanFixture(t, h, "dq")
	parent := "projects/" + f.project + "/locations/us-central1"
	rules := []*pb.DataQualityRule{
		{Name: "status-present", Column: "status", Dimension: "COMPLETENESS",
			RuleType: &pb.DataQualityRule_NonNullExpectation_{NonNullExpectation: &pb.DataQualityRule_NonNullExpectation{}}},
		{Name: "id-unique", Column: "id", Dimension: "UNIQUENESS",
			RuleType: &pb.DataQualityRule_UniquenessExpectation_{UniquenessExpectation: &pb.DataQualityRule_UniquenessExpectation{}}},
		{Name: "amount-range", Column: "amount", Dimension: "VALIDITY", Threshold: 0.9,
			RuleType: &pb.DataQualityRule_RangeExpectation_{RangeExpectation: &pb.DataQualityRule_RangeExpectation{MinValue: "0", MaxValue: "100"}}},
		{Name: "status-set", Column: "status", Dimension: "VALIDITY", IgnoreNull: true,
			RuleType: &pb.DataQualityRule_SetExpectation_{SetExpectation: &pb.DataQualityRule_SetExpectation{Values: []string{"open", "closed"}}}},
		{Name: "status-regex", Column: "status", Dimension: "VALIDITY", IgnoreNull: true,
			RuleType: &pb.DataQualityRule_RegexExpectation_{RegexExpectation: &pb.DataQualityRule_RegexExpectation{Regex: "^(open|closed)$"}}},
		{Name: "amount-mean", Column: "amount", Dimension: "ACCURACY",
			RuleType: &pb.DataQualityRule_StatisticRangeExpectation_{StatisticRangeExpectation: &pb.DataQualityRule_StatisticRangeExpectation{
				Statistic: pb.DataQualityRule_StatisticRangeExpectation_MEAN, MinValue: "0", MaxValue: "100"}}},
		{Name: "amount-positive", Dimension: "VALIDITY", Threshold: 0.99,
			RuleType: &pb.DataQualityRule_RowConditionExpectation_{RowConditionExpectation: &pb.DataQualityRule_RowConditionExpectation{SqlExpression: "amount >= 0"}}},
		{Name: "enough-rows", Dimension: "VOLUME",
			RuleType: &pb.DataQualityRule_TableConditionExpectation_{TableConditionExpectation: &pb.DataQualityRule_TableConditionExpectation{SqlExpression: "COUNT(*) >= 150"}}},
		{Name: "no-negatives", Dimension: "VALIDITY",
			RuleType:     &pb.DataQualityRule_SqlAssertion_{SqlAssertion: &pb.DataQualityRule_SqlAssertion{SqlStatement: "SELECT * FROM ${data()} WHERE amount < 0"}},
			DebugQueries: []*pb.DataQualityRule_DebugQuery{{SqlStatement: "SELECT COUNT(*) AS negatives, MIN(id) AS first_id FROM ${data()} WHERE amount < 0"}}},
	}
	resultsTable := "//bigquery.googleapis.com/projects/" + f.project + "/datasets/" + f.dataset + "/tables/dq_results"
	mailbox := consoleAddr(t, h)
	for transport, c := range f.clients {
		t.Run(transport, func(t *testing.T) {
			suffix := fmt.Sprintf("%s%d", transport[:1], time.Now().UnixNano()%1e6)
			src := &pb.DataSource{Source: &pb.DataSource_Resource{Resource: f.resource}}
			owner := "owner-" + suffix + "@example.test"
			spec := &pb.DataQualitySpec{Rules: rules, RowFilter: "id <= 190",
				PostScanActions: &pb.DataQualitySpec_PostScanActions{BigqueryExport: &pb.DataQualitySpec_PostScanActions_BigQueryExport{ResultsTable: resultsTable},
					NotificationReport: &pb.DataQualitySpec_PostScanActions_NotificationReport{
						Recipients:            &pb.DataQualitySpec_PostScanActions_Recipients{Emails: []string{owner}},
						ScoreThresholdTrigger: &pb.DataQualitySpec_PostScanActions_ScoreThresholdTrigger{ScoreThreshold: 90}}}}
			id := "dq-" + suffix
			sc := createScan(t, ctx, c, parent, id, &pb.DataScan{DisplayName: "Orders " + suffix, Labels: map[string]string{"team": "sales"}, Data: src,
				Spec: &pb.DataScan_DataQualitySpec{DataQualitySpec: spec}})
			if sc.GetName() != parent+"/dataScans/"+id || sc.GetState() != pb.State_ACTIVE || sc.GetType() != pb.DataScanType_DATA_QUALITY ||
				sc.GetExecutionSpec().GetTrigger().GetOnDemand() == nil {
				t.Errorf("the scan is %v", sc)
			}
			// "If the table doesn't exist, it is created when the scan is created."
			if _, err := f.bq.Dataset(f.dataset).Table("dq_results").Metadata(ctx); err != nil {
				t.Errorf("the results table: %v", err)
			}
			for _, bad := range []struct {
				name string
				id   string
				d    *pb.DataScan
				want codes.Code
			}{
				{"taken ID", id, &pb.DataScan{Data: src, Spec: &pb.DataScan_DataQualitySpec{DataQualitySpec: &pb.DataQualitySpec{Rules: rules[:1]}}}, codes.AlreadyExists},
				{"missing table", "x-" + suffix, &pb.DataScan{Data: &pb.DataSource{Source: &pb.DataSource_Resource{Resource: f.resource + "-gone"}},
					Spec: &pb.DataScan_DataQualitySpec{DataQualitySpec: &pb.DataQualitySpec{Rules: rules[:1]}}}, codes.InvalidArgument},
				{"no rules", "x-" + suffix, &pb.DataScan{Data: src, Spec: &pb.DataScan_DataQualitySpec{DataQualitySpec: &pb.DataQualitySpec{}}}, codes.InvalidArgument},
				{"threshold on an aggregate rule", "x-" + suffix, &pb.DataScan{Data: src, Spec: &pb.DataScan_DataQualitySpec{DataQualitySpec: &pb.DataQualitySpec{
					Rules: []*pb.DataQualityRule{{Dimension: "VOLUME", Threshold: 0.5, RuleType: rules[7].GetRuleType()}}}}}, codes.InvalidArgument},
				{"four decimals", "x-" + suffix, &pb.DataScan{Data: src, Spec: &pb.DataScan_DataQualitySpec{DataQualitySpec: &pb.DataQualitySpec{
					Rules: rules[:1], SamplingPercent: 10.0005}}}, codes.InvalidArgument},
			} {
				op, err := c.scans.CreateDataScan(ctx, &pb.CreateDataScanRequest{Parent: parent, DataScanId: bad.id, DataScan: bad.d})
				if err == nil {
					_, err = op.Wait(ctx)
				}
				if quotaCode(err) != bad.want {
					t.Errorf("CreateDataScan(%s) = %v; want %v", bad.name, err, bad.want)
				}
			}

			j := runScan(t, ctx, c, sc.GetName())
			if j.GetState() != pb.DataScanJob_SUCCEEDED {
				t.Fatalf("the job is %v", j)
			}
			res := j.GetDataQualityResult()
			if res.GetRowCount() != 190 || len(res.GetRules()) != len(rules) {
				t.Fatalf("result = %v; want 190 rows and %d rules", res, len(rules))
			}
			got := map[string]*pb.DataQualityRuleResult{}
			for _, rr := range res.GetRules() {
				got[rr.GetRule().GetName()] = rr
			}
			// Ids 1 to 190: 3 null statuses (50, 100, 150), 4 negative
			// amounts (40, 80, 120, 160).
			for name, want := range map[string]struct {
				passed               bool
				evaluated, ok, nulls int64
			}{
				"status-present":  {false, 190, 187, 3},
				"id-unique":       {true, 190, 190, 0},
				"amount-range":    {true, 190, 186, 0},
				"status-set":      {true, 187, 187, 3},
				"status-regex":    {true, 187, 187, 3},
				"amount-positive": {false, 190, 186, 0},
			} {
				rr := got[name]
				if rr.GetPassed() != want.passed || rr.GetEvaluatedCount() != want.evaluated || rr.GetPassedCount() != want.ok || rr.GetNullCount() != want.nulls {
					t.Errorf("rule %s = passed %v, evaluated %d, passed %d, null %d; want %+v", name, rr.GetPassed(), rr.GetEvaluatedCount(),
						rr.GetPassedCount(), rr.GetNullCount(), want)
				}
				if !want.passed && rr.GetFailingRowsQuery() == "" {
					t.Errorf("rule %s failed without a failing rows query", name)
				}
			}
			if !got["amount-mean"].GetPassed() || !got["enough-rows"].GetPassed() {
				t.Errorf("aggregate rules = %v, %v; want both passed", got["amount-mean"], got["enough-rows"])
			}
			neg := got["no-negatives"]
			if neg.GetPassed() || neg.GetAssertionRowCount() != 4 {
				t.Errorf("the assertion = %v; want failed with 4 rows", neg)
			}
			if sets := neg.GetDebugQueriesResultSets(); len(sets) != 1 || len(sets[0].GetResults()) != 2 ||
				sets[0].GetResults()[0].GetName() != "negatives" || sets[0].GetResults()[0].GetValue() != "4" || sets[0].GetResults()[1].GetValue() != "40" {
				t.Errorf("the debug query's results = %v", sets)
			}
			// The failing rows query returns the failing rows.
			if n := f.count(t, ctx, "SELECT COUNT(*) FROM ("+strings.TrimSuffix(got["status-present"].GetFailingRowsQuery(), ";")+")"); n != 3 {
				t.Errorf("the null check's failing rows query returns %d rows; want 3: %s", n, got["status-present"].GetFailingRowsQuery())
			}
			if n := f.count(t, ctx, "SELECT COUNT(*) FROM ("+strings.TrimSuffix(got["amount-positive"].GetFailingRowsQuery(), ";")+")"); n != 4 {
				t.Errorf("the SQL row check's failing rows query returns %d rows; want 4", n)
			}
			if res.GetPassed() || fmt.Sprintf("%.2f", res.GetScore()) != "66.67" {
				t.Errorf("the job's pass and score = %v, %v; want false, 66.67 (6 of 9)", res.GetPassed(), res.GetScore())
			}
			dims := map[string]*pb.DataQualityDimensionResult{}
			for _, d := range res.GetDimensions() {
				dims[d.GetDimension().GetName()] = d
			}
			if len(dims) != 5 || dims["COMPLETENESS"].GetPassed() || !dims["UNIQUENESS"].GetPassed() || fmt.Sprintf("%.2f", dims["VALIDITY"].GetScore()) != "60.00" {
				t.Errorf("dimensions = %v", res.GetDimensions())
			}
			if er := res.GetPostScanActionsResult().GetBigqueryExportResult(); er.GetState() != pb.DataQualityResult_PostScanActionsResult_BigQueryExportResult_SUCCEEDED {
				t.Errorf("the export = %v", er)
			}
			// The score under 90 sends the notification report, to the
			// instance's mail sink.
			if m := waitMail(t, mailbox, owner, "Dataplex data quality scan "+id, 30*time.Second); !strings.Contains(m.Text, "Score: 66.67") ||
				!strings.Contains(m.Text, "Rule no-negatives (VALIDITY, column -): failed") {
				t.Errorf("the notification report = %+v", m)
			}
			jobID := j.GetName()[strings.LastIndex(j.GetName(), "/")+1:]
			if n := f.count(t, ctx, fmt.Sprintf("SELECT COUNT(*) FROM `%s.%s.dq_results` WHERE data_quality_job_id = '%s' AND job_rows_scanned = 190", f.project, f.dataset, jobID)); n != int64(len(rules)) {
				t.Errorf("the results table has %d rows of the job; want one per rule", n)
			}
			if n := f.count(t, ctx, fmt.Sprintf("SELECT COUNT(*) FROM `%s.%s.dq_results` WHERE data_quality_job_id = '%s' AND rule_name = 'no-negatives' AND rule_passed = FALSE AND data_quality_scan.data_scan_id = '%s' AND JSON_VALUE(job_labels, '$.team') = 'sales'", f.project, f.dataset, jobID, id)); n != 1 {
				t.Errorf("the assertion's exported row is missing or wrong")
			}

			full, err := c.scans.GetDataScan(ctx, &pb.GetDataScanRequest{Name: sc.GetName(), View: pb.GetDataScanRequest_FULL})
			if err != nil || full.GetDataQualityResult().GetRowCount() != 190 || full.GetExecutionStatus().GetLatestJobEndTime() == nil || len(full.GetDataQualitySpec().GetRules()) != len(rules) {
				t.Errorf("GetDataScan(FULL) = %v, %v", full, err)
			}
			basic, err := c.scans.GetDataScan(ctx, &pb.GetDataScanRequest{Name: sc.GetName()})
			if err != nil || basic.GetDataQualitySpec() != nil || basic.GetDataQualityResult() != nil {
				t.Errorf("GetDataScan(BASIC) = %v, %v; want no spec or result", basic, err)
			}
			jobs := c.scans.ListDataScanJobs(ctx, &pb.ListDataScanJobsRequest{Parent: sc.GetName()})
			if first, err := jobs.Next(); err != nil || first.GetName() != j.GetName() || first.GetDataQualityResult() != nil {
				t.Errorf("ListDataScanJobs = %v, %v", first, err)
			}
			if bj, err := c.scans.GetDataScanJob(ctx, &pb.GetDataScanJobRequest{Name: j.GetName()}); err != nil || bj.GetDataQualityResult() != nil || bj.GetState() != pb.DataScanJob_SUCCEEDED {
				t.Errorf("GetDataScanJob(BASIC) = %v, %v", bj, err)
			}
			found := false
			it := c.scans.ListDataScans(ctx, &pb.ListDataScansRequest{Parent: parent})
			for {
				s, err := it.Next()
				if errors.Is(err, iterator.Done) {
					break
				}
				if err != nil {
					t.Fatalf("ListDataScans: %v", err)
				}
				found = found || s.GetName() == sc.GetName()
			}
			if !found {
				t.Errorf("ListDataScans does not list %s", sc.GetName())
			}

			// Jobs of a scan run one at a time: the third of three started
			// together is still PENDING when it is cancelled, and ends
			// CANCELLED; the two before it succeed.
			var queued []string
			for range 3 {
				r, err := c.scans.RunDataScan(ctx, &pb.RunDataScanRequest{Name: sc.GetName()})
				if err != nil {
					t.Fatalf("RunDataScan: %v", err)
				}
				queued = append(queued, r.GetJob().GetName())
			}
			if _, err := c.scans.CancelDataScanJob(ctx, &pb.CancelDataScanJobRequest{Name: queued[2]}); err != nil {
				t.Fatalf("CancelDataScanJob: %v", err)
			}
			for i, n := range queued {
				want := pb.DataScanJob_SUCCEEDED
				if i == 2 {
					want = pb.DataScanJob_CANCELLED
				}
				if j := waitScanJob(t, ctx, c, n); j.GetState() != want {
					t.Errorf("job %d of 3 = %v; want %v", i+1, j.GetState(), want)
				}
			}

			// Update: a 50% sample of the same rows, stable from job to job.
			sampled := &pb.DataQualitySpec{Rules: rules[:2], SamplingPercent: 50}
			uop, err := c.scans.UpdateDataScan(ctx, &pb.UpdateDataScanRequest{DataScan: &pb.DataScan{Name: sc.GetName(), Description: "sampled",
				Spec: &pb.DataScan_DataQualitySpec{DataQualitySpec: sampled}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description", "data_quality_spec"}}})
			if err != nil {
				t.Fatalf("UpdateDataScan: %v", err)
			}
			if u, err := uop.Wait(ctx); err != nil || u.GetDescription() != "sampled" || len(u.GetDataQualitySpec().GetRules()) != 2 {
				t.Errorf("the updated scan = %v, %v", u, err)
			}
			s1, s2 := runScan(t, ctx, c, sc.GetName()), runScan(t, ctx, c, sc.GetName())
			n1, n2 := s1.GetDataQualityResult().GetRowCount(), s2.GetDataQualityResult().GetRowCount()
			if s1.GetState() != pb.DataScanJob_SUCCEEDED || n1 < 50 || n1 > 150 || n1 != n2 {
				t.Errorf("sampled jobs scanned %d and %d rows (%v); want the same sample of about 100", n1, n2, s1.GetMessage())
			}
			if _, err := c.scans.UpdateDataScan(ctx, &pb.UpdateDataScanRequest{DataScan: &pb.DataScan{Name: sc.GetName(),
				Data: &pb.DataSource{Source: &pb.DataSource_Resource{Resource: f.resource + "2"}}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}}); quotaCode(err) != codes.InvalidArgument {
				t.Errorf("UpdateDataScan(data) = %v; want INVALID_ARGUMENT", err)
			}

			dop, err := c.scans.DeleteDataScan(ctx, &pb.DeleteDataScanRequest{Name: sc.GetName()})
			if err != nil {
				t.Fatalf("DeleteDataScan: %v", err)
			}
			if err := dop.Wait(ctx); err != nil {
				t.Fatalf("DeleteDataScan's operation: %v", err)
			}
			if _, err := c.scans.GetDataScan(ctx, &pb.GetDataScanRequest{Name: sc.GetName()}); quotaCode(err) != codes.NotFound {
				t.Errorf("GetDataScan(deleted) = %v; want NOT_FOUND", err)
			}
		})
	}

	c := f.clients["grpc"]
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	src := &pb.DataSource{Source: &pb.DataSource_Resource{Resource: f.resource}}
	// Incremental: the second job scans only the rows added since the first.
	inc := createScan(t, ctx, c, parent, "inc-"+suffix, &pb.DataScan{Data: src,
		ExecutionSpec: &pb.DataScan_ExecutionSpec{Incremental: &pb.DataScan_ExecutionSpec_Field{Field: "created"}},
		Spec:          &pb.DataScan_DataQualitySpec{DataQualitySpec: &pb.DataQualitySpec{Rules: rules[1:2]}}})
	j1 := runScan(t, ctx, c, inc.GetName())
	if j1.GetDataQualityResult().GetRowCount() != 200 || j1.GetDataQualityResult().GetScannedData().GetIncrementalField().GetField() != "created" {
		t.Errorf("the first incremental job = %v", j1)
	}
	if err := f.bq.Dataset(f.dataset).Table("orders").Inserter().Put(ctx, scanOrders(201, 210)); err != nil {
		t.Fatal(err)
	}
	j2 := runScan(t, ctx, c, inc.GetName())
	if r := j2.GetDataQualityResult(); r.GetRowCount() != 10 || r.GetScannedData().GetIncrementalField().GetStart() <= j1.GetDataQualityResult().GetScannedData().GetIncrementalField().GetEnd() {
		t.Errorf("the second incremental job = %v; want the 10 new rows, after the first's end %s", j2, j1.GetDataQualityResult().GetScannedData().GetIncrementalField().GetEnd())
	}
	// A scheduled scan is not run on demand; it runs every minute.
	sched := createScan(t, ctx, c, parent, "sched-"+suffix, &pb.DataScan{Data: src,
		ExecutionSpec: &pb.DataScan_ExecutionSpec{Trigger: &pb.Trigger{Mode: &pb.Trigger_Schedule_{Schedule: &pb.Trigger_Schedule{Cron: "TZ=America/New_York * * * * *"}}}},
		Spec:          &pb.DataScan_DataQualitySpec{DataQualitySpec: &pb.DataQualitySpec{Rules: rules[1:2]}}})
	if _, err := c.scans.RunDataScan(ctx, &pb.RunDataScanRequest{Name: sched.GetName()}); quotaCode(err) != codes.FailedPrecondition {
		t.Errorf("RunDataScan(scheduled) = %v; want FAILED_PRECONDITION", err)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		first, err := c.scans.ListDataScanJobs(ctx, &pb.ListDataScanJobsRequest{Parent: sched.GetName()}).Next()
		if err == nil {
			if j := waitScanJob(t, ctx, c, first.GetName()); j.GetState() != pb.DataScanJob_SUCCEEDED {
				t.Errorf("the scheduled job = %v", j)
			}
			break
		}
		if !errors.Is(err, iterator.Done) {
			t.Fatalf("ListDataScanJobs: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("the scheduled scan has no job after 2 minutes")
		}
		time.Sleep(2 * time.Second)
	}
}

// covers: google.cloud.dataplex.v1.DataScanService/GenerateDataQualityRules
//
// TestDataplexDataProfileScans (#3064), with cloud.google.com/go/dataplex
// and cloud.google.com/go/bigquery: a data profile scan of the 200-row
// table, run on demand: each column's null and distinct ratios, top
// values, a string's lengths, an integer's and a double's average,
// standard deviation, minimum, quartiles and maximum, a repeated column's
// null ratio; the profile exported to a BigQuery table, one row per
// column; the data quality rules GenerateDataQualityRules recommends from
// the scan and from its job; and a 10% sample, under the 100 records a
// sampled profile needs, fails the job.
func TestDataplexDataProfileScans(t *testing.T) {
	h := New(t)
	ctx := h.Context()
	f := newDataScanFixture(t, h, "dp")
	parent := "projects/" + f.project + "/locations/us-central1"
	c := f.clients["grpc"]
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	results := "//bigquery.googleapis.com/projects/" + f.project + "/datasets/" + f.dataset + "/tables/profiles"
	sc := createScan(t, ctx, c, parent, "dp-"+suffix, &pb.DataScan{Data: &pb.DataSource{Source: &pb.DataSource_Resource{Resource: f.resource}},
		Spec: &pb.DataScan_DataProfileSpec{DataProfileSpec: &pb.DataProfileSpec{ExcludeFields: &pb.DataProfileSpec_SelectedFields{FieldNames: []string{"created"}},
			PostScanActions: &pb.DataProfileSpec_PostScanActions{BigqueryExport: &pb.DataProfileSpec_PostScanActions_BigQueryExport{ResultsTable: results}}}}})
	if sc.GetType() != pb.DataScanType_DATA_PROFILE {
		t.Errorf("the scan's type = %v", sc.GetType())
	}
	if _, err := c.scans.GenerateDataQualityRules(ctx, &pb.GenerateDataQualityRulesRequest{Name: sc.GetName()}); quotaCode(err) != codes.FailedPrecondition {
		t.Errorf("GenerateDataQualityRules before a job = %v; want FAILED_PRECONDITION", err)
	}
	j := runScan(t, ctx, c, sc.GetName())
	if j.GetState() != pb.DataScanJob_SUCCEEDED {
		t.Fatalf("the profile job = %v", j)
	}
	p := j.GetDataProfileResult()
	fields := map[string]*pb.DataProfileResult_Profile_Field{}
	for _, fl := range p.GetProfile().GetFields() {
		fields[fl.GetName()] = fl
	}
	if p.GetRowCount() != 200 || len(fields) != 4 || fields["created"] != nil {
		t.Fatalf("the profile = %v; want id, status, amount and tags of 200 rows", p)
	}
	id := fields["id"]
	ip := id.GetProfile().GetIntegerProfile()
	if id.GetType() != "INTEGER" || id.GetMode() != "REQUIRED" || id.GetProfile().GetNullRatio() != 0 || id.GetProfile().GetDistinctRatio() != 1 ||
		ip.GetMin() != 1 || ip.GetMax() != 200 || ip.GetAverage() != 100.5 || len(ip.GetQuartiles()) != 3 ||
		ip.GetQuartiles()[1] < 95 || ip.GetQuartiles()[1] > 105 || ip.GetStandardDeviation() < 57 || ip.GetStandardDeviation() > 59 {
		t.Errorf("id's profile = %v", id)
	}
	st := fields["status"].GetProfile()
	top := st.GetTopNValues()
	if st.GetNullRatio() != 0.02 || st.GetDistinctRatio() != 0.01 || len(top) != 2 || top[0].GetValue() != "open" || top[0].GetCount() != 131 ||
		st.GetStringProfile().GetMinLength() != 4 || st.GetStringProfile().GetMaxLength() != 6 {
		t.Errorf("status's profile = %v", st)
	}
	am := fields["amount"].GetProfile().GetDoubleProfile()
	if am.GetMin() != -1 || am.GetMax() != 99 || len(am.GetQuartiles()) != 3 {
		t.Errorf("amount's profile = %v", fields["amount"])
	}
	if tg := fields["tags"]; tg.GetMode() != "REPEATED" || tg.GetProfile().GetNullRatio() != 0.5 {
		t.Errorf("tags's profile = %v", tg)
	}
	if er := p.GetPostScanActionsResult().GetBigqueryExportResult(); er.GetState() != pb.DataProfileResult_PostScanActionsResult_BigQueryExportResult_SUCCEEDED {
		t.Errorf("the export = %v", er)
	}
	if n := f.count(t, ctx, fmt.Sprintf("SELECT COUNT(*) FROM `%s.%s.profiles` WHERE data_profile_job_id = '%s' AND job_rows_scanned = 200", f.project, f.dataset, j.GetName()[strings.LastIndex(j.GetName(), "/")+1:])); n != 4 {
		t.Errorf("the profile table has %d rows of the job; want one per column", n)
	}
	for _, name := range []string{sc.GetName(), j.GetName()} {
		g, err := c.scans.GenerateDataQualityRules(ctx, &pb.GenerateDataQualityRulesRequest{Name: name})
		if err != nil {
			t.Fatalf("GenerateDataQualityRules(%s): %v", name, err)
		}
		var kinds []string
		for _, r := range g.GetRule() {
			switch r.GetRuleType().(type) {
			case *pb.DataQualityRule_NonNullExpectation_:
				kinds = append(kinds, r.GetColumn()+":null")
			case *pb.DataQualityRule_UniquenessExpectation_:
				kinds = append(kinds, r.GetColumn()+":unique")
			case *pb.DataQualityRule_SetExpectation_:
				kinds = append(kinds, r.GetColumn()+":set")
			}
		}
		if want := "id:null id:unique status:set amount:null"; strings.Join(kinds, " ") != want {
			t.Errorf("GenerateDataQualityRules(%s) recommends %v; want %s", name, kinds, want)
		}
	}
	op, err := c.scans.UpdateDataScan(ctx, &pb.UpdateDataScanRequest{DataScan: &pb.DataScan{Name: sc.GetName(),
		Spec: &pb.DataScan_DataProfileSpec{DataProfileSpec: &pb.DataProfileSpec{SamplingPercent: 10}}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"data_profile_spec"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if j := runScan(t, ctx, c, sc.GetName()); j.GetState() != pb.DataScanJob_FAILED || !strings.Contains(j.GetMessage(), "at least 100 records") {
		t.Errorf("a 10%% sample of 200 rows = %v; want FAILED, under 100 records", j)
	}
}

// TestDataplexDataScansThroughTheConsole (#3064): the Data profiling &
// quality page: Create data quality scan with a null check and a SQL row
// check, Run now, the scan's page with its Jobs history and its job's
// page with the rules' results; Create data profile scan; Edit adds a
// rule; Delete removes both scans.
func TestDataplexDataScansThroughTheConsole(t *testing.T) {
	h := New(t)
	ctx := h.Context()
	addr := consoleAddr(t, h)
	f := newDataScanFixture(t, h, "ui")
	c := f.clients["grpc"]
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	table := f.project + "." + f.dataset + ".orders"
	rules := `[{"type":"Null check","column":"status","dimension":"COMPLETENESS","name":"status-present"},` +
		`{"type":"SQL row check","dimension":"VALIDITY","sql":"amount >= 0","threshold":"95"}]`
	dq := "dq-ui-" + suffix
	if code, out := consoleCreate(t, addr, "dataplex-quality", f.project, map[string]string{"displayName": "Console DQ", "scanId": dq,
		"region": "us-central1", "table": table, "scope": "Entire data", "identity": "agent", "schedule": "On-demand", "rules": rules,
		"sampling": "100", "export": "true", "exportDataset": f.dataset, "exportTable": "console_results", "labels": `{"team":"data"}`,
		"notify": "true", "emails": "owner@example.test", "onFailure": "true"}); code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("Create data quality scan = %d: %s", code, out)
	}
	name := "projects/" + f.project + "/locations/us-central1/dataScans/" + dq
	t.Cleanup(func() {
		if op, err := c.scans.DeleteDataScan(context.WithoutCancel(ctx), &pb.DeleteDataScanRequest{Name: name}); err == nil {
			_ = op.Wait(context.WithoutCancel(ctx))
		}
	})
	got, err := c.scans.GetDataScan(ctx, &pb.GetDataScanRequest{Name: name, View: pb.GetDataScanRequest_FULL})
	if err != nil || got.GetDisplayName() != "Console DQ" || len(got.GetDataQualitySpec().GetRules()) != 2 ||
		got.GetDataQualitySpec().GetRules()[1].GetThreshold() != 0.95 || got.GetLabels()["team"] != "data" ||
		got.GetDataQualitySpec().GetPostScanActions().GetNotificationReport().GetJobFailureTrigger() == nil {
		t.Fatalf("GetDataScan = %v, %v", got, err)
	}
	act := func(path []string, action string, values map[string]string) (int, string) {
		t.Helper()
		return consoleAct(t, addr, "dataplex-quality", f.project, path, action, values)
	}
	if code, out := act([]string{"us-central1", dq}, "run", nil); code != http.StatusOK {
		t.Fatalf("Run now = %d: %s", code, out)
	}
	first, err := c.scans.ListDataScanJobs(ctx, &pb.ListDataScanJobsRequest{Parent: name}).Next()
	if err != nil {
		t.Fatalf("ListDataScanJobs: %v", err)
	}
	j := waitScanJob(t, ctx, c, first.GetName())
	if j.GetState() != pb.DataScanJob_SUCCEEDED {
		t.Fatalf("the job = %v", j)
	}
	jobID := j.GetName()[strings.LastIndex(j.GetName(), "/")+1:]
	q := url.Values{"project": {f.project}, "name": {"us-central1", dq}}
	if code, body := consoleDo(t, addr, http.MethodGet, "/api/detail/dataplex-quality?"+q.Encode(), ""); code != http.StatusOK ||
		!strings.Contains(body, jobID) || !strings.Contains(body, "Jobs history") || !strings.Contains(body, "status-present") {
		t.Errorf("the scan's page = %d: %s; want its job and rules", code, body)
	}
	q = url.Values{"project": {f.project}, "name": {"us-central1", dq, "jobs", jobID}}
	if code, body := consoleDo(t, addr, http.MethodGet, "/api/detail/dataplex-quality?"+q.Encode(), ""); code != http.StatusOK ||
		!strings.Contains(body, "Failing rows query") || !strings.Contains(body, "Succeeded") {
		t.Errorf("the job's page = %d: %s", code, body)
	}
	code, body := consoleDo(t, addr, http.MethodGet, "/api/resources/dataplex-quality?project="+url.QueryEscape(f.project), "")
	if code != http.StatusOK || !strings.Contains(body, dq) || !strings.Contains(body, "Data quality") {
		t.Errorf("the list = %d: %s", code, body)
	}
	dp := "dp-ui-" + suffix
	if code, out := act(nil, "create-profile", map[string]string{"scanId": dp, "region": "us-central1", "table": table, "scope": "Entire data",
		"mode": "STANDARD", "filterColumns": "true", "excludeColumns": "tags", "identity": "agent", "schedule": "On-demand", "sampling": "100"}); code != http.StatusOK {
		t.Fatalf("Create data profile scan = %d: %s", code, out)
	}
	dpName := "projects/" + f.project + "/locations/us-central1/dataScans/" + dp
	t.Cleanup(func() {
		if op, err := c.scans.DeleteDataScan(context.WithoutCancel(ctx), &pb.DeleteDataScanRequest{Name: dpName}); err == nil {
			_ = op.Wait(context.WithoutCancel(ctx))
		}
	})
	if p, err := c.scans.GetDataScan(ctx, &pb.GetDataScanRequest{Name: dpName, View: pb.GetDataScanRequest_FULL}); err != nil ||
		p.GetDataProfileSpec().GetExcludeFields().GetFieldNames()[0] != "tags" {
		t.Errorf("the profile scan = %v, %v", p, err)
	}
	edited := `[{"type":"Null check","column":"status","dimension":"COMPLETENESS","name":"status-present"},` +
		`{"type":"Uniqueness check","column":"id","dimension":"UNIQUENESS"}]`
	if code, out := act([]string{"us-central1", dq}, "edit", map[string]string{"displayName": "Console DQ", "description": "edited",
		"schedule": "On-demand", "rules": edited, "sampling": "100", "labels": `{"team":"data"}`}); code != http.StatusOK {
		t.Fatalf("Edit = %d: %s", code, out)
	}
	if e, err := c.scans.GetDataScan(ctx, &pb.GetDataScanRequest{Name: name, View: pb.GetDataScanRequest_FULL}); err != nil || e.GetDescription() != "edited" ||
		e.GetDataQualitySpec().GetRules()[1].GetUniquenessExpectation() == nil {
		t.Errorf("the edited scan = %v, %v", e, err)
	}
	for _, id := range []string{dq, dp} {
		if code, out := act([]string{"us-central1", id}, "delete", nil); code != http.StatusOK {
			t.Fatalf("Delete %s = %d: %s", id, code, out)
		}
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, err := c.scans.GetDataScan(ctx, &pb.GetDataScanRequest{Name: name})
		if quotaCode(err) == codes.NotFound {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("GetDataScan after Delete = %v; want NOT_FOUND", err)
		}
		time.Sleep(time.Second)
	}
}
