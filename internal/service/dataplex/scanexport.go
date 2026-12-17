package dataplex

// The BigQuery export of data scan results (#3064): the results tables'
// schemas as Google documents them (read 2026-12-16:
// https://docs.cloud.google.com/dataplex/docs/use-auto-data-quality#table-schema
// and .../use-data-profiling's export table schema), every field
// NULLABLE, partitioned daily on job_start_time; a data quality job
// writes one row per rule, a data profile job one row per field.
//
// UNVERIFIED: the values of rule_type (the console's rule names; the
// docs' one example is "Range Check"), rule_evaluation_type ("Per row",
// the docs' example, or "Aggregate"), rule_parameters (the rule's
// expectation as JSON, the docs' example {min: 24, max:5345}) and the
// job configuration's keys beyond trigger and incremental.
// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.

import (
	"strconv"
	"strings"
	"time"

	pb "cloud.google.com/go/dataplex/apiv1/dataplexpb"
	"google.golang.org/protobuf/encoding/protojson"
)

func col(name, typ string, fields ...Column) Column {
	return Column{Name: name, Type: typ, Mode: "NULLABLE", Fields: fields}
}

func repeated(name, typ string, fields ...Column) Column {
	return Column{Name: name, Type: typ, Mode: "REPEATED", Fields: fields}
}

var dataSourceColumn = col("data_source", "RECORD",
	col("resource_name", "STRING"), col("dataplex_entity_project_id", "STRING"), col("dataplex_entity_project_number", "INTEGER"),
	col("dataplex_lake_id", "STRING"), col("dataplex_zone_id", "STRING"), col("dataplex_entity_id", "STRING"),
	col("table_project_id", "STRING"), col("table_project_number", "INTEGER"), col("dataset_id", "STRING"), col("table_id", "STRING"))

// qualityExportSchema is a data quality scan's results table.
var qualityExportSchema = []Column{
	col("data_quality_scan", "RECORD", col("resource_name", "STRING"), col("project_id", "STRING"), col("location", "STRING"),
		col("data_scan_id", "STRING"), col("display_name", "STRING")),
	dataSourceColumn,
	col("data_quality_job_id", "STRING"),
	col("data_quality_job_configuration", "JSON"),
	col("job_labels", "JSON"),
	col("job_start_time", "TIMESTAMP"),
	col("job_end_time", "TIMESTAMP"),
	col("job_quality_result", "RECORD", col("passed", "BOOLEAN"), col("score", "FLOAT"), col("incremental_start", "STRING"), col("incremental_end", "STRING")),
	col("job_dimension_result", "JSON"),
	col("job_rows_scanned", "INTEGER"),
	col("rule_name", "STRING"),
	col("rule_description", "STRING"),
	col("rule_type", "STRING"),
	col("rule_evaluation_type", "STRING"),
	col("rule_column", "STRING"),
	col("rule_dimension", "STRING"),
	col("rule_threshold_percent", "FLOAT"),
	col("rule_parameters", "JSON"),
	col("rule_passed", "BOOLEAN"),
	col("rule_rows_evaluated", "INTEGER"),
	col("rule_rows_passed", "INTEGER"),
	col("rule_rows_passed_percent", "FLOAT"),
	col("rule_rows_null", "INTEGER"),
	col("rule_failed_records_query", "STRING"),
	col("created_on", "TIMESTAMP"),
	col("last_updated", "TIMESTAMP"),
	col("rule_assertion_row_count", "INTEGER"),
	repeated("debug_queries", "RECORD", col("description", "STRING"), col("sql_statement", "STRING"),
		repeated("debug_query_results", "RECORD", col("name", "STRING"), col("type", "STRING"), col("value", "STRING"))),
	col("rule_attributes", "JSON"),
	col("rule_source", "RECORD", repeated("rule_path_elements", "RECORD",
		col("entry_source", "RECORD", col("entry_type", "STRING"), col("entry", "STRING"), col("display_name", "STRING")),
		col("entry_link_source", "RECORD", col("entry_link_type", "STRING"), col("entry_link", "STRING")))),
}

// profileExportSchema is a data profile scan's results table.
var profileExportSchema = []Column{
	col("data_profile_scan", "RECORD", col("resource_name", "STRING"), col("project_id", "STRING"), col("location", "STRING"),
		col("data_scan_id", "STRING")),
	dataSourceColumn,
	col("data_profile_job_id", "STRING"),
	col("data_profile_job_configuration", "JSON"),
	col("job_labels", "JSON"),
	col("job_start_time", "TIMESTAMP"),
	col("job_end_time", "TIMESTAMP"),
	col("job_rows_scanned", "INTEGER"),
	col("column_name", "STRING"),
	col("column_type", "STRING"),
	col("column_mode", "STRING"),
	col("percent_null", "FLOAT"),
	col("percent_unique", "FLOAT"),
	col("min_string_length", "INTEGER"),
	col("max_string_length", "INTEGER"),
	col("average_string_length", "FLOAT"),
	col("min_value", "FLOAT"),
	col("max_value", "FLOAT"),
	col("average_value", "FLOAT"),
	col("standard_deviation", "FLOAT"),
	col("quartile_lower", "INTEGER"),
	col("quartile_median", "INTEGER"),
	col("quartile_upper", "INTEGER"),
	repeated("top_n", "RECORD", col("value", "STRING"), col("count", "INTEGER"), col("percent", "FLOAT")),
}

func tsValue(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05.999999 UTC") }

func (r *scanRun) trigger() string {
	switch r.scan.GetExecutionSpec().GetTrigger().GetMode().(type) {
	case *pb.Trigger_Schedule_:
		return "schedule"
	case *pb.Trigger_OneTime_:
		return "onetime"
	}
	return "ondemand"
}

// scanParts are the scan's name's project and location and its ID.
func (r *scanRun) scanParts() (project, location, id string) {
	m := scanRE.FindStringSubmatch(r.scan.GetName())
	if m == nil {
		return "", "", ""
	}
	return m[1], m[2], m[3]
}

func (r *scanRun) dataSource() map[string]any {
	ds := map[string]any{"resource_name": r.src.resource(), "table_project_id": r.src.project, "dataset_id": r.src.dataset, "table_id": r.src.table}
	if e := r.scan.GetData().GetEntity(); e != "" {
		ds["resource_name"] = e
		if m := entityRE.FindStringSubmatch(e); m != nil {
			ds["dataplex_entity_project_id"] = m[1]
			ds["dataplex_lake_id"], ds["dataplex_zone_id"], ds["dataplex_entity_id"] = m[3], m[4], m[5]
			if n, err := strconv.ParseInt(m[1], 10, 64); err == nil {
				ds["dataplex_entity_project_number"] = n
			}
		}
	}
	if n, err := strconv.ParseInt(r.src.project, 10, 64); err == nil {
		ds["table_project_number"] = n
	}
	return ds
}

func labelsJSON(l map[string]string) string {
	if l == nil {
		l = map[string]string{}
	}
	return jsonString(l)
}

func (r *scanRun) jobID(j *pb.DataScanJob) string {
	return j.GetName()[strings.LastIndex(j.GetName(), "/")+1:]
}

// ruleParameters is a rule's expectation as JSON.
func ruleParameters(rule *pb.DataQualityRule) string {
	var b []byte
	switch t := rule.GetRuleType().(type) {
	case *pb.DataQualityRule_RangeExpectation_:
		b, _ = protojson.Marshal(t.RangeExpectation)
	case *pb.DataQualityRule_SetExpectation_:
		b, _ = protojson.Marshal(t.SetExpectation)
	case *pb.DataQualityRule_RegexExpectation_:
		b, _ = protojson.Marshal(t.RegexExpectation)
	case *pb.DataQualityRule_StatisticRangeExpectation_:
		b, _ = protojson.Marshal(t.StatisticRangeExpectation)
	case *pb.DataQualityRule_RowConditionExpectation_:
		b, _ = protojson.Marshal(t.RowConditionExpectation)
	case *pb.DataQualityRule_TableConditionExpectation_:
		b, _ = protojson.Marshal(t.TableConditionExpectation)
	case *pb.DataQualityRule_SqlAssertion_:
		b, _ = protojson.Marshal(t.SqlAssertion)
	}
	if len(b) == 0 {
		return "{}"
	}
	return string(b)
}

func (r *scanRun) qualityRows(j *pb.DataScanJob, res *pb.DataQualityResult) []map[string]any {
	project, location, id := r.scanParts()
	q := r.scan.GetDataQualitySpec()
	conf := map[string]any{"trigger": r.trigger(), "incremental": r.scan.GetExecutionSpec().GetField() != ""}
	if q.GetSamplingPercent() > 0 {
		conf["sampling_percent"] = q.GetSamplingPercent()
	}
	if q.GetRowFilter() != "" {
		conf["row_filter"] = q.GetRowFilter()
	}
	dims := map[string]any{}
	for _, d := range res.GetDimensions() {
		dims[d.GetDimension().GetName()] = map[string]any{"passed": d.GetPassed(), "score": d.GetScore()}
	}
	quality := map[string]any{"passed": res.GetPassed(), "score": float64(res.GetScore())}
	if inc := res.GetScannedData().GetIncrementalField(); inc != nil {
		quality["incremental_start"], quality["incremental_end"] = inc.GetStart(), inc.GetEnd()
	}
	now := tsValue(r.now())
	var rows []map[string]any
	for _, rr := range res.GetRules() {
		rule := rr.GetRule()
		k, _ := kindOf(rule)
		eval := "Per row"
		if !k.rowLevel {
			eval = "Aggregate"
		}
		row := map[string]any{
			"data_quality_scan":              map[string]any{"resource_name": r.scan.GetName(), "project_id": project, "location": location, "data_scan_id": id, "display_name": r.scan.GetDisplayName()},
			"data_source":                    r.dataSource(),
			"data_quality_job_id":            r.jobID(j),
			"data_quality_job_configuration": jsonString(conf),
			"job_labels":                     labelsJSON(r.scan.GetLabels()),
			"job_start_time":                 tsValue(j.GetStartTime().AsTime()),
			"job_end_time":                   tsValue(j.GetEndTime().AsTime()),
			"job_quality_result":             quality,
			"job_dimension_result":           jsonString(dims),
			"job_rows_scanned":               res.GetRowCount(),
			"rule_name":                      rule.GetName(),
			"rule_description":               rule.GetDescription(),
			"rule_type":                      k.name,
			"rule_evaluation_type":           eval,
			"rule_column":                    rule.GetColumn(),
			"rule_dimension":                 rule.GetDimension(),
			"rule_parameters":                ruleParameters(rule),
			"rule_passed":                    rr.GetPassed(),
			"rule_rows_null":                 rr.GetNullCount(),
			"created_on":                     now,
			"last_updated":                   now,
			"rule_attributes":                labelsJSON(rule.GetAttributes()),
		}
		if k.rowLevel {
			th := rule.GetThreshold()
			if th == 0 {
				th = 1
			}
			row["rule_threshold_percent"] = th * 100
			row["rule_rows_evaluated"] = rr.GetEvaluatedCount()
			row["rule_rows_passed"] = rr.GetPassedCount()
			row["rule_rows_passed_percent"] = rr.GetPassRatio() * 100
			if rr.GetFailingRowsQuery() != "" {
				row["rule_failed_records_query"] = rr.GetFailingRowsQuery()
			}
		}
		if _, ok := rule.GetRuleType().(*pb.DataQualityRule_SqlAssertion_); ok {
			row["rule_assertion_row_count"] = rr.GetAssertionRowCount()
		}
		var dq []any
		for i, q := range rule.GetDebugQueries() {
			var results []any
			if i < len(rr.GetDebugQueriesResultSets()) {
				for _, x := range rr.GetDebugQueriesResultSets()[i].GetResults() {
					results = append(results, map[string]any{"name": x.GetName(), "type": x.GetType(), "value": x.GetValue()})
				}
			}
			dq = append(dq, map[string]any{"description": q.GetDescription(), "sql_statement": q.GetSqlStatement(), "debug_query_results": results})
		}
		if len(dq) > 0 {
			row["debug_queries"] = dq
		}
		rows = append(rows, row)
	}
	return rows
}

func (r *scanRun) profileRows(j *pb.DataScanJob, res *pb.DataProfileResult) []map[string]any {
	project, location, id := r.scanParts()
	p := r.scan.GetDataProfileSpec()
	conf := map[string]any{"trigger": r.trigger(), "incremental": r.scan.GetExecutionSpec().GetField() != ""}
	if p.GetSamplingPercent() > 0 {
		conf["sampling_percent"] = p.GetSamplingPercent()
	}
	if p.GetRowFilter() != "" {
		conf["row_filter"] = p.GetRowFilter()
	}
	if inc, exc := p.GetIncludeFields().GetFieldNames(), p.GetExcludeFields().GetFieldNames(); len(inc) > 0 || len(exc) > 0 {
		conf["column_filter"] = map[string]any{"include_fields": inc, "exclude_fields": exc}
	}
	var rows []map[string]any
	for _, f := range res.GetProfile().GetFields() {
		info := f.GetProfile()
		row := map[string]any{
			"data_profile_scan":              map[string]any{"resource_name": r.scan.GetName(), "project_id": project, "location": location, "data_scan_id": id},
			"data_source":                    r.dataSource(),
			"data_profile_job_id":            r.jobID(j),
			"data_profile_job_configuration": jsonString(conf),
			"job_labels":                     labelsJSON(r.scan.GetLabels()),
			"job_start_time":                 tsValue(j.GetStartTime().AsTime()),
			"job_end_time":                   tsValue(j.GetEndTime().AsTime()),
			"job_rows_scanned":               res.GetRowCount(),
			"column_name":                    f.GetName(),
			"column_type":                    f.GetType(),
			"column_mode":                    f.GetMode(),
			"percent_null":                   info.GetNullRatio() * 100,
		}
		if groupable(Column{Type: f.GetType(), Mode: f.GetMode()}) {
			row["percent_unique"] = info.GetDistinctRatio() * 100
		}
		switch x := info.GetFieldInfo().(type) {
		case *pb.DataProfileResult_Profile_Field_ProfileInfo_StringProfile:
			row["min_string_length"], row["max_string_length"], row["average_string_length"] = x.StringProfile.GetMinLength(), x.StringProfile.GetMaxLength(), x.StringProfile.GetAverageLength()
		case *pb.DataProfileResult_Profile_Field_ProfileInfo_IntegerProfile:
			i := x.IntegerProfile
			row["min_value"], row["max_value"], row["average_value"], row["standard_deviation"] = float64(i.GetMin()), float64(i.GetMax()), i.GetAverage(), i.GetStandardDeviation()
			if q := i.GetQuartiles(); len(q) == 3 {
				row["quartile_lower"], row["quartile_median"], row["quartile_upper"] = q[0], q[1], q[2]
			}
		case *pb.DataProfileResult_Profile_Field_ProfileInfo_DoubleProfile:
			d := x.DoubleProfile
			row["min_value"], row["max_value"], row["average_value"], row["standard_deviation"] = d.GetMin(), d.GetMax(), d.GetAverage(), d.GetStandardDeviation()
			if q := d.GetQuartiles(); len(q) == 3 {
				row["quartile_lower"], row["quartile_median"], row["quartile_upper"] = int64(q[0]), int64(q[1]), int64(q[2])
			}
		}
		var top []any
		for _, t := range info.GetTopNValues() {
			top = append(top, map[string]any{"value": t.GetValue(), "count": t.GetCount(), "percent": t.GetRatio() * 100})
		}
		if len(top) > 0 {
			row["top_n"] = top
		}
		rows = append(rows, row)
	}
	return rows
}
