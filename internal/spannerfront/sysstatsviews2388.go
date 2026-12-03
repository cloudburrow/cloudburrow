package spannerfront

// The statistics tables as a query reads them (#2388): the front answers
// each SPANNER_SYS statistics table a query names with a subquery of its
// rows, as optimizerViews answers SUPPORTED_OPTIMIZER_VERSIONS, so the
// engine runs the rest of the query (its filters, joins, aggregates and
// order) on them. GoogleSQL's rows are an UNNEST of an ARRAY of STRUCTs in
// the table's column types, its distributions ARRAYs of one STRUCT;
// PostgreSQL's a UNION ALL of rows in its types, without the ARRAY<STRUCT>
// columns, which Google says PostgreSQL-dialect databases do not have (the
// _JSON_STRING columns carry them).

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// colKind is a statistics column's type.
type colKind int

const (
	kTS colKind = iota
	kStr
	kBool
	kInt
	kFloat
	kInts
	kStrs
	kDist
	kOps
	kLocks
	kBytes
)

// distFields are a distribution STRUCT's fields.
const distFields = "`COUNT` INT64, `MEAN` FLOAT64, `SUM_OF_SQUARED_DEVIATION` FLOAT64, `NUM_FINITE_BUCKETS` INT64, `GROWTH_FACTOR` FLOAT64, `SCALE` FLOAT64, `BUCKET_COUNTS` ARRAY<INT64>"

var googleSQLTypes = map[colKind]string{
	kTS: "TIMESTAMP", kStr: "STRING", kBool: "BOOL", kInt: "INT64", kFloat: "FLOAT64", kInts: "ARRAY<INT64>", kStrs: "ARRAY<STRING>",
	kDist:  "ARRAY<STRUCT<" + distFields + ">>",
	kOps:   "ARRAY<STRUCT<`TABLE` STRING, `INSERT_OR_UPDATE_COUNT` INT64, `INSERT_OR_UPDATE_BYTES` INT64>>",
	kLocks: "ARRAY<STRUCT<`column` STRING, `lock_mode` STRING, `transaction_tag` STRING>>",
	kBytes: "BYTES",
}

var pgTypes = map[colKind]string{
	kTS: "timestamptz", kStr: "character varying", kBool: "boolean", kInt: "bigint", kFloat: "double precision",
	kInts: "bigint[]", kStrs: "character varying[]", kBytes: "bytea",
}

type statsCol struct {
	name string
	kind colKind
}

// statsTable is one SPANNER_SYS table: its columns, and its rows for an
// interval.
type statsTable struct {
	family string // QUERY, READ, TXN, LOCK
	top    bool
	grain  int
	cols   []statsCol
}

func cols(spec string) []statsCol {
	kinds := map[string]colKind{"ts": kTS, "s": kStr, "b": kBool, "i": kInt, "f": kFloat, "is": kInts, "ss": kStrs, "d": kDist, "o": kOps, "l": kLocks, "y": kBytes}
	var out []statsCol
	for _, f := range strings.Fields(spec) {
		name, kind, _ := strings.Cut(f, ":")
		out = append(out, statsCol{name, kinds[kind]})
	}
	return out
}

// The columns, in Google's order (the introspection pages' table schemas,
// re-read 2026-12-02).
var (
	queryTopCols = cols(`INTERVAL_END:ts REQUEST_TAG:s QUERY_TYPE:s TEXT:s TEXT_TRUNCATED:b TEXT_FINGERPRINT:i EXECUTION_COUNT:i
		AVG_LATENCY_SECONDS:f AVG_ROWS:f AVG_BYTES:f AVG_ROWS_SCANNED:f AVG_CPU_SECONDS:f ALL_FAILED_EXECUTION_COUNT:i
		ALL_FAILED_AVG_LATENCY_SECONDS:f CANCELLED_OR_DISCONNECTED_EXECUTION_COUNT:i TIMED_OUT_EXECUTION_COUNT:i AVG_BYTES_WRITTEN:f
		AVG_ROWS_WRITTEN:f STATEMENT_COUNT:i RUN_IN_RW_TRANSACTION_EXECUTION_COUNT:i LATENCY_DISTRIBUTION:d AVG_MEMORY_PEAK_USAGE_BYTES:f
		AVG_MEMORY_USAGE_PERCENTAGE:f AVG_QUERY_PLAN_CREATION_TIME_SECS:f AVG_FILESYSTEM_DELAY_SECS:f AVG_REMOTE_SERVER_CALLS:f
		AVG_ROWS_SPOOLED:f AVG_DISK_IO_COST:f LATENCY_DISTRIBUTION_JSON_STRING:s AVG_COLUMNAR_READ_SHARE:f QUERY_OPTIMIZER_VERSIONS:is
		STATISTICS_PACKAGE_NAMES:ss CPU_SECONDS_DISTRIBUTION:d CPU_SECONDS_DISTRIBUTION_JSON_STRING:s ROW_SCANNED_DISTRIBUTION:d
		ROW_SCANNED_DISTRIBUTION_JSON_STRING:s`)
	queryTotalCols = cols(`INTERVAL_END:ts EXECUTION_COUNT:i AVG_LATENCY_SECONDS:f AVG_ROWS:f AVG_BYTES:f AVG_ROWS_SCANNED:f
		AVG_CPU_SECONDS:f ALL_FAILED_EXECUTION_COUNT:i ALL_FAILED_AVG_LATENCY_SECONDS:f CANCELLED_OR_DISCONNECTED_EXECUTION_COUNT:i
		TIMED_OUT_EXECUTION_COUNT:i AVG_BYTES_WRITTEN:f AVG_ROWS_WRITTEN:f RUN_IN_RW_TRANSACTION_EXECUTION_COUNT:i LATENCY_DISTRIBUTION:d
		LATENCY_DISTRIBUTION_JSON_STRING:s AVG_COLUMNAR_READ_SHARE:f CPU_SECONDS_DISTRIBUTION:d CPU_SECONDS_DISTRIBUTION_JSON_STRING:s
		ROW_SCANNED_DISTRIBUTION:d ROW_SCANNED_DISTRIBUTION_JSON_STRING:s`)
	readTopCols = cols(`INTERVAL_END:ts REQUEST_TAG:s READ_TYPE:s READ_COLUMNS:ss FPRINT:i EXECUTION_COUNT:i AVG_ROWS:f AVG_BYTES:f
		AVG_CPU_SECONDS:f AVG_LOCKING_DELAY_SECONDS:f AVG_CLIENT_WAIT_SECONDS:f AVG_LEADER_REFRESH_DELAY_SECONDS:f
		RUN_IN_RW_TRANSACTION_EXECUTION_COUNT:i AVG_DISK_IO_COST:f`)
	readTotalCols = cols(`INTERVAL_END:ts EXECUTION_COUNT:i AVG_ROWS:f AVG_BYTES:f AVG_CPU_SECONDS:f AVG_LOCKING_DELAY_SECONDS:f
		AVG_CLIENT_WAIT_SECONDS:f AVG_LEADER_REFRESH_DELAY_SECONDS:f RUN_IN_RW_TRANSACTION_EXECUTION_COUNT:i`)
	// Round 3 (docs re-read 2026-12-02): the TOP tables count
	// SERIALIZABLE_PESSIMISTIC, SERIALIZABLE_OPTIMISTIC and
	// REPEATABLE_READ_OPTIMISTIC attempts, the TOTAL tables
	// SERIALIZABLE_PESSIMISTIC and REPEATABLE_READ_OPTIMISTIC only; no table
	// has a REPEATABLE_READ_PESSIMISTIC column.
	txnCounts   = `ATTEMPT_COUNT:i COMMIT_ATTEMPT_COUNT:i COMMIT_ABORT_COUNT:i COMMIT_RETRY_COUNT:i COMMIT_FAILED_PRECONDITION_COUNT:i `
	txnAverages = ` AVG_PARTICIPANTS:f AVG_TOTAL_LATENCY_SECONDS:f AVG_COMMIT_LATENCY_SECONDS:f AVG_BYTES:f
		TOTAL_LATENCY_DISTRIBUTION:d OPERATIONS_BY_TABLE:o TOTAL_LATENCY_DISTRIBUTION_JSON_STRING:s OPERATIONS_BY_TABLE_JSON_STRING:s
		COMMIT_LATENCY_DISTRIBUTION:d COMMIT_LATENCY_DISTRIBUTION_JSON_STRING:s PARTICIPANTS_DISTRIBUTION:d PARTICIPANTS_DISTRIBUTION_JSON_STRING:s`
	txnTopCols = cols(`INTERVAL_END:ts TRANSACTION_TAG:s FPRINT:i READ_COLUMNS:ss WRITE_CONSTRUCTIVE_COLUMNS:ss WRITE_DELETE_TABLES:ss ` + txnCounts +
		`SERIALIZABLE_PESSIMISTIC_TXN_COUNT:i SERIALIZABLE_OPTIMISTIC_TXN_COUNT:i REPEATABLE_READ_OPTIMISTIC_TXN_COUNT:i` + txnAverages)
	txnTotalCols = cols(`INTERVAL_END:ts ` + txnCounts + `SERIALIZABLE_PESSIMISTIC_TXN_COUNT:i REPEATABLE_READ_OPTIMISTIC_TXN_COUNT:i` + txnAverages)
	lockTopCols  = cols(`INTERVAL_END:ts ROW_RANGE_START_KEY:y LOCK_WAIT_SECONDS:f SAMPLE_LOCK_REQUESTS:l SAMPLE_LOCK_REQUESTS_JSON_STRING:s
		LOCK_WAIT_DISTRIBUTION:d LOCK_WAIT_DISTRIBUTION_JSON_STRING:s`)
	lockTotalCols = cols(`INTERVAL_END:ts TOTAL_LOCK_WAIT_SECONDS:f LOCK_WAIT_DISTRIBUTION:d LOCK_WAIT_DISTRIBUTION_JSON_STRING:s`)
)

// statsTables are the tables by lower-case name: query_stats_top_minute
// and the rest.
var statsTables = func() map[string]*statsTable {
	out := map[string]*statsTable{}
	for g, gr := range statsGrains {
		for _, f := range []struct {
			family, prefix string
			top, total     []statsCol
		}{
			{"QUERY", "query_stats", queryTopCols, queryTotalCols},
			{"READ", "read_stats", readTopCols, readTotalCols},
			{"TXN", "txn_stats", txnTopCols, txnTotalCols},
			{"LOCK", "lock_stats", lockTopCols, lockTotalCols},
		} {
			suffix := strings.ToLower(gr.suffix)
			out[f.prefix+"_top_"+suffix] = &statsTable{family: f.family, top: true, grain: g, cols: f.top}
			out[f.prefix+"_total_"+suffix] = &statsTable{family: f.family, grain: g, cols: f.total}
		}
	}
	return out
}()

// mentionsStats says whether sql may name a statistics table or function,
// before it is lexed.
func mentionsStats(sql string) bool {
	l := strings.ToLower(sql)
	return strings.Contains(l, "_stats_") || strings.Contains(l, "distribution_percentile") || strings.Contains(l, "distribution_agg")
}

func avg(sum float64, n int64) any {
	if n == 0 {
		return nil
	}
	return sum / float64(n)
}

// rows is t's rows for database at now, each in t.cols' order.
func (t *statsTable) rows(st *sysStats, database string, now time.Time) [][]any {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out [][]any
	for _, end := range st.readable(database, t.grain, now) {
		iv := st.dbs[database].Grains[t.grain][end]
		at := time.Unix(end, 0).UTC()
		switch {
		case t.family == "QUERY" && t.top:
			for _, q := range topQueries(iv) {
				out = append(out, queryRow(at, q, true))
			}
		case t.family == "QUERY" && iv.QTotal != nil:
			out = append(out, queryRow(at, iv.QTotal, false))
		case t.family == "READ" && t.top:
			for _, r := range topReads(iv) {
				out = append(out, readRow(at, r, true))
			}
		case t.family == "READ" && iv.RTotal != nil:
			out = append(out, readRow(at, iv.RTotal, false))
		case t.family == "TXN" && t.top:
			for _, x := range topTxns(iv) {
				out = append(out, txnRow(at, x, true))
			}
		case t.family == "TXN" && iv.TTotal != nil:
			out = append(out, txnRow(at, iv.TTotal, false))
		case t.family == "LOCK" && t.top:
			for _, l := range topLocks(iv) {
				out = append(out, lockRow(at, l, true))
			}
		case t.family == "LOCK" && iv.LTotal != nil:
			out = append(out, lockRow(at, iv.LTotal, false))
		}
	}
	return out
}

func queryRow(at time.Time, q *queryAcc, top bool) []any {
	n := q.Exec
	// a query writes no bytes; a DML statement's are the patched
	// emulator's count (round 3), NULL when it reported none
	var bytesWritten any = 0.0
	if q.dml() {
		bytesWritten = nil
		if q.BytesWrittenN > 0 {
			bytesWritten = avg(q.BytesWritten, q.BytesWrittenN)
		}
	}
	common := func() []any {
		return []any{n, avg(q.Latency, n), avg(q.Rows, n), avg(q.Bytes, n), avg(q.Scanned, q.ScannedN), avg(q.CPU, n),
			q.Failed, avg(q.FailedLatency, q.Failed), q.Cancelled, q.TimedOut, bytesWritten, avg(q.RowsWritten, n)}
	}
	if !top {
		row := append([]any{at}, common()...)
		return append(row, q.RW, q.LatDist, distJSON(q.LatDist), 0.0, q.CPUDist, distJSON(q.CPUDist), q.ScanDist, distJSON(q.ScanDist))
	}
	var tag any = q.Tag
	if q.Tag == "" {
		tag = nil
	}
	versions, packages := q.Versions, q.Packages
	if versions == nil {
		versions = []int64{}
	}
	if packages == nil {
		packages = []string{}
	}
	row := append([]any{at, tag, q.Type, q.Text, q.Truncated, q.FP}, common()...)
	return append(row, q.Stmts, q.RW, q.LatDist,
		// memory is not measured (the engine's allocations are not
		// visible to the front); plan creation is the sampled
		// executions' plans' build time; the engine reads no file
		// system (it holds every table in memory), its single split
		// makes no remote call, it spools no row to disk, and no data is
		// on HDD storage
		nil, nil, avg(q.PlanTime, q.PlanN), 0.0, 0.0, 0.0, 0.0,
		distJSON(q.LatDist), 0.0, versions, packages, q.CPUDist, distJSON(q.CPUDist), q.ScanDist, distJSON(q.ScanDist))
}

// dml says whether the executions wrote rows: a DML statement's.
func (q *queryAcc) dml() bool { return q.RowsWritten > 0 || isDML(q.Text) }

func readRow(at time.Time, r *readAcc, top bool) []any {
	n := r.Exec
	// the locking delay is the time the read waited for another
	// transaction's locks (sysstatslocks2388.go); the engine has one
	// replica (no leader to refresh)
	stats := []any{n, avg(r.Rows, n), avg(r.Bytes, n), avg(r.CPU, n), avg(r.LockWait, n), avg(r.ClientWait, n), 0.0, r.RW}
	if !top {
		return append([]any{at}, stats...)
	}
	var tag any = r.Tag
	if r.Tag == "" {
		tag = nil
	}
	cs := r.Cols
	if cs == nil {
		cs = []string{}
	}
	return append(append([]any{at, tag, r.Type, cs, r.FP}, stats...), 0.0)
}

type opsEntry struct {
	Table string `json:"TABLE"`
	Count int64  `json:"INSERT_OR_UPDATE_COUNT"`
	Bytes int64  `json:"INSERT_OR_UPDATE_BYTES"`
}

func txnRow(at time.Time, x *txnAcc, top bool) []any {
	var ops []opsEntry
	for table, o := range x.Ops {
		ops = append(ops, opsEntry{table, o.Count, o.Bytes})
	}
	sort.Slice(ops, func(i, j int) bool { return ops[i].Table < ops[j].Table })
	opsJSON, _ := json.Marshal(ops)
	if ops == nil {
		opsJSON = []byte("[]")
	}
	counts := []any{x.Attempts, x.Commits, x.Aborts, x.Retries, x.FailedPre}
	averages := []any{avg(x.Participants, x.Commits), avg(x.TotalLatency, x.Commits), avg(x.CommitLat, x.Commits), avg(x.Bytes, x.Commits),
		x.TotalDist, ops, distJSON(x.TotalDist), string(opsJSON), x.CommitDist, distJSON(x.CommitDist), x.PartDist, distJSON(x.PartDist)}
	if !top {
		row := append(append([]any{at}, counts...), x.SerPess, x.RROpt)
		return append(row, averages...)
	}
	stats := append(append(counts, x.SerPess, x.SerOpt, x.RROpt), averages...)
	var tag any = x.Tag
	if x.Tag == "" {
		tag = nil
	}
	orEmpty := func(s []string) []string {
		if s == nil {
			return []string{}
		}
		return s
	}
	return append([]any{at, tag, x.FP, orEmpty(x.ReadCols), orEmpty(x.WriteCols), orEmpty(x.DelTables)}, stats...)
}

// statsGSQLString is s as a GoogleSQL string literal.
func statsGSQLString(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for _, r := range s {
		switch {
		case r == '\'' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

// statsPGString is s as a PostgreSQL string literal.
func statsPGString(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func floatText(f float64) string {
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// literal is v, of kind k, as a GoogleSQL literal.
func literal(v any, k colKind) string {
	if v == nil {
		return "NULL"
	}
	switch x := v.(type) {
	case time.Time:
		return "TIMESTAMP " + statsGSQLString(x.UTC().Format(time.RFC3339Nano))
	case string:
		if k == kBytes {
			return "B" + statsGSQLString(x)
		}
		return statsGSQLString(x)
	case []byte:
		return "B" + statsGSQLString(string(x))
	case []lockEntry:
		parts := make([]string, len(x))
		for i, e := range x {
			var tag any
			if e.Tag != nil {
				tag = *e.Tag
			}
			parts[i] = "(" + statsGSQLString(e.Column) + ", " + statsGSQLString(e.Mode) + ", " + literal(tag, kStr) + ")"
		}
		return googleSQLTypes[kLocks] + "[" + strings.Join(parts, ", ") + "]"
	case bool:
		return strings.ToUpper(strconv.FormatBool(x))
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return "NULL"
		}
		return "CAST(" + statsGSQLString(floatText(x)) + " AS FLOAT64)"
	case []int64:
		parts := make([]string, len(x))
		for i, n := range x {
			parts[i] = strconv.FormatInt(n, 10)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case []string:
		parts := make([]string, len(x))
		for i, s := range x {
			parts[i] = statsGSQLString(s)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case *expDist:
		// typed: the engine does not coerce an anonymous STRUCT in an
		// ARRAY to the column's
		return fmt.Sprintf("%s[STRUCT<%s>(%d, %s, %s, %d, %s, %s, %s)]", googleSQLTypes[kDist], distFields, x.Count, literal(x.Mean, kFloat), literal(x.SSD, kFloat), distBuckets,
			literal(distGrowth, kFloat), literal(x.Scale, kFloat), literal(x.Buckets, kInts))
	case []opsEntry:
		parts := make([]string, len(x))
		for i, o := range x {
			parts[i] = fmt.Sprintf("(%s, %d, %d)", statsGSQLString(o.Table), o.Count, o.Bytes)
		}
		return googleSQLTypes[kOps] + "[" + strings.Join(parts, ", ") + "]"
	}
	return "NULL"
}

// pgLiteral is v, of kind k, as a PostgreSQL value of the column's type.
func pgLiteral(v any, k colKind) string {
	typ := pgTypes[k]
	if v == nil {
		return "CAST(NULL AS " + typ + ")"
	}
	switch x := v.(type) {
	case time.Time:
		return "CAST(" + statsPGString(x.UTC().Format(time.RFC3339Nano)) + " AS timestamptz)"
	case string:
		return "CAST(" + statsPGString(x) + " AS " + typ + ")"
	case []byte:
		// bytea's escape format: a backslash written \\
		return "CAST(" + statsPGString(strings.ReplaceAll(string(x), `\`, `\\`)) + " AS bytea)"
	case bool:
		return strconv.FormatBool(x)
	case int64:
		return "CAST(" + strconv.FormatInt(x, 10) + " AS bigint)"
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return "CAST(NULL AS double precision)"
		}
		return "CAST(" + statsPGString(floatText(x)) + " AS double precision)"
	case []int64:
		parts := make([]string, len(x))
		for i, n := range x {
			parts[i] = strconv.FormatInt(n, 10)
		}
		return "CAST(ARRAY[" + strings.Join(parts, ", ") + "] AS bigint[])"
	case []string:
		parts := make([]string, len(x))
		for i, s := range x {
			parts[i] = statsPGString(s)
		}
		return "CAST(ARRAY[" + strings.Join(parts, ", ") + "] AS character varying[])"
	}
	return "CAST(NULL AS " + typ + ")"
}

// colName is a column's name in the dialect: PostgreSQL's are lower case.
func colName(c statsCol, pg bool) string {
	if pg {
		return strings.ToLower(c.name)
	}
	return c.name
}

// statsRowsSQL is the subquery of t's rows.
func statsRowsSQL(t *statsTable, rows [][]any, pg bool) string {
	if !pg {
		var fields []string
		for _, c := range t.cols {
			fields = append(fields, "`"+c.name+"` "+googleSQLTypes[c.kind])
		}
		var vals []string
		for _, r := range rows {
			parts := make([]string, len(r))
			for i, v := range r {
				parts[i] = literal(v, t.cols[i].kind)
			}
			vals = append(vals, "("+strings.Join(parts, ", ")+")")
		}
		return "SELECT * FROM UNNEST(ARRAY<STRUCT<" + strings.Join(fields, ", ") + ">>[" + strings.Join(vals, ", ") + "])"
	}
	row := func(r []any) string {
		var parts []string
		for i, c := range t.cols {
			if c.kind == kDist || c.kind == kOps || c.kind == kLocks {
				continue
			}
			var v any
			if r != nil {
				v = r[i]
			}
			parts = append(parts, pgLiteral(v, c.kind)+" AS "+colName(c, true))
		}
		return "SELECT " + strings.Join(parts, ", ")
	}
	if len(rows) == 0 {
		return row(nil) + " FROM (SELECT 1) AS _cb_one WHERE false"
	}
	var out []string
	for _, r := range rows {
		out = append(out, row(r))
	}
	return strings.Join(out, " UNION ALL ")
}

// statsViews is sql with each statistics table it names answered with its
// rows, and the SPANNER_SYS distribution functions with their
// expressions; ok is false when it names none.
func (s *Instances) statsViews(ctx context.Context, sql, database string) (string, bool, error) {
	if !mentionsStats(sql) {
		return sql, false, nil
	}
	pg := s.isPGDatabase(ctx, database)
	toks, err := lexSQL(sql, pg)
	if err != nil {
		return sql, false, nil
	}
	name := func(t token) string {
		if t.kind == tkIdent || t.kind == tkQIdent {
			return strings.ToLower(t.text)
		}
		return ""
	}
	now := s.now()
	var b strings.Builder
	last, changed := 0, false
	for i := 0; i+2 < len(toks); i++ {
		if !(toks[i+1].kind == tkPunct && toks[i+1].text == ".") || name(toks[i]) != "spanner_sys" {
			continue
		}
		view := name(toks[i+2])
		t := statsTables[view]
		if t == nil {
			continue
		}
		if i > 0 && toks[i-1].kind == tkPunct && toks[i-1].text == "." {
			continue
		}
		if i+3 < len(toks) && toks[i+3].kind == tkPunct && (toks[i+3].text == "." || toks[i+3].text == "(") {
			continue
		}
		next := toks[i+3]
		aliased := next.kind == tkQIdent || (next.kind == tkIdent && !aliasEnds[strings.ToUpper(next.text)])
		b.WriteString(sql[last:toks[i].start])
		b.WriteString("(" + statsRowsSQL(t, t.rows(s.stats, database, now), pg) + ")")
		if !aliased {
			b.WriteString(" AS " + view)
		}
		last = toks[i+2].end
		i += 2
		changed = true
	}
	if changed {
		b.WriteString(sql[last:])
		sql = b.String()
	}
	out, fchanged, err := distributionFunctions(sql, pg)
	if err != nil {
		return "", false, err
	}
	return out, changed || fchanged, nil
}
