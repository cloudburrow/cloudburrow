package dataplex

// DataScanService (#3064): data quality and data profile scans of
// BigQuery tables, run on the instance's BigQuery, as Google documents
// them (read 2026-12-16): the v1 protos' comments (datascans.proto,
// data_quality.proto, data_profile.proto, processing.proto, which are
// the REST reference's text), and
// https://docs.cloud.google.com/dataplex/docs/auto-data-quality-overview,
// .../use-auto-data-quality, .../data-profiling-overview,
// .../use-data-profiling and .../quotas:
//
//   - a scan's ID is 1 to 63 lowercase letters, digits and hyphens,
//     starting with a letter and ending with a letter or digit; omitted,
//     one is generated with the prefix "data-scan-"; a project has at most
//     1,000 data scans per region (quotas: "Maximum number of data scans
//     per project per region");
//   - the data source (a BigQuery table, by its service-qualified name or
//     by a Dataplex entity) is required and immutable, and so are the
//     scan's type, its execution identity and its incremental field; a
//     data quality scan has at least one rule and at most 1,000;
//   - a rule names a dimension (one of the seven Google predefines or a
//     custom one of at most 30 upper-case letters), its name is letters,
//     digits and hyphens, at most 63, starting with a letter and ending
//     with a letter or digit, its description at most 1,024 characters,
//     its threshold in [0, 1] and only on row-level rules, ignore_null
//     only on range, regex, set and uniqueness rules, at most one debug
//     query;
//   - sampling is a percentage in [0, 100] with up to three decimals, not
//     applied at 0 or 100; a LIGHTWEIGHT profile takes no sampling, row
//     filter or field selection; a notification report has one to five
//     recipients;
//   - RunDataScan runs only on-demand scans; a one-time scan runs once
//     when created, has no job, and is deleted its TTL (default 24 hours,
//     at most 365 days) after it completes; a scheduled scan runs on its
//     cron schedule, with an optional CRON_TZ= or TZ= prefix;
//   - ListDataScans's page size is at most 1,000 and 500 by default,
//     ListDataScanJobs's at most 1,000 and 10 by default; jobs are listed
//     in the BASIC view, newest first, and filtered on start_time and
//     end_time; a scan keeps its last 300 jobs ("the last 300 jobs or for
//     the past year, whichever occurs first");
//   - GenerateDataQualityRules takes a scan with a successful profile job,
//     or such a job.
//
// Not served (UNIMPLEMENTED): data discovery and data documentation scans,
// rule templates (TemplateReference) and catalog-based rules, and
// publishing results to the catalog, all of which need the catalog this
// package does not serve yet.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/mail"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	pb "cloud.google.com/go/dataplex/apiv1/dataplexpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"github.com/robfig/cron/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/cloudburrow/cloudburrow/internal/aipfilter"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

var (
	scanRE       = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/dataScans/([^/]+)$`)
	scanJobRE    = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/dataScans/([^/]+)/jobs/([^/]+)$`)
	bqTableRE    = regexp.MustCompile(`^//bigquery\.googleapis\.com/projects/([^/]+)/datasets/([^/]+)/tables/([^/]+)$`)
	bqTableRelRE = regexp.MustCompile(`^projects/([^/]+)/datasets/([^/]+)/tables/([^/]+)$`)
	ruleNameRE   = regexp.MustCompile(`^[a-zA-Z]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
	dimensionRE  = regexp.MustCompile(`^[A-Z]{1,30}$`)
)

const (
	maxScans        = 1000
	maxRules        = 1000
	maxJobsKept     = 300
	maxRecipients   = 5
	maxRuleDesc     = 1024
	defaultScanPage = 500
	maxScanPage     = 1000
	defaultJobPage  = 10
	maxJobPage      = 1000
	defaultTTL      = 24 * time.Hour
	maxTTL          = 365 * 24 * time.Hour
	// NotificationSender is the From of a data quality scan's notification
	// report (UNVERIFIED: Google's sender is not documented; the local one
	// names no Google domain, as Cloud Monitoring's alerts here do).
	// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
	NotificationSender = "dataplex-noreply@cloudburrow.localhost"
	// NotificationSource is the reports' X-CloudBurrow-Source.
	NotificationSource = "dataplex"
)

// Column is a BigQuery column: its name, its type as the tables API
// spells it (STRING, INTEGER, FLOAT, NUMERIC, BOOLEAN, TIMESTAMP, RECORD,
// ...), its mode (NULLABLE, REQUIRED, REPEATED) and a record's fields.
type Column struct {
	Name   string
	Type   string
	Mode   string
	Fields []Column
}

// Table is a BigQuery table's type (TABLE, VIEW, EXTERNAL,
// MATERIALIZED_VIEW, ...), its dataset's location and its columns.
type Table struct {
	Kind     string
	Location string
	Columns  []Column
}

// Rows are a query's columns and its rows' values: nil, bool, int64,
// float64, string (every other scalar, as BigQuery's JSON spells it) or
// []any (an ARRAY).
type Rows struct {
	Columns []Column
	Values  [][]any
}

// Warehouse runs the scans on BigQuery.
type Warehouse interface {
	// Table describes a table; an error with code NotFound when it or its
	// dataset does not exist.
	Table(ctx context.Context, project, dataset, table string) (*Table, error)
	// Query runs a GoogleSQL query as a job in project and returns its
	// rows.
	Query(ctx context.Context, project, sql string) (*Rows, error)
	// EnsureTable creates dataset.table with schema, partitioned daily on
	// partitionField when it is set, unless the table exists; an error
	// with code NotFound when the dataset does not exist.
	EnsureTable(ctx context.Context, project, dataset, table string, schema []Column, partitionField string) error
	// Insert appends rows (column name to value, a RECORD's value a map,
	// a repeated column's a slice) to dataset.table.
	Insert(ctx context.Context, project, dataset, table string, rows []map[string]any) error
}

// Mailer sends a plain-text message, as the instance's mail sink does.
type Mailer interface {
	Send(ctx context.Context, source, from string, to []string, subject, text string) error
}

// SetWarehouse sets the BigQuery the scans run on; without one a scan
// cannot be created ("BigQuery is not served").
func (s *Server) SetWarehouse(w Warehouse) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wh = w
}

// SetMailer sets where notification reports are sent.
func (s *Server) SetMailer(m Mailer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mail = m
}

// scanRef is a parsed data scan name.
type scanRef struct{ project, location, id string }

func (r scanRef) key() string {
	return keyPrefix + "datascan/" + r.project + "/" + r.location + "/" + r.id
}
func (r scanRef) jobPrefix() string {
	return keyPrefix + "datascanjob/" + r.project + "/" + r.location + "/" + r.id + "/"
}
func (r scanRef) jobKey(job string) string { return r.jobPrefix() + job }

func (s *Server) parseScan(name string) (scanRef, []string, error) {
	m := scanRE.FindStringSubmatch(name)
	if m == nil {
		return scanRef{}, nil, invalid("Invalid name %q: it must be projects/PROJECT/locations/LOCATION/dataScans/DATASCAN.", name)
	}
	p, err := s.project(m[1])
	if err != nil {
		return scanRef{}, nil, err
	}
	return scanRef{project: p, location: m[2], id: m[3]}, m, nil
}

func (s *Server) parseScanJob(name string) (scanRef, string, error) {
	m := scanJobRE.FindStringSubmatch(name)
	if m == nil {
		return scanRef{}, "", invalid("Invalid name %q: it must be projects/PROJECT/locations/LOCATION/dataScans/DATASCAN/jobs/JOB.", name)
	}
	p, err := s.project(m[1])
	if err != nil {
		return scanRef{}, "", err
	}
	return scanRef{project: p, location: m[2], id: m[3]}, m[4], nil
}

func (s *Server) getScan(r scanRef, name string) (*pb.DataScan, error) {
	d := &pb.DataScan{}
	if err := s.load(r.key(), d); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, notFound("DataScan", name)
		}
		return nil, err
	}
	return d, nil
}

func (s *Server) getJob(r scanRef, job, name string) (*pb.DataScanJob, error) {
	j := &pb.DataScanJob{}
	if err := s.load(r.jobKey(job), j); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, notFound("DataScanJob", name)
		}
		return nil, err
	}
	return j, nil
}

// scanView is a stored scan as a view answers it: BASIC leaves out the
// spec and the result.
func scanView(d *pb.DataScan, full bool) *pb.DataScan {
	d = proto.Clone(d).(*pb.DataScan)
	if !full {
		d.Spec, d.Result = nil, nil
	}
	return d
}

func jobView(j *pb.DataScanJob, full bool) *pb.DataScanJob {
	j = proto.Clone(j).(*pb.DataScanJob)
	if !full {
		j.Spec, j.Result = nil, nil
	}
	return j
}

// --- Validation.

// target is the BigQuery table a scan reads.
type target struct{ project, dataset, table string }

func (t target) sql() string { return "`" + t.project + "." + t.dataset + "." + t.table + "`" }

func (t target) resource() string {
	return "//bigquery.googleapis.com/projects/" + t.project + "/datasets/" + t.dataset + "/tables/" + t.table
}

// sourceTarget resolves a scan's data source to its BigQuery table: a
// resource names it; an entity is a BigQuery table entity of a zone,
// whose data path names it. Must be called with mu held.
func (s *Server) sourceTarget(src *pb.DataSource) (target, error) {
	switch {
	case src.GetResource() != "" && src.GetEntity() != "":
		return target{}, invalid("data.entity and data.resource are mutually exclusive.")
	case src.GetResource() != "":
		m := bqTableRE.FindStringSubmatch(src.GetResource())
		if m == nil {
			if strings.HasPrefix(src.GetResource(), "//storage.googleapis.com/") {
				return target{}, invalid("Invalid data.resource %q: a Cloud Storage bucket is the source of a data discovery scan only.", src.GetResource())
			}
			return target{}, invalid("Invalid data.resource %q: it must be //bigquery.googleapis.com/projects/PROJECT_ID/datasets/DATASET_ID/tables/TABLE_ID.", src.GetResource())
		}
		return target{project: m[1], dataset: m[2], table: m[3]}, nil
	case src.GetEntity() != "":
		r, err := s.parseEntity(src.GetEntity())
		if err != nil {
			return target{}, invalid("Invalid data.entity %q: it must be projects/PROJECT/locations/LOCATION/lakes/LAKE/zones/ZONE/entities/ENTITY.", src.GetEntity())
		}
		e, err := s.getEntity(r, src.GetEntity())
		if err != nil {
			return target{}, err
		}
		m := bqTableRelRE.FindStringSubmatch(e.GetDataPath())
		if e.GetSystem() != pb.StorageSystem_BIGQUERY || e.GetType() != pb.Entity_TABLE || m == nil {
			return target{}, invalid("Invalid data.entity %q: a data quality or data profile scan reads a BigQuery table entity.", src.GetEntity())
		}
		return target{project: m[1], dataset: m[2], table: m[3]}, nil
	}
	return target{}, invalid("data is required: a data scan's source is a BigQuery table (data.resource) or a Dataplex entity (data.entity).")
}

// exportTarget parses a results table: //bigquery.googleapis.com/projects/
// P/datasets/D/tables/T, or (a data quality scan's) projects/P/datasets/
// D/tables/T.
func exportTarget(table string, relative bool) (target, error) {
	m := bqTableRE.FindStringSubmatch(table)
	if m == nil && relative {
		m = bqTableRelRE.FindStringSubmatch(table)
	}
	if m == nil {
		return target{}, invalid("Invalid results_table %q: it must be //bigquery.googleapis.com/projects/PROJECT_ID/datasets/DATASET_ID/tables/TABLE_ID.", table)
	}
	return target{project: m[1], dataset: m[2], table: m[3]}, nil
}

func checkSampling(p float32) error {
	if p < 0 || p > 100 || math.IsNaN(float64(p)) {
		return invalid("sampling_percent must be between 0.0 and 100.0, got %v.", p)
	}
	// "with up to 3 significant decimal digits"
	if x := float64(p) * 1000; math.Abs(x-math.Round(x)) > 0.01 {
		return invalid("sampling_percent %v has more than 3 decimal digits.", p)
	}
	return nil
}

// ruleKind is a rule's type: its name, whether it is row-level, and
// whether it takes a column, ignore_null and a threshold.
type ruleKind struct {
	name       string // the console's name, which the export's rule_type is
	rowLevel   bool
	column     bool // the rule needs a column
	ignoreNull bool
}

func kindOf(r *pb.DataQualityRule) (ruleKind, error) {
	switch r.GetRuleType().(type) {
	case *pb.DataQualityRule_RangeExpectation_:
		return ruleKind{"Range Check", true, true, true}, nil
	case *pb.DataQualityRule_NonNullExpectation_:
		return ruleKind{"Null Check", true, true, false}, nil
	case *pb.DataQualityRule_SetExpectation_:
		return ruleKind{"Set Check", true, true, true}, nil
	case *pb.DataQualityRule_RegexExpectation_:
		return ruleKind{"Regex Check", true, true, true}, nil
	case *pb.DataQualityRule_UniquenessExpectation_:
		return ruleKind{"Uniqueness Check", true, true, true}, nil
	case *pb.DataQualityRule_StatisticRangeExpectation_:
		return ruleKind{"Statistic Check", false, true, false}, nil
	case *pb.DataQualityRule_RowConditionExpectation_:
		return ruleKind{"SQL Row Check", true, false, false}, nil
	case *pb.DataQualityRule_TableConditionExpectation_:
		return ruleKind{"SQL Aggregate Check", false, false, false}, nil
	case *pb.DataQualityRule_SqlAssertion_:
		return ruleKind{"SQL Assertion", false, false, false}, nil
	case *pb.DataQualityRule_TemplateReference_:
		return ruleKind{}, status.Error(codes.Unimplemented, "Data quality rule templates (template_reference) are not supported yet: they are catalog entries, and the catalog is not served.")
	}
	return ruleKind{}, invalid("A data quality rule must have exactly one rule type.")
}

func checkRule(i int, r *pb.DataQualityRule) error {
	k, err := kindOf(r)
	if err != nil {
		return err
	}
	at := fmt.Sprintf("data_quality_spec.rules[%d]", i)
	if r.GetName() != "" && !ruleNameRE.MatchString(r.GetName()) {
		return invalid("Invalid %s.name %q: it must contain only letters, numbers and hyphens, start with a letter, end with a number or a letter, and be at most 63 characters.", at, r.GetName())
	}
	if len([]rune(r.GetDescription())) > maxRuleDesc {
		return invalid("%s.description must be at most %d characters.", at, maxRuleDesc)
	}
	if r.GetDimension() == "" {
		return invalid("%s.dimension is required: every data quality rule is associated with a dimension.", at)
	}
	if !dimensionRE.MatchString(r.GetDimension()) {
		return invalid("Invalid %s.dimension %q: a custom dimension name is at most 30 upper-case letters.", at, r.GetDimension())
	}
	if k.column && strings.TrimSpace(r.GetColumn()) == "" {
		return invalid("%s.column is required for a %s rule.", at, k.name)
	}
	if r.GetThreshold() < 0 || r.GetThreshold() > 1 || math.IsNaN(r.GetThreshold()) {
		return invalid("%s.threshold must be in [0.0, 1.0].", at)
	}
	if r.GetThreshold() != 0 && !k.rowLevel {
		return invalid("%s.threshold is only valid for row-level rules; a %s rule is an aggregate rule.", at, k.name)
	}
	if r.GetIgnoreNull() && !k.ignoreNull {
		return invalid("%s.ignore_null is only valid for range, regex, set and uniqueness rules.", at)
	}
	switch t := r.GetRuleType().(type) {
	case *pb.DataQualityRule_RangeExpectation_:
		if t.RangeExpectation.GetMinValue() == "" && t.RangeExpectation.GetMaxValue() == "" {
			return invalid("%s.range_expectation: at least one of min_value and max_value need to be provided.", at)
		}
	case *pb.DataQualityRule_StatisticRangeExpectation_:
		e := t.StatisticRangeExpectation
		if e.GetStatistic() == pb.DataQualityRule_StatisticRangeExpectation_STATISTIC_UNDEFINED {
			return invalid("%s.statistic_range_expectation.statistic is required: MEAN, MIN or MAX.", at)
		}
		if e.GetMinValue() == "" && e.GetMaxValue() == "" {
			return invalid("%s.statistic_range_expectation: at least one of min_value and max_value need to be provided.", at)
		}
	case *pb.DataQualityRule_RegexExpectation_:
		if t.RegexExpectation.GetRegex() == "" {
			return invalid("%s.regex_expectation.regex is required.", at)
		}
		if _, err := regexp.Compile(t.RegexExpectation.GetRegex()); err != nil {
			return invalid("Invalid %s.regex_expectation.regex %q: %v", at, t.RegexExpectation.GetRegex(), err)
		}
	case *pb.DataQualityRule_RowConditionExpectation_:
		if strings.TrimSpace(t.RowConditionExpectation.GetSqlExpression()) == "" {
			return invalid("%s.row_condition_expectation.sql_expression is required.", at)
		}
	case *pb.DataQualityRule_TableConditionExpectation_:
		if strings.TrimSpace(t.TableConditionExpectation.GetSqlExpression()) == "" {
			return invalid("%s.table_condition_expectation.sql_expression is required.", at)
		}
	case *pb.DataQualityRule_SqlAssertion_:
		if strings.TrimSpace(t.SqlAssertion.GetSqlStatement()) == "" {
			return invalid("%s.sql_assertion.sql_statement is required.", at)
		}
	}
	if len(r.GetDebugQueries()) > 1 {
		return invalid("%s.debug_queries: only one debug query is supported.", at)
	}
	for _, q := range r.GetDebugQueries() {
		if strings.TrimSpace(q.GetSqlStatement()) == "" {
			return invalid("%s.debug_queries[0].sql_statement is required.", at)
		}
		if len([]rune(q.GetDescription())) > maxRuleDesc {
			return invalid("%s.debug_queries[0].description must be at most %d characters.", at, maxRuleDesc)
		}
	}
	return nil
}

// ruleFilterOpts are the fields a data quality spec's rule filter can
// name ("You can filter the request by the name or attribute key-value
// pairs defined on the rule": name, dimension, column, threshold,
// ignore_null and attributes, auto-data-quality-overview#rule-filtering).
var ruleFilterOpts = []aipfilter.Option{aipfilter.Fields("name", "dimension", "column", "threshold", "ignore_null", "attributes")}

func checkQualitySpec(q *pb.DataQualitySpec) error {
	if q.GetEnableCatalogBasedRules() {
		return status.Error(codes.Unimplemented, "Catalog-based rules (enable_catalog_based_rules) are not supported yet: the catalog is not served.")
	}
	if q.GetCatalogPublishingEnabled() {
		return status.Error(codes.Unimplemented, "Publishing data quality results to the catalog (catalog_publishing_enabled) is not supported yet: the catalog is not served.")
	}
	if len(q.GetRules()) == 0 {
		return invalid("data_quality_spec.rules is required: at least one rule is required.")
	}
	if len(q.GetRules()) > maxRules {
		return invalid("data_quality_spec.rules: a data quality scan has at most %d rules, got %d.", maxRules, len(q.GetRules()))
	}
	for i, r := range q.GetRules() {
		if err := checkRule(i, r); err != nil {
			return err
		}
	}
	if err := checkSampling(q.GetSamplingPercent()); err != nil {
		return err
	}
	if q.GetFilter() != "" {
		if _, err := aipfilter.Compile(q.GetFilter(), (&pb.DataQualityRule{}).ProtoReflect().Descriptor(), ruleFilterOpts...); err != nil {
			return invalid("Invalid data_quality_spec.filter %q: %v", q.GetFilter(), err)
		}
	}
	if e := q.GetPostScanActions().GetBigqueryExport(); e.GetResultsTable() != "" {
		if _, err := exportTarget(e.GetResultsTable(), true); err != nil {
			return err
		}
	}
	if n := q.GetPostScanActions().GetNotificationReport(); n != nil {
		emails := n.GetRecipients().GetEmails()
		if len(emails) == 0 {
			return invalid("notification_report.recipients is required: at least one email address.")
		}
		if len(emails) > maxRecipients {
			return invalid("notification_report.recipients: at most %d email addresses, got %d.", maxRecipients, len(emails))
		}
		for _, e := range emails {
			if a, err := mail.ParseAddress(e); err != nil || a.Address != e {
				return invalid("Invalid notification_report.recipients email %q.", e)
			}
		}
		if t := n.GetScoreThresholdTrigger(); t != nil && (t.GetScoreThreshold() < 0 || t.GetScoreThreshold() > 100) {
			return invalid("notification_report.score_threshold_trigger.score_threshold must be in [0, 100].")
		}
	}
	return nil
}

func checkProfileSpec(p *pb.DataProfileSpec) error {
	if p.GetCatalogPublishingEnabled() {
		return status.Error(codes.Unimplemented, "Publishing data profiles to the catalog (catalog_publishing_enabled) is not supported yet: the catalog is not served.")
	}
	if p.GetMode() == pb.DataProfileSpec_LIGHTWEIGHT && (p.GetSamplingPercent() != 0 || p.GetRowFilter() != "" ||
		len(p.GetIncludeFields().GetFieldNames()) > 0 || len(p.GetExcludeFields().GetFieldNames()) > 0) {
		return invalid("A LIGHTWEIGHT data profile takes none of sampling_percent, row_filter, include_fields and exclude_fields.")
	}
	if err := checkSampling(p.GetSamplingPercent()); err != nil {
		return err
	}
	for _, sel := range []*pb.DataProfileSpec_SelectedFields{p.GetIncludeFields(), p.GetExcludeFields()} {
		for _, f := range sel.GetFieldNames() {
			if f == "" || strings.Contains(f, ".") {
				return invalid("Invalid field name %q: only top-level field names are supported.", f)
			}
		}
	}
	if e := p.GetPostScanActions().GetBigqueryExport(); e.GetResultsTable() != "" {
		if _, err := exportTarget(e.GetResultsTable(), false); err != nil {
			return err
		}
	}
	return nil
}

// cronParser parses a schedule's cron: five fields, with an optional
// CRON_TZ= or TZ= prefix naming an IANA time zone.
var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

func checkExecution(spec *pb.DataScan_ExecutionSpec, ident *pb.ExecutionIdentity) error {
	switch t := spec.GetTrigger().GetMode().(type) {
	case *pb.Trigger_Schedule_:
		if strings.TrimSpace(t.Schedule.GetCron()) == "" {
			return invalid("execution_spec.trigger.schedule.cron is required for Schedule scans.")
		}
		if _, err := cronParser.Parse(t.Schedule.GetCron()); err != nil {
			return invalid("Invalid execution_spec.trigger.schedule.cron %q: %v", t.Schedule.GetCron(), err)
		}
	case *pb.Trigger_OneTime_:
		if d := t.OneTime.GetTtlAfterScanCompletion(); d != nil {
			if err := d.CheckValid(); err != nil || d.AsDuration() < 0 || d.AsDuration() > maxTTL {
				return invalid("execution_spec.trigger.one_time.ttl_after_scan_completion must be between 0 seconds and 365 days.")
			}
		}
	}
	if ident.GetUserCredential() != nil {
		if _, ok := spec.GetTrigger().GetMode().(*pb.Trigger_OneTime_); !ok {
			return invalid("execution_identity.user_credential supports only the ONE_TIME trigger type.")
		}
	}
	if sa := ident.GetServiceAccount(); sa != nil && !strings.Contains(sa.GetEmail(), "@") {
		return invalid("execution_identity.service_account.email is required: a service account's email.")
	}
	return nil
}

// checkScan validates a scan's settings (not its source).
func checkScan(d *pb.DataScan) error {
	if err := checkCommon(d.GetDisplayName(), d.GetDescription(), d.GetLabels()); err != nil {
		return err
	}
	if err := checkLabels(d.GetLabels()); err != nil {
		return err
	}
	switch sp := d.GetSpec().(type) {
	case *pb.DataScan_DataQualitySpec:
		if err := checkQualitySpec(sp.DataQualitySpec); err != nil {
			return err
		}
	case *pb.DataScan_DataProfileSpec:
		if err := checkProfileSpec(sp.DataProfileSpec); err != nil {
			return err
		}
	case *pb.DataScan_DataDiscoverySpec:
		return status.Error(codes.Unimplemented, "Data discovery scans are not supported yet.")
	case *pb.DataScan_DataDocumentationSpec:
		return status.Error(codes.Unimplemented, "Data documentation scans are not supported yet.")
	default:
		return invalid("A data scan's spec is required: data_quality_spec or data_profile_spec.")
	}
	return checkExecution(d.GetExecutionSpec(), d.GetExecutionIdentity())
}

func scanType(d *pb.DataScan) pb.DataScanType {
	switch d.GetSpec().(type) {
	case *pb.DataScan_DataQualitySpec:
		return pb.DataScanType_DATA_QUALITY
	case *pb.DataScan_DataProfileSpec:
		return pb.DataScanType_DATA_PROFILE
	case *pb.DataScan_DataDiscoverySpec:
		return pb.DataScanType_DATA_DISCOVERY
	case *pb.DataScan_DataDocumentationSpec:
		return pb.DataScanType_DATA_DOCUMENTATION
	}
	return pb.DataScanType_DATA_SCAN_TYPE_UNSPECIFIED
}

// prepare checks, outside mu, what the scan needs of BigQuery: that its
// table exists and is a TABLE, that its incremental field is one of its
// DATE or TIMESTAMP columns, and that its results table exists, which it
// creates when it does not ("If the table doesn't exist, it is created
// when the scan is created or updated").
func (s *Server) prepare(ctx context.Context, wh Warehouse, src target, d *pb.DataScan) error {
	if wh == nil {
		return status.Error(codes.FailedPrecondition, "BigQuery is not served on this instance: data quality and data profile scans run on it. Start the instance with the bigquery service.")
	}
	t, err := wh.Table(ctx, src.project, src.dataset, src.table)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return invalid("The data source %s does not exist: %v", src.resource(), status.Convert(err).Message())
		}
		return err
	}
	if t.Kind != "" && t.Kind != "TABLE" {
		return invalid("The data source %s is a %s: data quality and data profile scans read BigQuery tables of type TABLE.", src.resource(), t.Kind)
	}
	if f := d.GetExecutionSpec().GetField(); f != "" {
		c, ok := findColumn(t.Columns, f)
		if !ok || (c.Type != "DATE" && c.Type != "TIMESTAMP") || c.Mode == "REPEATED" {
			return invalid("Invalid execution_spec.field %q: the incremental field is an unnested DATE or TIMESTAMP column of %s.", f, src.resource())
		}
	}
	var table string
	var schema []Column
	switch sp := d.GetSpec().(type) {
	case *pb.DataScan_DataQualitySpec:
		table, schema = sp.DataQualitySpec.GetPostScanActions().GetBigqueryExport().GetResultsTable(), qualityExportSchema
	case *pb.DataScan_DataProfileSpec:
		table, schema = sp.DataProfileSpec.GetPostScanActions().GetBigqueryExport().GetResultsTable(), profileExportSchema
	}
	if table == "" {
		return nil
	}
	et, _ := exportTarget(table, true)
	if err := wh.EnsureTable(ctx, et.project, et.dataset, et.table, schema, "job_start_time"); err != nil {
		if status.Code(err) == codes.NotFound {
			return invalid("The results table %s cannot be created: %v", table, status.Convert(err).Message())
		}
		return err
	}
	return nil
}

func findColumn(cols []Column, name string) (Column, bool) {
	for _, c := range cols {
		if strings.EqualFold(c.Name, name) {
			return c, true
		}
	}
	return Column{}, false
}

func randomScanID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "data-scan-" + hex.EncodeToString(b[:])
}

// --- The service.

// dataScanServer is DataScanService over the Server.
type dataScanServer struct {
	pb.UnimplementedDataScanServiceServer
	s *Server
}

// DataScans is the DataScanService the server serves.
func (s *Server) DataScans() pb.DataScanServiceServer { return dataScanServer{s: s} }

func (d dataScanServer) CreateDataScan(ctx context.Context, req *pb.CreateDataScanRequest) (*longrunningpb.Operation, error) {
	s := d.s
	m := locRE.FindStringSubmatch(req.GetParent())
	if m == nil {
		return nil, invalid("Invalid parent %q: it must be projects/PROJECT/locations/LOCATION.", req.GetParent())
	}
	id := req.GetDataScanId()
	if id == "" {
		id = randomScanID()
	} else if !idRE.MatchString(id) {
		return nil, invalid("Invalid data_scan_id %q: it must contain only lowercase letters, numbers and hyphens, start with a letter, end with a number or a letter, and be between 1-63 characters.", id)
	}
	in := proto.Clone(req.GetDataScan()).(*pb.DataScan)
	if in == nil {
		return nil, invalid("data_scan is required.")
	}
	if err := checkScan(in); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.settle()
	p, err := s.location(m[1], m[2])
	if err == nil {
		err = s.scanCountOK(p, m[2])
	}
	var src target
	if err == nil {
		src, err = s.sourceTarget(in.GetData())
	}
	wh := s.wh
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if err := s.prepare(ctx, wh, src, in); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r := scanRef{project: p, location: m[2], id: id}
	name := req.GetParent() + "/dataScans/" + id
	if ok, err := s.exists(r.key()); err != nil {
		return nil, err
	} else if ok {
		return nil, status.Errorf(codes.AlreadyExists, "DataScan %s already exists.", name)
	}
	if req.GetValidateOnly() {
		return s.validated(m[1], m[2], name, "create")
	}
	now := s.ts()
	in.Name, in.Uid, in.CreateTime, in.UpdateTime = name, newUID(), now, now
	in.State, in.Type = pb.State_CREATING, scanType(in)
	in.ExecutionStatus = &pb.DataScan_ExecutionStatus{}
	in.Result = nil
	if in.ExecutionSpec == nil {
		in.ExecutionSpec = &pb.DataScan_ExecutionSpec{}
	}
	if in.ExecutionSpec.Trigger == nil || in.ExecutionSpec.Trigger.Mode == nil {
		in.ExecutionSpec.Trigger = &pb.Trigger{Mode: &pb.Trigger_OnDemand_{OnDemand: &pb.Trigger_OnDemand{}}}
	}
	if ot := in.GetExecutionSpec().GetTrigger().GetOneTime(); ot != nil && ot.TtlAfterScanCompletion == nil {
		ot.TtlAfterScanCompletion = durationpb.New(defaultTTL)
	}
	if err := s.save(r.key(), in); err != nil {
		return nil, err
	}
	return s.startOp(m[1], m[2], name, "create", func() (proto.Message, error) {
		in.State = pb.State_ACTIVE
		if err := s.save(r.key(), in); err != nil {
			return nil, err
		}
		if in.GetExecutionSpec().GetTrigger().GetOneTime() != nil {
			// "The scan runs once, and does not create an associated
			// ScanJob child resource."
			s.enqueue(r, in, "")
		}
		return scanView(in, true), nil
	})
}

// scanCountOK refuses a 1,001st scan in a project's region.
func (s *Server) scanCountOK(project, location string) error {
	ks, err := s.keys(keyPrefix + "datascan/" + project + "/" + location + "/")
	if err != nil {
		return err
	}
	if len(ks) >= maxScans {
		return status.Errorf(codes.ResourceExhausted, "Quota exceeded: a project has at most %d data scans per region.", maxScans)
	}
	return nil
}

func (d dataScanServer) GetDataScan(_ context.Context, req *pb.GetDataScanRequest) (*pb.DataScan, error) {
	s := d.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, _, err := s.parseScan(req.GetName())
	if err != nil {
		return nil, err
	}
	sc, err := s.getScan(r, req.GetName())
	if err != nil {
		return nil, err
	}
	return scanView(sc, req.GetView() == pb.GetDataScanRequest_FULL), nil
}

func (d dataScanServer) ListDataScans(_ context.Context, req *pb.ListDataScansRequest) (*pb.ListDataScansResponse, error) {
	s := d.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	m := locRE.FindStringSubmatch(req.GetParent())
	if m == nil {
		return nil, invalid("Invalid parent %q: it must be projects/PROJECT/locations/LOCATION.", req.GetParent())
	}
	p, err := s.project(m[1])
	if err != nil {
		return nil, err
	}
	if req.GetPageSize() < 0 {
		return nil, invalid("page_size must not be negative.")
	}
	ks, err := s.keys(keyPrefix + "datascan/" + p + "/" + m[2] + "/")
	if err != nil {
		return nil, err
	}
	var all []*pb.DataScan
	for _, k := range ks {
		sc := &pb.DataScan{}
		if err := s.load(k, sc); err != nil {
			return nil, err
		}
		all = append(all, scanView(sc, false))
	}
	all, err = filterOrder(req.GetFilter(), req.GetOrderBy(), all)
	if err != nil {
		return nil, err
	}
	idx := make([]string, len(all))
	for i := range all {
		idx[i] = fmt.Sprint(i)
	}
	page, next, err := pageOf(req.GetParent()+"|scans|"+req.GetFilter()+"|"+req.GetOrderBy(), idx, req.GetPageToken(), req.GetPageSize(), defaultScanPage, maxScanPage)
	if err != nil {
		return nil, err
	}
	resp := &pb.ListDataScansResponse{NextPageToken: next}
	for _, i := range page {
		var n int
		_, _ = fmt.Sscan(i, &n)
		resp.DataScans = append(resp.DataScans, all[n])
	}
	return resp, nil
}

// updatable are UpdateDataScan's mask paths.
var updatable = map[string]bool{"description": true, "display_name": true, "labels": true, "execution_spec": true,
	"execution_spec.trigger": true, "data_quality_spec": true, "data_profile_spec": true}

func (d dataScanServer) UpdateDataScan(ctx context.Context, req *pb.UpdateDataScanRequest) (*longrunningpb.Operation, error) {
	s := d.s
	in := req.GetDataScan()
	if in == nil {
		return nil, invalid("data_scan is required.")
	}
	s.mu.Lock()
	s.settle()
	r, m, err := s.parseScan(in.GetName())
	var cur *pb.DataScan
	if err == nil {
		cur, err = s.getScan(r, in.GetName())
	}
	var src target
	if err == nil {
		src, err = s.sourceTarget(cur.GetData())
	}
	wh := s.wh
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	paths := []string{}
	for _, p := range req.GetUpdateMask().GetPaths() {
		p = camelToSnake(p)
		if !updatable[p] {
			return nil, invalid("Invalid update_mask path %q: it is not a field that can be updated.", p)
		}
		paths = append(paths, p)
	}
	if len(paths) == 0 {
		// No mask: every field that can be updated, as the request gives it.
		paths = []string{"description", "display_name", "labels", "execution_spec"}
		switch scanType(cur) {
		case pb.DataScanType_DATA_QUALITY:
			paths = append(paths, "data_quality_spec")
		case pb.DataScanType_DATA_PROFILE:
			paths = append(paths, "data_profile_spec")
		}
	}
	if in.GetData() != nil && !proto.Equal(in.GetData(), cur.GetData()) {
		return nil, invalid("data is immutable: a data scan's source cannot be changed.")
	}
	if in.GetExecutionIdentity() != nil && !proto.Equal(in.GetExecutionIdentity(), cur.GetExecutionIdentity()) {
		return nil, invalid("execution_identity is immutable.")
	}
	next := proto.Clone(cur).(*pb.DataScan)
	for _, p := range paths {
		switch p {
		case "description":
			next.Description = in.GetDescription()
		case "display_name":
			next.DisplayName = in.GetDisplayName()
		case "labels":
			next.Labels = in.GetLabels()
		case "execution_spec", "execution_spec.trigger":
			if p == "execution_spec" && in.GetExecutionSpec().GetField() != cur.GetExecutionSpec().GetField() {
				return nil, invalid("execution_spec.field is immutable: an incremental scan's field cannot be unset or changed.")
			}
			trig := proto.Clone(in.GetExecutionSpec().GetTrigger()).(*pb.Trigger)
			if trig == nil || trig.Mode == nil {
				trig = &pb.Trigger{Mode: &pb.Trigger_OnDemand_{OnDemand: &pb.Trigger_OnDemand{}}}
			}
			if (trig.GetOneTime() != nil) != (cur.GetExecutionSpec().GetTrigger().GetOneTime() != nil) {
				return nil, invalid("A one-time scan's trigger cannot be changed to or from one_time.")
			}
			next.ExecutionSpec.Trigger = trig
		case "data_quality_spec":
			if scanType(cur) != pb.DataScanType_DATA_QUALITY || in.GetDataQualitySpec() == nil {
				return nil, invalid("data_quality_spec: a data scan's type cannot be changed; this is a %s scan.", cur.GetType())
			}
			next.Spec = &pb.DataScan_DataQualitySpec{DataQualitySpec: in.GetDataQualitySpec()}
		case "data_profile_spec":
			if scanType(cur) != pb.DataScanType_DATA_PROFILE || in.GetDataProfileSpec() == nil {
				return nil, invalid("data_profile_spec: a data scan's type cannot be changed; this is a %s scan.", cur.GetType())
			}
			next.Spec = &pb.DataScan_DataProfileSpec{DataProfileSpec: in.GetDataProfileSpec()}
		}
	}
	if err := checkScan(next); err != nil {
		return nil, err
	}
	if err := s.prepare(ctx, wh, src, next); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	if _, err := s.getScan(r, in.GetName()); err != nil {
		return nil, err
	}
	if req.GetValidateOnly() {
		return s.validated(m[1], m[2], cur.GetName(), "update")
	}
	next.UpdateTime = s.ts()
	if err := s.save(r.key(), next); err != nil {
		return nil, err
	}
	return s.startOp(m[1], m[2], cur.GetName(), "update", func() (proto.Message, error) {
		got, err := s.getScan(r, cur.GetName())
		if err != nil {
			return nil, err
		}
		return scanView(got, true), nil
	})
}

// DeleteDataScan deletes the scan and its jobs, cancelling a running one
// (UNVERIFIED: force's comment says without it "the request will only
// work if the data scan has no child resources"; scans with jobs were
// deleted with their jobs before force was added, and still are).
// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
func (d dataScanServer) DeleteDataScan(_ context.Context, req *pb.DeleteDataScanRequest) (*longrunningpb.Operation, error) {
	s := d.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, m, err := s.parseScan(req.GetName())
	if err != nil {
		return nil, err
	}
	sc, err := s.getScan(r, req.GetName())
	if err != nil {
		return nil, err
	}
	sc.State = pb.State_DELETING
	if err := s.save(r.key(), sc); err != nil {
		return nil, err
	}
	return s.startOp(m[1], m[2], sc.GetName(), "delete", func() (proto.Message, error) {
		return nil, s.deleteScan(r)
	})
}

// deleteScan removes a scan and its jobs, cancelling what runs. mu held.
func (s *Server) deleteScan(r scanRef) error {
	if c := s.running[r.key()]; c != nil {
		for _, cancel := range c {
			cancel()
		}
	}
	ks, err := s.st.List(r.jobPrefix())
	if err != nil {
		return err
	}
	for _, k := range ks {
		if err := s.del(k); err != nil {
			return err
		}
	}
	return s.del(r.key())
}

func (d dataScanServer) RunDataScan(_ context.Context, req *pb.RunDataScanRequest) (*pb.RunDataScanResponse, error) {
	s := d.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, _, err := s.parseScan(req.GetName())
	if err != nil {
		return nil, err
	}
	sc, err := s.getScan(r, req.GetName())
	if err != nil {
		return nil, err
	}
	switch sc.GetExecutionSpec().GetTrigger().GetMode().(type) {
	case *pb.Trigger_Schedule_:
		return nil, status.Errorf(codes.FailedPrecondition, "DataScan %s runs on a schedule: only OnDemand data scans can be run.", sc.GetName())
	case *pb.Trigger_OneTime_:
		return nil, status.Errorf(codes.FailedPrecondition, "DataScan %s is a one-time scan: run isn't supported for one-time scans.", sc.GetName())
	}
	if sc.GetState() != pb.State_ACTIVE {
		return nil, status.Errorf(codes.FailedPrecondition, "DataScan %s is %s.", sc.GetName(), sc.GetState())
	}
	j, err := s.newJob(r, sc)
	if err != nil {
		return nil, err
	}
	return &pb.RunDataScanResponse{Job: jobView(j, false)}, nil
}

// newJob records a PENDING job of the scan and queues it. mu held.
func (s *Server) newJob(r scanRef, sc *pb.DataScan) (*pb.DataScanJob, error) {
	id := newUID()
	now := s.ts()
	j := &pb.DataScanJob{Name: sc.GetName() + "/jobs/" + id, Uid: newUID(), CreateTime: now, State: pb.DataScanJob_PENDING, Type: sc.GetType()}
	switch sp := sc.GetSpec().(type) {
	case *pb.DataScan_DataQualitySpec:
		j.Spec = &pb.DataScanJob_DataQualitySpec{DataQualitySpec: sp.DataQualitySpec}
	case *pb.DataScan_DataProfileSpec:
		j.Spec = &pb.DataScanJob_DataProfileSpec{DataProfileSpec: sp.DataProfileSpec}
	}
	if err := s.save(r.jobKey(id), j); err != nil {
		return nil, err
	}
	sc.ExecutionStatus = &pb.DataScan_ExecutionStatus{LatestJobCreateTime: now,
		LatestJobStartTime: sc.GetExecutionStatus().GetLatestJobStartTime(), LatestJobEndTime: sc.GetExecutionStatus().GetLatestJobEndTime()}
	if err := s.save(r.key(), sc); err != nil {
		return nil, err
	}
	if err := s.pruneJobs(r); err != nil {
		return nil, err
	}
	s.enqueue(r, sc, id)
	return j, nil
}

// pruneJobs keeps a scan's newest maxJobsKept jobs, dropping the oldest
// finished ones. mu held.
func (s *Server) pruneJobs(r scanRef) error {
	ks, jobs, err := s.scanJobs(r)
	if err != nil || len(ks) <= maxJobsKept {
		return err
	}
	for i := maxJobsKept; i < len(ks); i++ {
		if !finished(jobs[i].GetState()) {
			continue
		}
		if err := s.del(ks[i]); err != nil {
			return err
		}
	}
	return nil
}

// scanJobs are a scan's jobs, newest first, with their keys. mu held.
func (s *Server) scanJobs(r scanRef) ([]string, []*pb.DataScanJob, error) {
	ks, err := s.keys(r.jobPrefix())
	if err != nil {
		return nil, nil, err
	}
	jobs := make([]*pb.DataScanJob, len(ks))
	for i, k := range ks {
		jobs[i] = &pb.DataScanJob{}
		if err := s.load(k, jobs[i]); err != nil {
			return nil, nil, err
		}
	}
	idx := make([]int, len(ks))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		ta, tb := jobs[idx[a]].GetCreateTime().AsTime(), jobs[idx[b]].GetCreateTime().AsTime()
		if !ta.Equal(tb) {
			return ta.After(tb)
		}
		return ks[idx[a]] > ks[idx[b]]
	})
	sk, sj := make([]string, len(ks)), make([]*pb.DataScanJob, len(ks))
	for i, n := range idx {
		sk[i], sj[i] = ks[n], jobs[n]
	}
	return sk, sj, nil
}

func finished(st pb.DataScanJob_State) bool {
	switch st {
	case pb.DataScanJob_SUCCEEDED, pb.DataScanJob_FAILED, pb.DataScanJob_CANCELLED, pb.DataScanJob_SUCCEEDED_WITH_ERRORS:
		return true
	}
	return false
}

func (d dataScanServer) GetDataScanJob(_ context.Context, req *pb.GetDataScanJobRequest) (*pb.DataScanJob, error) {
	s := d.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, job, err := s.parseScanJob(req.GetName())
	if err != nil {
		return nil, err
	}
	j, err := s.getJob(r, job, req.GetName())
	if err != nil {
		return nil, err
	}
	return jobView(j, req.GetView() == pb.GetDataScanJobRequest_FULL), nil
}

// jobFilterOpts: ListDataScanJobs filters on start_time and end_time only.
var jobFilterOpts = []aipfilter.Option{aipfilter.Fields("start_time", "end_time")}

func (d dataScanServer) ListDataScanJobs(_ context.Context, req *pb.ListDataScanJobsRequest) (*pb.ListDataScanJobsResponse, error) {
	s := d.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, _, err := s.parseScan(req.GetParent())
	if err != nil {
		return nil, err
	}
	if _, err := s.getScan(r, req.GetParent()); err != nil {
		return nil, err
	}
	if req.GetPageSize() < 0 {
		return nil, invalid("page_size must not be negative.")
	}
	_, jobs, err := s.scanJobs(r)
	if err != nil {
		return nil, err
	}
	for i := range jobs {
		jobs[i] = jobView(jobs[i], false)
	}
	if f := strings.TrimSpace(req.GetFilter()); f != "" {
		if jobs, err = aipfilter.Apply(f, jobs, jobFilterOpts...); err != nil {
			return nil, invalid("Invalid filter %q: %v", f, err)
		}
	}
	idx := make([]string, len(jobs))
	for i := range jobs {
		idx[i] = fmt.Sprint(i)
	}
	page, next, err := pageOf(req.GetParent()+"|jobs|"+req.GetFilter(), idx, req.GetPageToken(), req.GetPageSize(), defaultJobPage, maxJobPage)
	if err != nil {
		return nil, err
	}
	resp := &pb.ListDataScanJobsResponse{NextPageToken: next}
	for _, i := range page {
		var n int
		_, _ = fmt.Sscan(i, &n)
		resp.DataScanJobs = append(resp.DataScanJobs, jobs[n])
	}
	return resp, nil
}

// CancelDataScanJob cancels a pending or running job; cancelling a
// finished job is ignored.
func (d dataScanServer) CancelDataScanJob(_ context.Context, req *pb.CancelDataScanJobRequest) (*pb.CancelDataScanJobResponse, error) {
	s := d.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, job, err := s.parseScanJob(req.GetName())
	if err != nil {
		return nil, err
	}
	j, err := s.getJob(r, job, req.GetName())
	if err != nil {
		return nil, err
	}
	if finished(j.GetState()) || j.GetState() == pb.DataScanJob_CANCELING {
		return &pb.CancelDataScanJobResponse{}, nil
	}
	if j.GetState() == pb.DataScanJob_PENDING {
		j.State, j.EndTime, j.Message = pb.DataScanJob_CANCELLED, s.ts(), "The job was cancelled."
		s.cancelled[r.jobKey(job)] = true
	} else {
		j.State = pb.DataScanJob_CANCELING
		if cancel := s.running[r.key()][job]; cancel != nil {
			cancel()
		}
	}
	if err := s.save(r.jobKey(job), j); err != nil {
		return nil, err
	}
	return &pb.CancelDataScanJobResponse{}, nil
}

// GenerateDataQualityRules recommends rules from a data profile: the
// latest successful profile job of the scan named, or the job named.
func (d dataScanServer) GenerateDataQualityRules(_ context.Context, req *pb.GenerateDataQualityRulesRequest) (*pb.GenerateDataQualityRulesResponse, error) {
	s := d.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	var prof *pb.DataProfileResult
	if scanJobRE.MatchString(req.GetName()) {
		r, job, err := s.parseScanJob(req.GetName())
		if err != nil {
			return nil, err
		}
		j, err := s.getJob(r, job, req.GetName())
		if err != nil {
			return nil, err
		}
		if j.GetType() != pb.DataScanType_DATA_PROFILE || j.GetState() != pb.DataScanJob_SUCCEEDED {
			return nil, status.Errorf(codes.FailedPrecondition, "DataScanJob %s is not a successful, completed data profiling job.", req.GetName())
		}
		prof = j.GetDataProfileResult()
	} else {
		r, _, err := s.parseScan(req.GetName())
		if err != nil {
			return nil, invalid("Invalid name %q: it must be a data scan or a data scan job.", req.GetName())
		}
		sc, err := s.getScan(r, req.GetName())
		if err != nil {
			return nil, err
		}
		if sc.GetType() != pb.DataScanType_DATA_PROFILE {
			return nil, status.Errorf(codes.FailedPrecondition, "DataScan %s is not a data profiling scan.", req.GetName())
		}
		_, jobs, err := s.scanJobs(r)
		if err != nil {
			return nil, err
		}
		for _, j := range jobs {
			if j.GetState() == pb.DataScanJob_SUCCEEDED && j.GetDataProfileResult() != nil {
				prof = j.GetDataProfileResult()
				break
			}
		}
		if prof == nil && sc.GetDataProfileResult() != nil {
			prof = sc.GetDataProfileResult() // a one-time scan's
		}
		if prof == nil {
			return nil, status.Errorf(codes.FailedPrecondition, "DataScan %s has no successful, completed data profiling job.", req.GetName())
		}
	}
	return &pb.GenerateDataQualityRulesResponse{Rule: recommend(prof)}, nil
}

// --- Background: jobs, schedules and one-time scans.

// jobState is what the runner keeps of the jobs in flight.
type jobState struct {
	// running are the cancel functions of each scan's queued and running
	// jobs, by scan key then job ID ("" for a one-time scan's run).
	running map[string]map[string]context.CancelFunc
	// cancelled are the jobs cancelled while pending.
	cancelled map[string]bool
	// scanLocks serialize each scan's jobs: one runs at a time, the
	// others wait PENDING.
	scanLocks map[string]*sync.Mutex
	wg        sync.WaitGroup
	base      context.Context
	stop      context.CancelFunc
}

// enqueue starts a goroutine that runs the job (or the one-time scan's
// run when job is "") once the scan's previous jobs are done. mu held.
func (s *Server) enqueue(r scanRef, sc *pb.DataScan, job string) {
	if s.base == nil {
		s.base, s.stop = context.WithCancel(context.Background())
	}
	ctx, cancel := context.WithCancel(s.base)
	if s.running[r.key()] == nil {
		s.running[r.key()] = map[string]context.CancelFunc{}
	}
	s.running[r.key()][job] = cancel
	lk := s.scanLocks[r.key()]
	if lk == nil {
		lk = &sync.Mutex{}
		s.scanLocks[r.key()] = lk
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		lk.Lock()
		defer lk.Unlock()
		s.execute(ctx, r, sc.GetName(), job)
		s.mu.Lock()
		if m := s.running[r.key()]; m != nil {
			delete(m, job)
			if len(m) == 0 {
				delete(s.running, r.key())
			}
		}
		s.mu.Unlock()
	}()
}

// Close cancels the jobs in flight and waits for them.
func (s *Server) Close() {
	s.mu.Lock()
	stop := s.stop
	s.mu.Unlock()
	if stop != nil {
		stop()
	}
	s.wg.Wait()
}

// WaitJobs waits for every queued and running job to finish (tests).
func (s *Server) WaitJobs() { s.wg.Wait() }

// Tick runs what is due at now: scheduled scans whose next cron time has
// come get a job, and one-time scans past their TTL are deleted. `up`
// calls it every few seconds (StartScheduler).
func (s *Server) Tick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	now := s.now()
	ks, err := s.st.List(keyPrefix + "datascan/")
	if err != nil {
		return
	}
	for _, k := range ks {
		sc := &pb.DataScan{}
		if err := s.load(k, sc); err != nil || sc.GetState() != pb.State_ACTIVE {
			continue
		}
		r, _, err := s.parseScan(sc.GetName())
		if err != nil {
			continue
		}
		switch t := sc.GetExecutionSpec().GetTrigger().GetMode().(type) {
		case *pb.Trigger_Schedule_:
			sched, err := cronParser.Parse(t.Schedule.GetCron())
			if err != nil {
				continue
			}
			anchor := sc.GetUpdateTime().AsTime()
			if lc := sc.GetExecutionStatus().GetLatestJobCreateTime(); lc != nil && lc.AsTime().After(anchor) {
				anchor = lc.AsTime()
			}
			if next := sched.Next(anchor); !next.After(now) {
				_, _ = s.newJob(r, sc)
			}
		case *pb.Trigger_OneTime_:
			end := sc.GetExecutionStatus().GetLatestJobEndTime()
			if end == nil {
				continue
			}
			if !end.AsTime().Add(t.OneTime.GetTtlAfterScanCompletion().AsDuration()).After(now) {
				_ = s.deleteScan(r)
			}
		}
	}
}

// StartScheduler recovers the jobs a previous run of the instance left
// unfinished, then calls Tick every interval until ctx is done.
func (s *Server) StartScheduler(ctx context.Context, interval time.Duration) {
	s.RecoverJobs()
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.Tick()
			}
		}
	}()
}

// execute runs a job: PENDING to RUNNING to SUCCEEDED, FAILED or
// CANCELLED, then the post-scan actions, then the scan's latest result.
func (s *Server) execute(ctx context.Context, r scanRef, scanName, job string) {
	s.mu.Lock()
	sc, err := s.getScan(r, scanName)
	if err != nil || s.cancelled[r.jobKey(job)] {
		delete(s.cancelled, r.jobKey(job))
		s.mu.Unlock()
		return
	}
	var j *pb.DataScanJob
	if job != "" {
		if j, err = s.getJob(r, job, scanName+"/jobs/"+job); err != nil || j.GetState() != pb.DataScanJob_PENDING {
			s.mu.Unlock()
			return
		}
	} else {
		j = &pb.DataScanJob{Name: scanName + "/jobs/" + newUID(), CreateTime: s.ts(), Type: sc.GetType()}
	}
	start := s.ts()
	j.State, j.StartTime = pb.DataScanJob_RUNNING, start
	if job != "" {
		_ = s.save(r.jobKey(job), j)
	}
	sc.ExecutionStatus = &pb.DataScan_ExecutionStatus{LatestJobCreateTime: j.GetCreateTime(), LatestJobStartTime: start,
		LatestJobEndTime: sc.GetExecutionStatus().GetLatestJobEndTime()}
	_ = s.save(r.key(), sc)
	src, srcErr := s.sourceTarget(sc.GetData())
	prev := s.lastIncrementalEnd(r)
	wh, mailer := s.wh, s.mail
	s.mu.Unlock()

	run := &scanRun{wh: wh, scan: sc, job: j, src: src, prevEnd: prev, start: start.AsTime(), now: s.now}
	var res proto.Message
	if srcErr != nil {
		err = srcErr
	} else if wh == nil {
		err = errors.New("BigQuery is not served on this instance")
	} else {
		res, err = run.run(ctx)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	end := s.ts()
	j.EndTime = end
	switch {
	case ctx.Err() != nil:
		j.State, j.Message = pb.DataScanJob_CANCELLED, "The job was cancelled."
	case err != nil:
		j.State, j.Message = pb.DataScanJob_FAILED, err.Error()
	default:
		j.State = pb.DataScanJob_SUCCEEDED
		switch x := res.(type) {
		case *pb.DataQualityResult:
			j.Result = &pb.DataScanJob_DataQualityResult{DataQualityResult: x}
		case *pb.DataProfileResult:
			j.Result = &pb.DataScanJob_DataProfileResult{DataProfileResult: x}
		}
	}
	if j.GetState() != pb.DataScanJob_CANCELLED {
		// The post-scan actions, outside the lock: the export and the report.
		s.mu.Unlock()
		run.postScan(context.WithoutCancel(ctx), j, mailer)
		s.mu.Lock()
	}
	cur, err := s.getScan(r, scanName)
	if job != "" {
		if _, gerr := s.getJob(r, job, j.GetName()); gerr == nil {
			_ = s.save(r.jobKey(job), j)
		}
	}
	if err != nil {
		return // deleted meanwhile
	}
	cur.ExecutionStatus = &pb.DataScan_ExecutionStatus{LatestJobCreateTime: j.GetCreateTime(), LatestJobStartTime: start, LatestJobEndTime: end}
	if j.GetState() == pb.DataScanJob_SUCCEEDED {
		switch x := j.GetResult().(type) {
		case *pb.DataScanJob_DataQualityResult:
			cur.Result = &pb.DataScan_DataQualityResult{DataQualityResult: x.DataQualityResult}
		case *pb.DataScanJob_DataProfileResult:
			cur.Result = &pb.DataScan_DataProfileResult{DataProfileResult: x.DataProfileResult}
		}
	}
	_ = s.save(r.key(), cur)
}

// lastIncrementalEnd is the end of the range the scan's latest successful
// job scanned, "" when none did. mu held.
func (s *Server) lastIncrementalEnd(r scanRef) string {
	_, jobs, err := s.scanJobs(r)
	if err != nil {
		return ""
	}
	for _, j := range jobs {
		if j.GetState() != pb.DataScanJob_SUCCEEDED {
			continue
		}
		var sd *pb.ScannedData
		if q := j.GetDataQualityResult(); q != nil {
			sd = q.GetScannedData()
		} else if p := j.GetDataProfileResult(); p != nil {
			sd = p.GetScannedData()
		}
		if e := sd.GetIncrementalField().GetEnd(); e != "" {
			return e
		}
	}
	return ""
}

// resetScans deletes a project's scans and jobs (every project's when
// project is ""). mu held.
func (s *Server) resetScans(project string) error {
	prefix := keyPrefix + "datascan/"
	if project != "" {
		prefix += project + "/"
	}
	ks, err := s.st.List(prefix)
	if err != nil {
		return err
	}
	for _, k := range ks {
		parts := strings.Split(strings.TrimPrefix(k, keyPrefix+"datascan/"), "/")
		if len(parts) != 3 {
			continue
		}
		if err := s.deleteScan(scanRef{project: parts[0], location: parts[1], id: parts[2]}); err != nil {
			return err
		}
	}
	return nil
}

// TableLister is a Warehouse that also lists a project's tables, for the
// console's Table field.
type TableLister interface {
	Tables(ctx context.Context, project string) ([]string, error)
}

// Tables are a project's BigQuery tables as PROJECT.DATASET.TABLE, nil
// when the warehouse cannot list them.
func (s *Server) Tables(ctx context.Context, project string) []string {
	s.mu.Lock()
	wh := s.wh
	s.mu.Unlock()
	tl, ok := wh.(TableLister)
	if !ok {
		return nil
	}
	out, err := tl.Tables(ctx, project)
	if err != nil {
		return nil
	}
	return out
}

// RecoverJobs settles the jobs an instance stopped while they were in
// flight: a PENDING job is queued again; a RUNNING or CANCELING one,
// whose run was lost, ends FAILED, or CANCELLED when it was being
// cancelled (UNVERIFIED: Google's jobs do not outlive their service).
// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
func (s *Server) RecoverJobs() {
	s.mu.Lock()
	defer s.mu.Unlock()
	ks, err := s.st.List(keyPrefix + "datascan/")
	if err != nil {
		return
	}
	for _, k := range ks {
		sc := &pb.DataScan{}
		if err := s.load(k, sc); err != nil {
			continue
		}
		r, _, err := s.parseScan(sc.GetName())
		if err != nil {
			continue
		}
		jks, jobs, err := s.scanJobs(r)
		if err != nil {
			continue
		}
		// Oldest first, so the queue keeps its order.
		for i := len(jobs) - 1; i >= 0; i-- {
			j := jobs[i]
			switch j.GetState() {
			case pb.DataScanJob_PENDING:
				if _, running := s.running[r.key()][lastSegment(j.GetName())]; !running {
					s.enqueue(r, sc, lastSegment(j.GetName()))
				}
			case pb.DataScanJob_RUNNING, pb.DataScanJob_CANCELING:
				if _, running := s.running[r.key()][lastSegment(j.GetName())]; running {
					continue
				}
				j.EndTime = s.ts()
				if j.GetState() == pb.DataScanJob_CANCELING {
					j.State, j.Message = pb.DataScanJob_CANCELLED, "The job was cancelled."
				} else {
					j.State, j.Message = pb.DataScanJob_FAILED, "The job did not finish: the instance stopped while it ran."
				}
				_ = s.save(jks[i], j)
			}
		}
	}
}

func lastSegment(name string) string { return name[strings.LastIndex(name, "/")+1:] }
