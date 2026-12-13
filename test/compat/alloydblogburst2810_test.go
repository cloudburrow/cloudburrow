//go:build compat

package compat

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	vlogging "cloud.google.com/go/logging/apiv2"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	"github.com/jackc/pgx/v5"
	"google.golang.org/api/iterator"
)

// envAlloyDBLogBurst turns on TestAlloyDBLogBurst2810, a bounded load:
// "<MB/s>,<seconds>", for example "70,60" (4.2 GB, the 4 GB a minute
// #2810 sets the collector). Unset, the test skips: the burst writes
// gigabytes to the instance's node, so it is run on purpose, not in every
// shard.
const envAlloyDBLogBurst = "CLOUDBURROW_TEST_ALLOYDB_LOG_BURST"

// alloyDBLogBurstMax bounds the bytes one run may have the server write.
const alloyDBLogBurstMax = 10 << 30

// alloyDBLogBurstGap is the text of the collector's WARNING line for a
// range of the server log it passed over unread.
const alloyDBLogBurstGap = "bytes of the server log were not read"

// alloyDBLogBurstQuery is a query whose auto_explain plan line, with
// alloyDB2311AutoExplain's flags (text, VERBOSE), is tens of KB: its text
// and its Output list both name cols columns.
func alloyDBLogBurstQuery(mark string, cols int) string {
	var b strings.Builder
	b.WriteString("SELECT /* " + mark + " */ ")
	for i := 0; i < cols; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "g + %d AS burst_column_%d", i, i)
	}
	b.WriteString(" FROM generate_series(1, 1) g")
	return b.String()
}

// TestAlloyDBLogBurst2810 (#2810): with envAlloyDBLogBurst set, a PG17
// primary with the user's auto_explain on every execution (text,
// VERBOSE) writes plans at the set rate for the set time, paced from the
// bytes each execution adds to the server's csvlog files (pg_ls_logdir,
// over 200 executions). The collector must keep up: the last mark,
// written after the burst, reaches postgres.log, and no WARNING line
// says a range of the server log was passed over.
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.logging.v2.LoggingServiceV2/ListLogEntries
func TestAlloyDBLogBurst2810(t *testing.T) {
	spec := os.Getenv(envAlloyDBLogBurst)
	if spec == "" {
		t.Skipf("%s is unset: the bounded log burst runs only on purpose", envAlloyDBLogBurst)
	}
	var mbps, seconds float64
	if _, err := fmt.Sscanf(spec, "%g,%g", &mbps, &seconds); err != nil || mbps <= 0 || seconds <= 0 {
		t.Fatalf("%s=%q, want <MB/s>,<seconds>", envAlloyDBLogBurst, spec)
	}
	total := mbps * 1e6 * seconds
	if total > alloyDBLogBurstMax {
		t.Fatalf("%s=%q writes %.1f GB, over the %d GiB bound", envAlloyDBLogBurst, spec, total/1e9, alloyDBLogBurstMax>>30)
	}
	h := New(t)
	c := alloyDBClients(t, h)["grpc"]
	shardEndpoint(h, envSQLLogging, EnvLogging)
	lc, err := vlogging.NewClient(h.Context(), loggingClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lc.Close() })
	project := h.Project()
	start := time.Now().Add(-time.Second)
	lines := func(filter string) []string {
		it := lc.ListLogEntries(h.Context(), &loggingpb.ListLogEntriesRequest{ResourceNames: []string{"projects/" + project},
			Filter: `logName="projects/` + project + `/logs/alloydb.googleapis.com%2Fpostgres.log" AND timestamp>="` +
				start.UTC().Format(time.RFC3339Nano) + `" AND ` + filter})
		var out []string
		for {
			e, err := it.Next()
			if errors.Is(err, iterator.Done) {
				return out
			}
			if err != nil {
				t.Fatalf("ListLogEntries %s: %v", filter, err)
			}
			out = append(out, e.GetTextPayload())
		}
	}
	waitPlan := func(mark string, within time.Duration) string {
		t.Helper()
		for deadline := time.Now().Add(within); ; {
			if got := lines(`textPayload:"` + mark + `" AND textPayload:"plan:"`); len(got) > 0 {
				return got[0]
			}
			if time.Now().After(deadline) {
				t.Fatalf("no auto_explain plan line for %s in postgres.log after %s", mark, within)
			}
			time.Sleep(2 * time.Second)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	cl := alloyDBNewCluster(ctx, t, h, c, fmt.Sprintf("burst-%d", time.Now().UnixNano()%1e6), alloydbpb.DatabaseVersion_POSTGRES_17)
	flags := map[string]string{"alloydb.enable_auto_explain": "on"}
	for k, v := range alloyDB2311AutoExplain {
		flags[k] = v
	}
	primary := alloyDBNewPrimary(ctx, t, c, cl.GetName(), flags)
	d := alloyDBDialer(t, h)

	// One plan line's size, as Cloud Logging has it, paces the burst.
	const cols = 1500
	pg := alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw")
	defer func() { _ = pg.Close(ctx) }()
	calib := fmt.Sprintf("burst2810-calibrate-%d", time.Now().UnixNano())
	calibQuery := alloyDBLogBurstQuery(calib, cols)
	alloyDBExec(ctx, t, pg, calibQuery)
	msg := len(waitPlan(calib, 3*time.Minute))
	if msg < 10_000 {
		t.Fatalf("the calibration plan line is %d bytes, want tens of KB", msg)
	}
	// The bytes each execution adds to the server's csvlog files: its
	// plan line, the statement again in the line's query column, and
	// Query insights' own plan line, which Cloud Logging never receives.
	logBytes := func() int64 {
		t.Helper()
		var n int64
		if err := pg.QueryRow(ctx, "SELECT coalesce(sum(size), 0)::bigint FROM pg_ls_logdir()").Scan(&n); err != nil {
			t.Fatalf("pg_ls_logdir: %v", err)
		}
		return n
	}
	const calibN = 200
	before := logBytes()
	for i := 0; i < calibN; i++ {
		alloyDBExec(ctx, t, pg, calibQuery)
	}
	time.Sleep(time.Second)
	per := int((logBytes() - before) / calibN)
	if per < msg {
		t.Fatalf("each execution added %d bytes to the server log, less than its %d-byte plan line", per, msg)
	}
	want := int64(total) / int64(per)
	t.Logf("each execution writes %d bytes of server log (a %d-byte plan line): %d executions for %.1f GB at %.0f MB/s over %.0f s", per, msg, want, total/1e9, mbps, seconds)

	const workers = 8
	conns := make([]*pgx.Conn, workers)
	for i := range conns {
		conns[i] = alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw")
	}
	var done atomic.Int64
	var failed atomic.Value
	perSec := mbps * 1e6 / float64(per)
	begin := time.Now()
	var wg sync.WaitGroup
	for i, conn := range conns {
		wg.Add(1)
		go func(i int, conn *pgx.Conn) {
			defer wg.Done()
			defer func() { _ = conn.Close(ctx) }()
			q := alloyDBLogBurstQuery(fmt.Sprintf("burst2810-load-%d", i), cols)
			for {
				n := done.Add(1)
				if n > want || ctx.Err() != nil {
					return
				}
				// Paced: execution n starts no earlier than n/perSec
				// after the start.
				if ahead := time.Until(begin.Add(time.Duration(float64(n) / perSec * float64(time.Second)))); ahead > 0 {
					time.Sleep(ahead)
				}
				rows, err := conn.Query(ctx, q)
				if err == nil {
					rows.Close()
					err = rows.Err()
				}
				if err != nil {
					failed.CompareAndSwap(nil, err)
					return
				}
			}
		}(i, conn)
	}
	wg.Wait()
	took := time.Since(begin)
	if err, _ := failed.Load().(error); err != nil {
		t.Fatalf("burst query: %v", err)
	}
	t.Logf("burst: %d executions, about %.2f GB of plan lines in %s (%.1f MB/s)", want, float64(want*int64(per))/1e9,
		took.Round(time.Millisecond), float64(want*int64(per))/1e6/took.Seconds())

	// The collector keeps up: a mark written after the burst is shipped,
	// and no range of the log was passed over.
	last := fmt.Sprintf("burst2810-last-%d", time.Now().UnixNano())
	alloyDBExec(ctx, t, pg, "SELECT /* "+last+" */ count(*) FROM generate_series(1, 3)")
	waitStart := time.Now()
	waitPlan(last, 5*time.Minute)
	t.Logf("the mark written after the burst reached postgres.log %s later", time.Since(waitStart).Round(time.Second))
	if gaps := lines(`textPayload:"` + alloyDBLogBurstGap + `"`); len(gaps) > 0 {
		t.Errorf("%d WARNING lines say the collector passed over part of the server log at %.0f MB/s; the first: %q", len(gaps), mbps, gaps[0])
	}
}
