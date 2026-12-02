package bigqueryfront

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// BigQuery's TimesFM functions (#2293), the table-valued functions
// https://docs.cloud.google.com/bigquery/docs/reference/standard-sql/bigqueryml-syntax-ai-forecast,
// …-ai-detect-anomalies and …-ai-evaluate document (read 2026-11-29),
// which run on "the TimesFM model built into BigQuery ML", no model or
// endpoint of the user's:
//
//	AI.FORECAST({TABLE t | (query)}, data_col => 'c', timestamp_col => 'ts'
//	  [, model => 'TimesFM 2.5'] [, id_cols => ['id', …]] [, horizon => 10]
//	  [, forecast_end_timestamp => TIMESTAMP] [, confidence_level => 0.95]
//	  [, output_historical_time_series => FALSE] [, context_window => n])
//	AI.DETECT_ANOMALIES({TABLE h | (history)} [, {TABLE t | (target)}],
//	  data_col => …, timestamp_col => … [, target_last_n_points => n]
//	  [, target_start_timestamp => TIMESTAMP] [, model] [, id_cols]
//	  [, anomaly_prob_threshold => 0.95] [, context_window])
//	AI.EVALUATE({TABLE h | (history)}, {TABLE a | (actual)}, data_col => …,
//	  timestamp_col => … [, model] [, id_cols] [, horizon => 1024]
//	  [, context_window])
//
// The front reads the input rows, sends each series (each id_cols value)
// to the instance's TimesFM 2.5 (internal/modelgarden's TimesFMService,
// google/timesfm-2.5-200m-pytorch on the instance's cluster, started on
// first use) and writes the call into the query as a subquery of the
// documented output columns (literalRows: arrays of at most rowsPerArray
// rows, as a horizon of 10,000 is more than the engine's array literal
// takes). A series of fewer than 3 points answers
// "The time series data is too short." in its status column, as
// documented; the rest is empty. The context window is the one named, or
// the smallest of TimesFM 2.5's (64 … 15,360) that covers the series, and
// only the series' latest points that many are sent.
//
// The forecast's value is TimesFM's median (its point forecast) and the
// prediction interval the confidence level's central interval of its
// deciles: linear between p10 … p90, and past them by the normal
// quantiles of each side's spread. forecast_timestamp steps from the
// series' last timestamp by its input frequency: a whole number of
// calendar months when every interval is one, else the median interval.
//
// AI.DETECT_ANOMALIES forecasts each series from its history over the
// target's timestamps and scores each target point:
// anomaly_probability is P(|X − median| < |y − median|) under a normal of
// the forecast's spread on y's side, lower_bound and upper_bound the
// threshold's central interval, and is_anomaly whether the probability
// exceeds the threshold; only a series' latest 1,024 target points are
// scored, as documented. AI.EVALUATE forecasts each series over its
// actual points, in time order, at most horizon of them, and answers
// AI.EVALUATE's six metrics as ML.EVALUATE's for ARIMA_PLUS are computed
// (modelxreg.go's tsEvaluate: percentages, MASE over the history's mean
// one-step change).
//
// model => 'TimesFM 3.0' (Preview), AI.FORECAST's multivariate form
// (target_cols, past_covariate_cols, future_covariate_cols), which needs
// it, and AI.EVALUATE's TabFM form (label_col, n_ensembles) run on models
// published under non-commercial licences, which only the end user may
// accept (#2295, aiforecast3.go): until they do, those forms answer 501
// naming the licence and the opt-in, and nothing is run.
//
// UNVERIFIED (re-read 2026-11-29: the pages quote no other error text and give no formula):
// the refusals' words; the interval and anomaly probability's
// construction from TimesFM's deciles; the frequency rule; the order of
// the rows (series by id, then time); a context of 15,360 cut to what
// fits beside a horizon past 1,024 (TimesFM 2.5 reads at most 16,384
// points of context and horizon together); a target point on or before
// its history's last answering NULLs.

// tfFunctions are the TimesFM functions, by name.
var tfFunctions = map[string]map[string]bool{
	"FORECAST": {"data_col": true, "timestamp_col": true, "model": true, "id_cols": true, "horizon": true,
		"forecast_end_timestamp": true, "confidence_level": true, "output_historical_time_series": true, "context_window": true,
		"target_cols": true, "past_covariate_cols": true, "future_covariate_cols": true},
	"DETECT_ANOMALIES": {"data_col": true, "timestamp_col": true, "target_last_n_points": true, "target_start_timestamp": true,
		"model": true, "id_cols": true, "anomaly_prob_threshold": true, "context_window": true},
	"EVALUATE": {"data_col": true, "timestamp_col": true, "model": true, "id_cols": true, "horizon": true, "context_window": true,
		"label_col": true, "n_ensembles": true},
}

// tfContextWindows are TimesFM 2.5's context windows.
var tfContextWindows = []int{64, 128, 256, 512, 1024, 2048, 4096, 8192, 15360}

// Limits of TimesFM 2.5 in BigQuery.
const (
	tfMaxHorizon   = 10000
	tfMaxContext   = 15360
	tfMaxEvaluated = 1024 // AI.DETECT_ANOMALIES' latest target points
	tfTooShort     = "The time series data is too short."
	tfMinPoints    = 3
)

// The models' names, as model => names them.
const (
	tfModel25 = "TimesFM 2.5"
	tfModel30 = "TimesFM 3.0"
)

// Limits of TimesFM 3.0 in BigQuery: AI.FORECAST's horizon,
// AI.DETECT_ANOMALIES' target_last_n_points, and the context window (n ×
// 32 for n from 2 to 64; 2,048 when not given, also the most points the
// model reads).
const (
	tf3MaxHorizon     = 1024
	tf3MaxTargetLastN = 2048
	tf3MaxContext     = 2048
)

// tfCall is one TimesFM function call of a query.
type tfCall struct {
	fn         string
	start, end int
	inputs     []string // the positional inputs' queries
	named      map[string]string
}

func (c tfCall) name() string { return "AI." + c.fn }

// findTimesFMCalls finds text's AI.FORECAST, AI.DETECT_ANOMALIES and
// AI.EVALUATE calls.
func findTimesFMCalls(text string) ([]tfCall, int, string) {
	up := strings.ToUpper(text)
	if !strings.Contains(up, "FORECAST") && !strings.Contains(up, "DETECT_ANOMALIES") && !strings.Contains(up, "EVALUATE") {
		return nil, 0, ""
	}
	toks, ok := lex(text)
	if !ok {
		return nil, 0, ""
	}
	depth := tokenDepths(toks)
	var calls []tfCall
	for i := 0; i+3 < len(toks); i++ {
		if !toks[i].is("AI") || !toks[i+1].punct(".") || toks[i+2].kind != tokWord || !toks[i+3].punct("(") || i > 0 && toks[i-1].punct(".") {
			continue
		}
		fn := strings.ToUpper(toks[i+2].text)
		known, ok := tfFunctions[fn]
		if !ok {
			continue
		}
		end := matchParen(toks, i+3)
		if end < 0 {
			return nil, 400, "Syntax error: unclosed AI." + fn + "("
		}
		c := tfCall{fn: fn, start: toks[i].pos, end: toks[end].end, named: map[string]string{}}
		for _, a := range splitCallArgs(toks, depth, i+3, end) {
			if len(a) == 0 {
				return nil, 400, "Syntax error: an empty argument of " + c.name()
			}
			if len(a) > 3 && a[0].kind == tokWord && a[1].punct("=") && a[2].punct(">") {
				name := strings.ToLower(a[0].text)
				if !known[name] {
					return nil, 400, "Unknown argument " + name + " of " + c.name()
				}
				if _, dup := c.named[name]; dup {
					return nil, 400, c.name() + " was given its " + name + " argument twice"
				}
				c.named[name] = strings.TrimSpace(text[a[3].pos:a[len(a)-1].end])
				continue
			}
			if len(c.named) > 0 {
				return nil, 400, c.name() + " takes its input data first; name the other arguments (data_col => ...)"
			}
			sql, msg := tfInputSQL(text, a, c.name())
			if msg != "" {
				return nil, 400, msg
			}
			c.inputs = append(c.inputs, sql)
		}
		calls = append(calls, c)
		i = end
	}
	return calls, 0, ""
}

// tfInputSQL is the query of an input argument: TABLE t or (query).
func tfInputSQL(text string, a []token, fn string) (string, string) {
	switch {
	case a[0].is("TABLE"):
		p, n := readModelPath(a[1:])
		if n == 0 || n+1 != len(a) {
			return "", "Syntax error: expected a table name after TABLE in " + fn
		}
		parts := make([]string, len(p))
		for i, s := range p {
			parts[i] = sqlIdent(s)
		}
		return "SELECT * FROM " + strings.Join(parts, "."), ""
	case a[0].punct("(") && matchParen(a, 0) == len(a)-1 && len(a) > 2 && (a[1].is("SELECT") || a[1].is("WITH") || a[1].punct("(")):
		return strings.TrimSpace(text[a[1].pos:a[len(a)-2].end]), ""
	}
	return "", "The input data of " + fn + " must be TABLE table_name or a query in parentheses"
}

// ctePrefix is the statement's leading WITH clause, its common table
// expressions that end before at, so an input that names one (TABLE
// citibike_trips, as Google's examples do) reads it; "" when there is none.
func ctePrefix(text string, at int) []string {
	toks, ok := lex(text)
	if !ok || len(toks) == 0 || !toks[0].is("WITH") {
		return nil
	}
	var ctes []string
	i := 1
	if i < len(toks) && toks[i].is("RECURSIVE") {
		i++
	}
	for i+2 < len(toks) {
		if toks[i].kind != tokWord && toks[i].kind != tokQuoted || !toks[i+1].is("AS") || !toks[i+2].punct("(") {
			break
		}
		end := matchParen(toks, i+2)
		if end < 0 || toks[end].end > at {
			break
		}
		ctes = append(ctes, text[toks[i].pos:toks[end].end])
		i = end + 1
		if i < len(toks) && toks[i].punct(",") {
			i++
			continue
		}
		break
	}
	return ctes
}

// withCTEs puts ctes before sql, merging a WITH sql starts with.
func withCTEs(ctes []string, sql string) string {
	if len(ctes) == 0 {
		return sql
	}
	if toks, ok := lex(sql); ok && len(toks) > 0 && toks[0].is("WITH") {
		rest := strings.TrimSpace(sql[toks[0].end:])
		if len(toks) > 1 && toks[1].is("RECURSIVE") {
			return "WITH RECURSIVE " + strings.Join(ctes, ", ") + ", " + strings.TrimSpace(sql[toks[1].end:])
		}
		return "WITH " + strings.Join(ctes, ", ") + ", " + rest
	}
	return "WITH " + strings.Join(ctes, ", ") + " " + sql
}

// rewriteAITimesFM evaluates text's TimesFM function calls into
// subqueries.
func (f front) rewriteAITimesFM(r *http.Request, q queryOptions, text string) (string, int, string) {
	calls, code, msg := findTimesFMCalls(text)
	if code != 0 || len(calls) == 0 {
		return text, code, msg
	}
	var b strings.Builder
	last := 0
	for _, c := range calls {
		sub, code, msg := f.timesFMSubquery(r, q, c, ctePrefix(text, c.start))
		if code != 0 {
			return "", code, msg
		}
		b.WriteString(text[last:c.start])
		b.WriteString(sub)
		last = c.end
	}
	b.WriteString(text[last:])
	return b.String(), 0, ""
}

// tfArgs reads a call's named arguments.
type tfArgs struct {
	c   tfCall
	f   front
	r   *http.Request
	q   queryOptions
	msg string
	// model is tfModel25 or tfModel30, once modelAndContext read it.
	model string
}

// v3 reports whether the call runs on TimesFM 3.0.
func (a *tfArgs) v3() bool { return a.model == tfModel30 }

// gate is TimesFM 3.0's licence check (#2295, aiforecast3.go), once the
// arguments are checked and before any input is read: nothing for
// TimesFM 2.5.
func (a *tfArgs) gate() (int, string) {
	if !a.v3() {
		return 0, ""
	}
	return a.f.gatedReady(a.r, gatedTimesFM, a.c.name()+" with model => 'TimesFM 3.0'")
}

func (a *tfArgs) fail(format string, args ...any) {
	if a.msg == "" {
		a.msg = fmt.Sprintf(format, args...)
	}
}

func (a *tfArgs) has(name string) bool { _, ok := a.c.named[name]; return ok }

func (a *tfArgs) str(name string, required bool) string {
	v, ok := a.c.named[name]
	if !ok {
		if required {
			a.fail("%s requires the %s argument", a.c.name(), name)
		}
		return ""
	}
	s, ok := unquoteString(v)
	if !ok {
		a.fail("The %s argument of %s must be a STRING literal", name, a.c.name())
	}
	return s
}

func (a *tfArgs) integer(name string, def int64) int64 {
	v, ok := a.c.named[name]
	if !ok {
		return def
	}
	n, err := strconv.ParseInt(strings.ReplaceAll(v, " ", ""), 10, 64)
	if err != nil {
		a.fail("The %s argument of %s must be an INT64 literal, not %s", name, a.c.name(), v)
	}
	return n
}

func (a *tfArgs) float(name string, def float64) float64 {
	v, ok := a.c.named[name]
	if !ok {
		return def
	}
	x, err := strconv.ParseFloat(strings.ReplaceAll(v, " ", ""), 64)
	if err != nil {
		a.fail("The %s argument of %s must be a FLOAT64 literal, not %s", name, a.c.name(), v)
	}
	return x
}

func (a *tfArgs) boolean(name string) bool {
	v, ok := a.c.named[name]
	if !ok {
		return false
	}
	switch strings.ToUpper(v) {
	case "TRUE":
		return true
	case "FALSE":
		return false
	}
	a.fail("The %s argument of %s must be TRUE or FALSE", name, a.c.name())
	return false
}

func (a *tfArgs) strings(name string) []string {
	v, ok := a.c.named[name]
	if !ok {
		return nil
	}
	out, ok := parseStringArray(v)
	if !ok {
		a.fail("The %s argument of %s must be an ARRAY<STRING> literal, such as ['id']", name, a.c.name())
	}
	return out
}

// timestamp evaluates a TIMESTAMP argument, an expression BigQuery allows
// there (target_start_timestamp's rolling windows), as Unix microseconds.
func (a *tfArgs) timestamp(name string) (int64, bool) {
	v, ok := a.c.named[name]
	if !ok || a.msg != "" {
		return 0, false
	}
	cols, rows, code, msg := a.f.queryAllRows(a.r, a.q, "SELECT UNIX_MICROS(CAST(("+v+") AS TIMESTAMP)) AS t")
	if code != 0 || len(cols) != 1 || len(rows) != 1 || rows[0][0] == nil {
		if msg == "" {
			msg = "it is NULL"
		}
		a.fail("The %s argument of %s must be a TIMESTAMP: %s", name, a.c.name(), msg)
		return 0, false
	}
	n, err := strconv.ParseInt(*rows[0][0], 10, 64)
	if err != nil {
		a.fail("The %s argument of %s must be a TIMESTAMP", name, a.c.name())
	}
	return n, true
}

// tfSeries is one time series of an input: its id values (as the query
// answered them), its points in time order.
type tfSeries struct {
	key   string
	id    []*string
	times []int64
	data  []float64 // NaN for NULL
	// extra are the values of readTimesFMInput's extra columns, in their
	// order, each a slice parallel to times (multivariate AI.FORECAST's
	// other targets and its covariates, #2295).
	extra [][]float64
}

// points is the number of the series' non-NULL values.
func (s *tfSeries) points() int {
	n := 0
	for _, v := range s.data {
		if !math.IsNaN(v) {
			n++
		}
	}
	return n
}

// tfIDCol is an id column: its name and BigQuery type (STRING, INT64,
// ARRAY<STRING> or ARRAY<INT64>).
type tfIDCol struct{ name, typ string }

// tfInput is an input's series, by key, in key order.
type tfInput struct {
	series []*tfSeries
	byKey  map[string]*tfSeries
}

// readTimesFMInput runs sql and reads its series.
func (f front) readTimesFMInput(r *http.Request, q queryOptions, fn, sql, dataCol, tsCol string, idNames []string) (tfInput, []tfIDCol, int, string) {
	return f.readTimesFMColumns(r, q, fn, sql, dataCol, "data_col", tsCol, idNames, nil, nil)
}

// readTimesFMColumns is readTimesFMInput with the data column's argument
// named (data_col, or target_cols for multivariate AI.FORECAST) and extra
// numeric columns read beside it, each named by its argument in
// extraArgs.
func (f front) readTimesFMColumns(r *http.Request, q queryOptions, fn, sql, dataCol, dataArg, tsCol string, idNames []string,
	extraCols, extraArgs []string) (tfInput, []tfIDCol, int, string) {
	cols, rows, code, msg := f.queryAllRows(r, q, sql)
	if code != 0 {
		return tfInput{}, nil, code, msg
	}
	find := func(name string) int {
		for i, c := range cols {
			if strings.EqualFold(c.Name, name) {
				return i
			}
		}
		return -1
	}
	di, ti := find(dataCol), find(tsCol)
	if di < 0 {
		return tfInput{}, nil, 400, fmt.Sprintf("%s: the %s '%s' is not a column of the input data", fn, dataArg, dataCol)
	}
	if ti < 0 {
		return tfInput{}, nil, 400, fmt.Sprintf("%s: the timestamp_col '%s' is not a column of the input data", fn, tsCol)
	}
	switch mlTypeOf(cols[di].Type) {
	case "INT64", "NUMERIC", "BIGNUMERIC", "FLOAT64":
	default:
		return tfInput{}, nil, 400, fmt.Sprintf("%s: the %s %s must be of type INT64, NUMERIC, BIGNUMERIC or FLOAT64, not %s", fn, dataArg, cols[di].Name, cols[di].Type)
	}
	xi := make([]int, len(extraCols))
	for k, n := range extraCols {
		if xi[k] = find(n); xi[k] < 0 {
			return tfInput{}, nil, 400, fmt.Sprintf("%s: the %s '%s' is not a column of the input data", fn, extraArgs[k], n)
		}
		switch mlTypeOf(cols[xi[k]].Type) {
		case "INT64", "NUMERIC", "BIGNUMERIC", "FLOAT64":
		default:
			return tfInput{}, nil, 400, fmt.Sprintf("%s: the %s %s must be of type INT64, NUMERIC, BIGNUMERIC or FLOAT64, not %s", fn, extraArgs[k], cols[xi[k]].Name, cols[xi[k]].Type)
		}
	}
	tt := strings.ToUpper(cols[ti].Type)
	if tt != "TIMESTAMP" && tt != "DATE" && tt != "DATETIME" {
		return tfInput{}, nil, 400, fmt.Sprintf("%s: the timestamp_col %s must be of type TIMESTAMP, DATE or DATETIME, not %s", fn, cols[ti].Name, cols[ti].Type)
	}
	var ids []tfIDCol
	var idx []int
	arrays := false
	for _, n := range idNames {
		i := find(n)
		if i < 0 {
			return tfInput{}, nil, 400, fmt.Sprintf("%s: the id column '%s' is not a column of the input data", fn, n)
		}
		typ := strings.ToUpper(cols[i].Type)
		if inner, ok := strings.CutPrefix(typ, "ARRAY<"); ok {
			typ = "ARRAY<" + mlTypeOf(strings.TrimSuffix(inner, ">")) + ">"
			arrays = true
		} else {
			typ = mlTypeOf(typ)
		}
		switch typ {
		case "STRING", "INT64", "ARRAY<STRING>", "ARRAY<INT64>":
		default:
			return tfInput{}, nil, 400, fmt.Sprintf("%s: the id column %s must be of type STRING, INT64, ARRAY<STRING> or ARRAY<INT64>, not %s", fn, cols[i].Name, cols[i].Type)
		}
		ids = append(ids, tfIDCol{name: cols[i].Name, typ: typ})
		idx = append(idx, i)
	}
	if arrays {
		// An ARRAY id's values, as JSON the front can read back.
		var repl []string
		for k, c := range ids {
			if strings.HasPrefix(c.typ, "ARRAY<") {
				repl = append(repl, "TO_JSON_STRING("+sqlIdent(cols[idx[k]].Name)+") AS "+sqlIdent(cols[idx[k]].Name))
			}
		}
		cols2, rows2, code, msg := f.queryAllRows(r, q, "SELECT * REPLACE ("+strings.Join(repl, ", ")+") FROM ("+sql+")")
		if code != 0 {
			return tfInput{}, nil, code, msg
		}
		if len(cols2) != len(cols) {
			return tfInput{}, nil, 500, "cloudburrow: the input's columns changed between two reads"
		}
		rows = rows2
	}
	in := tfInput{byKey: map[string]*tfSeries{}}
	for _, row := range rows {
		if row[ti] == nil {
			continue
		}
		t, ok := parseTSValue(*row[ti], tt)
		if !ok {
			return tfInput{}, nil, 500, "cloudburrow: could not read the timestamp " + *row[ti]
		}
		v := math.NaN()
		if row[di] != nil {
			x, err := strconv.ParseFloat(*row[di], 64)
			if err != nil {
				return tfInput{}, nil, 500, "cloudburrow: could not read the value " + *row[di]
			}
			v = x
		}
		xv := make([]float64, len(xi))
		for k, i := range xi {
			xv[k] = math.NaN()
			if row[i] != nil {
				x, err := strconv.ParseFloat(*row[i], 64)
				if err != nil {
					return tfInput{}, nil, 500, "cloudburrow: could not read the value " + *row[i]
				}
				xv[k] = x
			}
		}
		id := make([]*string, len(idx))
		var kb strings.Builder
		for k, i := range idx {
			id[k] = row[i]
			if row[i] == nil {
				kb.WriteString("\x00N")
			} else {
				kb.WriteString("\x00S" + *row[i])
			}
		}
		key := kb.String()
		s := in.byKey[key]
		if s == nil {
			s = &tfSeries{key: key, id: id, extra: make([][]float64, len(xi))}
			in.byKey[key] = s
			in.series = append(in.series, s)
		}
		s.times = append(s.times, t)
		s.data = append(s.data, v)
		for k := range xv {
			s.extra[k] = append(s.extra[k], xv[k])
		}
	}
	for _, s := range in.series {
		order := make([]int, len(s.times))
		for i := range order {
			order[i] = i
		}
		sort.SliceStable(order, func(a, b int) bool { return s.times[order[a]] < s.times[order[b]] })
		ts, ds := make([]int64, len(order)), make([]float64, len(order))
		xs := make([][]float64, len(s.extra))
		for k := range xs {
			xs[k] = make([]float64, len(order))
		}
		for i, o := range order {
			ts[i], ds[i] = s.times[o], s.data[o]
			for k := range xs {
				xs[k][i] = s.extra[k][o]
			}
		}
		s.times, s.data, s.extra = ts, ds, xs
	}
	sort.SliceStable(in.series, func(a, b int) bool { return tfKeyLess(in.series[a], in.series[b], ids) })
	return in, ids, 0, ""
}

// tfKeyLess orders series by their id values: NULL first, numbers as
// numbers.
func tfKeyLess(a, b *tfSeries, ids []tfIDCol) bool {
	for k := range a.id {
		x, y := a.id[k], b.id[k]
		switch {
		case x == nil && y == nil:
			continue
		case x == nil:
			return true
		case y == nil:
			return false
		}
		if *x == *y {
			continue
		}
		if ids[k].typ == "INT64" {
			nx, e1 := strconv.ParseInt(*x, 10, 64)
			ny, e2 := strconv.ParseInt(*y, 10, 64)
			if e1 == nil && e2 == nil {
				return nx < ny
			}
		}
		return *x < *y
	}
	return false
}

// tfIDDecl is the id columns' STRUCT fields, each followed by ", ".
func tfIDDecl(ids []tfIDCol) string {
	var b strings.Builder
	for _, c := range ids {
		b.WriteString(sqlIdent(c.name) + " " + c.typ + ", ")
	}
	return b.String()
}

// tfIDSQL is a series' id values as literals, each followed by ", ".
func tfIDSQL(ids []tfIDCol, s *tfSeries) string {
	var b strings.Builder
	for k, c := range ids {
		v := s.id[k]
		switch {
		case v == nil:
			b.WriteString("CAST(NULL AS " + c.typ + ")")
		case c.typ == "STRING":
			b.WriteString(sqlString(*v))
		case c.typ == "INT64":
			if _, err := strconv.ParseInt(*v, 10, 64); err == nil {
				b.WriteString(*v)
			} else {
				b.WriteString("CAST(NULL AS INT64)")
			}
		default:
			var elems []json.RawMessage
			if json.Unmarshal([]byte(*v), &elems) != nil {
				b.WriteString("CAST(NULL AS " + c.typ + ")")
				break
			}
			var out []string
			for _, e := range elems {
				if c.typ == "ARRAY<STRING>" {
					var s string
					if json.Unmarshal(e, &s) == nil {
						out = append(out, sqlString(s))
					}
					continue
				}
				// TO_JSON_STRING writes an INT64 as a number, or a string
				// past 2^53.
				var n json.Number
				if json.Unmarshal(e, &n) == nil {
					out = append(out, n.String())
					continue
				}
				var s string
				if json.Unmarshal(e, &s) == nil {
					out = append(out, s)
				}
			}
			b.WriteString(c.typ + "[" + strings.Join(out, ", ") + "]")
		}
		b.WriteString(", ")
	}
	return b.String()
}

// tfFrequency is a series' input frequency: months calendar months when
// every interval is a whole number of them, else step microseconds.
type tfFrequency struct {
	months int
	step   int64
}

// frequencyOf reads a series' frequency from its timestamps.
func frequencyOf(times []int64) tfFrequency {
	if len(times) < 2 {
		return tfFrequency{step: int64(24 * time.Hour / time.Microsecond)}
	}
	var months []int
	var steps []int64
	monthly := true
	for i := 1; i < len(times); i++ {
		if d := times[i] - times[i-1]; d > 0 {
			steps = append(steps, d)
		}
		a, b := time.UnixMicro(times[i-1]).UTC(), time.UnixMicro(times[i]).UTC()
		m := (b.Year()-a.Year())*12 + int(b.Month()) - int(a.Month())
		if m < 1 || !a.AddDate(0, m, 0).Equal(b) || a.Day() > 28 {
			monthly = false
		}
		months = append(months, m)
	}
	if monthly {
		sort.Ints(months)
		return tfFrequency{months: months[len(months)/2]}
	}
	if len(steps) == 0 {
		return tfFrequency{step: int64(24 * time.Hour / time.Microsecond)}
	}
	sort.Slice(steps, func(a, b int) bool { return steps[a] < steps[b] })
	return tfFrequency{step: steps[len(steps)/2]}
}

// at is the k-th point after last.
func (fq tfFrequency) at(last int64, k int) int64 {
	if fq.months > 0 {
		return time.UnixMicro(last).UTC().AddDate(0, fq.months*k, 0).UnixMicro()
	}
	return last + int64(k)*fq.step
}

// stepOf is the step after last that t falls on, the nearest one.
func (fq tfFrequency) stepOf(last, t int64) int {
	if fq.months > 0 {
		a, b := time.UnixMicro(last).UTC(), time.UnixMicro(t).UTC()
		m := (b.Year()-a.Year())*12 + int(b.Month()) - int(a.Month())
		if m >= 0 && b.Before(a.AddDate(0, m, 0)) {
			m--
		}
		return int(math.Round(float64(m) / float64(fq.months)))
	}
	return int(math.Round(float64(t-last) / float64(fq.step)))
}

// tfForecast is one series' forecast: the median and the deciles of each
// step.
type tfForecast struct {
	point   []float64
	deciles [9][]float64
}

// quantile is the forecast's p quantile at step k (0-based).
func (fc tfForecast) quantile(k int, p float64) float64 {
	d := make([]float64, 9)
	for i := range d {
		d[i] = fc.deciles[i][k]
	}
	switch {
	case p >= 0.1 && p <= 0.9:
		x := p*10 - 1 // 0 … 8
		i := int(math.Floor(x))
		if i >= 8 {
			return d[8]
		}
		return d[i] + (x-float64(i))*(d[i+1]-d[i])
	case p < 0.1:
		sd := (d[4] - d[0]) / normalQuantile(0.8)
		return d[4] + math.Sqrt2*math.Erfinv(2*p-1)*sd
	default:
		sd := (d[8] - d[4]) / normalQuantile(0.8)
		return d[4] + math.Sqrt2*math.Erfinv(2*p-1)*sd
	}
}

// interval is the level's central prediction interval at step k.
func (fc tfForecast) interval(k int, level float64) (float64, float64) {
	return fc.quantile(k, (1-level)/2), fc.quantile(k, (1+level)/2)
}

// spread is the forecast's standard deviation at step k on y's side of
// the median, read from the deciles (p10 and p90 are 1.2816 deviations
// from p50 under a normal).
func (fc tfForecast) spread(k int, y float64) float64 {
	z := normalQuantile(0.8)
	if y < fc.deciles[4][k] {
		return (fc.deciles[4][k] - fc.deciles[0][k]) / z
	}
	return (fc.deciles[8][k] - fc.deciles[4][k]) / z
}

// tfRequest is one series sent to TimesFM.
type tfRequest struct {
	input   []float64
	horizon int
	context int // 0: TimesFM's choice, the smallest window that covers it
}

// timesFM forecasts the series on the instance's TimesFM.
func (f front) timesFM(ctx context.Context, reqs []tfRequest) ([]tfForecast, int, string) {
	if f.timesfm == "" {
		return nil, 501, "Not implemented here: BigQuery's TimesFM is not served on this instance (the BigQuery front has no --timesfm). Nothing was run."
	}
	out := make([]tfForecast, 0, len(reqs))
	// At most 64 series a call, so no one request carries every series.
	for start := 0; start < len(reqs); start += 64 {
		end := min(start+64, len(reqs))
		var instances []map[string]any
		for _, rq := range reqs[start:end] {
			in := make([]any, len(rq.input))
			for i, v := range rq.input {
				if math.IsNaN(v) {
					in[i] = nil
				} else {
					in[i] = v
				}
			}
			inst := map[string]any{"input": in, "horizon": rq.horizon}
			if rq.context > 0 {
				inst["context"] = rq.context
			}
			instances = append(instances, inst)
		}
		b, _ := json.Marshal(map[string]any{"instances": instances})
		// The first call starts TimesFM on the cluster: the image pull,
		// PyTorch, timesfm and the checkpoint.
		cctx, cancel := context.WithTimeout(ctx, 40*time.Minute)
		req, err := http.NewRequestWithContext(cctx, http.MethodPost, strings.TrimSuffix(f.timesfm, "/")+"/v1/timesfm:forecast", bytes.NewReader(b))
		if err != nil {
			cancel()
			return nil, 500, err.Error()
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			return nil, 503, "A retryable error occurred: the instance's TimesFM did not answer: " + err.Error()
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
		resp.Body.Close()
		cancel()
		if err != nil {
			return nil, 503, "A retryable error occurred: reading TimesFM's answer: " + err.Error()
		}
		if resp.StatusCode != http.StatusOK {
			var e struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal(body, &e)
			if e.Error == "" {
				e.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
			}
			code := 500
			if resp.StatusCode == http.StatusServiceUnavailable {
				code = 503
			}
			return nil, code, "cloudburrow: the instance's TimesFM failed: " + e.Error
		}
		var p struct {
			Predictions []map[string][]float64 `json:"predictions"`
		}
		if json.Unmarshal(body, &p) != nil || len(p.Predictions) != end-start {
			return nil, 500, "cloudburrow: the instance's TimesFM answered no forecast for every series"
		}
		for i, pr := range p.Predictions {
			fc := tfForecast{point: pr["point_forecast"]}
			ok := len(fc.point) == reqs[start+i].horizon
			for j := range fc.deciles {
				fc.deciles[j] = pr["p"+strconv.Itoa((j+1)*10)]
				ok = ok && len(fc.deciles[j]) == len(fc.point)
			}
			if !ok {
				return nil, 500, "cloudburrow: the instance's TimesFM answered a forecast of the wrong length"
			}
			out = append(out, fc)
		}
	}
	return out, 0, ""
}

// tfContext checks context_window and model, and returns the window (0
// for TimesFM's choice).
func (a *tfArgs) modelAndContext() (int, int, string) {
	a.model = tfModel25
	if a.has("model") {
		m := a.str("model", false)
		switch strings.ToUpper(strings.Join(strings.Fields(m), " ")) {
		case "TIMESFM 2.5":
		case "TIMESFM 3.0":
			a.model = tfModel30
		default:
			if a.msg == "" {
				return 0, 400, fmt.Sprintf("Invalid model '%s' of %s: it must be 'TimesFM 2.5' or 'TimesFM 3.0'", m, a.c.name())
			}
		}
	}
	if a.v3() {
		// n × 32 for n from 2 to 64; 2,048 when not given.
		cw := tf3MaxContext
		if a.has("context_window") {
			n := a.integer("context_window", 0)
			if a.msg == "" && (n < 64 || n > tf3MaxContext || n%32 != 0) {
				return 0, 400, fmt.Sprintf("Invalid context_window %d of %s: for TimesFM 3.0 it must be n * 32, where n is an integer from 2 to 64", n, a.c.name())
			}
			cw = int(n)
		}
		return cw, 0, ""
	}
	cw := 0
	if a.has("context_window") {
		n := a.integer("context_window", 0)
		ok := false
		for _, w := range tfContextWindows {
			ok = ok || int64(w) == n
		}
		if !ok && a.msg == "" {
			return 0, 400, fmt.Sprintf("Invalid context_window %d of %s: for TimesFM 2.5 it must be one of 64, 128, 256, 512, 1024, 2048, 4096, 8192 or 15360", n, a.c.name())
		}
		cw = int(n)
	}
	return cw, 0, ""
}

// tfHistory is the latest points of a series TimesFM reads (cw is
// TimesFM 3.0's window, never 0, when the call runs on it).
func tfHistory(data []float64, cw int) []float64 {
	n := tfMaxContext
	if cw > 0 {
		n = cw
	}
	if len(data) > n {
		return data[len(data)-n:]
	}
	return data
}

// timesFMSubquery is call c's rows as a subquery.
func (f front) timesFMSubquery(r *http.Request, q queryOptions, c tfCall, ctes []string) (string, int, string) {
	a := &tfArgs{c: c, f: f, r: r, q: q}
	switch {
	case c.fn == "FORECAST" && (a.has("target_cols") || a.has("past_covariate_cols") || a.has("future_covariate_cols")):
		return f.aiForecastMultivariate(r, q, a, ctes) // aiforecast3.go, #2295
	case c.fn == "EVALUATE" && (a.has("label_col") || a.has("n_ensembles") || !a.has("data_col") && !a.has("timestamp_col")):
		return f.aiEvaluateTabFM(r, q, a, ctes) // aievaluatetabfm.go, #2295
	}
	want := map[string][2]int{"FORECAST": {1, 1}, "DETECT_ANOMALIES": {1, 2}, "EVALUATE": {2, 2}}[c.fn]
	if len(c.inputs) < want[0] || len(c.inputs) > want[1] {
		switch c.fn {
		case "FORECAST":
			return "", 400, "AI.FORECAST takes one input: TABLE table_name or a query in parentheses"
		case "DETECT_ANOMALIES":
			return "", 400, "AI.DETECT_ANOMALIES takes the history data and, optionally, the target data: TABLE table_name or a query in parentheses"
		default:
			return "", 400, "AI.EVALUATE takes the history data and the actual data: TABLE table_name or a query in parentheses"
		}
	}
	dataCol, tsCol := a.str("data_col", true), a.str("timestamp_col", true)
	idNames := a.strings("id_cols")
	cw, code, msg := a.modelAndContext()
	if code != 0 {
		return "", code, msg
	}
	if a.msg != "" {
		return "", 400, a.msg
	}
	switch c.fn {
	case "FORECAST":
		return f.aiForecast(r, q, a, ctes, dataCol, tsCol, idNames, cw)
	case "DETECT_ANOMALIES":
		return f.aiDetectAnomalies(r, q, a, ctes, dataCol, tsCol, idNames, cw)
	}
	return f.aiEvaluate(r, q, a, ctes, dataCol, tsCol, idNames, cw)
}

func (f front) aiForecast(r *http.Request, q queryOptions, a *tfArgs, ctes []string, dataCol, tsCol string, idNames []string, cw int) (string, int, string) {
	if a.has("horizon") && a.has("forecast_end_timestamp") {
		return "", 400, "AI.FORECAST can't be given both horizon and forecast_end_timestamp"
	}
	horizon := a.integer("horizon", 10)
	level := a.float("confidence_level", 0.95)
	history := a.boolean("output_historical_time_series")
	end, byEnd := a.timestamp("forecast_end_timestamp")
	if a.msg != "" {
		return "", 400, a.msg
	}
	maxH := tfMaxHorizon
	if a.v3() {
		maxH = tf3MaxHorizon
	}
	if !byEnd && (horizon < 1 || horizon > int64(maxH)) {
		return "", 400, fmt.Sprintf("Invalid horizon %d of AI.FORECAST: for %s it must be from 1 to %s", horizon, a.model, map[bool]string{true: "1,024", false: "10,000"}[a.v3()])
	}
	if level < 0 || level >= 1 || math.IsNaN(level) {
		return "", 400, fmt.Sprintf("Invalid confidence_level %v of AI.FORECAST: it must be at least 0 and less than 1", level)
	}
	if code, msg := a.gate(); code != 0 {
		return "", code, msg
	}
	in, ids, code, msg := f.readTimesFMInput(r, q, "AI.FORECAST", withCTEs(ctes, a.c.inputs[0]), dataCol, tsCol, idNames)
	if code != 0 {
		return "", code, msg
	}
	var reqs []tfRequest
	var served []*tfSeries
	hs := map[*tfSeries]int{}
	freqs := map[*tfSeries]tfFrequency{}
	for _, s := range in.series {
		if s.points() < tfMinPoints {
			continue
		}
		fq := frequencyOf(s.times)
		h := int(horizon)
		if byEnd {
			last := s.times[len(s.times)-1]
			h = 0
			for h < maxH+1 && fq.at(last, h+1) <= end {
				h++
			}
			if h < 1 || h > maxH {
				lim := strconv.Itoa(maxH)
				if maxH == tfMaxHorizon {
					lim = "10,000"
				} else if maxH == tf3MaxHorizon {
					lim = "1,024"
				}
				return "", 400, fmt.Sprintf("The forecast_end_timestamp of AI.FORECAST gives a horizon of %s for a series, outside 1 to %s: "+
					"choose a timestamp after the series' last and within %s of its intervals", map[bool]string{true: "more than " + lim, false: strconv.Itoa(h)}[h > maxH], lim, lim)
			}
		}
		reqs = append(reqs, tfRequest{input: tfHistory(s.data, cw), horizon: h, context: cw})
		served, hs[s], freqs[s] = append(served, s), h, fq
	}
	fcs := map[*tfSeries]tfForecast{}
	if len(reqs) > 0 {
		out, code, msg := f.forecastOn(r, a, reqs)
		if code != 0 {
			return "", code, msg
		}
		for i, s := range served {
			fcs[s] = out[i]
		}
	}
	idDecl := tfIDDecl(ids)
	var rows []string
	for _, s := range in.series {
		idv := tfIDSQL(ids, s)
		fc, ok := fcs[s]
		if history {
			for k, t := range s.times {
				rows = append(rows, fmt.Sprintf("(%s'history', %s, %s, CAST(NULL AS FLOAT64), CAST(NULL AS FLOAT64), CAST(NULL AS FLOAT64), %s)",
					idv, sqlTS(t), sqlNaN(s.data[k]), sqlString(map[bool]string{true: "", false: tfTooShort}[ok])))
			}
		}
		if !ok {
			if !history {
				rows = append(rows, fmt.Sprintf("(%sCAST(NULL AS TIMESTAMP), CAST(NULL AS FLOAT64), %s, CAST(NULL AS FLOAT64), CAST(NULL AS FLOAT64), %s)",
					idv, sqlF(level), sqlString(tfTooShort)))
			}
			continue
		}
		last := s.times[len(s.times)-1]
		for k := 0; k < hs[s]; k++ {
			lo, hi := fc.interval(k, level)
			t := sqlTS(freqs[s].at(last, k+1))
			if history {
				rows = append(rows, fmt.Sprintf("(%s'forecast', %s, %s, %s, %s, %s, '')", idv, t, sqlF(fc.point[k]), sqlF(level), sqlF(lo), sqlF(hi)))
			} else {
				rows = append(rows, fmt.Sprintf("(%s%s, %s, %s, %s, %s, '')", idv, t, sqlF(fc.point[k]), sqlF(level), sqlF(lo), sqlF(hi)))
			}
		}
	}
	if history {
		return literalRows("STRUCT<"+idDecl+"time_series_type STRING, time_series_timestamp TIMESTAMP, time_series_data FLOAT64, "+
			"confidence_level FLOAT64, prediction_interval_lower_bound FLOAT64, prediction_interval_upper_bound FLOAT64, ai_forecast_status STRING>", rows), 0, ""
	}
	return literalRows("STRUCT<"+idDecl+"forecast_timestamp TIMESTAMP, forecast_value FLOAT64, confidence_level FLOAT64, "+
		"prediction_interval_lower_bound FLOAT64, prediction_interval_upper_bound FLOAT64, ai_forecast_status STRING>", rows), 0, ""
}

func (f front) aiDetectAnomalies(r *http.Request, q queryOptions, a *tfArgs, ctes []string, dataCol, tsCol string, idNames []string, cw int) (string, int, string) {
	lastN, byN := a.integer("target_last_n_points", 0), a.has("target_last_n_points")
	thr := a.float("anomaly_prob_threshold", 0.95)
	start, byStart := a.timestamp("target_start_timestamp")
	if a.msg != "" {
		return "", 400, a.msg
	}
	switch {
	case byN && byStart:
		return "", 400, "AI.DETECT_ANOMALIES can't be given both target_last_n_points and target_start_timestamp"
	case len(a.c.inputs) == 2 && (byN || byStart):
		return "", 400, "AI.DETECT_ANOMALIES can't be given target_last_n_points or target_start_timestamp with target data"
	case len(a.c.inputs) == 1 && !byN && !byStart:
		return "", 400, "AI.DETECT_ANOMALIES requires target data, target_last_n_points or target_start_timestamp"
	case byN && !a.v3() && (lastN < 1 || lastN > tfMaxHorizon):
		return "", 400, fmt.Sprintf("Invalid target_last_n_points %d of AI.DETECT_ANOMALIES: for TimesFM 2.5 it must be from 1 to 10,000", lastN)
	case byN && a.v3() && (lastN < 1 || lastN > tf3MaxTargetLastN):
		return "", 400, fmt.Sprintf("Invalid target_last_n_points %d of AI.DETECT_ANOMALIES: for TimesFM 3.0 it must be from 1 to 2,048", lastN)
	case thr < 0 || thr >= 1 || math.IsNaN(thr):
		return "", 400, fmt.Sprintf("Invalid anomaly_prob_threshold %v of AI.DETECT_ANOMALIES: it must be at least 0 and less than 1", thr)
	}
	if code, msg := a.gate(); code != 0 {
		return "", code, msg
	}
	hist, ids, code, msg := f.readTimesFMInput(r, q, "AI.DETECT_ANOMALIES", withCTEs(ctes, a.c.inputs[0]), dataCol, tsCol, idNames)
	if code != 0 {
		return "", code, msg
	}
	type pair struct{ hist, target *tfSeries }
	var pairs []pair
	if len(a.c.inputs) == 2 {
		target, tids, code, msg := f.readTimesFMInput(r, q, "AI.DETECT_ANOMALIES", withCTEs(ctes, a.c.inputs[1]), dataCol, tsCol, idNames)
		if code != 0 {
			return "", code, msg
		}
		for k := range tids {
			if tids[k].typ != ids[k].typ {
				return "", 400, "AI.DETECT_ANOMALIES: the target data's id column " + tids[k].name + " must have the history data's type, " + ids[k].typ
			}
		}
		for _, t := range target.series {
			h := hist.byKey[t.key]
			if h == nil {
				h = &tfSeries{key: t.key, id: t.id}
			}
			pairs = append(pairs, pair{h, t})
		}
	} else {
		for _, s := range hist.series {
			cut := len(s.times)
			if byN {
				cut = max(0, len(s.times)-int(lastN))
			} else {
				cut = sort.Search(len(s.times), func(i int) bool { return s.times[i] >= start })
			}
			if cut == len(s.times) {
				continue
			}
			pairs = append(pairs, pair{&tfSeries{key: s.key, id: s.id, times: s.times[:cut], data: s.data[:cut]},
				&tfSeries{key: s.key, id: s.id, times: s.times[cut:], data: s.data[cut:]}})
		}
	}
	// Each series' scored points (its latest 1,024) and their steps.
	var reqs []tfRequest
	var served []int
	steps := make([][]int, len(pairs))
	for i, p := range pairs {
		if n := len(p.target.times); n > tfMaxEvaluated {
			p.target = &tfSeries{key: p.target.key, id: p.target.id, times: p.target.times[n-tfMaxEvaluated:], data: p.target.data[n-tfMaxEvaluated:]}
			pairs[i] = p
		}
		if p.hist.points() < tfMinPoints {
			continue
		}
		fq, last := frequencyOf(p.hist.times), p.hist.times[len(p.hist.times)-1]
		h := 0
		steps[i] = make([]int, len(p.target.times))
		for k, t := range p.target.times {
			st := fq.stepOf(last, t)
			if t <= last || st < 1 || st > tfMaxHorizon {
				st = 0
			}
			steps[i][k] = st
			h = max(h, st)
		}
		if h == 0 {
			continue
		}
		reqs = append(reqs, tfRequest{input: tfHistory(p.hist.data, cw), horizon: h, context: cw})
		served = append(served, i)
	}
	fcs := map[int]tfForecast{}
	if len(reqs) > 0 {
		out, code, msg := f.forecastOn(r, a, reqs)
		if code != 0 {
			return "", code, msg
		}
		for j, i := range served {
			fcs[i] = out[j]
		}
	}
	var rows []string
	for i, p := range pairs {
		idv := tfIDSQL(ids, p.target)
		fc, ok := fcs[i]
		status := ""
		if p.hist.points() < tfMinPoints {
			status = tfTooShort
		}
		for k, t := range p.target.times {
			y := p.target.data[k]
			cols := "CAST(NULL AS BOOL), CAST(NULL AS FLOAT64), CAST(NULL AS FLOAT64), CAST(NULL AS FLOAT64)"
			if ok && steps[i][k] > 0 {
				st := steps[i][k] - 1
				lo, hi := fc.interval(st, thr)
				prob := "CAST(NULL AS FLOAT64)"
				anom := "CAST(NULL AS BOOL)"
				if !math.IsNaN(y) {
					sd := fc.spread(st, y)
					pr := 1.0
					if dev := math.Abs(y - fc.deciles[4][st]); sd > 0 {
						pr = math.Erf(dev / (sd * math.Sqrt2))
					} else if dev == 0 {
						pr = 0
					}
					prob, anom = sqlF(pr), strconv.FormatBool(pr > thr)
				}
				cols = fmt.Sprintf("%s, %s, %s, %s", anom, sqlF(lo), sqlF(hi), prob)
			}
			rows = append(rows, fmt.Sprintf("(%s%s, %s, %s, %s)", idv, sqlTS(t), sqlNaN(y), cols, sqlString(status)))
		}
	}
	return literalRows("STRUCT<"+tfIDDecl(ids)+"time_series_timestamp TIMESTAMP, time_series_data FLOAT64, is_anomaly BOOL, "+
		"lower_bound FLOAT64, upper_bound FLOAT64, anomaly_probability FLOAT64, ai_detect_anomalies_status STRING>", rows), 0, ""
}

func (f front) aiEvaluate(r *http.Request, q queryOptions, a *tfArgs, ctes []string, dataCol, tsCol string, idNames []string, cw int) (string, int, string) {
	horizon := a.integer("horizon", 1024)
	if a.msg != "" {
		return "", 400, a.msg
	}
	if horizon < 1 || horizon > tfMaxHorizon {
		return "", 400, fmt.Sprintf("Invalid horizon %d of AI.EVALUATE: it must be from 1 to 10,000", horizon)
	}
	if code, msg := a.gate(); code != 0 {
		return "", code, msg
	}
	hist, ids, code, msg := f.readTimesFMInput(r, q, "AI.EVALUATE", withCTEs(ctes, a.c.inputs[0]), dataCol, tsCol, idNames)
	if code != 0 {
		return "", code, msg
	}
	actual, aids, code, msg := f.readTimesFMInput(r, q, "AI.EVALUATE", withCTEs(ctes, a.c.inputs[1]), dataCol, tsCol, idNames)
	if code != 0 {
		return "", code, msg
	}
	for k := range aids {
		if aids[k].typ != ids[k].typ {
			return "", 400, "AI.EVALUATE: the actual data's id column " + aids[k].name + " must have the history data's type, " + ids[k].typ
		}
	}
	type pair struct {
		hist *tfSeries
		ys   []float64 // the actual values evaluated, in time order
	}
	var pairs []pair
	var reqs []tfRequest
	var served []int
	for _, s := range actual.series {
		h := hist.byKey[s.key]
		if h == nil {
			h = &tfSeries{key: s.key, id: s.id}
		}
		var ys []float64
		for _, v := range s.data {
			if len(ys) == int(horizon) {
				break
			}
			ys = append(ys, v)
		}
		pairs = append(pairs, pair{h, ys})
		if h.points() >= tfMinPoints && len(ys) > 0 {
			reqs = append(reqs, tfRequest{input: tfHistory(h.data, cw), horizon: len(ys), context: cw})
			served = append(served, len(pairs)-1)
		}
	}
	fcs := map[int]tfForecast{}
	if len(reqs) > 0 {
		out, code, msg := f.forecastOn(r, a, reqs)
		if code != 0 {
			return "", code, msg
		}
		for j, i := range served {
			fcs[i] = out[j]
		}
	}
	var rows []string
	for i, p := range pairs {
		idv := tfIDSQL(ids, &tfSeries{id: p.hist.id})
		fc, ok := fcs[i]
		if !ok {
			rows = append(rows, fmt.Sprintf("(%sCAST(NULL AS FLOAT64), CAST(NULL AS FLOAT64), CAST(NULL AS FLOAT64), CAST(NULL AS FLOAT64), "+
				"CAST(NULL AS FLOAT64), CAST(NULL AS FLOAT64), %s)", idv, sqlString(tfTooShort)))
			continue
		}
		var naive float64
		nn := 0
		prev := math.NaN()
		for _, v := range p.hist.data {
			if !math.IsNaN(v) && !math.IsNaN(prev) {
				naive += math.Abs(v - prev)
				nn++
			}
			if !math.IsNaN(v) {
				prev = v
			}
		}
		if nn > 0 {
			naive /= float64(nn)
		}
		var ae, se, ape, sape float64
		n, nape := 0, 0
		for k, y := range p.ys {
			if math.IsNaN(y) {
				continue
			}
			pv := fc.point[k]
			e := math.Abs(y - pv)
			ae, se, n = ae+e, se+e*e, n+1
			if y != 0 {
				ape, nape = ape+100*e/math.Abs(y), nape+1
			}
			if d := math.Abs(y) + math.Abs(pv); d > 0 {
				sape += 200 * e / d
			}
		}
		if n == 0 {
			rows = append(rows, fmt.Sprintf("(%sCAST(NULL AS FLOAT64), CAST(NULL AS FLOAT64), CAST(NULL AS FLOAT64), CAST(NULL AS FLOAT64), "+
				"CAST(NULL AS FLOAT64), CAST(NULL AS FLOAT64), '')", idv))
			continue
		}
		fn := float64(n)
		mape, mase := "CAST(NULL AS FLOAT64)", "CAST(NULL AS FLOAT64)"
		if nape > 0 {
			mape = sqlF(ape / float64(nape))
		}
		if naive > 0 {
			mase = sqlF(ae / fn / naive)
		}
		rows = append(rows, fmt.Sprintf("(%s%s, %s, %s, %s, %s, %s, '')", idv, sqlF(ae/fn), sqlF(se/fn), sqlF(math.Sqrt(se/fn)), mape, sqlF(sape/fn), mase))
	}
	return literalRows("STRUCT<"+tfIDDecl(ids)+"mean_absolute_error FLOAT64, mean_squared_error FLOAT64, root_mean_squared_error FLOAT64, "+
		"mean_absolute_percentage_error FLOAT64, symmetric_mean_absolute_percentage_error FLOAT64, mean_absolute_scaled_error FLOAT64, "+
		"ai_evaluate_status STRING>", rows), 0, ""
}
