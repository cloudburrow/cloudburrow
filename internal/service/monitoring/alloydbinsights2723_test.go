package monitoring

import (
	"testing"
	"time"
)

// The collector's readings of a server (#2723) start at zero with it: its
// first reading's latencies, lock waits, wait events and executions are
// that span's, not a baseline. The first sample's span from the builtin's
// start; an instance first read later, from the last sample; and the
// pg_stat_statements totals, which may predate the collector, are still
// counted only from a reading of them.

func insights2723(calls int64) AlloyDBInstance {
	hist := AlloyDBHistogram{Buckets: make([]int64, AlloyDBLatencyBuckets.Count+2), Count: calls, Sum: float64(calls) * 100}
	hist.Buckets[5] = calls
	return AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "primary", VCPUs: 2, Nodes: 1, Up: true,
		HasServer: true, HasTelemetry: true, HasExecutions: true,
		Latencies:  []AlloyDBLatency{{Database: "shop", User: "app", Client: "10.0.0.7", Hist: hist}},
		Locks:      []AlloyDBLockWait{{Database: "shop", User: "app", Client: "10.0.0.7", LockType: "relation", Us: calls * 1000}},
		WaitEvents: []AlloyDBWaitEvent{{Type: "Lock", Name: "relation", Count: calls, Us: float64(calls) * 1000}},
		Executions: []AlloyDBExec{{Database: "shop", User: "app", Client: "10.0.0.7", QueryHash: "42", QueryString: "SELECT $1",
			Calls: calls, ExecUs: float64(calls) * 10, Rows: calls}},
		Queries: []AlloyDBQuery{{QueryHash: "42", QueryString: "SELECT $1", User: "app", Database: "shop", ExecUs: calls * 10, Rows: calls}}}
}

// sums2723 is each series' sum over the last hour, by metric; a
// distribution's is its count. Every point's interval starts at t0 or
// after.
func sums2723(t *testing.T, b *AlloyDBBuiltin, t0, now time.Time, metrics ...string) map[string]float64 {
	t.Helper()
	out := map[string]float64{}
	for _, m := range metrics {
		ts, err := b.Series("p1", m, t0.Add(-time.Hour), now)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range ts {
			for _, p := range s.GetPoints() {
				if st := p.GetInterval().GetStartTime().AsTime(); st.Before(t0) || !st.Before(p.GetInterval().GetEndTime().AsTime()) {
					t.Errorf("%s's point interval = %v", m, p.GetInterval())
				}
				if d := p.GetValue().GetDistributionValue(); d != nil {
					out[m] += float64(d.GetCount())
				} else {
					out[m] += float64(p.GetValue().GetInt64Value()) + p.GetValue().GetDoubleValue()
				}
			}
		}
	}
	return out
}

var metrics2723 = []string{AlloyDBLatencies, AlloyDBLockTime, AlloyDBWaitCount, AlloyDBQueryExecTime, AlloyDBQueryRowCount}

// TestAlloyDBInsightsFirstSample2723: the executions before the
// builtin's first sample are counted, over the span from its start.
func TestAlloyDBInsightsFirstSample2723(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	now := t0
	src := &fakeAlloyDB{instances: []AlloyDBInstance{insights2723(3)}}
	b := NewAlloyDBBuiltin(src, func() time.Time { return now })
	now = t0.Add(time.Minute)
	b.Sample()
	src.instances = []AlloyDBInstance{insights2723(5)}
	now = t0.Add(2 * time.Minute)
	b.Sample()
	got := sums2723(t, b, t0, now, metrics2723...)
	want := map[string]float64{AlloyDBLatencies: 5, AlloyDBLockTime: 5000, AlloyDBWaitCount: 5, AlloyDBQueryExecTime: 50, AlloyDBQueryRowCount: 5}
	for m, w := range want {
		if got[m] != w {
			t.Errorf("%s = %v, want %v", m, got[m], w)
		}
	}
}

// TestAlloyDBInsightsNewInstance2723: an instance the collector first
// reads after the builtin's first sample (created since, or its collector
// started since) has its executions so far counted over the span from
// the last sample; its pg_stat_statements totals are not (no earlier
// reading of them), so nothing is counted twice.
func TestAlloyDBInsightsNewInstance2723(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	now := t0
	src := &fakeAlloyDB{}
	b := NewAlloyDBBuiltin(src, func() time.Time { return now })
	b.Sample()
	// The instance's server, not read by the collector yet.
	unread := insights2723(0)
	unread.HasTelemetry, unread.HasExecutions = false, false
	unread.Latencies, unread.Locks, unread.WaitEvents, unread.Executions = nil, nil, nil, nil
	src.instances = []AlloyDBInstance{unread}
	now = t0.Add(time.Minute)
	b.Sample()
	src.instances = []AlloyDBInstance{insights2723(4)}
	now = t0.Add(2 * time.Minute)
	b.Sample()
	// A second instance first read now, with no earlier reading at all.
	other := insights2723(2)
	other.Instance = "other"
	src.instances = []AlloyDBInstance{insights2723(4), other}
	now = t0.Add(3 * time.Minute)
	b.Sample()
	got := sums2723(t, b, t0, now, metrics2723...)
	want := map[string]float64{AlloyDBLatencies: 6, AlloyDBLockTime: 6000, AlloyDBWaitCount: 6, AlloyDBQueryExecTime: 60, AlloyDBQueryRowCount: 6}
	for m, w := range want {
		if got[m] != w {
			t.Errorf("%s = %v, want %v", m, got[m], w)
		}
	}
}
