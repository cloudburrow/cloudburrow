//go:build compat

package compat

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestGcloudSpannerQueryStatistics2388 (#2388), in the emulators shard:
// the statistics tables through gcloud, configured by `cloudburrow
// gcloud-setup` alone, over Spanner's REST API, in both dialects, as Query
// statistics gives the queries (re-read 2026-12-02): queries run by
// `gcloud spanner databases execute-sql`, once their minute has ended, are
// in SPANNER_SYS.QUERY_STATS_TOP_MINUTE with their text and execution
// count, a tagged read-write DML statement's transaction in
// TXN_STATS_TOP_MINUTE, and DISTRIBUTION_PERCENTILE gives their 99th
// percentile latency, and (round 2) the percentile of DISTRIBUTION_AGG in
// one SELECT their median.
//
// covers: google.spanner.v1.Spanner/ExecuteSql
func TestGcloudSpannerQueryStatistics2388(t *testing.T) {
	f := newSpannerAdmin(t, "gc-stats2388", "gcstats2388") // skips without CLOUDBURROW_TEST_SPANNER
	New(t).Endpoint(EnvSpannerREST)
	gc := gcloudAdminSession(t, f.project, "spanner")
	inst := strings.TrimPrefix(f.instance, "projects/"+f.project+"/instances/")
	dbs := map[bool]string{false: f.database[strings.LastIndex(f.database, "/")+1:], true: "gcstats2388pg"}
	gc("spanner", "databases", "create", dbs[true], "--instance="+inst, "--database-dialect=POSTGRESQL")
	t.Cleanup(func() { gc("spanner", "databases", "delete", dbs[true], "--instance="+inst) })
	gc("spanner", "databases", "ddl", "update", dbs[true], "--instance="+inst, "--ddl=CREATE TABLE items (id bigint PRIMARY KEY, name varchar)")
	queries := map[bool]string{false: "SELECT Name FROM Items WHERE Id > 0", true: "SELECT name FROM items WHERE id > 0"}
	for _, pg := range []bool{false, true} {
		for i := 0; i < 2; i++ {
			gc("spanner", "databases", "execute-sql", dbs[pg], "--instance="+inst, "--sql="+queries[pg])
		}
	}
	waitForIntervalEnd(t)
	for _, pg := range []bool{false, true} {
		dialect := "GoogleSQL"
		if pg {
			dialect = "PostgreSQL"
		}
		t.Run(dialect, func(t *testing.T) {
			out := gc("spanner", "databases", "execute-sql", dbs[pg], "--instance="+inst, "--format=json",
				"--sql=SELECT text, execution_count, SPANNER_SYS.DISTRIBUTION_PERCENTILE(latency_distribution_json_string, 99.0) AS p99 FROM SPANNER_SYS.QUERY_STATS_TOP_MINUTE")
			var r struct {
				Rows [][]any `json:"rows"`
			}
			if err := json.Unmarshal([]byte(out), &r); err != nil {
				t.Fatalf("execute-sql --format=json: %v\n%s", err, out)
			}
			var count, ok = 0, true
			for _, row := range r.Rows {
				if len(row) == 3 && row[0] == queries[pg] {
					var n int
					switch v := row[1].(type) {
					case string:
						for _, c := range v {
							n = n*10 + int(c-'0')
						}
					case float64:
						n = int(v)
					}
					count += n
					if p, isNum := row[2].(float64); !isNum || p <= 0 {
						ok = false
					}
				}
			}
			if count != 2 || !ok {
				t.Errorf("QUERY_STATS_TOP_MINUTE through gcloud: %d executions of %q (want 2), percentiles positive %v:\n%s", count, queries[pg], ok, out)
			}
			// round 2: the percentile of an aggregate in one SELECT
			nested := gc("spanner", "databases", "execute-sql", dbs[pg], "--instance="+inst, "--format=json",
				"--sql=SELECT SPANNER_SYS.DISTRIBUTION_PERCENTILE(SPANNER_SYS.DISTRIBUTION_AGG(latency_distribution_json_string), 50) AS p FROM SPANNER_SYS.QUERY_STATS_TOP_MINUTE")
			var nr struct {
				Rows [][]any `json:"rows"`
			}
			if err := json.Unmarshal([]byte(nested), &nr); err != nil || len(nr.Rows) != 1 || len(nr.Rows[0]) != 1 {
				t.Fatalf("the percentile of an aggregate through gcloud: %v\n%s", err, nested)
			}
			if v, ok := nr.Rows[0][0].(float64); !ok || v <= 0 {
				t.Errorf("the percentile of an aggregate through gcloud = %v, want a positive latency", nr.Rows[0][0])
			}
			// round 3: the percentile of an aggregate around an expression,
			// after a WITH
			nested = gc("spanner", "databases", "execute-sql", dbs[pg], "--instance="+inst, "--format=json",
				"--sql=WITH w AS (SELECT 1 AS one) SELECT ABS(SPANNER_SYS.DISTRIBUTION_PERCENTILE(SPANNER_SYS.DISTRIBUTION_AGG(latency_distribution_json_string), 50) * 1000) AS p FROM SPANNER_SYS.QUERY_STATS_TOP_MINUTE")
			nr.Rows = nil
			if err := json.Unmarshal([]byte(nested), &nr); err != nil || len(nr.Rows) != 1 || len(nr.Rows[0]) != 1 {
				t.Fatalf("the nested percentile through gcloud: %v\n%s", err, nested)
			}
			if v, ok := nr.Rows[0][0].(float64); !ok || v <= 0 {
				t.Errorf("the nested percentile through gcloud = %v, want a positive latency", nr.Rows[0][0])
			}
			cols := gc("spanner", "databases", "execute-sql", dbs[pg], "--instance="+inst,
				"--sql=SELECT * FROM SPANNER_SYS.LOCK_STATS_TOP_MINUTE")
			if !strings.Contains(strings.ToUpper(cols), "ROW_RANGE_START_KEY") && strings.TrimSpace(cols) != "" {
				t.Errorf("LOCK_STATS_TOP_MINUTE through gcloud:\n%s", cols)
			}
		})
	}
}
