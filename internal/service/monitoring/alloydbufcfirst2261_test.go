package monitoring

import (
	"testing"
	"time"
)

// TestAlloyDBUltraFastCacheNeedsTwoReadings2261 reproduces the state of main
// run 49165304090 (Landing 212), where TestAlloyDBInsightsExecutions2261 read
// instance/postgres/ultrafastcache_hitrate = []. A new instance's first
// reading already has its tagged executions (#2723), so pertag/row_count
// has a series after a single sample. The Ultra Fast Cache hit rate is the
// share of the buffer cache misses between two readings that storage did not
// serve, so it has no series until the second reading. Google documents
// both hit rates as "Sampled every 60 seconds. After sampling, data is not
// visible for up to 180 seconds"
// (docs.cloud.google.com/monitoring/api/metrics_gcp_a_b), so a client
// polls for them. A read at least minGap later takes the second reading,
// and the series then appears on the instance and on its node.
func TestAlloyDBUltraFastCacheNeedsTwoReadings2261(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 22, 0, 0, 0, time.UTC)
	now := t0
	inst := func(calls, blksRead, readBytes int64) AlloyDBInstance {
		return AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "primary", VCPUs: 4, Nodes: 1, Up: true,
			NodeID: "primary-pod", HasServer: true, MaxConnections: 100, UltraFastCache: true, HasStorageReads: true, BlockSize: 8192,
			StorageReadBytes: readBytes, Databases: []AlloyDBDatabase{{Name: "postgres", BlksRead: blksRead}},
			HasTelemetry: true, HasExecutions: true,
			Executions: []AlloyDBExec{{Database: "postgres", User: "postgres", Client: "10.0.0.7", TagHash: "t1",
				Tags: AlloyDBTags{Application: "e2e-shop", Route: "/items"}, Calls: calls, ExecUs: float64(calls) * 10, Rows: calls * 5}}}
	}
	src := &fakeAlloyDB{}
	b := NewAlloyDBBuiltin(src, func() time.Time { return now })
	// The builtin's own sample, before the instance exists.
	b.Sample()
	read := func(metric string) int {
		t.Helper()
		ts, err := b.Series("p1", metric, now.Add(-time.Hour), now.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range ts {
			for _, p := range s.GetPoints() {
				if v := p.GetValue().GetDoubleValue(); metric != AlloyDBTagRowCount && (v < 0 || v > 1) {
					t.Errorf("%s = %v, want a ratio", metric, v)
				}
			}
		}
		return len(ts)
	}
	// The instance is created and runs the workload. The test's read of
	// pertag/row_count takes the instance's first reading.
	src.instances = []AlloyDBInstance{inst(3, 100, 1<<20)}
	now = t0.Add(30 * time.Second)
	if n := read(AlloyDBTagRowCount); n != 1 {
		t.Fatalf("pertag/row_count after the first reading: %d series, want 1", n)
	}
	// The same moment, as in CI: no second reading yet, so no hit rate.
	for _, m := range []string{AlloyDBUFCHitRate, AlloyDBNodeUFCHitRate} {
		if n := read(m); n != 0 {
			t.Fatalf("%s after one reading: %d series, want none (a rate needs two)", m, n)
		}
	}
	// 1,000 blocks missed the buffer cache, a quarter of them from storage.
	src.instances = []AlloyDBInstance{inst(6, 1100, 1<<20+2048000)}
	now = now.Add(b.minGap)
	for _, m := range []string{AlloyDBUFCHitRate, AlloyDBNodeUFCHitRate} {
		if n := read(m); n != 1 {
			t.Fatalf("%s after the second reading: %d series, want 1", m, n)
		}
	}
	ts, _ := b.Series("p1", AlloyDBUFCHitRate, t0, now)
	if pts := ts[0].GetPoints(); len(pts) != 1 || pts[0].GetValue().GetDoubleValue() != 0.75 {
		t.Fatalf("ultrafastcache_hitrate = %v, want one point of 0.75", pts)
	}
}
