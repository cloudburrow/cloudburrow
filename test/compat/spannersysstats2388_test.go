//go:build compat

package compat

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	spannerdriver "github.com/googleapis/go-sql-spanner"
	"google.golang.org/api/iterator"

	"github.com/cloudburrow/cloudburrow/internal/localclient"
)

// statsRow is a statistics row's columns by (upper-case) name, each as
// genericString gives it.
type statsRow map[string]string

// statsQuery runs sql and returns its rows and column names.
func statsQuery(ctx context.Context, c *spanner.Client, sql string) ([]statsRow, []string, error) {
	it := c.Single().Query(ctx, spanner.Statement{SQL: sql})
	defer it.Stop()
	var rows []statsRow
	var names []string
	for {
		r, err := it.Next()
		if err == iterator.Done {
			if names == nil && it.Metadata != nil {
				for _, f := range it.Metadata.GetRowType().GetFields() {
					names = append(names, f.GetName())
				}
			}
			return rows, names, nil
		}
		if err != nil {
			return nil, nil, err
		}
		names = r.ColumnNames()
		row := statsRow{}
		for i, n := range names {
			var v spanner.GenericColumnValue
			if err := r.Column(i, &v); err != nil {
				return nil, nil, err
			}
			row[strings.ToUpper(n)] = genericString(v)
		}
		rows = append(rows, row)
	}
}

// waitForIntervalEnd waits until the minute holding now has ended, and a
// second more, so that its statistics are readable ("at 11:59:30 AM, the
// most recent intervals available to SQL queries are: 1 minute: 11:58:00–
// 11:58:59 AM").
func waitForIntervalEnd(t *testing.T) {
	t.Helper()
	end := time.Now().UTC().Truncate(time.Minute).Add(time.Minute + time.Second)
	t.Logf("waiting %s for the minute's statistics", time.Until(end).Round(time.Second))
	time.Sleep(time.Until(end))
}

// TestSpannerQueryStatistics2388 (#2388) drives the official Go client,
// in both dialects, through the statistics tables Google documents (Query
// statistics, Read statistics, Transaction statistics, Lock statistics,
// all re-read 2026-12-02): queries, a tagged query, a failing query, a
// read and a tagged read-write transaction run, the minute ends, and then
//   - SPANNER_SYS.QUERY_STATS_TOP_MINUTE has a row for each query with its
//     text, request tag, QUERY_TYPE, execution and failure counts, and
//     the latency, CPU, rows, bytes and rows scanned measured, under a
//     fingerprint shared by its executions; QUERY_STATS_TOTAL_MINUTE
//     counts them all;
//   - READ_STATS_TOP_MINUTE has the read's columns, TXN_STATS_TOP_MINUTE
//     the transaction's tag, commit attempts and written columns;
//   - the 10-minute and hour tables answer with Google's columns;
//   - (round 2) a read-write transaction that waits for an older one's lock
//     on Singers(2) (the patched emulator's wound-wait) is a
//     LOCK_STATS_TOP_MINUTE row of that key with its wait and its sampled
//     requests, counted in LOCK_STATS_TOTAL_MINUTE, and its read's
//     AVG_LOCKING_DELAY_SECONDS is positive;
//   - SPANNER_SYS.DISTRIBUTION_PERCENTILE of a distribution (GoogleSQL's
//     STRUCT and JSON string, PostgreSQL's JSON string) and Google's
//     DISTRIBUTION_AGG example give a positive latency, and so does the
//     percentile of an aggregate in one SELECT (round 2);
//   - AVG_QUERY_PLAN_CREATION_TIME_SECS is measured (round 2);
//   - (round 3) row locks: a read-write transaction that updates Singers(4)
//     does not wait for one that holds Singers(3); a DML statement's
//     AVG_BYTES_WRITTEN is the bytes it wrote, and its transaction's
//     AVG_BYTES counts them; TXN_STATS_TOTAL_MINUTE has Google's columns
//     (no REPEATABLE_READ_PESSIMISTIC_TXN_COUNT); the percentile of an
//     aggregate inside an expression, with unnamed columns, DISTINCT, WITH
//     and UNION ALL;
//   - the query's plan was sampled (the console's Query insights reads it);
//   - the database/sql driver reads the same tables.
//
// covers: google.spanner.v1.Spanner/ExecuteStreamingSql, google.spanner.v1.Spanner/Read, google.spanner.v1.Spanner/Commit
func TestSpannerQueryStatistics2388(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvSpanner)
	rest := h.Endpoint(EnvSpannerREST)
	t.Setenv("SPANNER_EMULATOR_HOST", addr)
	// the harness's minute is not enough: the test waits up to a minute
	// for the interval to end
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	type fixture struct {
		pg      bool
		client  *spanner.Client
		q, tq   string // the queries
		name    func(string) string
		started time.Time
	}
	var fs []*fixture
	for _, pg := range []bool{false, true} {
		dbID := "stats2388g"
		if pg {
			dbID = "stats2388p"
		}
		f := &fixture{pg: pg, client: plansDB(t, ctx, addr, h.Project(), dbID, pg), name: func(s string) string { return s }}
		if pg {
			f.name = strings.ToLower
		}
		f.q = f.name("SELECT FirstName, LastName FROM Singers WHERE SingerId > 2")
		f.tq = f.name("SELECT AlbumTitle FROM Albums WHERE SingerId = 1")
		fs = append(fs, f)
	}
	// the workload, for both dialects, then one wait
	for _, f := range fs {
		f.started = time.Now().UTC()
		for i := 0; i < 3; i++ {
			if _, _, err := statsQuery(ctx, f.client, f.q); err != nil {
				t.Fatalf("query: %v", err)
			}
		}
		it := f.client.Single().QueryWithOptions(ctx, spanner.Statement{SQL: f.tq}, spanner.QueryOptions{RequestTag: "app=cb,action=albums"})
		if err := it.Do(func(*spanner.Row) error { return nil }); err != nil {
			t.Fatalf("tagged query: %v", err)
		}
		if _, _, err := statsQuery(ctx, f.client, f.name("SELECT Nope FROM Singers")); err == nil {
			t.Fatal("a query of a missing column succeeded")
		}
		ri := f.client.Single().Read(ctx, f.name("Singers"), spanner.AllKeys(), []string{f.name("SingerId"), f.name("FirstName")})
		if err := ri.Do(func(*spanner.Row) error { return nil }); err != nil {
			t.Fatalf("read: %v", err)
		}
		_, err := f.client.ReadWriteTransactionWithOptions(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
			if _, err := tx.Update(ctx, spanner.Statement{SQL: f.name("UPDATE Singers SET LastName = 'Stats' WHERE SingerId = 1")}); err != nil {
				return err
			}
			return tx.BufferWrite([]*spanner.Mutation{spanner.InsertOrUpdate(f.name("Singers"),
				[]string{f.name("SingerId"), f.name("FirstName")}, []any{int64(99), "Ninety"})})
		}, spanner.TransactionOptions{TransactionTag: "cb-txn-2388"})
		if err != nil {
			t.Fatalf("read-write transaction: %v", err)
		}
		lockConflict(t, ctx, f.client, f.name)
		noConflict(t, ctx, f.client, f.name)
	}
	waitForIntervalEnd(t)

	for _, f := range fs {
		dialect := "GoogleSQL"
		if f.pg {
			dialect = "PostgreSQL"
		}
		t.Run(dialect, func(t *testing.T) {
			c := f.client
			mustRows := func(sql string) ([]statsRow, []string) {
				t.Helper()
				rows, names, err := statsQuery(ctx, c, sql)
				if err != nil {
					t.Fatalf("%s: %v", sql, err)
				}
				return rows, names
			}
			// a row per query and minute; the executions may span two
			rows, names := mustRows("SELECT * FROM SPANNER_SYS.QUERY_STATS_TOP_MINUTE")
			for _, want := range []string{"INTERVAL_END", "REQUEST_TAG", "QUERY_TYPE", "TEXT", "TEXT_TRUNCATED", "TEXT_FINGERPRINT",
				"EXECUTION_COUNT", "AVG_LATENCY_SECONDS", "AVG_ROWS", "AVG_BYTES", "AVG_ROWS_SCANNED", "AVG_CPU_SECONDS",
				"ALL_FAILED_EXECUTION_COUNT", "LATENCY_DISTRIBUTION_JSON_STRING", "CPU_SECONDS_DISTRIBUTION_JSON_STRING"} {
				if !containsFold(names, want) {
					t.Errorf("QUERY_STATS_TOP_MINUTE has no %s column: %v", want, names)
				}
			}
			if containsFold(names, "LATENCY_DISTRIBUTION") == f.pg {
				t.Errorf("LATENCY_DISTRIBUTION in %s's columns = %v; PostgreSQL has only the _JSON_STRING column", dialect, !f.pg)
			}
			byText := map[string][]statsRow{}
			for _, r := range rows {
				byText[r["TEXT"]] = append(byText[r["TEXT"]], r)
			}
			sum := func(rs []statsRow, col string) (n int) {
				for _, r := range rs {
					var v int
					fmt.Sscan(r[col], &v)
					n += v
				}
				return n
			}
			q := byText[f.q]
			if sum(q, "EXECUTION_COUNT") != 3 {
				t.Fatalf("the query's rows %v; want 3 executions", q)
			}
			for _, r := range q {
				if r["TEXT_FINGERPRINT"] != q[0]["TEXT_FINGERPRINT"] || r["QUERY_TYPE"] != "QUERY" || !strings.EqualFold(r["REQUEST_TAG"], "null") && r["REQUEST_TAG"] != "" ||
					r["AVG_ROWS"] != "3" || !positive(r["AVG_BYTES"]) || !positive(r["AVG_LATENCY_SECONDS"]) || !positive(r["AVG_CPU_SECONDS"]) ||
					r["ALL_FAILED_EXECUTION_COUNT"] != "0" {
					t.Errorf("the query's row %v", r)
				}
				if !strings.Contains(r["LATENCY_DISTRIBUTION_JSON_STRING"], `"COUNT":`) {
					t.Errorf("LATENCY_DISTRIBUTION_JSON_STRING %q", r["LATENCY_DISTRIBUTION_JSON_STRING"])
				}
			}
			scanned := false
			for _, r := range q {
				scanned = scanned || positive(r["AVG_ROWS_SCANNED"])
			}
			if !scanned {
				t.Errorf("no row of the query has AVG_ROWS_SCANNED: %v", q)
			}
			tagged := byText[f.tq]
			if len(tagged) != 1 || tagged[0]["REQUEST_TAG"] != "app=cb,action=albums" || tagged[0]["TEXT_FINGERPRINT"] == q[0]["TEXT_FINGERPRINT"] ||
				tagged[0]["EXECUTION_COUNT"] != "1" {
				t.Errorf("the tagged query's rows %v", tagged)
			}
			failed := byText[f.name("SELECT Nope FROM Singers")]
			if sum(failed, "ALL_FAILED_EXECUTION_COUNT") != 1 || sum(failed, "EXECUTION_COUNT") != 1 {
				t.Errorf("the failed query's rows %v", failed)
			}
			total, _ := mustRows("SELECT * FROM SPANNER_SYS.QUERY_STATS_TOTAL_MINUTE")
			if n := sum(total, "EXECUTION_COUNT"); n < 6 {
				t.Errorf("QUERY_STATS_TOTAL_MINUTE counts %d executions, want at least 6: %v", n, total)
			}

			// the read and the transaction
			reads, _ := mustRows("SELECT * FROM SPANNER_SYS.READ_STATS_TOP_MINUTE")
			wantCols := f.name("Singers.FirstName") + "," + f.name("Singers.SingerId")
			found := false
			for _, r := range reads {
				found = found || strings.Contains(strings.NewReplacer(" ", "", `"`, "").Replace(r["READ_COLUMNS"]), wantCols) && r["EXECUTION_COUNT"] == "1" && r["AVG_ROWS"] == "5"
			}
			if !found {
				t.Errorf("no read of %s, 5 rows, in %v", wantCols, reads)
			}
			txns, _ := mustRows("SELECT * FROM SPANNER_SYS.TXN_STATS_TOP_MINUTE")
			found = false
			for _, r := range txns {
				if r["TRANSACTION_TAG"] == "cb-txn-2388" {
					found = true
					if r["COMMIT_ATTEMPT_COUNT"] != "1" || r["COMMIT_ABORT_COUNT"] != "0" ||
						!strings.Contains(r["WRITE_CONSTRUCTIVE_COLUMNS"], f.name("Singers.LastName")) ||
						!strings.Contains(r["WRITE_CONSTRUCTIVE_COLUMNS"], f.name("Singers.FirstName")) || !positive(r["AVG_TOTAL_LATENCY_SECONDS"]) {
						t.Errorf("the transaction's row %v", r)
					}
				}
			}
			if !found {
				t.Errorf("no transaction tagged cb-txn-2388 in %v", txns)
			}
			// round 3: the DML statement's bytes written, measured by the
			// patched emulator: SingerId's 8+8 and 'Stats' 8+5
			dml := byText[f.name("UPDATE Singers SET LastName = 'Stats' WHERE SingerId = 1")]
			// (the key and the column it sets, not the rest of the row)
			if len(dml) != 1 || dml[0]["AVG_BYTES_WRITTEN"] != "29" || dml[0]["AVG_ROWS_WRITTEN"] != "1" {
				t.Errorf("the DML statement's rows %v; want AVG_BYTES_WRITTEN 29", dml)
			}
			if r := byText[f.q]; len(r) > 0 && r[0]["AVG_BYTES_WRITTEN"] != "0" {
				t.Errorf("a query's AVG_BYTES_WRITTEN = %q, want 0", r[0]["AVG_BYTES_WRITTEN"])
			}
			for _, r := range txns {
				if r["TRANSACTION_TAG"] == "cb-txn-2388" && !positive(r["AVG_BYTES"]) {
					t.Errorf("the transaction's AVG_BYTES = %q", r["AVG_BYTES"])
				}
			}
			_, tnames := mustRows("SELECT * FROM SPANNER_SYS.TXN_STATS_TOTAL_MINUTE")
			if containsFold(tnames, "REPEATABLE_READ_PESSIMISTIC_TXN_COUNT") || containsFold(tnames, "SERIALIZABLE_OPTIMISTIC_TXN_COUNT") ||
				!containsFold(tnames, "REPEATABLE_READ_OPTIMISTIC_TXN_COUNT") {
				t.Errorf("TXN_STATS_TOTAL_MINUTE columns %v", tnames)
			}
			_, tnames = mustRows("SELECT * FROM SPANNER_SYS.TXN_STATS_TOP_MINUTE")
			if containsFold(tnames, "REPEATABLE_READ_PESSIMISTIC_TXN_COUNT") || !containsFold(tnames, "SERIALIZABLE_OPTIMISTIC_TXN_COUNT") {
				t.Errorf("TXN_STATS_TOP_MINUTE columns %v", tnames)
			}

			// every table answers
			for _, table := range []string{"QUERY_STATS_TOP_10MINUTE", "QUERY_STATS_TOP_HOUR", "QUERY_STATS_TOTAL_HOUR", "READ_STATS_TOTAL_MINUTE",
				"READ_STATS_TOP_10MINUTE", "TXN_STATS_TOTAL_MINUTE", "TXN_STATS_TOP_HOUR", "LOCK_STATS_TOP_10MINUTE", "LOCK_STATS_TOTAL_HOUR"} {
				_, names := mustRows("SELECT * FROM SPANNER_SYS." + table)
				if len(names) == 0 || !containsFold(names, "INTERVAL_END") {
					t.Errorf("%s columns %v", table, names)
				}
			}
			// the lock wait: Google's "row key ranges with the most lock
			// wait" query, and the read that waited
			key := f.name("Singers") + "(2)"
			lockSQL := "SELECT lock_wait_seconds, sample_lock_requests_json_string FROM SPANNER_SYS.LOCK_STATS_TOP_MINUTE WHERE row_range_start_key = b'" + key + "' ORDER BY lock_wait_seconds DESC"
			if f.pg {
				lockSQL = "SELECT lock_wait_seconds, sample_lock_requests_json_string FROM spanner_sys.lock_stats_top_minute WHERE row_range_start_key = '" + key + "'::bytea ORDER BY lock_wait_seconds DESC"
			}
			locks, _ := mustRows(lockSQL)
			found = false
			for _, r := range locks {
				if positive(r["LOCK_WAIT_SECONDS"]) {
					found = true
					if !strings.Contains(r["SAMPLE_LOCK_REQUESTS_JSON_STRING"], `"lock_mode"`) || !strings.Contains(r["SAMPLE_LOCK_REQUESTS_JSON_STRING"], "cb-lock-") {
						t.Errorf("the conflict's sample lock requests %s", r["SAMPLE_LOCK_REQUESTS_JSON_STRING"])
					}
				}
			}
			if !found {
				t.Errorf("no LOCK_STATS_TOP_MINUTE row of %s with a wait in %v", key, locks)
			}
			if !f.pg {
				// GoogleSQL's ARRAY<STRUCT> column
				rows, _ := mustRows("SELECT s.lock_mode, s.transaction_tag FROM SPANNER_SYS.LOCK_STATS_TOP_MINUTE, UNNEST(sample_lock_requests) AS s WHERE s.transaction_tag LIKE 'cb-lock-%'")
				if len(rows) == 0 {
					t.Error("no SAMPLE_LOCK_REQUESTS entry names a tagged transaction")
				}
			}
			ltotal, _ := mustRows("SELECT * FROM SPANNER_SYS.LOCK_STATS_TOTAL_MINUTE")
			waited := false
			for _, r := range ltotal {
				waited = waited || positive(r["TOTAL_LOCK_WAIT_SECONDS"])
			}
			if !waited {
				t.Errorf("LOCK_STATS_TOTAL_MINUTE %v", ltotal)
			}
			found = false
			for _, r := range reads {
				found = found || strings.Contains(r["READ_COLUMNS"], f.name("BirthDate")) && positive(r["AVG_LOCKING_DELAY_SECONDS"])
			}
			if !found {
				t.Errorf("the read that waited has no AVG_LOCKING_DELAY_SECONDS in %v", reads)
			}
			planned := false
			for _, r := range q {
				planned = planned || positive(r["AVG_QUERY_PLAN_CREATION_TIME_SECS"])
			}
			if !planned {
				t.Errorf("no row of the query has AVG_QUERY_PLAN_CREATION_TIME_SECS: %v", q)
			}

			// Google's percentile examples
			fp := q[0]["TEXT_FINGERPRINT"]
			percentiles := []string{"SELECT interval_end, avg_latency_seconds, SPANNER_SYS.DISTRIBUTION_PERCENTILE(latency_distribution_json_string, 99.0) AS percentile_latency " +
				"FROM SPANNER_SYS.QUERY_STATS_TOP_MINUTE WHERE text_fingerprint = " + fp}
			if !f.pg {
				percentiles = append(percentiles, "SELECT interval_end, avg_latency_seconds, SPANNER_SYS.DISTRIBUTION_PERCENTILE(latency_distribution[OFFSET(0)], 99.0) AS percentile_latency "+
					"FROM SPANNER_SYS.QUERY_STATS_TOP_MINUTE WHERE text_fingerprint = "+fp,
					`SELECT IF(latency_dist IS NOT NULL, SPANNER_SYS.DISTRIBUTION_PERCENTILE(latency_dist, 99.0), NULL) AS p99_latency_last_hour
FROM (SELECT SPANNER_SYS.DISTRIBUTION_AGG(IF(T.LATENCY_DISTRIBUTION[SAFE_OFFSET(0)].COUNT > 0, T.LATENCY_DISTRIBUTION[SAFE_OFFSET(0)], NULL)) AS latency_dist
  FROM SPANNER_SYS.QUERY_STATS_TOP_MINUTE AS T
  WHERE T.INTERVAL_END > TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL 1 HOUR) AND T.INTERVAL_END <= CURRENT_TIMESTAMP() AND T.TEXT_FINGERPRINT = `+fp+`)`)
			} else {
				percentiles = append(percentiles, `SELECT CASE WHEN latency_dist IS NOT NULL THEN SPANNER_SYS.DISTRIBUTION_PERCENTILE(latency_dist, 99.0) ELSE NULL END AS p99_latency_last_hour
FROM (SELECT SPANNER_SYS.DISTRIBUTION_AGG(CASE WHEN T.LATENCY_DISTRIBUTION_JSON_STRING::jsonb ->> 'COUNT' != '0' THEN T.LATENCY_DISTRIBUTION_JSON_STRING ELSE NULL END) AS latency_dist
  FROM SPANNER_SYS.QUERY_STATS_TOP_MINUTE AS T
  WHERE T.INTERVAL_END > spanner.timestamptz_subtract(now(), '1 HOUR') AND T.INTERVAL_END <= now() AND T.TEXT_FINGERPRINT = `+fp+`) AS agg`)
			}
			for _, p := range percentiles {
				rows, names := mustRows(p)
				last := strings.ToUpper(names[len(names)-1])
				if len(rows) == 0 {
					t.Errorf("%s: no rows", p)
				}
				for _, r := range rows {
					if !positive(r[last]) {
						t.Errorf("%s: %s = %q, want a positive latency", p, last, r[last])
					}
				}
			}
			nested := []string{"SELECT SPANNER_SYS.DISTRIBUTION_PERCENTILE(SPANNER_SYS.DISTRIBUTION_AGG(LATENCY_DISTRIBUTION_JSON_STRING), 50) AS p FROM SPANNER_SYS.QUERY_STATS_TOP_MINUTE WHERE TEXT_FINGERPRINT = " + fp}
			if !f.pg {
				nested = append(nested, "SELECT TEXT_FINGERPRINT, SPANNER_SYS.DISTRIBUTION_PERCENTILE(SPANNER_SYS.DISTRIBUTION_AGG(LATENCY_DISTRIBUTION[OFFSET(0)]), 99) AS p FROM SPANNER_SYS.QUERY_STATS_TOP_MINUTE WHERE TEXT_FINGERPRINT = "+fp+" GROUP BY TEXT_FINGERPRINT")
			}
			// round 3: the nested forms
			const agg = "SPANNER_SYS.DISTRIBUTION_AGG(LATENCY_DISTRIBUTION_JSON_STRING)"
			where := " FROM SPANNER_SYS.QUERY_STATS_TOP_MINUTE WHERE TEXT_FINGERPRINT = " + fp
			nested = append(nested,
				// an expression around the percentile and around the aggregate
				"SELECT ABS(SPANNER_SYS.DISTRIBUTION_PERCENTILE("+agg+", 50) * 1000) AS p"+where,
				"SELECT SPANNER_SYS.DISTRIBUTION_PERCENTILE(CASE WHEN COUNT(*) > 0 THEN "+agg+" END, 50) AS p"+where,
				// DISTINCT and WITH
				"SELECT DISTINCT TEXT_FINGERPRINT AS f, SPANNER_SYS.DISTRIBUTION_PERCENTILE("+agg+", 50) AS p"+where+" GROUP BY TEXT_FINGERPRINT",
				"WITH w AS (SELECT 1 AS one) SELECT SPANNER_SYS.DISTRIBUTION_PERCENTILE("+agg+", 50) AS p"+where)
			for _, n := range nested {
				rows, _ := mustRows(n)
				if len(rows) != 1 || !positive(rows[0]["P"]) {
					t.Errorf("%s = %v, want a positive latency", n, rows)
				}
			}
			// UNION ALL: the branch aggregates
			float := "FLOAT64"
			if f.pg {
				float = "double precision"
			}
			rows, _ = mustRows("SELECT 'a' AS s, SPANNER_SYS.DISTRIBUTION_PERCENTILE(" + agg + ", 50) AS p" + where +
				" UNION ALL SELECT 'b' AS s, CAST(1.5 AS " + float + ") AS p ORDER BY s")
			if len(rows) != 2 || rows[0]["S"] != "a" || !positive(rows[0]["P"]) || rows[1]["P"] != "1.5" {
				t.Errorf("UNION ALL = %v", rows)
			}
			// an unnamed column is named as the engine names it
			_, plain := mustRows(f.name("SELECT COUNT(*) FROM Singers"))
			rows, unnamed := mustRows("SELECT COUNT(*), SPANNER_SYS.DISTRIBUTION_PERCENTILE(" + agg + ", 50) AS p" + where)
			if len(rows) != 1 || len(unnamed) != 2 || unnamed[0] != plain[0] || !positive(rows[0]["P"]) {
				t.Errorf("an unnamed column: %v %q, want %q", rows, unnamed, plain)
			}

			// the plan sample Query insights draws
			base := rest
			if !strings.Contains(base, "://") {
				base = "http://" + base
			}
			resp, err := instanceHTTP.Get(base + "/cloudburrow/spanner/sys-stats?database=" + url.QueryEscape(c.DatabaseName()))
			if err != nil {
				t.Fatal(err)
			}
			var report struct {
				Samples []struct {
					Fingerprint string `json:"fingerprint"`
					ID          string `json:"id"`
				} `json:"samples"`
			}
			err = json.NewDecoder(resp.Body).Decode(&report)
			resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			var sample string
			for _, s := range report.Samples {
				if s.Fingerprint == fp {
					sample = s.ID
				}
			}
			if sample == "" {
				t.Fatalf("no plan sample of the query in %+v", report.Samples)
			}
			resp, err = instanceHTTP.Get(base + "/cloudburrow/spanner/sys-stats?database=" + url.QueryEscape(c.DatabaseName()) + "&fingerprint=" + fp + "&sample=" + sample)
			if err != nil {
				t.Fatal(err)
			}
			var plan struct {
				PlanNodes []map[string]any `json:"planNodes"`
			}
			err = json.NewDecoder(resp.Body).Decode(&plan)
			resp.Body.Close()
			if err != nil || len(plan.PlanNodes) == 0 {
				t.Errorf("the sampled plan: %v %+v", err, plan)
			}

			// the database/sql driver
			parts := strings.Split(c.DatabaseName(), "/")
			conn, err := localclient.SpannerSQL(spannerdriver.ConnectorConfig{Host: addr, Project: parts[1], Instance: parts[3], Database: parts[5],
				Params: map[string]string{"use_plain_text": "true"}, Configurator: spannerSQLInstanceCreds3413})
			if err != nil {
				t.Fatalf("localclient.SpannerSQL: %v", err)
			}
			db := sql.OpenDB(conn)
			defer db.Close()
			var n int64
			if err := db.QueryRowContext(ctx, "SELECT SUM(execution_count) FROM spanner_sys.query_stats_total_minute").Scan(&n); err != nil || n < 6 {
				t.Errorf("database/sql: SUM(execution_count) = %d, %v; want at least 6", n, err)
			}
		})
	}
}

// lockConflict runs two read-write transactions on Singers(2): the older,
// tagged cb-lock-holder, updates the row and keeps its lock for a second
// and a half; the younger, cb-lock-waiter, reads the row and updates it,
// and so waits (wound-wait: a younger transaction waits for an older one).
func lockConflict(t *testing.T, ctx context.Context, c *spanner.Client, name func(string) string) {
	t.Helper()
	held := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		first := true
		_, err := c.ReadWriteTransactionWithOptions(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
			if _, err := tx.Update(ctx, spanner.Statement{SQL: name("UPDATE Singers SET LastName = 'Held' WHERE SingerId = 2")}); err != nil {
				return err
			}
			if first {
				first = false
				close(held)
			}
			time.Sleep(1500 * time.Millisecond)
			return nil
		}, spanner.TransactionOptions{TransactionTag: "cb-lock-holder"})
		done <- err
	}()
	select {
	case <-held:
	case err := <-done:
		t.Fatalf("the holding transaction: %v", err)
	}
	start := time.Now()
	_, err := c.ReadWriteTransactionWithOptions(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		if _, err := tx.ReadRow(ctx, name("Singers"), spanner.Key{int64(2)}, []string{name("SingerId"), name("BirthDate")}); err != nil {
			return err
		}
		_, err := tx.Update(ctx, spanner.Statement{SQL: name("UPDATE Singers SET FirstName = 'Waited' WHERE SingerId = 2")})
		return err
	}, spanner.TransactionOptions{TransactionTag: "cb-lock-waiter"})
	if err != nil {
		t.Fatalf("the waiting transaction: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the holding transaction: %v", err)
	}
	if w := time.Since(start); w < 500*time.Millisecond {
		t.Errorf("the younger transaction finished in %v: it did not wait for the older one's lock", w)
	}
}

// noConflict (round 3) runs two read-write transactions on different rows:
// one updates Singers(3) and holds its lock for a second and a half; the
// other, younger, updates Singers(4) and commits without waiting for it.
func noConflict(t *testing.T, ctx context.Context, c *spanner.Client, name func(string) string) {
	t.Helper()
	held := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		first := true
		_, err := c.ReadWriteTransactionWithOptions(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
			if _, err := tx.Update(ctx, spanner.Statement{SQL: name("UPDATE Singers SET LastName = 'Three' WHERE SingerId = 3")}); err != nil {
				return err
			}
			if first {
				first = false
				close(held)
			}
			time.Sleep(1500 * time.Millisecond)
			return nil
		}, spanner.TransactionOptions{TransactionTag: "cb-row-3"})
		done <- err
	}()
	select {
	case <-held:
	case err := <-done:
		t.Fatalf("the transaction on Singers(3): %v", err)
	}
	start := time.Now()
	_, err := c.ReadWriteTransactionWithOptions(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		if _, err := tx.ReadRow(ctx, name("Singers"), spanner.Key{int64(4)}, []string{name("SingerId")}); err != nil {
			return err
		}
		_, err := tx.Update(ctx, spanner.Statement{SQL: name("UPDATE Singers SET LastName = 'Four' WHERE SingerId = 4")})
		return err
	}, spanner.TransactionOptions{TransactionTag: "cb-row-4"})
	w := time.Since(start)
	if err != nil {
		t.Fatalf("the transaction on Singers(4): %v", err)
	}
	if w >= time.Second {
		t.Errorf("the transaction on Singers(4) took %v: it waited for the one on Singers(3)", w)
	}
	if err := <-done; err != nil {
		t.Fatalf("the transaction on Singers(3): %v", err)
	}
}

func containsFold(names []string, want string) bool {
	for _, n := range names {
		if strings.EqualFold(n, want) {
			return true
		}
	}
	return false
}

func positive(s string) bool {
	var f float64
	_, err := fmt.Sscan(s, &f)
	return err == nil && f > 0
}
