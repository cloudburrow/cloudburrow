package dataplex

// A data scan job's work on BigQuery (#3064): the rows it reads (the
// table, less the row filter, the increment and the sample), each data
// quality rule's query and result, the scores, and each column's
// profile.
//
// What Google documents and this follows:
//
//   - row-level rules (range, null, set, regex, uniqueness, SQL row
//     condition) count the rows evaluated and passed; a rule passes when
//     passed/evaluated reaches its threshold (0 meaning 1.0); a null value
//     fails, unless ignore_null, which leaves null rows out of the count
//     ("exclude null rows from the evaluated_count, by setting
//     ignore_nulls = true"); aggregate rules (statistic range, SQL
//     aggregate condition, SQL assertion) pass on true, and an assertion
//     when its statement returns no rows;
//   - "${data()}" in a rule's SQL is the source table with its row
//     filter, sampling and increment ("the data reference parameter
//     ${data()}");
//   - a failed row-level rule's failing_rows_query returns every column of
//     the rows that did not pass: SELECT * FROM `p.d.t` WHERE
//     (NOT((condition) IS TRUE)), the docs' example;
//   - the scores are "the percentage of rules that passed", for the job,
//     each dimension and each column, to two decimals;
//   - a profile has each field's null ratio, distinct ratio (against the
//     rows scanned) and top ten non-null values for groupable types; a
//     string's length minimum, maximum and average; a number's average,
//     standard deviation, minimum, quartiles and maximum; a RECORD, JSON,
//     GEOGRAPHY or REPEATED field its null ratio only; a sampled profile
//     needs "at least 100 records in the sampled data to return a result".
//
// UNVERIFIED (the docs leave it unsaid, decided here): a rule's SQL that
// BigQuery refuses fails the job with BigQuery's message; a rule
// evaluated against no rows passes, with pass ratio 1; suspended rules
// are not run and have no result; the incremental range starts at the
// smallest value newer than the previous job's end; regex rules match
// anywhere in the value (REGEXP_CONTAINS); sampling keeps each row with
// the sampling probability, chosen by a fingerprint of the row so the
// same table samples the same rows.
// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	pb "cloud.google.com/go/dataplex/apiv1/dataplexpb"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/aipfilter"
)

// scanRun is one job's run.
type scanRun struct {
	wh      Warehouse
	scan    *pb.DataScan
	job     *pb.DataScanJob
	src     target
	prevEnd string
	start   time.Time
	now     func() time.Time

	table   *Table
	scanned *pb.ScannedData
	rows    int64
	// incStart and incEnd bound the increment, as SQL literals of the
	// field's type ("" when the scan is not incremental).
	incLo, incHi string
}

func quoteIdent(name string) string { return "`" + strings.ReplaceAll(name, "`", "\\`") + "`" }

// sqlString is a GoogleSQL string literal.
func sqlString(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\n", `\n`, "\r", `\r`)
	return "'" + r.Replace(s) + "'"
}

// standardType maps a tables API type to its GoogleSQL name.
func standardType(t string) string {
	switch t {
	case "INTEGER":
		return "INT64"
	case "FLOAT":
		return "FLOAT64"
	case "BOOLEAN":
		return "BOOL"
	case "RECORD":
		return "STRUCT"
	}
	return t
}

func numeric(t string) bool {
	switch standardType(t) {
	case "INT64", "FLOAT64", "NUMERIC", "BIGNUMERIC":
		return true
	}
	return false
}

// literal is value as a GoogleSQL literal of the column's type: a number
// as written for a numeric column, base64 decoded for BYTES, a typed
// literal for a date or time, a string otherwise.
func literal(colType, value string) (string, error) {
	switch t := standardType(colType); t {
	case "INT64", "FLOAT64", "NUMERIC", "BIGNUMERIC":
		if _, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err != nil {
			return "", fmt.Errorf("%q is not a number, and the column is %s", value, t)
		}
		if t == "NUMERIC" || t == "BIGNUMERIC" {
			return t + " " + sqlString(strings.TrimSpace(value)), nil
		}
		return strings.TrimSpace(value), nil
	case "BOOL":
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "true", "false":
			return strings.ToUpper(strings.TrimSpace(value)), nil
		}
		return "", fmt.Errorf("%q is not a boolean", value)
	case "BYTES":
		return "FROM_BASE64(" + sqlString(value) + ")", nil
	case "DATE", "DATETIME", "TIME", "TIMESTAMP":
		return t + " " + sqlString(value), nil
	}
	return sqlString(value), nil
}

// data is the rows the job reads, as a query: the table, its row filter,
// its increment and its sample.
func (r *scanRun) data() string {
	where := []string{}
	if f := r.rowFilter(); f != "" {
		where = append(where, "("+f+")")
	}
	if f := r.scan.GetExecutionSpec().GetField(); f != "" && r.incHi != "" {
		if r.incLo != "" {
			where = append(where, quoteIdent(f)+" > "+r.incLo)
		}
		where = append(where, quoteIdent(f)+" <= "+r.incHi)
	}
	if p := r.sampling(); p > 0 && p < 100 {
		where = append(where, sampleCondition(p))
	}
	q := "SELECT * FROM " + r.src.sql()
	if len(where) > 0 {
		q += " AS t WHERE " + strings.Join(where, " AND ")
	}
	return q
}

// sampleCondition keeps a row with probability p percent, chosen by a
// fingerprint of the row, to a thousandth of a percent.
func sampleCondition(p float64) string {
	return fmt.Sprintf("MOD(ABS(FARM_FINGERPRINT(TO_JSON_STRING(t))), 100000) < %d", int64(math.Round(p*1000)))
}

func (r *scanRun) rowFilter() string {
	if q := r.scan.GetDataQualitySpec(); q != nil {
		return strings.TrimSpace(q.GetRowFilter())
	}
	return strings.TrimSpace(r.scan.GetDataProfileSpec().GetRowFilter())
}

func (r *scanRun) sampling() float64 {
	if q := r.scan.GetDataQualitySpec(); q != nil {
		return float64(q.GetSamplingPercent())
	}
	return float64(r.scan.GetDataProfileSpec().GetSamplingPercent())
}

// expand replaces ${data()} in a rule's SQL with the job's rows.
func (r *scanRun) expand(sql string) string {
	return strings.ReplaceAll(sql, "${data()}", "("+r.data()+")")
}

func (r *scanRun) query(ctx context.Context, sql string) (*Rows, error) {
	rows, err := r.wh.Query(ctx, r.src.project, sql)
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (r *scanRun) one(ctx context.Context, sql string) ([]any, error) {
	rows, err := r.query(ctx, sql)
	if err != nil {
		return nil, err
	}
	if len(rows.Values) == 0 {
		return nil, nil
	}
	return rows.Values[0], nil
}

func asInt(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case float64:
		return int64(x)
	case string:
		n, _ := strconv.ParseInt(x, 10, 64)
		if n == 0 {
			f, _ := strconv.ParseFloat(x, 64)
			return int64(f)
		}
		return n
	case bool:
		if x {
			return 1
		}
	}
	return 0
}

func asFloat(v any) float64 {
	switch x := v.(type) {
	case int64:
		return float64(x)
	case float64:
		return x
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	}
	return 0
}

func asBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return strings.EqualFold(x, "true")
	case int64:
		return x != 0
	}
	return false
}

func asString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = asString(e)
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	return fmt.Sprint(v)
}

// round2 rounds to two decimals, as the scores are.
func round2(x float64) float64 { return math.Round(x*100) / 100 }

// run reads the table and computes the job's result.
func (r *scanRun) run(ctx context.Context) (proto.Message, error) {
	t, err := r.wh.Table(ctx, r.src.project, r.src.dataset, r.src.table)
	if err != nil {
		return nil, fmt.Errorf("read the data source %s: %v", r.src.resource(), status.Convert(err).Message())
	}
	r.table = t
	if err := r.increment(ctx); err != nil {
		return nil, err
	}
	row, err := r.one(ctx, "SELECT COUNT(*) FROM ("+r.data()+")")
	if err != nil {
		return nil, fmt.Errorf("count the rows scanned: %v", status.Convert(err).Message())
	}
	if len(row) > 0 {
		r.rows = asInt(row[0])
	}
	if r.scan.GetDataQualitySpec() != nil {
		return r.quality(ctx)
	}
	return r.profile(ctx)
}

// increment fixes the job's range of an incremental scan: the values of
// its field newer than the previous job's end, up to the newest now.
func (r *scanRun) increment(ctx context.Context) error {
	f := r.scan.GetExecutionSpec().GetField()
	if f == "" {
		return nil
	}
	c, ok := findColumn(r.table.Columns, f)
	if !ok || (c.Type != "DATE" && c.Type != "TIMESTAMP") {
		return fmt.Errorf("the incremental field %q is not a DATE or TIMESTAMP column of %s", f, r.src.resource())
	}
	if r.prevEnd != "" {
		r.incLo = c.Type + " " + sqlString(r.prevEnd)
	}
	conv := "CAST(%s AS STRING)"
	if c.Type == "TIMESTAMP" {
		conv = "FORMAT_TIMESTAMP('%%Y-%%m-%%dT%%H:%%M:%%E*SZ', %s, 'UTC')"
	}
	q := "SELECT " + fmt.Sprintf(conv, "MIN("+quoteIdent(f)+")") + ", " + fmt.Sprintf(conv, "MAX("+quoteIdent(f)+")") + " FROM " + r.src.sql()
	cond := []string{}
	if rf := r.rowFilter(); rf != "" {
		cond = append(cond, "("+rf+")")
	}
	if r.incLo != "" {
		cond = append(cond, quoteIdent(f)+" > "+r.incLo)
	}
	if len(cond) > 0 {
		q += " WHERE " + strings.Join(cond, " AND ")
	}
	row, err := r.one(ctx, q)
	if err != nil {
		return fmt.Errorf("read the increment of %s: %v", f, status.Convert(err).Message())
	}
	lo, hi := "", ""
	if len(row) == 2 {
		lo, hi = asString(row[0]), asString(row[1])
	}
	if hi == "" {
		// No new data: nothing newer than the previous end.
		lo, hi = r.prevEnd, r.prevEnd
		r.incHi = r.incLo
		if r.incHi == "" {
			r.incHi = "NULL"
		}
	} else {
		r.incHi = c.Type + " " + sqlString(hi)
	}
	r.scanned = &pb.ScannedData{DataRange: &pb.ScannedData_IncrementalField_{IncrementalField: &pb.ScannedData_IncrementalField{Field: f, Start: lo, End: hi}}}
	return nil
}

// --- Data quality.

// activeRules are the rules the job runs: not suspended, and matching the
// spec's filter.
func activeRules(q *pb.DataQualitySpec) ([]*pb.DataQualityRule, error) {
	var out []*pb.DataQualityRule
	for _, rule := range q.GetRules() {
		if !rule.GetSuspended() {
			out = append(out, rule)
		}
	}
	if f := strings.TrimSpace(q.GetFilter()); f != "" {
		var err error
		if out, err = aipfilter.Apply(f, out, ruleFilterOpts...); err != nil {
			return nil, fmt.Errorf("data_quality_spec.filter: %v", err)
		}
	}
	return out, nil
}

func (r *scanRun) quality(ctx context.Context) (*pb.DataQualityResult, error) {
	rules, err := activeRules(r.scan.GetDataQualitySpec())
	if err != nil {
		return nil, err
	}
	res := &pb.DataQualityResult{RowCount: r.rows, ScannedData: r.scanned}
	for i, rule := range rules {
		rr, err := r.evaluate(ctx, rule)
		if err != nil {
			name := rule.GetName()
			if name == "" {
				name = fmt.Sprintf("#%d", i+1)
			}
			return nil, fmt.Errorf("rule %s: %v", name, err)
		}
		res.Rules = append(res.Rules, rr)
	}
	score(res)
	if res.ScannedData == nil {
		res.ScannedData = &pb.ScannedData{}
	}
	return res, nil
}

// score sets the job's, the dimensions' and the columns' pass and score:
// the percentage of their rules that passed.
func score(res *pb.DataQualityResult) {
	pct := func(passed, total int) *float32 {
		if total == 0 {
			v := float32(100)
			return &v
		}
		v := float32(round2(100 * float64(passed) / float64(total)))
		return &v
	}
	type tally struct{ passed, total int }
	var dims []string
	byDim := map[string]*tally{}
	var cols []string
	byCol := map[string]*tally{}
	colDims := map[string][]string{}
	byColDim := map[string]*tally{}
	passed := 0
	for _, rr := range res.Rules {
		ok := 0
		if rr.GetPassed() {
			ok = 1
			passed++
		}
		d := rr.GetRule().GetDimension()
		if d != "" {
			if byDim[d] == nil {
				byDim[d] = &tally{}
				dims = append(dims, d)
			}
			byDim[d].passed += ok
			byDim[d].total++
		}
		if c := rr.GetRule().GetColumn(); c != "" {
			if byCol[c] == nil {
				byCol[c] = &tally{}
				cols = append(cols, c)
			}
			byCol[c].passed += ok
			byCol[c].total++
			if d != "" {
				k := c + "\x00" + d
				if byColDim[k] == nil {
					byColDim[k] = &tally{}
					colDims[c] = append(colDims[c], d)
				}
				byColDim[k].passed += ok
				byColDim[k].total++
			}
		}
	}
	res.Passed = passed == len(res.Rules)
	res.Score = pct(passed, len(res.Rules))
	res.Dimensions = nil
	for _, d := range dims {
		t := byDim[d]
		res.Dimensions = append(res.Dimensions, &pb.DataQualityDimensionResult{Dimension: &pb.DataQualityDimension{Name: d},
			Passed: t.passed == t.total, Score: pct(t.passed, t.total)})
	}
	res.Columns = nil
	for _, c := range cols {
		t := byCol[c]
		cr := &pb.DataQualityColumnResult{Column: c, Passed: t.passed == t.total, Score: pct(t.passed, t.total)}
		for _, d := range colDims[c] {
			cd := byColDim[c+"\x00"+d]
			cr.Dimensions = append(cr.Dimensions, &pb.DataQualityDimensionResult{Dimension: &pb.DataQualityDimension{Name: d},
				Passed: cd.passed == cd.total, Score: pct(cd.passed, cd.total)})
		}
		res.Columns = append(res.Columns, cr)
	}
}

// condition is a row-level rule's condition on a row, as GoogleSQL.
func (r *scanRun) condition(rule *pb.DataQualityRule) (string, error) {
	col := quoteIdent(rule.GetColumn())
	var ctype string
	if rule.GetColumn() != "" {
		c, ok := findColumn(r.table.Columns, rule.GetColumn())
		if !ok {
			if _, rc := rule.GetRuleType().(*pb.DataQualityRule_RowConditionExpectation_); !rc {
				return "", fmt.Errorf("the column %q is not a column of %s", rule.GetColumn(), r.src.resource())
			}
		}
		ctype = c.Type
	}
	switch t := rule.GetRuleType().(type) {
	case *pb.DataQualityRule_NonNullExpectation_:
		return col + " IS NOT NULL", nil
	case *pb.DataQualityRule_RangeExpectation_:
		e := t.RangeExpectation
		var parts []string
		if e.GetMinValue() != "" {
			lit, err := literal(ctype, e.GetMinValue())
			if err != nil {
				return "", fmt.Errorf("min_value: %v", err)
			}
			op := ">="
			if e.GetStrictMinEnabled() {
				op = ">"
			}
			parts = append(parts, col+" "+op+" "+lit)
		}
		if e.GetMaxValue() != "" {
			lit, err := literal(ctype, e.GetMaxValue())
			if err != nil {
				return "", fmt.Errorf("max_value: %v", err)
			}
			op := "<="
			if e.GetStrictMaxEnabled() {
				op = "<"
			}
			parts = append(parts, col+" "+op+" "+lit)
		}
		return strings.Join(parts, " AND "), nil
	case *pb.DataQualityRule_SetExpectation_:
		if len(t.SetExpectation.GetValues()) == 0 {
			return "FALSE", nil
		}
		lits := make([]string, len(t.SetExpectation.GetValues()))
		for i, v := range t.SetExpectation.GetValues() {
			lit, err := literal(ctype, v)
			if err != nil {
				return "", fmt.Errorf("values: %v", err)
			}
			lits[i] = lit
		}
		return col + " IN (" + strings.Join(lits, ", ") + ")", nil
	case *pb.DataQualityRule_RegexExpectation_:
		e := col
		if standardType(ctype) != "STRING" {
			e = "CAST(" + col + " AS STRING)"
		}
		return "REGEXP_CONTAINS(" + e + ", " + sqlString(t.RegexExpectation.GetRegex()) + ")", nil
	case *pb.DataQualityRule_RowConditionExpectation_:
		return r.expand(t.RowConditionExpectation.GetSqlExpression()), nil
	}
	return "", fmt.Errorf("not a row-level rule")
}

// failingRows is the query of the rows a failed row-level rule did not
// pass: every column of the table.
func (r *scanRun) failingRows(rule *pb.DataQualityRule, cond string) string {
	var where []string
	if f := r.rowFilter(); f != "" {
		where = append(where, "("+f+")")
	}
	if f := r.scan.GetExecutionSpec().GetField(); f != "" && r.incHi != "" {
		if r.incLo != "" {
			where = append(where, quoteIdent(f)+" > "+r.incLo)
		}
		where = append(where, quoteIdent(f)+" <= "+r.incHi)
	}
	if rule.GetIgnoreNull() {
		where = append(where, quoteIdent(rule.GetColumn())+" IS NOT NULL")
	}
	where = append(where, "(NOT(("+cond+") IS TRUE))")
	return "SELECT * FROM " + r.src.sql() + " WHERE " + strings.Join(where, " AND ") + ";"
}

func (r *scanRun) evaluate(ctx context.Context, rule *pb.DataQualityRule) (*pb.DataQualityRuleResult, error) {
	rr := &pb.DataQualityRuleResult{Rule: rule}
	data := "WITH data AS (" + r.data() + ") "
	col := quoteIdent(rule.GetColumn())
	nulls := "0"
	if rule.GetColumn() != "" {
		nulls = "COUNTIF(" + col + " IS NULL)"
	}
	threshold := rule.GetThreshold()
	if threshold == 0 {
		threshold = 1
	}
	switch t := rule.GetRuleType().(type) {
	case *pb.DataQualityRule_UniquenessExpectation_:
		q := data + "SELECT (SELECT COUNT(*) FROM data), (SELECT " + nulls + " FROM data), " +
			"(SELECT COUNT(*) FROM data WHERE " + col + " IN (SELECT " + col + " FROM data WHERE " + col + " IS NOT NULL GROUP BY " + col + " HAVING COUNT(*) = 1))"
		row, err := r.one(ctx, q)
		if err != nil {
			return nil, queryErr(err)
		}
		total, nullCount, passed := asInt(row[0]), asInt(row[1]), asInt(row[2])
		r.rowLevel(rr, total, nullCount, passed, threshold)
		if !rr.Passed {
			cond := col + " IN (SELECT " + col + " FROM " + r.src.sql() + " WHERE " + col + " IS NOT NULL GROUP BY " + col + " HAVING COUNT(*) = 1)"
			rr.FailingRowsQuery = r.failingRows(rule, cond)
		}
	case *pb.DataQualityRule_StatisticRangeExpectation_:
		e := t.StatisticRangeExpectation
		c, ok := findColumn(r.table.Columns, rule.GetColumn())
		if !ok {
			return nil, fmt.Errorf("the column %q is not a column of %s", rule.GetColumn(), r.src.resource())
		}
		agg := map[pb.DataQualityRule_StatisticRangeExpectation_ColumnStatistic]string{
			pb.DataQualityRule_StatisticRangeExpectation_MEAN: "AVG", pb.DataQualityRule_StatisticRangeExpectation_MIN: "MIN",
			pb.DataQualityRule_StatisticRangeExpectation_MAX: "MAX"}[e.GetStatistic()]
		ltype := c.Type
		if agg == "AVG" {
			ltype = "FLOAT64"
		}
		conds := []string{"s IS NOT NULL"}
		if e.GetMinValue() != "" {
			lit, err := literal(ltype, e.GetMinValue())
			if err != nil {
				return nil, fmt.Errorf("min_value: %v", err)
			}
			op := ">="
			if e.GetStrictMinEnabled() {
				op = ">"
			}
			conds = append(conds, "s "+op+" "+lit)
		}
		if e.GetMaxValue() != "" {
			lit, err := literal(ltype, e.GetMaxValue())
			if err != nil {
				return nil, fmt.Errorf("max_value: %v", err)
			}
			op := "<="
			if e.GetStrictMaxEnabled() {
				op = "<"
			}
			conds = append(conds, "s "+op+" "+lit)
		}
		q := data + "SELECT IFNULL(" + strings.Join(conds, " AND ") + ", FALSE), n FROM (SELECT " + agg + "(" + col + ") AS s, " + nulls + " AS n FROM data)"
		row, err := r.one(ctx, q)
		if err != nil {
			return nil, queryErr(err)
		}
		rr.Passed, rr.NullCount = asBool(row[0]), asInt(row[1])
	case *pb.DataQualityRule_TableConditionExpectation_:
		q := data + "SELECT IFNULL((" + r.expand(t.TableConditionExpectation.GetSqlExpression()) + "), FALSE), " + nulls + " FROM data"
		row, err := r.one(ctx, q)
		if err != nil {
			return nil, queryErr(err)
		}
		if row != nil {
			rr.Passed, rr.NullCount = asBool(row[0]), asInt(row[1])
		}
	case *pb.DataQualityRule_SqlAssertion_:
		stmt := strings.TrimRight(strings.TrimSpace(t.SqlAssertion.GetSqlStatement()), ";")
		row, err := r.one(ctx, "SELECT COUNT(*) FROM ("+r.expand(stmt)+")")
		if err != nil {
			return nil, queryErr(err)
		}
		rr.AssertionRowCount = asInt(row[0])
		rr.Passed = rr.AssertionRowCount == 0
	default:
		cond, err := r.condition(rule)
		if err != nil {
			return nil, err
		}
		q := data + "SELECT COUNT(*), " + nulls + ", COUNTIF((" + cond + ") IS TRUE) FROM data"
		row, err := r.one(ctx, q)
		if err != nil {
			return nil, queryErr(err)
		}
		r.rowLevel(rr, asInt(row[0]), asInt(row[1]), asInt(row[2]), threshold)
		if !rr.Passed {
			rr.FailingRowsQuery = r.failingRows(rule, cond)
		}
	}
	for _, dq := range rule.GetDebugQueries() {
		set, err := r.debug(ctx, dq)
		if err != nil {
			return nil, fmt.Errorf("debug query: %v", err)
		}
		rr.DebugQueriesResultSets = append(rr.DebugQueriesResultSets, set)
	}
	return rr, nil
}

// rowLevel fills a row-level rule's counts and verdict.
func (r *scanRun) rowLevel(rr *pb.DataQualityRuleResult, total, nulls, passed int64, threshold float64) {
	rr.NullCount = nulls
	rr.EvaluatedCount = total
	if rr.GetRule().GetIgnoreNull() {
		rr.EvaluatedCount = total - nulls
	}
	rr.PassedCount = passed
	if rr.EvaluatedCount == 0 {
		rr.PassRatio = 1
	} else {
		rr.PassRatio = float64(passed) / float64(rr.EvaluatedCount)
	}
	rr.Passed = rr.PassRatio >= threshold-1e-12
}

// debug runs a rule's debug query: up to ten values of its first row.
func (r *scanRun) debug(ctx context.Context, dq *pb.DataQualityRule_DebugQuery) (*pb.DataQualityRuleResult_DebugQueryResultSet, error) {
	stmt := strings.TrimRight(strings.TrimSpace(dq.GetSqlStatement()), ";")
	rows, err := r.query(ctx, r.expand(stmt))
	if err != nil {
		return nil, queryErr(err)
	}
	set := &pb.DataQualityRuleResult_DebugQueryResultSet{}
	if len(rows.Values) == 0 {
		return set, nil
	}
	for i, c := range rows.Columns {
		if i == 10 || i >= len(rows.Values[0]) {
			break
		}
		name := c.Name
		if strings.HasPrefix(name, "f") && strings.HasSuffix(name, "_") {
			name = "" // an unnamed column: "Available if provided with an explicit alias"
		}
		set.Results = append(set.Results, &pb.DataQualityRuleResult_DebugQueryResult{Name: name, Type: standardType(c.Type), Value: asString(rows.Values[0][i])})
	}
	return set, nil
}

func queryErr(err error) error {
	return errors.New(status.Convert(err).Message())
}

// --- Data profile.

// groupable is whether a field has a distinct ratio and top values.
func groupable(c Column) bool {
	if c.Mode == "REPEATED" {
		return false
	}
	switch standardType(c.Type) {
	case "STRUCT", "JSON", "GEOGRAPHY", "RANGE":
		return false
	}
	return true
}

func (r *scanRun) profileFields() []Column {
	p := r.scan.GetDataProfileSpec()
	include := map[string]bool{}
	for _, f := range p.GetIncludeFields().GetFieldNames() {
		include[strings.ToLower(f)] = true
	}
	exclude := map[string]bool{}
	for _, f := range p.GetExcludeFields().GetFieldNames() {
		exclude[strings.ToLower(f)] = true
	}
	var out []Column
	for _, c := range r.table.Columns {
		n := strings.ToLower(c.Name)
		if (len(include) > 0 && !include[n]) || exclude[n] {
			continue
		}
		out = append(out, c)
	}
	return out
}

func (r *scanRun) profile(ctx context.Context) (*pb.DataProfileResult, error) {
	if p := r.sampling(); p > 0 && p < 100 && r.rows < 100 {
		return nil, fmt.Errorf("the sampled data has %d records: there must be at least 100 records in the sampled data to return a result", r.rows)
	}
	res := &pb.DataProfileResult{RowCount: r.rows, ScannedData: r.scanned, Profile: &pb.DataProfileResult_Profile{}}
	if res.ScannedData == nil {
		res.ScannedData = &pb.ScannedData{}
	}
	for _, c := range r.profileFields() {
		f, err := r.profileField(ctx, c)
		if err != nil {
			return nil, fmt.Errorf("profile the field %s: %v", c.Name, err)
		}
		res.Profile.Fields = append(res.Profile.Fields, f)
	}
	return res, nil
}

func (r *scanRun) profileField(ctx context.Context, c Column) (*pb.DataProfileResult_Profile_Field, error) {
	mode := c.Mode
	if mode == "" {
		mode = "NULLABLE"
	}
	f := &pb.DataProfileResult_Profile_Field{Name: c.Name, Type: c.Type, Mode: mode, Profile: &pb.DataProfileResult_Profile_Field_ProfileInfo{}}
	col := quoteIdent(c.Name)
	data := "WITH data AS (" + r.data() + ") "
	ratio := func(n int64) float64 {
		if r.rows == 0 {
			return 0
		}
		return float64(n) / float64(r.rows)
	}
	if c.Mode == "REPEATED" {
		row, err := r.one(ctx, data+"SELECT COUNTIF(ARRAY_LENGTH("+col+") = 0) FROM data")
		if err != nil {
			return nil, queryErr(err)
		}
		f.Profile.NullRatio = ratio(asInt(row[0]))
		return f, nil
	}
	if !groupable(c) {
		row, err := r.one(ctx, data+"SELECT COUNTIF("+col+" IS NULL) FROM data")
		if err != nil {
			return nil, queryErr(err)
		}
		f.Profile.NullRatio = ratio(asInt(row[0]))
		return f, nil
	}
	sel := []string{"COUNTIF(" + col + " IS NULL)", "COUNT(DISTINCT " + col + ")"}
	st := standardType(c.Type)
	switch {
	case st == "STRING":
		sel = append(sel, "MIN(LENGTH("+col+"))", "MAX(LENGTH("+col+"))", "AVG(LENGTH("+col+"))")
	case numeric(st):
		x := col
		if st != "INT64" {
			x = "CAST(" + col + " AS FLOAT64)"
		}
		sel = append(sel, "AVG("+x+")", "STDDEV_SAMP("+x+")", "MIN("+x+")", "MAX("+x+")", "APPROX_QUANTILES("+x+", 4)")
	}
	row, err := r.one(ctx, data+"SELECT "+strings.Join(sel, ", ")+" FROM data")
	if err != nil {
		return nil, queryErr(err)
	}
	f.Profile.NullRatio = ratio(asInt(row[0]))
	f.Profile.DistinctRatio = ratio(asInt(row[1]))
	switch {
	case st == "STRING":
		f.Profile.FieldInfo = &pb.DataProfileResult_Profile_Field_ProfileInfo_StringProfile{StringProfile: &pb.DataProfileResult_Profile_Field_ProfileInfo_StringFieldInfo{
			MinLength: asInt(row[2]), MaxLength: asInt(row[3]), AverageLength: asFloat(row[4])}}
	case st == "INT64":
		info := &pb.DataProfileResult_Profile_Field_ProfileInfo_IntegerFieldInfo{Average: asFloat(row[2]), StandardDeviation: asFloat(row[3]),
			Min: asInt(row[4]), Max: asInt(row[5])}
		if q, ok := row[6].([]any); ok && len(q) == 5 {
			info.Quartiles = []int64{asInt(q[1]), asInt(q[2]), asInt(q[3])}
		}
		f.Profile.FieldInfo = &pb.DataProfileResult_Profile_Field_ProfileInfo_IntegerProfile{IntegerProfile: info}
	case numeric(st):
		info := &pb.DataProfileResult_Profile_Field_ProfileInfo_DoubleFieldInfo{Average: asFloat(row[2]), StandardDeviation: asFloat(row[3]),
			Min: asFloat(row[4]), Max: asFloat(row[5])}
		if q, ok := row[6].([]any); ok && len(q) == 5 {
			info.Quartiles = []float64{asFloat(q[1]), asFloat(q[2]), asFloat(q[3])}
		}
		f.Profile.FieldInfo = &pb.DataProfileResult_Profile_Field_ProfileInfo_DoubleProfile{DoubleProfile: info}
	}
	top, err := r.query(ctx, data+"SELECT CAST("+col+" AS STRING) AS v, COUNT(*) AS n FROM data WHERE "+col+" IS NOT NULL GROUP BY v ORDER BY n DESC, v LIMIT 10")
	if err != nil {
		return nil, queryErr(err)
	}
	for _, v := range top.Values {
		n := asInt(v[1])
		f.Profile.TopNValues = append(f.Profile.TopNValues, &pb.DataProfileResult_Profile_Field_ProfileInfo_TopNValue{Value: asString(v[0]), Count: n, Ratio: ratio(n)})
	}
	return f, nil
}

// recommend is GenerateDataQualityRules's answer for a profile
// (UNVERIFIED: Google documents only that it "Generates recommended data
// quality rules based on the results of a data profiling scan"; this
// recommends what the profile shows to hold): a null check
// (COMPLETENESS) for a field with no nulls; a uniqueness check
// (UNIQUENESS) for one whose every value is distinct; a set check
// (VALIDITY) for one with at most ten distinct values, all among its top
// values; a range check (VALIDITY) from a number's minimum to its
// maximum; a length regex check (VALIDITY) for a string.
// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
func recommend(p *pb.DataProfileResult) []*pb.DataQualityRule {
	var out []*pb.DataQualityRule
	for _, f := range p.GetProfile().GetFields() {
		info := f.GetProfile()
		if f.GetMode() == "REPEATED" {
			continue
		}
		if info.GetNullRatio() == 0 && p.GetRowCount() > 0 {
			out = append(out, &pb.DataQualityRule{Column: f.GetName(), Dimension: "COMPLETENESS",
				RuleType: &pb.DataQualityRule_NonNullExpectation_{NonNullExpectation: &pb.DataQualityRule_NonNullExpectation{}}})
		}
		nonNull := 1 - info.GetNullRatio()
		if p.GetRowCount() > 0 && nonNull > 0 && math.Abs(info.GetDistinctRatio()-nonNull) < 1e-9 && len(info.GetTopNValues()) > 0 && info.GetTopNValues()[0].GetCount() == 1 {
			out = append(out, &pb.DataQualityRule{Column: f.GetName(), Dimension: "UNIQUENESS", IgnoreNull: info.GetNullRatio() > 0,
				RuleType: &pb.DataQualityRule_UniquenessExpectation_{UniquenessExpectation: &pb.DataQualityRule_UniquenessExpectation{}}})
		}
		switch x := info.GetFieldInfo().(type) {
		case *pb.DataProfileResult_Profile_Field_ProfileInfo_IntegerProfile:
			out = append(out, &pb.DataQualityRule{Column: f.GetName(), Dimension: "VALIDITY", IgnoreNull: info.GetNullRatio() > 0,
				RuleType: &pb.DataQualityRule_RangeExpectation_{RangeExpectation: &pb.DataQualityRule_RangeExpectation{
					MinValue: strconv.FormatInt(x.IntegerProfile.GetMin(), 10), MaxValue: strconv.FormatInt(x.IntegerProfile.GetMax(), 10)}}})
			continue
		case *pb.DataProfileResult_Profile_Field_ProfileInfo_DoubleProfile:
			out = append(out, &pb.DataQualityRule{Column: f.GetName(), Dimension: "VALIDITY", IgnoreNull: info.GetNullRatio() > 0,
				RuleType: &pb.DataQualityRule_RangeExpectation_{RangeExpectation: &pb.DataQualityRule_RangeExpectation{
					MinValue: strconv.FormatFloat(x.DoubleProfile.GetMin(), 'g', -1, 64), MaxValue: strconv.FormatFloat(x.DoubleProfile.GetMax(), 'g', -1, 64)}}})
			continue
		}
		top := info.GetTopNValues()
		var covered float64
		for _, t := range top {
			covered += t.GetRatio()
		}
		if len(top) > 0 && len(top) <= 10 && math.Abs(covered-nonNull) < 1e-9 && (len(top) < 10 || info.GetDistinctRatio()*float64(p.GetRowCount()) <= 10) &&
			!(len(top) > 1 && top[0].GetCount() == 1) {
			vals := make([]string, len(top))
			for i, t := range top {
				vals[i] = t.GetValue()
			}
			sort.Strings(vals)
			out = append(out, &pb.DataQualityRule{Column: f.GetName(), Dimension: "VALIDITY", IgnoreNull: info.GetNullRatio() > 0,
				RuleType: &pb.DataQualityRule_SetExpectation_{SetExpectation: &pb.DataQualityRule_SetExpectation{Values: vals}}})
		}
	}
	return out
}

// --- Post-scan actions.

// postScan exports the job's results to BigQuery and sends the
// notification report, recording each action's result on the job.
func (r *scanRun) postScan(ctx context.Context, j *pb.DataScanJob, mailer Mailer) {
	switch sp := r.scan.GetSpec().(type) {
	case *pb.DataScan_DataQualitySpec:
		acts := sp.DataQualitySpec.GetPostScanActions()
		res := j.GetDataQualityResult()
		if table := acts.GetBigqueryExport().GetResultsTable(); table != "" && res != nil {
			er := &pb.DataQualityResult_PostScanActionsResult_BigQueryExportResult{State: pb.DataQualityResult_PostScanActionsResult_BigQueryExportResult_SUCCEEDED}
			if err := r.export(ctx, table, true, qualityExportSchema, r.qualityRows(j, res)); err != nil {
				er.State, er.Message = pb.DataQualityResult_PostScanActionsResult_BigQueryExportResult_FAILED, err.Error()
			} else {
				er.Message = "Exported the results to " + table + "."
			}
			res.PostScanActionsResult = &pb.DataQualityResult_PostScanActionsResult{BigqueryExportResult: er}
		}
		if n := acts.GetNotificationReport(); n != nil && mailer != nil {
			r.notify(ctx, j, n, mailer)
		}
	case *pb.DataScan_DataProfileSpec:
		res := j.GetDataProfileResult()
		if table := sp.DataProfileSpec.GetPostScanActions().GetBigqueryExport().GetResultsTable(); table != "" && res != nil {
			er := &pb.DataProfileResult_PostScanActionsResult_BigQueryExportResult{State: pb.DataProfileResult_PostScanActionsResult_BigQueryExportResult_SUCCEEDED}
			if err := r.export(ctx, table, false, profileExportSchema, r.profileRows(j, res)); err != nil {
				er.State, er.Message = pb.DataProfileResult_PostScanActionsResult_BigQueryExportResult_FAILED, err.Error()
			} else {
				er.Message = "Exported the results to " + table + "."
			}
			res.PostScanActionsResult = &pb.DataProfileResult_PostScanActionsResult{BigqueryExportResult: er}
		}
	}
}

func (r *scanRun) export(ctx context.Context, table string, relative bool, schema []Column, rows []map[string]any) error {
	t, err := exportTarget(table, relative)
	if err != nil {
		return err
	}
	if err := r.wh.EnsureTable(ctx, t.project, t.dataset, t.table, schema, "job_start_time"); err != nil {
		return queryErr(err)
	}
	if len(rows) == 0 {
		return nil
	}
	if err := r.wh.Insert(ctx, t.project, t.dataset, t.table, rows); err != nil {
		return queryErr(err)
	}
	return nil
}

// notify sends the notification report when one of its triggers holds:
// the job ended (job_end_trigger), failed (job_failure_trigger), or
// succeeded with a score below the threshold (score_threshold_trigger).
func (r *scanRun) notify(ctx context.Context, j *pb.DataScanJob, n *pb.DataQualitySpec_PostScanActions_NotificationReport, mailer Mailer) {
	res := j.GetDataQualityResult()
	var why string
	switch {
	case n.GetJobEndTrigger() != nil:
		why = "the job ended"
	case n.GetJobFailureTrigger() != nil && j.GetState() == pb.DataScanJob_FAILED:
		why = "the job failed"
	case n.GetScoreThresholdTrigger() != nil && j.GetState() == pb.DataScanJob_SUCCEEDED && res.Score != nil &&
		res.GetScore() < n.GetScoreThresholdTrigger().GetScoreThreshold():
		why = fmt.Sprintf("the data quality score %.2f is below %.2f", res.GetScore(), n.GetScoreThresholdTrigger().GetScoreThreshold())
	default:
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Dataplex data quality scan report\n\nData scan: %s\nJob: %s\nState: %s\nData source: %s\nReason: %s\n",
		r.scan.GetName(), j.GetName(), j.GetState(), r.src.resource(), why)
	if j.GetMessage() != "" {
		fmt.Fprintf(&b, "Message: %s\n", j.GetMessage())
	}
	if res != nil {
		fmt.Fprintf(&b, "\nPassed: %v\nScore: %.2f\nRows scanned: %d\n", res.GetPassed(), res.GetScore(), res.GetRowCount())
		for _, d := range res.GetDimensions() {
			fmt.Fprintf(&b, "Dimension %s: %s, score %.2f\n", d.GetDimension().GetName(), passWord(d.GetPassed()), d.GetScore())
		}
		for _, rr := range res.GetRules() {
			name := rr.GetRule().GetName()
			if name == "" {
				name = "(unnamed)"
			}
			fmt.Fprintf(&b, "Rule %s (%s, column %s): %s\n", name, rr.GetRule().GetDimension(), orDash(rr.GetRule().GetColumn()), passWord(rr.GetPassed()))
		}
	}
	subject := fmt.Sprintf("Dataplex data quality scan %s: %s", r.scan.GetName()[strings.LastIndex(r.scan.GetName(), "/")+1:], strings.ToLower(j.GetState().String()))
	_ = mailer.Send(ctx, NotificationSource, NotificationSender, n.GetRecipients().GetEmails(), subject, b.String())
}

func passWord(b bool) string {
	if b {
		return "passed"
	}
	return "failed"
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func jsonString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
