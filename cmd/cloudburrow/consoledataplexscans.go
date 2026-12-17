package main

// Dataplex Universal Catalog's Data profiling & quality page (#3064), as
// Google's console has it (read 2026-12-16:
// https://docs.cloud.google.com/dataplex/docs/use-auto-data-quality and
// .../use-data-profiling, at
// console.cloud.google.com/dataplex/govern/data-profiling-and-quality):
// the project's data scans in every region; Create data quality scan and
// Create data profile scan (Display name, ID, Description, Table, Scope
// Incremental or Entire data with its Timestamp column, Filter rows,
// Filter columns and Mode for a profile, Sampling size, Execution
// identity, Schedule Repeat, On-demand or One-time run with Set
// post-scan results auto-deletion; a quality scan's rules, from Profile
// based recommendations or built-in, SQL row, SQL aggregate and SQL
// assertion rules; Export scan results to BigQuery table, Labels and a
// quality scan's Notification report); a scan's page with its Overview,
// its Data quality scan configuration (or Data profile scan
// configuration), Latest job results and Jobs history, Run now, Edit and
// Delete; a job's page with its results and, while it is Pending or
// Running, Cancel. Paths are [region, scan ID] and [region, scan ID,
// "jobs", job ID].

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	pb "cloud.google.com/go/dataplex/apiv1/dataplexpb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/dataplex"
)

type dataplexScansProvider struct {
	srv *dataplex.Server
	// tables lists a project's BigQuery tables as PROJECT.DATASET.TABLE,
	// the Table field's completions; nil offers none.
	tables func(ctx context.Context, project string) []string
}

func (p dataplexScansProvider) ID() string    { return "dataplex-quality" }
func (p dataplexScansProvider) Title() string { return "Data profiling & quality" }

func (p dataplexScansProvider) api() (pb.DataScanServiceServer, error) {
	if p.srv == nil {
		return nil, errors.New("Dataplex has not started")
	}
	return p.srv.DataScans(), nil
}

func (p dataplexScansProvider) scans(ctx context.Context, project string) ([]*pb.DataScan, error) {
	s, err := p.api()
	if err != nil {
		return nil, err
	}
	var out []*pb.DataScan
	for _, loc := range dataplex.Regions() {
		r, err := s.ListDataScans(ctx, &pb.ListDataScansRequest{Parent: "projects/" + project + "/locations/" + loc, PageSize: 1000})
		if err != nil {
			return nil, err
		}
		out = append(out, r.GetDataScans()...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetName() < out[j].GetName() })
	return out, nil
}

func dpScanType(t pb.DataScanType) string {
	switch t {
	case pb.DataScanType_DATA_QUALITY:
		return "Data quality"
	case pb.DataScanType_DATA_PROFILE:
		return "Data profile"
	}
	return "—"
}

func dpJobState(s pb.DataScanJob_State) string {
	switch s {
	case pb.DataScanJob_PENDING:
		return "Pending"
	case pb.DataScanJob_RUNNING:
		return "Running"
	case pb.DataScanJob_CANCELING:
		return "Canceling"
	case pb.DataScanJob_CANCELLED:
		return "Cancelled"
	case pb.DataScanJob_SUCCEEDED:
		return "Succeeded"
	case pb.DataScanJob_FAILED:
		return "Failed"
	case pb.DataScanJob_SUCCEEDED_WITH_ERRORS:
		return "Succeeded with errors"
	}
	return "—"
}

// dpTable is a scan's source as the page shows it: PROJECT.DATASET.TABLE,
// or the entity's name.
func dpTable(d *pb.DataScan) string {
	if r := d.GetData().GetResource(); r != "" {
		parts := strings.Split(strings.TrimPrefix(r, "//bigquery.googleapis.com/"), "/")
		if len(parts) == 6 {
			return parts[1] + "." + parts[3] + "." + parts[5]
		}
		return r
	}
	return kmsOrDash(d.GetData().GetEntity())
}

var dpFrequencies = map[string]string{"Hourly": "0 * * * *", "Daily": "0 0 * * *", "Weekly": "0 0 * * 0", "Monthly": "0 0 1 * *"}

func dpSchedule(d *pb.DataScan) string {
	switch t := d.GetExecutionSpec().GetTrigger().GetMode().(type) {
	case *pb.Trigger_Schedule_:
		for name, cron := range dpFrequencies {
			if cron == t.Schedule.GetCron() {
				return name
			}
		}
		return "Custom: " + t.Schedule.GetCron()
	case *pb.Trigger_OneTime_:
		return "One-time run"
	}
	return "On-demand"
}

func (p dataplexScansProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: []string{"Display name", "Type", "Table", "Region", "Schedule", "Last run", "Last run status"},
		NameColumn: "Scan", Noun: "data scans"}
	if project == "" {
		listing.Prompt = "Dataplex lists data scans per project. Choose one in the toolbar."
		return listing, nil
	}
	scans, err := p.scans(ctx, project)
	if err != nil {
		return console.Listing{}, err
	}
	s, _ := p.api()
	for _, d := range scans {
		loc, id := kmsLocation(d.GetName()), lastSegment(d.GetName())
		last, lastState := "—", "—"
		if st := d.GetExecutionStatus().GetLatestJobStartTime(); st != nil {
			last = kmsTime(st)
		}
		if r, err := s.ListDataScanJobs(ctx, &pb.ListDataScanJobsRequest{Parent: d.GetName(), PageSize: 1}); err == nil && len(r.GetDataScanJobs()) > 0 {
			lastState = dpJobState(r.GetDataScanJobs()[0].GetState())
		} else if d.GetExecutionStatus().GetLatestJobEndTime() != nil {
			lastState = "Succeeded"
			full, err := s.GetDataScan(ctx, &pb.GetDataScanRequest{Name: d.GetName(), View: pb.GetDataScanRequest_FULL})
			if err == nil && full.GetResult() == nil {
				lastState = "Failed"
			}
		}
		listing.Items = append(listing.Items, console.Resource{Name: id, Status: dataplexState(d.GetState()), Opens: []string{loc, id},
			Fields: map[string]string{"Display name": kmsOrDash(d.GetDisplayName()), "Type": dpScanType(d.GetType()), "Table": dpTable(d),
				"Region": loc, "Schedule": dpSchedule(d), "Last run": last, "Last run status": lastState}})
	}
	listing.Total = len(listing.Items)
	listing.RowsOpenable = true
	return listing, nil
}

// --- The forms.

var dpDimensions = []string{"COMPLETENESS", "ACCURACY", "CONSISTENCY", "VALIDITY", "UNIQUENESS", "FRESHNESS", "VOLUME"}

const (
	dpRuleNull      = "Null check"
	dpRuleRange     = "Range check"
	dpRuleSet       = "Set check"
	dpRuleRegex     = "Regex check"
	dpRuleUnique    = "Uniqueness check"
	dpRuleStatistic = "Statistic check"
	dpRuleSQLRow    = "SQL row check"
	dpRuleSQLAgg    = "SQL aggregate check"
	dpRuleAssertion = "SQL assertion"
)

var dpRuleTypes = []string{dpRuleNull, dpRuleRange, dpRuleSet, dpRuleRegex, dpRuleUnique, dpRuleStatistic, dpRuleSQLRow, dpRuleSQLAgg, dpRuleAssertion}

// dpRulesField is the rules' group: a row per rule, its type and what
// that type takes.
func dpRulesField(def string) console.Field {
	return console.Field{Name: "rules", Label: "Rule", Type: console.GroupFieldType, Default: def, Section: "Data quality rules", AddLabel: "Add rules",
		Help: "Built-in rule types take a column: Range check its Min and Max, Set check its Values (comma-separated), Regex check its Regex, " +
			"Statistic check its Statistic and Min or Max. SQL row check takes a boolean expression on a row, SQL aggregate check one on the table " +
			"(for example COUNT(*) > 0), SQL assertion a query that returns the rows in error; ${data()} is the scanned data. " +
			"The passing threshold (%) is a row-level rule's; Ignore null leaves null values out of range, set, regex and uniqueness checks.",
		Group: []console.Field{
			{Name: "type", Label: "Rule type", Type: "select", Options: dpRuleTypes},
			{Name: "column", Label: "Column", Type: "text"},
			{Name: "dimension", Label: "Dimension", Type: "select", Options: dpDimensions},
			{Name: "min", Label: "Min", Type: "text"},
			{Name: "max", Label: "Max", Type: "text"},
			{Name: "strictMin", Label: "Strict min", Type: "checkbox"},
			{Name: "strictMax", Label: "Strict max", Type: "checkbox"},
			{Name: "values", Label: "Values", Type: "text"},
			{Name: "regex", Label: "Regex", Type: "text"},
			{Name: "statistic", Label: "Statistic", Type: "select", Options: []string{"", "MEAN", "MIN", "MAX"}},
			{Name: "sql", Label: "SQL", Type: "textarea"},
			{Name: "threshold", Label: "Passing threshold (%)", Type: "text", Pattern: `(100|[0-9]{1,2}(\.[0-9]+)?)?`, Help: "a percentage from 0 to 100"},
			{Name: "ignoreNull", Label: "Ignore null", Type: "checkbox"},
			{Name: "name", Label: "Rule name", Type: "text", Pattern: `([a-zA-Z]([a-zA-Z0-9\-]{0,61}[a-zA-Z0-9])?)?`, Help: "letters, numbers and hyphens, starting with a letter"},
			{Name: "description", Label: "Description", Type: "text"},
		}}
}

// dpRuleRow is a rule as the group's row.
func dpRuleRow(r *pb.DataQualityRule) map[string]string {
	row := map[string]string{"column": r.GetColumn(), "dimension": r.GetDimension(), "name": r.GetName(), "description": r.GetDescription(),
		"ignoreNull": strconv.FormatBool(r.GetIgnoreNull()), "strictMin": "false", "strictMax": "false"}
	if r.GetThreshold() > 0 {
		row["threshold"] = strconv.FormatFloat(r.GetThreshold()*100, 'f', -1, 64)
	}
	switch t := r.GetRuleType().(type) {
	case *pb.DataQualityRule_NonNullExpectation_:
		row["type"] = dpRuleNull
	case *pb.DataQualityRule_RangeExpectation_:
		row["type"], row["min"], row["max"] = dpRuleRange, t.RangeExpectation.GetMinValue(), t.RangeExpectation.GetMaxValue()
		row["strictMin"], row["strictMax"] = strconv.FormatBool(t.RangeExpectation.GetStrictMinEnabled()), strconv.FormatBool(t.RangeExpectation.GetStrictMaxEnabled())
	case *pb.DataQualityRule_SetExpectation_:
		row["type"], row["values"] = dpRuleSet, strings.Join(t.SetExpectation.GetValues(), ", ")
	case *pb.DataQualityRule_RegexExpectation_:
		row["type"], row["regex"] = dpRuleRegex, t.RegexExpectation.GetRegex()
	case *pb.DataQualityRule_UniquenessExpectation_:
		row["type"] = dpRuleUnique
	case *pb.DataQualityRule_StatisticRangeExpectation_:
		e := t.StatisticRangeExpectation
		row["type"], row["min"], row["max"] = dpRuleStatistic, e.GetMinValue(), e.GetMaxValue()
		row["strictMin"], row["strictMax"] = strconv.FormatBool(e.GetStrictMinEnabled()), strconv.FormatBool(e.GetStrictMaxEnabled())
		if e.GetStatistic() != pb.DataQualityRule_StatisticRangeExpectation_STATISTIC_UNDEFINED {
			row["statistic"] = e.GetStatistic().String()
		}
	case *pb.DataQualityRule_RowConditionExpectation_:
		row["type"], row["sql"] = dpRuleSQLRow, t.RowConditionExpectation.GetSqlExpression()
	case *pb.DataQualityRule_TableConditionExpectation_:
		row["type"], row["sql"] = dpRuleSQLAgg, t.TableConditionExpectation.GetSqlExpression()
	case *pb.DataQualityRule_SqlAssertion_:
		row["type"], row["sql"] = dpRuleAssertion, t.SqlAssertion.GetSqlStatement()
	}
	return row
}

func dpRulesJSON(rules []*pb.DataQualityRule) string {
	if len(rules) == 0 {
		return ""
	}
	rows := make([]map[string]string, len(rules))
	for i, r := range rules {
		rows[i] = dpRuleRow(r)
	}
	b, _ := json.Marshal(rows)
	return string(b)
}

// dpParseRules reads the rules' rows. prev are the scan's rules, whose
// debug queries, attributes and suspension a row of the same name keeps.
func dpParseRules(value string, prev []*pb.DataQualityRule) ([]*pb.DataQualityRule, error) {
	rows, err := console.ParseGroup(value)
	if err != nil {
		return nil, err
	}
	byName := map[string]*pb.DataQualityRule{}
	for _, r := range prev {
		if r.GetName() != "" {
			byName[r.GetName()] = r
		}
	}
	var out []*pb.DataQualityRule
	for i, row := range rows {
		r := &pb.DataQualityRule{Column: strings.TrimSpace(row["column"]), Dimension: row["dimension"], Name: strings.TrimSpace(row["name"]),
			Description: row["description"], IgnoreNull: row["ignoreNull"] == "true"}
		if t := strings.TrimSpace(row["threshold"]); t != "" {
			v, err := strconv.ParseFloat(t, 64)
			if err != nil || v < 0 || v > 100 {
				return nil, fmt.Errorf("rule %d: the passing threshold is a percentage from 0 to 100", i+1)
			}
			r.Threshold = v / 100
		}
		min, max := strings.TrimSpace(row["min"]), strings.TrimSpace(row["max"])
		switch row["type"] {
		case dpRuleNull:
			r.RuleType = &pb.DataQualityRule_NonNullExpectation_{NonNullExpectation: &pb.DataQualityRule_NonNullExpectation{}}
		case dpRuleRange:
			r.RuleType = &pb.DataQualityRule_RangeExpectation_{RangeExpectation: &pb.DataQualityRule_RangeExpectation{MinValue: min, MaxValue: max,
				StrictMinEnabled: row["strictMin"] == "true", StrictMaxEnabled: row["strictMax"] == "true"}}
		case dpRuleSet:
			var vals []string
			for _, v := range strings.Split(row["values"], ",") {
				if v = strings.TrimSpace(v); v != "" {
					vals = append(vals, v)
				}
			}
			r.RuleType = &pb.DataQualityRule_SetExpectation_{SetExpectation: &pb.DataQualityRule_SetExpectation{Values: vals}}
		case dpRuleRegex:
			r.RuleType = &pb.DataQualityRule_RegexExpectation_{RegexExpectation: &pb.DataQualityRule_RegexExpectation{Regex: row["regex"]}}
		case dpRuleUnique:
			r.RuleType = &pb.DataQualityRule_UniquenessExpectation_{UniquenessExpectation: &pb.DataQualityRule_UniquenessExpectation{}}
		case dpRuleStatistic:
			r.RuleType = &pb.DataQualityRule_StatisticRangeExpectation_{StatisticRangeExpectation: &pb.DataQualityRule_StatisticRangeExpectation{
				Statistic: pb.DataQualityRule_StatisticRangeExpectation_ColumnStatistic(pb.DataQualityRule_StatisticRangeExpectation_ColumnStatistic_value[row["statistic"]]),
				MinValue:  min, MaxValue: max, StrictMinEnabled: row["strictMin"] == "true", StrictMaxEnabled: row["strictMax"] == "true"}}
		case dpRuleSQLRow:
			r.RuleType = &pb.DataQualityRule_RowConditionExpectation_{RowConditionExpectation: &pb.DataQualityRule_RowConditionExpectation{SqlExpression: row["sql"]}}
		case dpRuleSQLAgg:
			r.RuleType = &pb.DataQualityRule_TableConditionExpectation_{TableConditionExpectation: &pb.DataQualityRule_TableConditionExpectation{SqlExpression: row["sql"]}}
		case dpRuleAssertion:
			r.RuleType = &pb.DataQualityRule_SqlAssertion_{SqlAssertion: &pb.DataQualityRule_SqlAssertion{SqlStatement: row["sql"]}}
		default:
			return nil, fmt.Errorf("rule %d: unknown rule type %q", i+1, row["type"])
		}
		if old := byName[r.GetName()]; old != nil {
			r.DebugQueries, r.Attributes, r.Suspended = old.GetDebugQueries(), old.GetAttributes(), old.GetSuspended()
		}
		out = append(out, r)
	}
	return out, nil
}

// dpSourceField is the Table: PROJECT.DATASET.TABLE (DATASET.TABLE in
// the project), or a Dataplex entity's name.
func (p dataplexScansProvider) dpSourceField(ctx context.Context, project string) console.Field {
	f := console.Field{Name: "table", Label: "Table", Type: "text", Required: true, Section: "Define scan",
		Help: "A BigQuery table as PROJECT.DATASET.TABLE (or DATASET.TABLE in this project), or a Dataplex entity, " +
			"projects/PROJECT/locations/REGION/lakes/LAKE/zones/ZONE/entities/ENTITY. Only standard BigQuery tables are supported."}
	if p.tables != nil && project != "" {
		f.Completions = p.tables(ctx, project)
	}
	return f
}

// dpSource reads the Table field.
func dpSource(project, v string) (*pb.DataSource, error) {
	v = strings.TrimSpace(v)
	if strings.HasPrefix(v, "projects/") && strings.Contains(v, "/entities/") {
		return &pb.DataSource{Source: &pb.DataSource_Entity{Entity: v}}, nil
	}
	if strings.HasPrefix(v, "//bigquery.googleapis.com/") {
		return &pb.DataSource{Source: &pb.DataSource_Resource{Resource: v}}, nil
	}
	parts := strings.Split(strings.ReplaceAll(v, ":", "."), ".")
	if len(parts) == 2 {
		parts = append([]string{project}, parts...)
	}
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return nil, fmt.Errorf("the table %q is not PROJECT.DATASET.TABLE", v)
	}
	return &pb.DataSource{Source: &pb.DataSource_Resource{Resource: "//bigquery.googleapis.com/projects/" + parts[0] + "/datasets/" + parts[1] + "/tables/" + parts[2]}}, nil
}

// dpScheduleFields are Schedule's fields, at d's values (nil for a new
// scan).
func dpScheduleFields(d *pb.DataScan) []console.Field {
	sched, freq, cron, ttl, autoDelete := "On-demand", "Daily", "", "", "false"
	switch t := d.GetExecutionSpec().GetTrigger().GetMode().(type) {
	case *pb.Trigger_Schedule_:
		sched, freq, cron = "Repeat", "Custom", t.Schedule.GetCron()
		for name, c := range dpFrequencies {
			if c == cron {
				freq = name
			}
		}
	case *pb.Trigger_OneTime_:
		sched = "One-time run"
		if d := t.OneTime.GetTtlAfterScanCompletion(); d != nil {
			autoDelete, ttl = "true", strconv.FormatFloat(d.AsDuration().Hours()/24, 'f', -1, 64)
		}
	}
	oneTime := []string{"One-time run"}
	if d != nil && sched != "One-time run" {
		oneTime = nil
	}
	options := append([]string{"Repeat", "On-demand"}, oneTime...)
	if d != nil && sched == "One-time run" {
		options = oneTime
	}
	return []console.Field{
		{Name: "schedule", Label: "Schedule", Type: "radio", Options: options, Default: sched, Section: "Schedule",
			Help: "Repeat runs the scan on a schedule; On-demand when you click Run now; One-time run once, when the scan is created. " +
				"A one-time scan cannot be changed to or from another schedule."},
		{Name: "frequency", Label: "Repeats", Type: "select", Options: []string{"Hourly", "Daily", "Weekly", "Monthly", "Custom"}, Default: freq,
			Section: "Schedule", ShowWhen: "schedule=Repeat"},
		{Name: "cron", Label: "Custom schedule", Type: "text", Default: cron, Section: "Schedule", ShowWhen: "schedule=Repeat&frequency=Custom",
			Help: "A unix-cron schedule, optionally prefixed CRON_TZ=ZONE or TZ=ZONE, such as TZ=America/New_York 0 6 * * 1."},
		{Name: "autoDelete", Label: "Set post-scan results auto-deletion", Type: "checkbox", Default: autoDelete, Section: "Schedule", ShowWhen: "schedule=One-time run"},
		{Name: "ttlDays", Label: "Delete the scan after (days)", Type: "text", Default: ttl, Section: "Schedule", Pattern: `([0-9]+(\.[0-9]+)?)?`,
			ShowWhen: "schedule=One-time run&autoDelete", Help: "From 0 to 365 days after the scan completes; 1 day when not set."},
	}
}

func dpTrigger(values map[string]string) (*pb.Trigger, error) {
	switch values["schedule"] {
	case "Repeat":
		cron := dpFrequencies[values["frequency"]]
		if values["frequency"] == "Custom" {
			cron = strings.TrimSpace(values["cron"])
		}
		return &pb.Trigger{Mode: &pb.Trigger_Schedule_{Schedule: &pb.Trigger_Schedule{Cron: cron}}}, nil
	case "One-time run":
		ot := &pb.Trigger_OneTime{}
		if values["autoDelete"] == "true" && strings.TrimSpace(values["ttlDays"]) != "" {
			days, err := strconv.ParseFloat(strings.TrimSpace(values["ttlDays"]), 64)
			if err != nil {
				return nil, fmt.Errorf("the auto-deletion is a number of days")
			}
			ot.TtlAfterScanCompletion = durationpb.New(time.Duration(days * 24 * float64(time.Hour)))
		}
		return &pb.Trigger{Mode: &pb.Trigger_OneTime_{OneTime: ot}}, nil
	}
	return &pb.Trigger{Mode: &pb.Trigger_OnDemand_{OnDemand: &pb.Trigger_OnDemand{}}}, nil
}

// dpDataFields are Filter rows and Sampling size, at their values.
func dpDataFields(rowFilter string, sampling float32, lightweight bool) []console.Field {
	show := ""
	if lightweight {
		show = "mode=STANDARD"
	}
	samp := "100"
	if sampling > 0 {
		samp = strconv.FormatFloat(float64(sampling), 'f', -1, 32)
	}
	and := func(s string) string {
		if show == "" {
			return s
		}
		return show + "&" + s
	}
	return []console.Field{
		{Name: "filterRows", Label: "Filter rows", Type: "checkbox", Default: strconv.FormatBool(rowFilter != ""), Section: "Define scan", ShowWhen: show},
		{Name: "rowFilter", Label: "Row filter", Type: "textarea", Default: rowFilter, Section: "Define scan", ShowWhen: and("filterRows"),
			Help: "A SQL expression of a WHERE clause, such as col1 >= 0 AND col2 < 10."},
		{Name: "sampling", Label: "Sampling size (%)", Type: "text", Default: samp, Section: "Define scan", ShowWhen: show,
			Pattern: `(100(\.0{1,3})?|[0-9]{1,2}(\.[0-9]{1,3})?)`, Help: "a percentage from 0.0 to 100.0 with up to three decimals; 100 scans all the data"},
	}
}

func dpSampling(values map[string]string) (float32, error) {
	v := strings.TrimSpace(values["sampling"])
	if v == "" {
		return 0, nil
	}
	f, err := strconv.ParseFloat(v, 32)
	if err != nil {
		return 0, fmt.Errorf("the sampling size is a percentage")
	}
	if f == 100 {
		return 0, nil
	}
	return float32(f), nil
}

func dpRowFilter(values map[string]string) string {
	if values["filterRows"] != "true" {
		return ""
	}
	return strings.TrimSpace(values["rowFilter"])
}

// dpExportFields are Export scan results to BigQuery table's fields.
func dpExportFields(table string) []console.Field {
	dataset, tbl := "", ""
	if table != "" {
		parts := strings.Split(strings.TrimPrefix(table, "//bigquery.googleapis.com/"), "/")
		if len(parts) == 6 {
			dataset, tbl = parts[1]+"."+parts[3], parts[5]
		}
	}
	return []console.Field{
		{Name: "export", Label: "Export scan results to BigQuery table", Type: "checkbox", Default: strconv.FormatBool(table != ""), Section: "Actions"},
		{Name: "exportDataset", Label: "BigQuery dataset", Type: "text", Default: dataset, Section: "Actions", ShowWhen: "export",
			Help: "PROJECT.DATASET, or DATASET in this project. The dataset must exist."},
		{Name: "exportTable", Label: "BigQuery table", Type: "text", Default: tbl, Section: "Actions", ShowWhen: "export",
			Help: "The results table; it is created when it does not exist."},
	}
}

func dpExportTable(project string, values map[string]string) (string, error) {
	if values["export"] != "true" {
		return "", nil
	}
	ds := strings.Split(strings.ReplaceAll(strings.TrimSpace(values["exportDataset"]), ":", "."), ".")
	if len(ds) == 1 {
		ds = []string{project, ds[0]}
	}
	t := strings.TrimSpace(values["exportTable"])
	if len(ds) != 2 || ds[1] == "" || t == "" {
		return "", fmt.Errorf("the export needs a BigQuery dataset and table")
	}
	return "//bigquery.googleapis.com/projects/" + ds[0] + "/datasets/" + ds[1] + "/tables/" + t, nil
}

// dpNotificationFields are a quality scan's Notification report.
func dpNotificationFields(n *pb.DataQualitySpec_PostScanActions_NotificationReport) []console.Field {
	score := ""
	if t := n.GetScoreThresholdTrigger(); t != nil {
		score = strconv.FormatFloat(float64(t.GetScoreThreshold()), 'f', -1, 32)
	}
	return []console.Field{
		{Name: "notify", Label: "Notification report", Type: "checkbox", Default: strconv.FormatBool(n != nil), Section: "Actions"},
		{Name: "emails", Label: "Email IDs", Type: "text", Default: strings.Join(n.GetRecipients().GetEmails(), ", "), Section: "Actions", ShowWhen: "notify",
			Help: "Up to five addresses, comma-separated."},
		{Name: "onScore", Label: "Quality score (<)", Type: "checkbox", Default: strconv.FormatBool(score != ""), Section: "Actions", ShowWhen: "notify"},
		{Name: "scoreThreshold", Label: "Score threshold", Type: "text", Default: score, Section: "Actions", ShowWhen: "notify&onScore",
			Pattern: `(100|[0-9]{1,2}(\.[0-9]+)?)?`, Help: "a score from 0 to 100"},
		{Name: "onFailure", Label: "Job failures", Type: "checkbox", Default: strconv.FormatBool(n.GetJobFailureTrigger() != nil), Section: "Actions", ShowWhen: "notify"},
		{Name: "onEnd", Label: "Job completion (success or failure)", Type: "checkbox", Default: strconv.FormatBool(n.GetJobEndTrigger() != nil), Section: "Actions", ShowWhen: "notify"},
	}
}

func dpNotification(values map[string]string) (*pb.DataQualitySpec_PostScanActions_NotificationReport, error) {
	if values["notify"] != "true" {
		return nil, nil
	}
	var emails []string
	for _, e := range strings.Split(values["emails"], ",") {
		if e = strings.TrimSpace(e); e != "" {
			emails = append(emails, e)
		}
	}
	n := &pb.DataQualitySpec_PostScanActions_NotificationReport{Recipients: &pb.DataQualitySpec_PostScanActions_Recipients{Emails: emails}}
	if values["onScore"] == "true" {
		v, err := strconv.ParseFloat(strings.TrimSpace(values["scoreThreshold"]), 32)
		if err != nil {
			return nil, fmt.Errorf("the quality score threshold is a number from 0 to 100")
		}
		n.ScoreThresholdTrigger = &pb.DataQualitySpec_PostScanActions_ScoreThresholdTrigger{ScoreThreshold: float32(v)}
	}
	if values["onFailure"] == "true" {
		n.JobFailureTrigger = &pb.DataQualitySpec_PostScanActions_JobFailureTrigger{}
	}
	if values["onEnd"] == "true" {
		n.JobEndTrigger = &pb.DataQualitySpec_PostScanActions_JobEndTrigger{}
	}
	return n, nil
}

func dpIdentityField() console.Field {
	return console.Field{Name: "identity", Label: "Execution identity", Type: "radio", Section: "Define scan",
		Options: []string{"agent", "serviceAccount", "user"}, Default: "agent",
		OptionLabels: map[string]string{"agent": "Dataplex service agent", "serviceAccount": "Service account", "user": "User credential"},
		Help:         "User credential is for one-time runs only. It cannot be changed later."}
}

func dpIdentity(values map[string]string) *pb.ExecutionIdentity {
	switch values["identity"] {
	case "serviceAccount":
		return &pb.ExecutionIdentity{Identity: &pb.ExecutionIdentity_ServiceAccount_{ServiceAccount: &pb.ExecutionIdentity_ServiceAccount{Email: strings.TrimSpace(values["serviceAccount"])}}}
	case "user":
		return &pb.ExecutionIdentity{Identity: &pb.ExecutionIdentity_UserCredential_{UserCredential: &pb.ExecutionIdentity_UserCredential{}}}
	case "agent":
		return &pb.ExecutionIdentity{Identity: &pb.ExecutionIdentity_DataplexServiceAgent_{DataplexServiceAgent: &pb.ExecutionIdentity_DataplexServiceAgent{}}}
	}
	return nil
}

func dpFieldNames(v string) *pb.DataProfileSpec_SelectedFields {
	var names []string
	for _, f := range strings.Split(v, ",") {
		if f = strings.TrimSpace(f); f != "" {
			names = append(names, f)
		}
	}
	if len(names) == 0 {
		return nil
	}
	return &pb.DataProfileSpec_SelectedFields{FieldNames: names}
}

// qualityForm is Create data quality scan's (and, with d, Edit's) fields.
func (p dataplexScansProvider) qualityForm(ctx context.Context, project string, d *pb.DataScan) []console.Field {
	q := d.GetDataQualitySpec()
	fields := p.commonHead(ctx, project, d)
	fields = append(fields, dpDataFields(q.GetRowFilter(), q.GetSamplingPercent(), false)...)
	if d == nil {
		fields = append(fields, dpIdentityField(),
			console.Field{Name: "serviceAccount", Label: "Service account", Type: "text", Section: "Define scan", ShowWhen: "identity=serviceAccount"})
	}
	fields = append(fields, dpScheduleFields(d)...)
	if d == nil {
		fields = append(fields, console.Field{Name: "recommendFrom", Label: "Profile based recommendations", Type: "select", Section: "Data quality rules",
			Options: append([]string{""}, p.profileScans(ctx, project)...),
			Help:    "A data profile scan with a successful job: the rules its latest profile recommends are added to the rules below."})
	}
	fields = append(fields, dpRulesField(dpRulesJSON(q.GetRules())))
	fields = append(fields, dpExportFields(q.GetPostScanActions().GetBigqueryExport().GetResultsTable())...)
	fields = append(fields, dataplexLabelField(console.FormatMap(d.GetLabels())))
	fields[len(fields)-1].Section = "Actions"
	return append(fields, dpNotificationFields(q.GetPostScanActions().GetNotificationReport())...)
}

// profileForm is Create data profile scan's (and, with d, Edit's).
func (p dataplexScansProvider) profileForm(ctx context.Context, project string, d *pb.DataScan) []console.Field {
	ps := d.GetDataProfileSpec()
	fields := p.commonHead(ctx, project, d)
	mode := "STANDARD"
	if ps.GetMode() == pb.DataProfileSpec_LIGHTWEIGHT {
		mode = "LIGHTWEIGHT"
	}
	fields = append(fields, console.Field{Name: "mode", Label: "Mode", Type: "radio", Options: []string{"STANDARD", "LIGHTWEIGHT"}, Default: mode,
		OptionLabels: map[string]string{"STANDARD": "Standard", "LIGHTWEIGHT": "Lightweight"}, Section: "Define scan",
		Help: "A lightweight profile takes no row filter, column filter or sampling."})
	fields = append(fields, dpDataFields(ps.GetRowFilter(), ps.GetSamplingPercent(), true)...)
	inc, exc := strings.Join(ps.GetIncludeFields().GetFieldNames(), ", "), strings.Join(ps.GetExcludeFields().GetFieldNames(), ", ")
	fields = append(fields,
		console.Field{Name: "filterColumns", Label: "Filter columns", Type: "checkbox", Default: strconv.FormatBool(inc != "" || exc != ""), Section: "Define scan", ShowWhen: "mode=STANDARD"},
		console.Field{Name: "includeColumns", Label: "Include columns", Type: "text", Default: inc, Section: "Define scan", ShowWhen: "mode=STANDARD&filterColumns",
			Help: "Top-level column names, comma-separated; all columns when empty."},
		console.Field{Name: "excludeColumns", Label: "Exclude columns", Type: "text", Default: exc, Section: "Define scan", ShowWhen: "mode=STANDARD&filterColumns"})
	if d == nil {
		fields = append(fields, dpIdentityField(),
			console.Field{Name: "serviceAccount", Label: "Service account", Type: "text", Section: "Define scan", ShowWhen: "identity=serviceAccount"})
	}
	fields = append(fields, dpScheduleFields(d)...)
	fields = append(fields, dpExportFields(ps.GetPostScanActions().GetBigqueryExport().GetResultsTable())...)
	fields = append(fields, dataplexLabelField(console.FormatMap(d.GetLabels())))
	fields[len(fields)-1].Section = "Actions"
	return fields
}

// commonHead are Display name, ID, Description, the region and the
// Table, with Scope: an edit shows the immutable ones as such.
func (p dataplexScansProvider) commonHead(ctx context.Context, project string, d *pb.DataScan) []console.Field {
	if d != nil {
		return []console.Field{
			{Name: "displayName", Label: "Display name", Type: "text", Default: d.GetDisplayName(), Section: "Define scan"},
			{Name: "description", Label: "Description", Type: "textarea", Default: d.GetDescription(), Section: "Define scan"},
		}
	}
	return []console.Field{
		{Name: "displayName", Label: "Display name", Type: "text", Section: "Define scan"},
		{Name: "scanId", Label: "ID", Type: "text", Required: true, Pattern: dataplexIDPattern, Help: dataplexIDHelp, DeriveFrom: "displayName", Section: "Define scan"},
		{Name: "description", Label: "Description", Type: "textarea", Section: "Define scan"},
		{Name: "region", Label: "Region", Type: "select", Required: true, Options: dataplex.Regions(), Default: "us-central1", Section: "Define scan",
			Help: "The scan's region; it cannot be changed later."},
		p.dpSourceField(ctx, project),
		{Name: "scope", Label: "Scope", Type: "radio", Options: []string{"Entire data", "Incremental"}, Default: "Entire data", Section: "Define scan",
			Help: "Incremental scans only the rows newer than the previous job's, by a DATE or TIMESTAMP column."},
		{Name: "timestampColumn", Label: "Timestamp column", Type: "text", Section: "Define scan", ShowWhen: "scope=Incremental"},
	}
}

// profileScans are the project's profile scans with a successful job,
// as REGION/ID.
func (p dataplexScansProvider) profileScans(ctx context.Context, project string) []string {
	if project == "" {
		return nil
	}
	scans, err := p.scans(ctx, project)
	if err != nil {
		return nil
	}
	var out []string
	for _, d := range scans {
		if d.GetType() == pb.DataScanType_DATA_PROFILE {
			out = append(out, kmsLocation(d.GetName())+"/"+lastSegment(d.GetName()))
		}
	}
	return out
}

func (p dataplexScansProvider) CreateForm() (string, []console.Field) {
	return "Create data quality scan", p.qualityForm(context.Background(), "", nil)
}

// CreateFormFor fills the Table's completions and the recommendations'
// profile scans for the project.
func (p dataplexScansProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	return p.qualityForm(ctx, project, nil)
}

// newScan is the scan a create form's values describe, spec aside.
func newScan(project string, values map[string]string) (*pb.DataScan, error) {
	src, err := dpSource(project, values["table"])
	if err != nil {
		return nil, err
	}
	labels, err := console.ParseMap(values["labels"])
	if err != nil {
		return nil, err
	}
	trig, err := dpTrigger(values)
	if err != nil {
		return nil, err
	}
	d := &pb.DataScan{DisplayName: values["displayName"], Description: values["description"], Labels: labels, Data: src,
		ExecutionSpec: &pb.DataScan_ExecutionSpec{Trigger: trig}, ExecutionIdentity: dpIdentity(values)}
	if values["scope"] == "Incremental" {
		d.ExecutionSpec.Incremental = &pb.DataScan_ExecutionSpec_Field{Field: strings.TrimSpace(values["timestampColumn"])}
	}
	return d, nil
}

func (p dataplexScansProvider) create(ctx context.Context, project string, values map[string]string, d *pb.DataScan) (string, error) {
	s, err := p.api()
	if err != nil {
		return "", err
	}
	op, err := s.CreateDataScan(ctx, &pb.CreateDataScanRequest{Parent: "projects/" + project + "/locations/" + values["region"],
		DataScanId: strings.TrimSpace(values["scanId"]), DataScan: d})
	if err != nil {
		return "", err
	}
	md := &pb.OperationMetadata{}
	_ = op.GetMetadata().UnmarshalTo(md)
	return md.GetTarget(), nil
}

func (p dataplexScansProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	if project == "" {
		return "", fmt.Errorf("choose a project before creating a data scan")
	}
	d, err := newScan(project, values)
	if err != nil {
		return "", err
	}
	q, err := p.qualitySpec(ctx, project, values, nil)
	if err != nil {
		return "", err
	}
	d.Spec = &pb.DataScan_DataQualitySpec{DataQualitySpec: q}
	return p.create(ctx, project, values, d)
}

// qualitySpec is the quality form's spec; prev the scan's, on an edit.
func (p dataplexScansProvider) qualitySpec(ctx context.Context, project string, values map[string]string, prev *pb.DataQualitySpec) (*pb.DataQualitySpec, error) {
	rules, err := dpParseRules(values["rules"], prev.GetRules())
	if err != nil {
		return nil, err
	}
	if from := values["recommendFrom"]; from != "" {
		s, err := p.api()
		if err != nil {
			return nil, err
		}
		loc, id, _ := strings.Cut(from, "/")
		g, err := s.GenerateDataQualityRules(ctx, &pb.GenerateDataQualityRulesRequest{Name: "projects/" + project + "/locations/" + loc + "/dataScans/" + id})
		if err != nil {
			return nil, err
		}
		rules = append(rules, g.GetRule()...)
	}
	sampling, err := dpSampling(values)
	if err != nil {
		return nil, err
	}
	table, err := dpExportTable(project, values)
	if err != nil {
		return nil, err
	}
	n, err := dpNotification(values)
	if err != nil {
		return nil, err
	}
	q := &pb.DataQualitySpec{Rules: rules, SamplingPercent: sampling, RowFilter: dpRowFilter(values), Filter: prev.GetFilter()}
	if table != "" || n != nil {
		q.PostScanActions = &pb.DataQualitySpec_PostScanActions{NotificationReport: n}
		if table != "" {
			q.PostScanActions.BigqueryExport = &pb.DataQualitySpec_PostScanActions_BigQueryExport{ResultsTable: table}
		}
	}
	return q, nil
}

func (p dataplexScansProvider) profileSpec(project string, values map[string]string) (*pb.DataProfileSpec, error) {
	table, err := dpExportTable(project, values)
	if err != nil {
		return nil, err
	}
	ps := &pb.DataProfileSpec{Mode: pb.DataProfileSpec_STANDARD}
	if values["mode"] == "LIGHTWEIGHT" {
		ps.Mode = pb.DataProfileSpec_LIGHTWEIGHT
	} else {
		if ps.SamplingPercent, err = dpSampling(values); err != nil {
			return nil, err
		}
		ps.RowFilter = dpRowFilter(values)
		if values["filterColumns"] == "true" {
			ps.IncludeFields, ps.ExcludeFields = dpFieldNames(values["includeColumns"]), dpFieldNames(values["excludeColumns"])
		}
	}
	if table != "" {
		ps.PostScanActions = &pb.DataProfileSpec_PostScanActions{BigqueryExport: &pb.DataProfileSpec_PostScanActions_BigQueryExport{ResultsTable: table}}
	}
	return ps, nil
}

// ListActions is Create data profile scan, beside Create data quality
// scan, as Google's page has both.
func (p dataplexScansProvider) ListActions(ctx context.Context, project string) []console.Action {
	if project == "" {
		return nil
	}
	return []console.Action{{ID: "create-profile", Label: "Create data profile scan", Title: "Create data profile scan", Submit: "Create",
		Page: true, Fields: p.profileForm(ctx, project, nil)}}
}

// --- A scan's and a job's pages.

func (p dataplexScansProvider) scanName(project string, path []string) string {
	return "projects/" + project + "/locations/" + path[0] + "/dataScans/" + path[1]
}

func dpPercent(v float64) string { return strconv.FormatFloat(v*100, 'f', 2, 64) + "%" }

func dpScore(s *float32) string {
	if s == nil {
		return "—"
	}
	return strconv.FormatFloat(float64(*s), 'f', 2, 32) + "%"
}

func dpPassed(b bool) string {
	if b {
		return "Passed"
	}
	return "Failed"
}

// dpRuleKind is a rule's type as the page names it.
func dpRuleKind(r *pb.DataQualityRule) string { return dpRuleRow(r)["type"] }

func dpRuleParams(r *pb.DataQualityRule) string {
	row := dpRuleRow(r)
	var parts []string
	for _, k := range []string{"min", "max", "values", "regex", "statistic", "sql"} {
		if v := row[k]; v != "" {
			parts = append(parts, k+": "+v)
		}
	}
	if len(parts) == 0 {
		return "—"
	}
	return strings.Join(parts, "; ")
}

func dpRuleName(r *pb.DataQualityRule, i int) string {
	if r.GetName() != "" {
		return r.GetName()
	}
	return fmt.Sprintf("Rule %d", i+1)
}

// qualityResults is a quality result's rules listing.
func qualityResults(res *pb.DataQualityResult) console.Listing {
	l := console.Listing{Columns: []string{"Rule type", "Column", "Dimension", "Result", "Evaluated", "Passed", "Null", "Pass ratio", "Failing rows query"},
		NameColumn: "Rule", Noun: "rules"}
	for i, rr := range res.GetRules() {
		r := rr.GetRule()
		eval, passed, ratio := "—", "—", "—"
		if rr.GetEvaluatedCount() > 0 || rr.GetPassRatio() > 0 {
			eval, passed, ratio = fmt.Sprint(rr.GetEvaluatedCount()), fmt.Sprint(rr.GetPassedCount()), dpPercent(rr.GetPassRatio())
		}
		if _, ok := r.GetRuleType().(*pb.DataQualityRule_SqlAssertion_); ok {
			eval = fmt.Sprint(rr.GetAssertionRowCount()) + " rows returned"
		}
		l.Items = append(l.Items, console.Resource{Name: dpRuleName(r, i), Status: dpPassed(rr.GetPassed()), Fields: map[string]string{
			"Rule type": dpRuleKind(r), "Column": kmsOrDash(r.GetColumn()), "Dimension": r.GetDimension(), "Result": dpPassed(rr.GetPassed()),
			"Evaluated": eval, "Passed": passed, "Null": fmt.Sprint(rr.GetNullCount()), "Pass ratio": ratio,
			"Failing rows query": kmsOrDash(rr.GetFailingRowsQuery())}})
	}
	l.Total = len(l.Items)
	return l
}

// profileResults is a profile's columns listing.
func profileResults(res *pb.DataProfileResult) console.Listing {
	l := console.Listing{Columns: []string{"Type", "Mode", "Null %", "Unique %", "Min", "Max", "Average", "Std. dev.", "Quartiles", "Top values"},
		NameColumn: "Column", Noun: "columns"}
	for _, f := range res.GetProfile().GetFields() {
		info := f.GetProfile()
		row := map[string]string{"Type": f.GetType(), "Mode": f.GetMode(), "Null %": dpPercent(info.GetNullRatio()), "Unique %": dpPercent(info.GetDistinctRatio()),
			"Min": "—", "Max": "—", "Average": "—", "Std. dev.": "—", "Quartiles": "—", "Top values": "—"}
		switch x := info.GetFieldInfo().(type) {
		case *pb.DataProfileResult_Profile_Field_ProfileInfo_StringProfile:
			sp := x.StringProfile
			row["Min"], row["Max"], row["Average"] = fmt.Sprintf("%d chars", sp.GetMinLength()), fmt.Sprintf("%d chars", sp.GetMaxLength()),
				fmt.Sprintf("%.2f chars", sp.GetAverageLength())
		case *pb.DataProfileResult_Profile_Field_ProfileInfo_IntegerProfile:
			ip := x.IntegerProfile
			row["Min"], row["Max"], row["Average"], row["Std. dev."] = fmt.Sprint(ip.GetMin()), fmt.Sprint(ip.GetMax()), fmt.Sprintf("%.4g", ip.GetAverage()),
				fmt.Sprintf("%.4g", ip.GetStandardDeviation())
			row["Quartiles"] = strings.Trim(fmt.Sprint(ip.GetQuartiles()), "[]")
		case *pb.DataProfileResult_Profile_Field_ProfileInfo_DoubleProfile:
			dp := x.DoubleProfile
			row["Min"], row["Max"], row["Average"], row["Std. dev."] = fmt.Sprint(dp.GetMin()), fmt.Sprint(dp.GetMax()), fmt.Sprintf("%.4g", dp.GetAverage()),
				fmt.Sprintf("%.4g", dp.GetStandardDeviation())
			row["Quartiles"] = strings.Trim(fmt.Sprint(dp.GetQuartiles()), "[]")
		}
		var top []string
		for _, t := range info.GetTopNValues() {
			top = append(top, fmt.Sprintf("%s (%s)", t.GetValue(), dpPercent(t.GetRatio())))
		}
		if len(top) > 0 {
			row["Top values"] = strings.Join(top, ", ")
		}
		l.Items = append(l.Items, console.Resource{Name: f.GetName(), Fields: row})
	}
	l.Total = len(l.Items)
	return l
}

func dpScanned(sd *pb.ScannedData) string {
	if inc := sd.GetIncrementalField(); inc != nil {
		return fmt.Sprintf("%s from %s to %s", inc.GetField(), kmsOrDash(inc.GetStart()), kmsOrDash(inc.GetEnd()))
	}
	return "Entire data"
}

func (p dataplexScansProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if len(path) != 2 && len(path) != 4 {
		return console.DeeperThan(4, path), nil
	}
	s, err := p.api()
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	name := p.scanName(project, path)
	d, err := s.GetDataScan(ctx, &pb.GetDataScanRequest{Name: name, View: pb.GetDataScanRequest_FULL})
	if err != nil {
		return console.Detail{Unavailable: "cannot read the data scan: " + consoleErr(err)}, nil
	}
	if len(path) == 4 {
		if path[2] != "jobs" {
			return console.DeeperThan(2, path), nil
		}
		return p.jobDetail(ctx, d, name+"/jobs/"+path[3])
	}
	jobs := console.Listing{Columns: []string{"Status", "Start time", "End time", "Records scanned", "Result"}, NameColumn: "Job ID", Noun: "jobs", RowsOpenable: true}
	var recent []*pb.DataScanJob
	if r, err := s.ListDataScanJobs(ctx, &pb.ListDataScanJobsRequest{Parent: name, PageSize: 300}); err != nil {
		jobs.Unavailable = consoleErr(err)
	} else {
		recent = r.GetDataScanJobs()
		for _, j := range recent {
			id := lastSegment(j.GetName())
			records, result := "—", kmsOrDash(j.GetMessage())
			if full, err := s.GetDataScanJob(ctx, &pb.GetDataScanJobRequest{Name: j.GetName(), View: pb.GetDataScanJobRequest_FULL}); err == nil {
				if q := full.GetDataQualityResult(); q != nil {
					records, result = fmt.Sprint(q.GetRowCount()), dpPassed(q.GetPassed())+", score "+dpScore(q.Score)
				} else if pr := full.GetDataProfileResult(); pr != nil {
					records, result = fmt.Sprint(pr.GetRowCount()), fmt.Sprintf("%d columns profiled", len(pr.GetProfile().GetFields()))
				}
			}
			end := "—"
			if j.GetEndTime() != nil {
				end = kmsTime(j.GetEndTime())
			}
			jobs.Items = append(jobs.Items, console.Resource{Name: id, Status: dpJobState(j.GetState()), Opens: []string{path[0], path[1], "jobs", id},
				Fields: map[string]string{"Status": dpJobState(j.GetState()), "Start time": kmsTime(j.GetStartTime()), "End time": end,
					"Records scanned": records, "Result": result}})
		}
		jobs.Total = len(jobs.Items)
	}
	overview := []console.Property{{Label: "Type", Value: dpScanType(d.GetType())}, {Label: "Table", Value: dpTable(d)},
		{Label: "Schedule", Value: dpSchedule(d)}, {Label: "Recent jobs", Value: fmt.Sprint(len(recent))}}
	if len(recent) > 0 {
		overview = append(overview, console.Property{Label: "Latest job status", Value: dpJobState(recent[0].GetState())})
	}
	var latest console.Listing
	var configLabel string
	var config []console.Property
	exportTable := ""
	switch {
	case d.GetDataQualitySpec() != nil:
		q := d.GetDataQualitySpec()
		configLabel = "Data quality scan configuration"
		res := d.GetDataQualityResult()
		if res != nil {
			failed := 0
			for _, rr := range res.GetRules() {
				if !rr.GetPassed() {
					failed++
				}
			}
			overview = append(overview, console.Property{Label: "Records scanned", Value: fmt.Sprint(res.GetRowCount())},
				console.Property{Label: "Latest result", Value: dpPassed(res.GetPassed())}, console.Property{Label: "Data quality score", Value: dpScore(res.Score)},
				console.Property{Label: "Failed checks", Value: fmt.Sprint(failed)})
		}
		latest = qualityResults(res)
		exportTable = q.GetPostScanActions().GetBigqueryExport().GetResultsTable()
		notif := "—"
		if n := q.GetPostScanActions().GetNotificationReport(); n != nil {
			var on []string
			if t := n.GetScoreThresholdTrigger(); t != nil {
				on = append(on, fmt.Sprintf("quality score < %g", t.GetScoreThreshold()))
			}
			if n.GetJobFailureTrigger() != nil {
				on = append(on, "job failures")
			}
			if n.GetJobEndTrigger() != nil {
				on = append(on, "job completion")
			}
			notif = strings.Join(n.GetRecipients().GetEmails(), ", ") + " on " + strings.Join(on, ", ")
		}
		config = []console.Property{{Label: "Row filter", Value: kmsOrDash(q.GetRowFilter())}, {Label: "Sampling size", Value: dpSamplingText(q.GetSamplingPercent())},
			{Label: "Rules", Value: fmt.Sprint(len(q.GetRules()))}, {Label: "Notification report", Value: notif}}
		rules := console.Listing{Columns: []string{"Rule type", "Column", "Dimension", "Parameters", "Passing threshold", "Ignore null"}, NameColumn: "Rule", Noun: "rules"}
		for i, r := range q.GetRules() {
			th := "100%"
			if r.GetThreshold() > 0 {
				th = dpPercent(r.GetThreshold())
			}
			rules.Items = append(rules.Items, console.Resource{Name: dpRuleName(r, i), Fields: map[string]string{"Rule type": dpRuleKind(r),
				"Column": kmsOrDash(r.GetColumn()), "Dimension": r.GetDimension(), "Parameters": dpRuleParams(r), "Passing threshold": th,
				"Ignore null": fmt.Sprint(r.GetIgnoreNull())}})
		}
		rules.Total = len(rules.Items)
		latest.TableTitle = "Latest job results"
		return p.scanDetail(d, overview, configLabel, config, exportTable, latest, jobs, &rules), nil
	default:
		ps := d.GetDataProfileSpec()
		configLabel = "Data profile scan configuration"
		if res := d.GetDataProfileResult(); res != nil {
			overview = append(overview, console.Property{Label: "Records scanned", Value: fmt.Sprint(res.GetRowCount())})
		}
		latest = profileResults(d.GetDataProfileResult())
		exportTable = ps.GetPostScanActions().GetBigqueryExport().GetResultsTable()
		mode := "Standard"
		if ps.GetMode() == pb.DataProfileSpec_LIGHTWEIGHT {
			mode = "Lightweight"
		}
		config = []console.Property{{Label: "Mode", Value: mode}, {Label: "Row filter", Value: kmsOrDash(ps.GetRowFilter())},
			{Label: "Sampling size", Value: dpSamplingText(ps.GetSamplingPercent())},
			{Label: "Include columns", Value: kmsOrDash(strings.Join(ps.GetIncludeFields().GetFieldNames(), ", "))},
			{Label: "Exclude columns", Value: kmsOrDash(strings.Join(ps.GetExcludeFields().GetFieldNames(), ", "))}}
		return p.scanDetail(d, overview, configLabel, config, exportTable, latest, jobs, nil), nil
	}
}

func dpSamplingText(p float32) string {
	if p == 0 || p == 100 {
		return "All data (100%)"
	}
	return strconv.FormatFloat(float64(p), 'f', -1, 32) + "%"
}

func (p dataplexScansProvider) scanDetail(d *pb.DataScan, overview []console.Property, configLabel string, config []console.Property,
	exportTable string, latest, jobs console.Listing, rules *console.Listing) console.Detail {
	scope := "Entire data"
	if f := d.GetExecutionSpec().GetField(); f != "" {
		scope = "Incremental on " + f
	}
	identity := "Dataplex service agent"
	switch {
	case d.GetExecutionIdentity().GetServiceAccount() != nil:
		identity = "Service account " + d.GetExecutionIdentity().GetServiceAccount().GetEmail()
	case d.GetExecutionIdentity().GetUserCredential() != nil:
		identity = "User credential"
	}
	props := append([]console.Property{{Label: "Name", Value: d.GetName()}, {Label: "Display name", Value: kmsOrDash(d.GetDisplayName())},
		{Label: "Description", Value: kmsOrDash(d.GetDescription())}, {Label: "Table", Value: dpTable(d)}, {Label: "Scope", Value: scope},
		{Label: "Schedule", Value: dpSchedule(d)}, {Label: "Execution identity", Value: identity}}, config...)
	props = append(props, console.Property{Label: "Export results to", Value: kmsOrDash(exportTable)},
		console.Property{Label: "Labels", Value: dataplexLabels(d.GetLabels())}, console.Property{Label: "Unique ID", Value: d.GetUid()},
		console.Property{Label: "Created", Value: kmsTime(d.GetCreateTime())}, console.Property{Label: "Last updated", Value: kmsTime(d.GetUpdateTime())})
	sections := []console.Section{
		{ID: "overview", Label: "Overview", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Overview", Properties: overview}}},
		{ID: "configuration", Label: configLabel, Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: configLabel, Properties: props}}},
	}
	if rules != nil {
		sections = append(sections, console.Section{ID: "rules", Label: "Rules", Listing: *rules})
	}
	sections = append(sections, console.Section{ID: "latest", Label: "Latest job results", Listing: latest},
		console.Section{ID: "jobs", Label: "Jobs history", Listing: jobs})
	return console.Detail{
		Summary:  []console.Property{{Label: "Type", Value: dpScanType(d.GetType())}, {Label: "Table", Value: dpTable(d)}, {Label: "Region", Value: kmsLocation(d.GetName())}},
		Sections: sections,
	}
}

func (p dataplexScansProvider) jobDetail(ctx context.Context, d *pb.DataScan, name string) (console.Detail, error) {
	s, _ := p.api()
	j, err := s.GetDataScanJob(ctx, &pb.GetDataScanJobRequest{Name: name, View: pb.GetDataScanJobRequest_FULL})
	if err != nil {
		return console.Detail{Unavailable: "cannot read the job: " + consoleErr(err)}, nil
	}
	end := "—"
	if j.GetEndTime() != nil {
		end = kmsTime(j.GetEndTime())
	}
	props := []console.Property{{Label: "Job ID", Value: lastSegment(j.GetName())}, {Label: "Status", Value: dpJobState(j.GetState())},
		{Label: "Type", Value: dpScanType(j.GetType())}, {Label: "Table", Value: dpTable(d)}, {Label: "Created", Value: kmsTime(j.GetCreateTime())},
		{Label: "Start time", Value: kmsTime(j.GetStartTime())}, {Label: "End time", Value: end}, {Label: "Message", Value: kmsOrDash(j.GetMessage())}}
	sections := []console.Section{}
	switch {
	case j.GetDataQualityResult() != nil:
		res := j.GetDataQualityResult()
		props = append(props, console.Property{Label: "Records scanned", Value: fmt.Sprint(res.GetRowCount())},
			console.Property{Label: "Data scanned", Value: dpScanned(res.GetScannedData())},
			console.Property{Label: "Result", Value: dpPassed(res.GetPassed())}, console.Property{Label: "Data quality score", Value: dpScore(res.Score)})
		for _, dim := range res.GetDimensions() {
			props = append(props, console.Property{Label: "Dimension " + dim.GetDimension().GetName(), Value: dpPassed(dim.GetPassed()) + ", score " + dpScore(dim.Score)})
		}
		if er := res.GetPostScanActionsResult().GetBigqueryExportResult(); er != nil {
			props = append(props, console.Property{Label: "Export", Value: er.GetState().String() + ": " + er.GetMessage()})
		}
		cols := console.Listing{Columns: []string{"Result", "Score"}, NameColumn: "Column", Noun: "columns"}
		for _, c := range res.GetColumns() {
			cols.Items = append(cols.Items, console.Resource{Name: c.GetColumn(), Fields: map[string]string{"Result": dpPassed(c.GetPassed()), "Score": dpScore(c.Score)}})
		}
		cols.Total = len(cols.Items)
		sections = append(sections, console.Section{ID: "rules", Label: "Rules", Listing: qualityResults(res)},
			console.Section{ID: "columns", Label: "Columns", Listing: cols})
	case j.GetDataProfileResult() != nil:
		res := j.GetDataProfileResult()
		props = append(props, console.Property{Label: "Records scanned", Value: fmt.Sprint(res.GetRowCount())},
			console.Property{Label: "Data scanned", Value: dpScanned(res.GetScannedData())})
		if er := res.GetPostScanActionsResult().GetBigqueryExportResult(); er != nil {
			props = append(props, console.Property{Label: "Export", Value: er.GetState().String() + ": " + er.GetMessage()})
		}
		sections = append(sections, console.Section{ID: "profile", Label: "Profile", Listing: profileResults(res)})
	}
	sections = append([]console.Section{{ID: "details", Label: "Details", Kind: console.KindProperties,
		Groups: []console.PropertyGroup{{Heading: "Job", Properties: props}}}}, sections...)
	return console.Detail{Summary: []console.Property{{Label: "Status", Value: dpJobState(j.GetState())}}, Sections: sections}, nil
}

func (p dataplexScansProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	s, err := p.api()
	if err != nil || (len(path) != 2 && len(path) != 4) {
		return nil
	}
	name := p.scanName(project, path)
	d, err := s.GetDataScan(ctx, &pb.GetDataScanRequest{Name: name, View: pb.GetDataScanRequest_FULL})
	if err != nil {
		return nil
	}
	if len(path) == 4 {
		j, err := s.GetDataScanJob(ctx, &pb.GetDataScanJobRequest{Name: name + "/jobs/" + path[3]})
		if err != nil {
			return nil
		}
		cancel := console.Action{ID: "cancel", Label: "Cancel", Confirm: "The job stops; its results are not kept."}
		if st := j.GetState(); st != pb.DataScanJob_PENDING && st != pb.DataScanJob_RUNNING {
			cancel.Unavailable = "Only a Pending or Running job can be cancelled."
		}
		return []console.Action{cancel}
	}
	run := console.Action{ID: "run", Label: "Run now"}
	switch d.GetExecutionSpec().GetTrigger().GetMode().(type) {
	case *pb.Trigger_Schedule_:
		run.Unavailable = "This scan runs on its schedule; only an on-demand scan can be run now."
	case *pb.Trigger_OneTime_:
		run.Unavailable = "A one-time scan runs once, when it is created."
	}
	var fields []console.Field
	if d.GetDataQualitySpec() != nil {
		fields = p.qualityForm(ctx, project, d)
	} else {
		fields = p.profileForm(ctx, project, d)
	}
	return []console.Action{run,
		{ID: "edit", Label: "Edit", Title: "Edit " + strings.ToLower(dpScanType(d.GetType())) + " scan", Submit: "Save", Page: true, Fields: fields},
		{ID: "delete", Label: "Delete", Destructive: true, Leaves: true, Confirm: "The scan and its jobs are deleted. Exported results stay in BigQuery."},
	}
}

func (p dataplexScansProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	s, err := p.api()
	if err != nil {
		return err
	}
	if len(path) == 0 && action == "create-profile" {
		if project == "" {
			return fmt.Errorf("choose a project before creating a data scan")
		}
		d, err := newScan(project, values)
		if err != nil {
			return err
		}
		ps, err := p.profileSpec(project, values)
		if err != nil {
			return err
		}
		d.Spec = &pb.DataScan_DataProfileSpec{DataProfileSpec: ps}
		_, err = p.create(ctx, project, values, d)
		return err
	}
	if len(path) != 2 && len(path) != 4 {
		return fmt.Errorf("no data scan")
	}
	name := p.scanName(project, path)
	if len(path) == 4 {
		if action != "cancel" {
			return fmt.Errorf("unknown action %q", action)
		}
		_, err := s.CancelDataScanJob(ctx, &pb.CancelDataScanJobRequest{Name: name + "/jobs/" + path[3]})
		return err
	}
	switch action {
	case "run":
		_, err := s.RunDataScan(ctx, &pb.RunDataScanRequest{Name: name})
		return err
	case "delete":
		_, err := s.DeleteDataScan(ctx, &pb.DeleteDataScanRequest{Name: name})
		return err
	case "edit":
		d, err := s.GetDataScan(ctx, &pb.GetDataScanRequest{Name: name, View: pb.GetDataScanRequest_FULL})
		if err != nil {
			return err
		}
		labels, err := console.ParseMap(values["labels"])
		if err != nil {
			return err
		}
		trig, err := dpTrigger(values)
		if err != nil {
			return err
		}
		upd := &pb.DataScan{Name: name, DisplayName: values["displayName"], Description: values["description"], Labels: labels,
			ExecutionSpec: &pb.DataScan_ExecutionSpec{Trigger: trig, Incremental: d.GetExecutionSpec().GetIncremental()}}
		paths := []string{"display_name", "description", "labels", "execution_spec"}
		if d.GetDataQualitySpec() != nil {
			q, err := p.qualitySpec(ctx, project, values, d.GetDataQualitySpec())
			if err != nil {
				return err
			}
			upd.Spec, paths = &pb.DataScan_DataQualitySpec{DataQualitySpec: q}, append(paths, "data_quality_spec")
		} else {
			ps, err := p.profileSpec(project, values)
			if err != nil {
				return err
			}
			upd.Spec, paths = &pb.DataScan_DataProfileSpec{DataProfileSpec: ps}, append(paths, "data_profile_spec")
		}
		_, err = s.UpdateDataScan(ctx, &pb.UpdateDataScanRequest{DataScan: upd, UpdateMask: &fieldmaskpb.FieldMask{Paths: paths}})
		return err
	}
	return fmt.Errorf("unknown action %q", action)
}
