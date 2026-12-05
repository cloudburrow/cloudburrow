package spannerfront

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

const statsDB = "projects/p/instances/i/databases/d"

// fill records a few executions, reads and transactions at at.
func fill(st *sysStats, at time.Time) {
	for i := 0; i < 3; i++ {
		st.recordQuery(queryExec{db: statsDB, text: "SELECT K FROM T", stmts: 1, at: at, latency: 4 * time.Millisecond,
			cpu: 2 * time.Millisecond, rows: 4, bytes: 64, scanned: 4, scannedKnown: i == 0})
	}
	st.recordQuery(queryExec{db: statsDB, text: "SELECT K FROM T", stmts: 1, at: at, latency: time.Millisecond, failed: true, timedOut: true})
	st.recordQuery(queryExec{db: statsDB, text: "SELECT V FROM T", tag: "app=one", stmts: 1, at: at, latency: time.Millisecond, cpu: time.Millisecond})
	st.recordQuery(queryExec{db: statsDB, text: "UPDATE T SET V = 'x' WHERE TRUE", pdml: true, stmts: 1, at: at, latency: time.Millisecond, cpu: time.Millisecond, written: 4})
	st.recordQuery(queryExec{db: statsDB, text: "UPDATE T SET V = 'y' WHERE TRUE", pdml: true, stmts: 1, at: at, failed: true})
	st.recordRead(readExec{db: statsDB, cols: []string{"T.K", "T.V"}, at: at, cpu: time.Millisecond, rows: 2, bytes: 40})
	st.recordTxn(txnAttempt{db: statsDB, tag: "txn", at: at, readCols: []string{"T.K"}, writeCols: []string{"T.V"}, committed: true,
		total: 10 * time.Millisecond, commit: 3 * time.Millisecond, bytes: 20, ops: map[string]*tableOps{"T": {Count: 1, Bytes: 20}}})
	st.recordTxn(txnAttempt{db: statsDB, tag: "txn", at: at, readCols: []string{"T.K"}, aborted: true, committed: true, total: 5 * time.Millisecond})
}

// TestStatsIntervals: an execution counts in the minute, 10 minutes and
// hour that hold it, each readable once it has ended ("at 11:59:30 AM,
// the most recent intervals available to SQL queries are: 1 minute:
// 11:58:00–11:58:59 AM; 10 minute: 11:40:00–11:49:59 AM; 1 hour: 10:00:00–
// 10:59:59 AM"), and kept for 6 hours, 4 days and 30 days.
func TestStatsIntervals(t *testing.T) {
	st := newSysStats()
	at := time.Date(2026, 12, 2, 11, 58, 30, 0, time.UTC)
	fill(st, at)
	want := map[int]time.Time{
		0: time.Date(2026, 12, 2, 11, 59, 0, 0, time.UTC),
		1: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC),
		2: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC),
	}
	for g, end := range want {
		if got := st.readable(statsDB, g, end.Add(-time.Second)); len(got) != 0 {
			t.Errorf("%s: readable before its end: %v", statsGrains[g].suffix, got)
		}
		if got := st.readable(statsDB, g, end); len(got) != 1 || got[0] != end.Unix() {
			t.Errorf("%s: readable at its end = %v, want [%d]", statsGrains[g].suffix, got, end.Unix())
		}
		if got := st.readable(statsDB, g, end.Add(statsGrains[g].keep-time.Second)); len(got) != 1 {
			t.Errorf("%s: gone before its retention", statsGrains[g].suffix)
		}
		if got := st.readable(statsDB, g, end.Add(statsGrains[g].keep)); len(got) != 0 {
			t.Errorf("%s: kept past its retention", statsGrains[g].suffix)
		}
	}
	if statsGrains[0].keep != 6*time.Hour || statsGrains[1].keep != 4*24*time.Hour || statsGrains[2].keep != 30*24*time.Hour {
		t.Errorf("retention %v", statsGrains)
	}
}

// TestStatsQueryRows: the TOP rows' fingerprints (the request tag's when
// there is one), counts, averages and PDML's, and the TOTAL row.
func TestStatsQueryRows(t *testing.T) {
	st := newSysStats()
	at := time.Date(2026, 12, 2, 11, 58, 30, 0, time.UTC)
	fill(st, at)
	now := at.Add(time.Minute)
	top := statsTables["query_stats_top_minute"].rows(st, statsDB, now)
	byText := map[string]map[string]any{}
	for _, r := range top {
		m := map[string]any{}
		for i, c := range queryTopCols {
			m[c.name] = r[i]
		}
		byText[m["TEXT"].(string)] = m
	}
	sel := byText["SELECT K FROM T"]
	if sel == nil {
		t.Fatalf("no row for the query: %v", byText)
	}
	if sel["TEXT_FINGERPRINT"] != fingerprint("SELECT K FROM T") || sel["EXECUTION_COUNT"] != int64(4) ||
		sel["ALL_FAILED_EXECUTION_COUNT"] != int64(1) || sel["TIMED_OUT_EXECUTION_COUNT"] != int64(1) || sel["QUERY_TYPE"] != "QUERY" {
		t.Errorf("the query's row: %v", sel)
	}
	// failed executions count in AVG_LATENCY_SECONDS; rows scanned are
	// averaged over the executions that measured them
	if v := sel["AVG_LATENCY_SECONDS"].(float64); v < 0.00324 || v > 0.00326 {
		t.Errorf("AVG_LATENCY_SECONDS = %v, want 0.00325", v)
	}
	if v := sel["AVG_ROWS_SCANNED"]; v != 4.0 {
		t.Errorf("AVG_ROWS_SCANNED = %v, want 4", v)
	}
	tagged := byText["SELECT V FROM T"]
	if tagged == nil || tagged["TEXT_FINGERPRINT"] != fingerprint("app=one") || tagged["REQUEST_TAG"] != "app=one" {
		t.Errorf("the tagged query's row: %v", tagged)
	}
	if tagged["AVG_ROWS_SCANNED"] != nil {
		t.Errorf("AVG_ROWS_SCANNED unmeasured = %v, want NULL", tagged["AVG_ROWS_SCANNED"])
	}
	// "Failed PDML queries are not tracked in the stats tables."
	pdml := byText["UPDATE T SET V = 'x' WHERE TRUE"]
	if pdml == nil || pdml["QUERY_TYPE"] != "PARTITIONED_QUERY" || pdml["EXECUTION_COUNT"] != int64(1) {
		t.Errorf("the PDML row: %v", pdml)
	}
	if byText["UPDATE T SET V = 'y' WHERE TRUE"] != nil {
		t.Error("a failed PDML statement is in the statistics")
	}
	total := statsTables["query_stats_total_minute"].rows(st, statsDB, now)
	if len(total) != 1 {
		t.Fatalf("%d TOTAL rows, want 1", len(total))
	}
	for i, c := range queryTotalCols {
		if c.name == "EXECUTION_COUNT" && total[0][i] != int64(6) {
			t.Errorf("TOTAL EXECUTION_COUNT = %v, want 6", total[0][i])
		}
	}
}

// TestStatsTopN: an interval's TOP table holds the statsTopN queries with
// the most CPU time, the TOTAL row all of them.
func TestStatsTopN(t *testing.T) {
	st := newSysStats()
	at := time.Date(2026, 12, 2, 11, 58, 30, 0, time.UTC)
	for i := 0; i < statsTopN+20; i++ {
		st.recordQuery(queryExec{db: statsDB, text: "SELECT " + strings.Repeat("1+", i) + "1", stmts: 1, at: at,
			latency: time.Duration(i+1) * time.Millisecond, cpu: time.Duration(i+1) * time.Millisecond})
	}
	top := statsTables["query_stats_top_minute"].rows(st, statsDB, at.Add(time.Minute))
	if len(top) != statsTopN {
		t.Fatalf("%d TOP rows, want %d", len(top), statsTopN)
	}
	for _, r := range top {
		for i, c := range queryTopCols {
			if c.name == "AVG_CPU_SECONDS" && r[i].(float64) < 0.020 {
				t.Errorf("a query with %v s of CPU is in the TOP rows", r[i])
			}
		}
	}
}

// TestStatsReadAndTxnRows: a read's columns and a transaction's attempts,
// commits and aborts.
func TestStatsReadAndTxnRows(t *testing.T) {
	st := newSysStats()
	at := time.Date(2026, 12, 2, 11, 58, 30, 0, time.UTC)
	fill(st, at)
	now := at.Add(time.Minute)
	reads := statsTables["read_stats_top_minute"].rows(st, statsDB, now)
	if len(reads) != 1 {
		t.Fatalf("%d read rows, want 1", len(reads))
	}
	for i, c := range readTopCols {
		switch c.name {
		case "READ_COLUMNS":
			if got := strings.Join(reads[0][i].([]string), ","); got != "T.K,T.V" {
				t.Errorf("READ_COLUMNS = %s", got)
			}
		case "EXECUTION_COUNT":
			if reads[0][i] != int64(1) {
				t.Errorf("EXECUTION_COUNT = %v", reads[0][i])
			}
		}
	}
	txns := statsTables["txn_stats_top_minute"].rows(st, statsDB, now)
	if len(txns) != 1 {
		t.Fatalf("%d transaction rows, want 1 (both attempts share a fingerprint)", len(txns))
	}
	got := map[string]any{}
	for i, c := range txnTopCols {
		got[c.name] = txns[0][i]
	}
	if got["COMMIT_ATTEMPT_COUNT"] != int64(2) || got["COMMIT_ABORT_COUNT"] != int64(1) || got["TRANSACTION_TAG"] != "txn" {
		t.Errorf("the transaction's row: %v", got)
	}
	if lock := statsTables["lock_stats_top_minute"].rows(st, statsDB, now); len(lock) != 0 {
		t.Errorf("lock rows %v; the emulator never waits on a lock", lock)
	}
}

// TestStatsSurviveRestart: the copy written holds the rows read back.
func TestStatsSurviveRestart(t *testing.T) {
	st := newSysStats()
	at := time.Date(2026, 12, 2, 11, 58, 30, 0, time.UTC)
	if st.toSave(at) != nil {
		t.Error("an empty front writes its statistics")
	}
	fill(st, at)
	st.addSample(statsDB, fingerprint("SELECT K FROM T"), &planSample{At: at, Latency: 0.004, Plan: []byte{1, 2}})
	if st.toSave(at.Add(statsSaveEvery)) == nil {
		t.Fatal("changed statistics are not written")
	}
	b, err := st.encode()
	if err != nil {
		t.Fatal(err)
	}
	back := newSysStats()
	if err := back.decode(b); err != nil {
		t.Fatal(err)
	}
	now := at.Add(time.Minute)
	for name, tbl := range statsTables {
		a, _ := json.Marshal(tbl.rows(st, statsDB, now))
		z, _ := json.Marshal(tbl.rows(back, statsDB, now))
		if string(a) != string(z) {
			t.Errorf("%s after the restart:\n%s\nwant\n%s", name, z, a)
		}
	}
	if p := back.samplePlan(statsDB, fingerprint("SELECT K FROM T"), strconv.FormatInt(at.UnixNano(), 10)); p == nil {
		t.Errorf("the plan sample is gone: %+v", back.report(statsDB, now).Samples)
	}
	back.drop("projects/p/instances/i")
	if len(back.report(statsDB, now).Top["MINUTE"]) != 0 {
		t.Error("a dropped instance's statistics are kept")
	}
}

// TestDistributionCalls: the calls found, with nested arguments.
func TestDistributionCalls(t *testing.T) {
	nested := "SELECT SPANNER_SYS.DISTRIBUTION_PERCENTILE(SPANNER_SYS.DISTRIBUTION_AGG(LATENCY_DISTRIBUTION[OFFSET(0)]), 99.0) AS p FROM X"
	calls := findDistCalls(nested, false)
	if len(calls) != 1 || calls[0].fn != "distribution_percentile" || len(calls[0].args) != 2 ||
		calls[0].args[0] != "SPANNER_SYS.DISTRIBUTION_AGG(LATENCY_DISTRIBUTION[OFFSET(0)])" || calls[0].args[1] != "99.0" {
		t.Fatalf("calls = %+v", calls)
	}
	// round 2: the percentile of an aggregate in one SELECT: the query
	// aggregates inside an outer SELECT that takes the percentile
	w, err := wrapAggPercentile("SELECT T.fp, SPANNER_SYS.DISTRIBUTION_PERCENTILE(SPANNER_SYS.DISTRIBUTION_AGG(T.LATENCY_DISTRIBUTION_JSON_STRING), 50) p50, "+
		"n AS cnt FROM X AS T WHERE a > 1 GROUP BY T.fp, n ORDER BY p50 DESC LIMIT 3", false, 0)
	if want := "SELECT _cb_q._cb_c0 AS fp, SPANNER_SYS.DISTRIBUTION_PERCENTILE(_cb_q._cb_d0_json_string, 50) AS p50, _cb_q._cb_c1 AS cnt FROM (SELECT T.fp AS _cb_c0, " +
		"SPANNER_SYS.DISTRIBUTION_AGG(T.LATENCY_DISTRIBUTION_JSON_STRING) AS _cb_d0_json_string, n AS _cb_c1 FROM X AS T WHERE a > 1 GROUP BY T.fp, n) AS _cb_q ORDER BY p50 DESC LIMIT 3"; err != nil || w != want {
		t.Errorf("wrapped = %v\n%s\nwant\n%s", err, w, want)
	}
	if out, ok, err := distributionFunctions(nested, false); err != nil || !ok || strings.Contains(strings.ToUpper(out), "SPANNER_SYS.") || !strings.Contains(out, ") AS _cb_q") {
		t.Errorf("the percentile of an aggregate in place = %v %v %.300s", ok, err, out)
	}
	if out, ok, err := distributionFunctions(strings.ReplaceAll(nested, "LATENCY_DISTRIBUTION[OFFSET(0)]", "latency_distribution_json_string"), true); err != nil || !ok ||
		strings.Contains(strings.ToUpper(out), "SPANNER_SYS.") {
		t.Errorf("PostgreSQL's percentile of an aggregate = %v %v %.300s", ok, err, out)
	}
	// round 3: the nested forms
	const pa = "SPANNER_SYS.DISTRIBUTION_PERCENTILE(SPANNER_SYS.DISTRIBUTION_AGG(d), 50)"
	const pq = "SPANNER_SYS.DISTRIBUTION_PERCENTILE(_cb_q._cb_d0, 50)"
	for in, want := range map[string]string{
		// an expression around the aggregate moves inside
		"SELECT SPANNER_SYS.DISTRIBUTION_PERCENTILE(IF(k > 0, SPANNER_SYS.DISTRIBUTION_AGG(d), NULL), 50) AS p FROM X GROUP BY k": "SELECT " + pq + " AS p FROM (SELECT IF(k > 0, SPANNER_SYS.DISTRIBUTION_AGG(d), NULL) AS _cb_d0 FROM X GROUP BY k) AS _cb_q",
		// one around the percentile stays outside
		"SELECT ROUND(" + pa + " * 1000, 2) AS ms FROM X": "SELECT ROUND(" + pq + " * 1000, 2) AS ms FROM (SELECT SPANNER_SYS.DISTRIBUTION_AGG(d) AS _cb_d0 FROM X) AS _cb_q",
		// an unnamed column has no name outside
		"SELECT a + 1, COUNT(*), " + pa + " FROM X GROUP BY a": "SELECT IF(TRUE, _cb_q._cb_c0, NULL), IF(TRUE, _cb_q._cb_c1, NULL), " + pq + " FROM (SELECT a + 1 AS _cb_c0, COUNT(*) AS _cb_c1, SPANNER_SYS.DISTRIBUTION_AGG(d) AS _cb_d0 FROM X GROUP BY a) AS _cb_q",
		// DISTINCT is the outer SELECT's
		"SELECT DISTINCT k, " + pa + " AS p FROM X GROUP BY k": "SELECT DISTINCT _cb_q._cb_c0 AS k, " + pq + " AS p FROM (SELECT k AS _cb_c0, SPANNER_SYS.DISTRIBUTION_AGG(d) AS _cb_d0 FROM X GROUP BY k) AS _cb_q",
		// WITH: the main query
		"WITH w AS (SELECT 1 AS one) SELECT " + pa + " AS p FROM X": "WITH w AS (SELECT 1 AS one) SELECT " + pq + " AS p FROM (SELECT SPANNER_SYS.DISTRIBUTION_AGG(d) AS _cb_d0 FROM X) AS _cb_q",
		// a common table expression's own
		"WITH w AS (SELECT " + pa + " AS p FROM X) SELECT p FROM w": "WITH w AS (SELECT " + pq + " AS p FROM (SELECT SPANNER_SYS.DISTRIBUTION_AGG(d) AS _cb_d0 FROM X) AS _cb_q) SELECT p FROM w",
		// UNION: the branch, without the whole query's ORDER BY
		"SELECT 'a' AS s, " + pa + " AS p FROM X UNION ALL SELECT 'b', 1.0 FROM Y ORDER BY p": "SELECT _cb_q._cb_c0 AS s, " + pq + " AS p FROM (SELECT 'a' AS _cb_c0, SPANNER_SYS.DISTRIBUTION_AGG(d) AS _cb_d0 FROM X) AS _cb_q UNION ALL SELECT 'b', 1.0 FROM Y ORDER BY p",
		"SELECT 'b' AS s, 1.0 AS p FROM Y UNION ALL SELECT 'a', " + pa + " FROM X ORDER BY p": "SELECT 'b' AS s, 1.0 AS p FROM Y UNION ALL SELECT IF(TRUE, _cb_q._cb_c0, NULL), " + pq + " FROM (SELECT 'a' AS _cb_c0, SPANNER_SYS.DISTRIBUTION_AGG(d) AS _cb_d0 FROM X) AS _cb_q ORDER BY p",
	} {
		toks, _ := lexSQL(in, false)
		pos := 0
		for _, t := range toks {
			if t.kind == tkIdent && strings.EqualFold(t.text, "DISTRIBUTION_PERCENTILE") {
				pos = t.start - len("SPANNER_SYS.")
				break
			}
		}
		if got, err := wrapAggPercentileAt(in, false, pos); err != nil || got != want {
			t.Errorf("%s\n= %v\n%s\nwant\n%s", in, err, got, want)
		}
		if out, ok, err := distributionFunctions(in, false); err != nil || !ok || strings.Contains(strings.ToUpper(out), "SPANNER_SYS.") {
			t.Errorf("%s rewritten = %v %v %.200s", in, ok, err, out)
		}
	}
	// PostgreSQL names a function call after the function
	if got, err := wrapAggPercentile("SELECT count(*), "+pa+" FROM x", true, 0); err != nil || !strings.HasPrefix(got, `SELECT _cb_q._cb_c0 AS "count", `) {
		t.Errorf("PostgreSQL's count(*) = %v %s", err, got)
	}
	for _, bad := range []string{
		"SELECT *, " + pa + " FROM X",
		"SELECT " + pa + " / COUNT(*) FROM X",
		"SELECT " + pa + " + a FROM X GROUP BY a",
		"SELECT AS STRUCT " + pa + " AS p FROM X",
		"SELECT k FROM X GROUP BY k HAVING " + pa + " > 1",
	} {
		if _, _, err := distributionFunctions(bad, false); status.Code(err) != codes.Unimplemented {
			t.Errorf("%s = %v, want UNIMPLEMENTED", bad, err)
		}
	}
	if _, _, err := distributionFunctions("SELECT a + 1, "+pa+" FROM x GROUP BY a", true); status.Code(err) != codes.Unimplemented {
		t.Errorf("PostgreSQL's unnamed expression = %v, want UNIMPLEMENTED", err)
	}
	sql := "SELECT SPANNER_SYS.DISTRIBUTION_PERCENTILE(d, 99.0) AS p, f(1, 2) FROM (SELECT SPANNER_SYS.DISTRIBUTION_AGG(LATENCY_DISTRIBUTION[OFFSET(0)]) AS d FROM X)"
	out, ok, err := distributionFunctions(sql, false)
	if err != nil || !ok || strings.Contains(strings.ToUpper(out), "SPANNER_SYS.") || !strings.Contains(out, ", f(1, 2) FROM (SELECT ") {
		t.Errorf("rewritten = %v %v %s", ok, err, out)
	}
	if _, _, err := distributionFunctions("SELECT SPANNER_SYS.DISTRIBUTION_PERCENTILE(x) FROM X", true); err == nil {
		t.Error("a call with one argument is accepted")
	}
	if !jsonArg("LATENCY_DISTRIBUTION_JSON_STRING") || jsonArg("LATENCY_DISTRIBUTION[OFFSET(0)]") {
		t.Error("jsonArg")
	}
	// the SQL, to run on the emulator by hand:
	// SYSSTATS_SQL_DIR=dir go test -run TestDistributionCalls
	if dir := os.Getenv("SYSSTATS_SQL_DIR"); dir != "" {
		st := newSysStats()
		at := time.Now().UTC().Add(-time.Minute)
		fill(st, at)
		for _, pg := range []bool{false, true} {
			for name, tbl := range statsTables {
				q := statsRowsSQL(tbl, tbl.rows(st, statsDB, time.Now()), pg)
				suffix := ".gsql"
				if pg {
					suffix = ".pg"
				}
				_ = os.WriteFile(filepath.Join(dir, name+suffix), []byte(q), 0o644)
			}
		}
	}
}

// TestValueBytes: the data sizes Google documents, with 8 bytes each.
func TestValueBytes(t *testing.T) {
	typ := func(c spannerpb.TypeCode) *spannerpb.Type { return &spannerpb.Type{Code: c} }
	for _, c := range []struct {
		v    *structpb.Value
		t    *spannerpb.Type
		want int64
	}{
		{structpb.NewBoolValue(true), typ(spannerpb.TypeCode_BOOL), 9},
		{structpb.NewStringValue("12"), typ(spannerpb.TypeCode_INT64), 16},
		{structpb.NewNumberValue(1.5), typ(spannerpb.TypeCode_FLOAT64), 16},
		{structpb.NewStringValue("2026-12-02"), typ(spannerpb.TypeCode_DATE), 12},
		{structpb.NewStringValue("2026-12-02T00:00:00Z"), typ(spannerpb.TypeCode_TIMESTAMP), 20},
		{structpb.NewStringValue("héllo"), typ(spannerpb.TypeCode_STRING), 14},
		{structpb.NewStringValue("AAEC"), typ(spannerpb.TypeCode_BYTES), 11},
		{structpb.NewStringValue("0"), typ(spannerpb.TypeCode_NUMERIC), 9},
		{structpb.NewNullValue(), typ(spannerpb.TypeCode_STRING), 8},
		{structpb.NewListValue(&structpb.ListValue{Values: []*structpb.Value{structpb.NewStringValue("1"), structpb.NewStringValue("2")}}),
			&spannerpb.Type{Code: spannerpb.TypeCode_ARRAY, ArrayElementType: typ(spannerpb.TypeCode_INT64)}, 24},
	} {
		if got := valueBytes(c.v, c.t); got != c.want {
			t.Errorf("valueBytes(%v %v) = %d, want %d", c.v, c.t.GetCode(), got, c.want)
		}
	}
}

// TestDMLEffects: a DML statement's table and the columns it writes.
func TestDMLEffects(t *testing.T) {
	for sql, want := range map[string]string{
		"INSERT INTO Singers (SingerId, Name) VALUES (1, 'a')":    "Singers:SingerId,Name:false",
		"INSERT OR UPDATE Singers (SingerId) VALUES (1)":          "Singers:SingerId:false",
		"UPDATE Singers SET Name = 'b', Age = Age + 1 WHERE TRUE": "Singers:Name,Age:false",
		"DELETE FROM Singers WHERE TRUE":                          "Singers::true",
		"@{PDML_MAX_PARALLELISM=2} DELETE Singers WHERE TRUE":     "Singers::true",
	} {
		table, cols, del := dmlEffects(sql, false)
		got := table + ":" + strings.Join(cols, ",") + ":" + map[bool]string{true: "true", false: "false"}[del]
		if got != want {
			t.Errorf("dmlEffects(%s) = %s, want %s", sql, got, want)
		}
	}
}

// TestStreamCount: a stream's rows and bytes, chunked values counted once.
func TestStreamCount(t *testing.T) {
	md := &spannerpb.ResultSetMetadata{RowType: &spannerpb.StructType{Fields: []*spannerpb.StructType_Field{
		{Name: "K", Type: &spannerpb.Type{Code: spannerpb.TypeCode_INT64}},
		{Name: "V", Type: &spannerpb.Type{Code: spannerpb.TypeCode_STRING}},
	}}}
	c := &streamCount{}
	c.add(&spannerpb.PartialResultSet{Metadata: md, Values: []*structpb.Value{structpb.NewStringValue("1"), structpb.NewStringValue("ab")}, ChunkedValue: true})
	c.add(&spannerpb.PartialResultSet{Values: []*structpb.Value{structpb.NewStringValue("cd"), structpb.NewStringValue("2"), structpb.NewStringValue("x")}})
	if c.rows() != 2 || c.bytes != 16+12+16+9 {
		t.Errorf("rows %d bytes %d, want 2 and %d", c.rows(), c.bytes, 16+12+16+9)
	}
}
