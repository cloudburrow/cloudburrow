package spannerfront

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc/metadata"
)

// TestStatsLockRows (#2388 round 2): a lock wait the emulator reports is
// a LOCK_STATS_TOP row of its row key range, with its samples named by
// transaction tag, and counts in the interval's TOTAL; a read's waits are
// its locking delay.
func TestStatsLockRows(t *testing.T) {
	s := &Instances{stats: newSysStats(), txns: newTxnTracker()}
	at := time.Date(2026, 12, 2, 11, 58, 30, 0, time.UTC)
	s.now = func() time.Time { return at }
	// the holder's transaction ended before the waiter's call returned
	s.txns.begin([]byte("7"), statsDB+"/sessions/a", &spannerpb.TransactionOptions{Mode: &spannerpb.TransactionOptions_ReadWrite_{ReadWrite: &spannerpb.TransactionOptions_ReadWrite{}}}, "holder", at)
	s.txns.end([]byte("7"), s.txns.get([]byte("7")), at, true, false)
	wire := `{"wait_seconds":1.5,"row_range_start_key":"Singers(2)","samples":[` +
		`{"column":"Singers.SingerInfo","lock_mode":"ReaderShared","transaction_id":"9"},` +
		`{"column":"Singers.SingerInfo","lock_mode":"Exclusive","transaction_id":"7"}]}`
	ctx, sink := withLockSink(context.Background())
	req := &spannerpb.ReadRequest{Session: statsDB + "/sessions/b", RequestOptions: &spannerpb.RequestOptions{TransactionTag: "waiter"}}
	s.noteLockWaits(ctx, req, metadata.Pairs(lockWaitTrailer, wire))
	s.noteLockWaits(ctx, req, metadata.Pairs(lockWaitTrailer, strings.Replace(wire, "1.5", "0.5", 1)))
	if got := sink.total(); got != 2*time.Second {
		t.Errorf("the read's lock wait = %v, want 2s", got)
	}
	now := at.Add(time.Minute)
	top := statsTables["lock_stats_top_minute"].rows(s.stats, statsDB, now)
	if len(top) != 1 {
		t.Fatalf("top rows = %v", top)
	}
	r := top[0]
	if string(r[1].([]byte)) != "Singers(2)" || r[2].(float64) != 2.0 {
		t.Errorf("row = %v", r)
	}
	entries := r[3].([]lockEntry)
	if len(entries) != 2 || entries[0].Mode != "ReaderShared" || *entries[0].Tag != "waiter" || entries[1].Mode != "Exclusive" || *entries[1].Tag != "holder" {
		t.Errorf("samples = %+v", entries)
	}
	if !strings.Contains(r[4].(string), `"lock_mode":"Exclusive","transaction_tag":"holder"`) {
		t.Errorf("SAMPLE_LOCK_REQUESTS_JSON_STRING = %s", r[4])
	}
	total := statsTables["lock_stats_total_10minute"].rows(s.stats, statsDB, at.Add(10*time.Minute))
	if len(total) != 1 || total[0][1].(float64) != 2.0 || total[0][2].(*expDist).Count != 2 {
		t.Errorf("total = %v", total)
	}
	// the literal the engine reads, in both dialects
	g := statsRowsSQL(statsTables["lock_stats_top_minute"], top, false)
	if !strings.Contains(g, "B'Singers(2)'") || !strings.Contains(g, "('Singers.SingerInfo', 'Exclusive', 'holder')") {
		t.Errorf("GoogleSQL rows = %s", g)
	}
	p := statsRowsSQL(statsTables["lock_stats_top_minute"], top, true)
	if !strings.Contains(p, "CAST('Singers(2)' AS bytea) AS row_range_start_key") || strings.Contains(p, "sample_lock_requests AS") && !strings.Contains(p, "sample_lock_requests_json_string") {
		t.Errorf("PostgreSQL rows = %s", p)
	}
	// a read's locking delay
	s.stats.recordRead(readExec{db: statsDB, cols: []string{"Singers.SingerInfo"}, at: at, lockWait: sink.total(), rows: 1})
	rr := statsTables["read_stats_top_minute"].rows(s.stats, statsDB, now)
	if len(rr) != 1 || rr[0][9].(float64) != 2.0 {
		t.Errorf("AVG_LOCKING_DELAY_SECONDS row = %v", rr)
	}
	// the report the console reads
	rep := s.stats.report(statsDB, now)
	if len(rep.LockTop["MINUTE"]) != 1 || rep.LockTop["MINUTE"][0].Samples[1].Tag != "holder" || len(rep.LockTotal["HOUR"]) != 0 {
		b, _ := json.Marshal(rep)
		t.Errorf("report = %s", b)
	}
}

// TestStatsPlanCreationTime: AVG_QUERY_PLAN_CREATION_TIME_SECS is the
// sampled executions' plans' build time; the file system delay, rows
// spooled and remote calls are the engine's zeros.
func TestStatsPlanCreationTime(t *testing.T) {
	st := newSysStats()
	at := time.Date(2026, 12, 2, 11, 58, 30, 0, time.UTC)
	st.recordQuery(queryExec{db: statsDB, text: "SELECT 1", stmts: 1, at: at, latency: time.Millisecond, planTime: 3 * time.Millisecond, planKnown: true})
	st.recordQuery(queryExec{db: statsDB, text: "SELECT 1", stmts: 1, at: at, latency: time.Millisecond})
	rows := statsTables["query_stats_top_minute"].rows(st, statsDB, at.Add(time.Minute))
	idx := func(name string) int {
		for i, c := range queryTopCols {
			if c.name == name {
				return i
			}
		}
		t.Fatalf("no column %s", name)
		return -1
	}
	r := rows[0]
	if v := r[idx("AVG_QUERY_PLAN_CREATION_TIME_SECS")].(float64); math.Abs(v-0.003) > 1e-9 {
		t.Errorf("plan creation = %v", v)
	}
	for _, c := range []string{"AVG_FILESYSTEM_DELAY_SECS", "AVG_ROWS_SPOOLED", "AVG_REMOTE_SERVER_CALLS", "AVG_DISK_IO_COST"} {
		if r[idx(c)] != 0.0 {
			t.Errorf("%s = %v, want 0", c, r[idx(c)])
		}
	}
	if r[idx("AVG_MEMORY_PEAK_USAGE_BYTES")] != nil {
		t.Error("memory is reported")
	}
}

// TestIndexAdvice: the advisor recommends an index for a query whose
// WHERE no key or index serves, and none when one does.
func TestIndexAdvice(t *testing.T) {
	sc := docsSchema(false)
	for _, c := range []struct{ sql, want string }{
		{"SELECT SingerId, FirstName FROM Singers WHERE LastName = 'Smith'", "CREATE INDEX IDX_Singers_LastName ON Singers(LastName) STORING (FirstName)"},
		{"SELECT * FROM Singers s WHERE s.BirthDate >= @d AND s.LastName = @n", "CREATE INDEX IDX_Singers_LastName_BirthDate ON Singers(LastName, BirthDate)"},
		{"SELECT SongName FROM Songs WHERE Duration > 300", "CREATE INDEX IDX_Songs_Duration ON Songs(Duration) STORING (SongName)"},
		{"SELECT * FROM Singers WHERE SingerId = 1", ""},
		{"SELECT * FROM Singers WHERE FirstName = 'A'", ""},
		{"SELECT * FROM Singers@{FORCE_INDEX=_BASE_TABLE} WHERE LastName = 'A'", ""},
		{"SELECT * FROM Singers JOIN Albums USING (SingerId) WHERE LastName = 'A'", ""},
		{"SELECT * FROM Singers WHERE UPPER(LastName) = 'A'", ""},
	} {
		got := strings.Join(indexAdvice(c.sql, sc), ";")
		if got != c.want {
			t.Errorf("%s: %q, want %q", c.sql, got, c.want)
		}
	}
	pg := docsSchema(true)
	if got := strings.Join(indexAdvice("SELECT firstname FROM singers WHERE lastname = $1", pg), ";"); got != `CREATE INDEX idx_singers_lastname ON "Singers"("LastName") INCLUDE ("FirstName")` {
		t.Errorf("PostgreSQL: %q", got)
	}
	if !noticeable(20, 1) || noticeable(5, 1) || noticeable(20, 15) {
		t.Error("noticeable")
	}
}
