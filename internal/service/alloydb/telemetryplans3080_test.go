package alloydb

import (
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
)

// serverSettings are the settings a server started with args has, as
// PostgreSQL takes its command line: the last -c of a name wins.
func serverSettings(args []string) map[string]string {
	out := map[string]string{}
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-c" {
			if k, v, ok := strings.Cut(args[i+1], "="); ok {
				out[k] = v
			}
		}
	}
	return out
}

// TestServerLogsEveryPlanFromItsStart3080 (#3080): an AlloyDB server's
// command line, as the instance's pod runs it (the extensions image's
// preloads, then TelemetryArgs), has alloydb_insights_explain log every
// top-level execution's plan from its first statement. Main run
// 49971900372 read "perquery/row_count: SELECT 15, INSERT 0": the
// collector turned plans on with ALTER SYSTEM and a reload at its second
// tick, a second or two after the instance was READY, and a client's first
// INSERT ran before its backend took the reload while its SELECTs just
// after did, so the INSERT's execution had no plan and no rows. The
// user's auto_explain flags stay theirs.
func TestServerLogsEveryPlanFromItsStart3080(t *testing.T) {
	for _, version := range []string{"POSTGRES_14", "POSTGRES_16", "POSTGRES_17"} {
		flags := []components.SQLInstanceFlag{{Name: "alloydb.enable_auto_explain", Value: "on"}}
		b := components.WithAlloyDBExtensions(components.Backend{Args: []string{"postgres", "-c", "auto_explain.log_min_duration=250",
			"-c", "auto_explain.sample_rate=0.5", "-c", insightsExplain + ".sample_rate=0.1"}}, "ext:local", version, flags)
		args := TelemetryArgs(b.Args)
		set := serverSettings(args)
		if !strings.Contains(set["shared_preload_libraries"], insightsExplain) {
			t.Fatalf("%s: %s is not preloaded: %v", version, insightsExplain, args)
		}
		for k, want := range map[string]string{
			insightsExplain + ".log_min_duration": "0", insightsExplain + ".sample_rate": "1",
			insightsExplain + ".log_analyze": "on", insightsExplain + ".log_buffers": "on", insightsExplain + ".log_format": "json",
			insightsExplain + ".log_nested_statements": "off", "log_min_duration_statement": "0", "compute_query_id": "on",
			// The user's auto_explain, by the instance's flags.
			"auto_explain.log_min_duration": "250", "auto_explain.sample_rate": "0.5",
		} {
			if set[k] != want {
				t.Errorf("%s: the server's %s = %q, want %q (args %v)", version, k, set[k], want, args)
			}
		}
	}
	// Without the extensions image, auto_explain's own settings are the
	// collector's ALTER SYSTEM's, not the command line's.
	set := serverSettings(TelemetryArgs([]string{"postgres"}))
	for _, k := range []string{"auto_explain.log_min_duration", "auto_explain.sample_rate", insightsExplain + ".sample_rate"} {
		if v, ok := set[k]; ok {
			t.Errorf("without %s, the command line sets %s = %s", insightsExplain, k, v)
		}
	}
}

// TestFirstInsertHasItsRows3080 (#3080): the first statements a server
// runs, an INSERT and then SELECTs, each have their plan's rows when the
// server logs plans from its start: the INSERT's ten written rows are its
// perquery rows beside the SELECTs' five each.
func TestFirstInsertHasItsRows3080(t *testing.T) {
	st := testState(defaultInsights())
	st.explain = insightsExplain
	insert := "INSERT INTO e2e_items SELECT n, 'item-' || n FROM generate_series($1::int, $1::int + 9) AS n"
	sel := "SELECT name FROM e2e_items WHERE id <= $1"
	recs := [][]string{
		logRecord("10.0.0.7", "s1", `duration: 0.300 ms  insights plan:
{"Query Text": "`+insert+`", "Plan": {"Node Type": "ModifyTable", "Operation": "Insert", "Actual Rows": 0, "Actual Loops": 1,
 "Shared Hit Blocks": 12, "Plans": [{"Node Type": "Function Scan", "Parent Relationship": "Outer", "Actual Rows": 10, "Actual Loops": 1}]}}`, 21),
		logRecord("10.0.0.7", "s1", "duration: 0.400 ms  execute <unnamed>: "+insert, 21),
	}
	for i := 0; i < 3; i++ {
		recs = append(recs,
			logRecord("10.0.0.7", "s1", `duration: 0.100 ms  insights plan:
{"Query Text": "`+sel+`", "Plan": {"Node Type": "Index Scan", "Actual Rows": 5, "Actual Loops": 1, "Shared Hit Blocks": 2}}`, 22),
			logRecord("10.0.0.7", "s1", "duration: 0.200 ms  execute <unnamed>: "+sel, 22))
	}
	for _, r := range recs {
		st.observeRecord(r, "alloydbadmin")
	}
	ins := st.exQ[latKey{db: "shop", user: "app", client: "10.0.0.7", query: 21}]
	q := st.exQ[latKey{db: "shop", user: "app", client: "10.0.0.7", query: 22}]
	if ins == nil || ins.Calls != 1 || ins.Rows != 10 || q == nil || q.Calls != 3 || q.Rows != 15 {
		t.Fatalf("the INSERT's figures %+v, the SELECT's %+v", ins, q)
	}
}

// TestBackgroundWorkersLeftOut3080 (#3080): a background worker's
// statement (no connection_from, no user), whose plan the server logs
// from its start, is not a query of Query insights': no execution, no
// plan sample, and its duration and plan lines are not postgres.log's.
func TestBackgroundWorkersLeftOut3080(t *testing.T) {
	st := testState(defaultInsights())
	st.explain = insightsExplain
	q := "SELECT EXISTS (SELECT $1 FROM pg_extension WHERE extname = $2) AND to_regproc($3) IS NOT NULL"
	plan := logRecord("", "", `duration: 0.050 ms  insights plan:
{"Query Text": "`+q+`", "Plan": {"Node Type": "Result", "Actual Rows": 1, "Actual Loops": 1, "Shared Hit Blocks": 4}}`, 31)
	dur := logRecord("", "", "duration: 0.060 ms  statement: "+q, 31)
	for _, r := range [][]string{plan, dur} {
		r[csvFrom], r[csvUser], r[csvDatabase], r[csvBackend] = "", "", "", "scann index maintenance"
		if _, shipped := st.observeRecord(r, "alloydbadmin"); shipped {
			t.Errorf("the worker's line was shipped: %q", r[csvMessage])
		}
	}
	if len(st.exA) != 0 || len(st.exQ) != 0 || len(st.agg) != 0 || len(st.plans) != 0 {
		t.Fatalf("the worker's statement was recorded: %v %v %v, plans %d", st.exA, st.exQ, st.agg, len(st.plans))
	}
}

// TestReadingsWaitForTheQueriesTexts3080 (#3080): from a log read's
// start until the queries it saw have their texts, the readings give the
// executions as they were before it, so a sample never has a new query's
// per-tag and aggregate rows without its per-query ones; once the texts
// are read (the read itself, or a later tick's), it has all of them,
// named; and a text that never comes holds them no longer than
// namedWait. A local run read "perquery/row_count: SELECT 0, INSERT 0"
// beside the tagged SELECT's per-tag rows, the per-query rows there ten
// seconds later.
func TestReadingsWaitForTheQueriesTexts3080(t *testing.T) {
	st := testState(defaultInsights())
	st.explain = insightsExplain
	s := &Server{tel: map[string]*telemetryState{st.instance.Name: st}}
	tagged := "/*application='e2e-shop',route='%2Fitems'*/ SELECT name FROM e2e_items WHERE id <= $1"
	run := func(queryID int64) {
		st.mu.Lock()
		defer st.mu.Unlock()
		st.observeRecord(logRecord("10.0.0.7", "s1", `duration: 0.100 ms  insights plan:
{"Query Text": "`+tagged+`", "Plan": {"Node Type": "Index Scan", "Actual Rows": 5, "Actual Loops": 1}}`, queryID), "alloydbadmin")
		st.observeRecord(logRecord("10.0.0.7", "s1", "duration: 0.200 ms  execute <unnamed>: "+tagged, queryID), "alloydbadmin")
	}
	name := func(id int64) {
		st.mu.Lock()
		defer st.mu.Unlock()
		st.queries[id] = "SELECT name FROM e2e_items WHERE id <= $1"
	}
	rows := func(tel Telemetry) (tag, query int64) {
		for _, e := range tel.PerTagExec {
			tag += e.Rows
		}
		for _, e := range tel.PerQueryExec {
			if tel.Queries[e.QueryID] == "" {
				t.Errorf("per-query figures of query %d with no text: %+v", e.QueryID, e)
			}
			query += e.Rows
		}
		return tag, query
	}
	check := func(when string, tag, query int64) {
		t.Helper()
		if gt, gq := rows(s.TelemetryOf(st.instance.Name)); gt != tag || gq != query {
			t.Fatalf("%s: per tag %d, per query %d, want %d and %d", when, gt, gq, tag, query)
		}
	}
	t0 := time.Date(2026, 12, 17, 7, 2, 45, 0, time.UTC)
	// A first read, its query named by the read itself.
	st.beginNamedRead(t0)
	run(41)
	check("during the first read", 0, 0)
	name(41)
	st.endNamedRead(t0.Add(time.Second))
	check("after the first read", 5, 5)
	// A second read whose new query's text is not there yet: held, and
	// still held after a later tick that does not find it either.
	st.beginNamedRead(t0.Add(5 * time.Second))
	run(41)
	run(42)
	st.endNamedRead(t0.Add(6 * time.Second))
	check("after the second read, query 42 not named", 5, 5)
	st.endNamedRead(t0.Add(7 * time.Second))
	check("a tick later, query 42 not named", 5, 5)
	// A third read meanwhile keeps the figures of before the second.
	st.beginNamedRead(t0.Add(8 * time.Second))
	run(41)
	st.endNamedRead(t0.Add(8 * time.Second))
	check("after the third read", 5, 5)
	name(42)
	st.endNamedRead(t0.Add(9 * time.Second))
	check("once query 42 is named", 20, 20)
	// A text that never comes: held namedWait at most.
	st.beginNamedRead(t0.Add(20 * time.Second))
	run(43)
	st.endNamedRead(t0.Add(20*time.Second + namedWait - time.Millisecond))
	check("query 43 not named, within namedWait", 20, 20)
	st.endNamedRead(t0.Add(20*time.Second + namedWait))
	if tag, _ := rows(Telemetry{PerTagExec: s.TelemetryOf(st.instance.Name).PerTagExec}); tag != 25 {
		t.Fatalf("after namedWait: per tag %d, want 25", tag)
	}
}
