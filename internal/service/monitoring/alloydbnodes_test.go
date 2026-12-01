package monitoring

import (
	"testing"
	"time"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
)

// TestAlloyDBReadPoolNodes2277: a read pool of three nodes, each its own
// server, has each node's node/* series by its node_id, its instance-wide
// series combined (commits summed, CPU's mean and maximum, the least
// memory available, the latency distributions merged), and its nodes up
// or down each on its own.
func TestAlloyDBReadPoolNodes2277(t *testing.T) {
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	now := t0
	hist := func(n int64, sum float64) AlloyDBHistogram {
		h := AlloyDBHistogram{Buckets: make([]int64, AlloyDBLatencyBuckets.Count+2), Sum: sum, Count: n}
		h.Buckets[20] = n
		return h
	}
	node := func(id string, up bool, cpu float64, mem, commits, execs int64) AlloyDBInstance {
		// A node that does not serve has no pod.
		n := AlloyDBInstance{NodeID: id, Up: up, HasPod: up, CPUSeconds: cpu, MemoryUsed: mem, MemoryMachine: 16 << 30,
			HasNet: up, RxBytes: 10, TxBytes: 10}
		if up {
			n.HasServer, n.Replica, n.MaxConnections = true, true, 100
			n.ByState = map[string]int64{"active": 1}
			n.Databases = []AlloyDBDatabase{{Name: "shop", Backends: 1, Commits: commits}}
			n.HasTelemetry = true
			n.Latencies = []AlloyDBLatency{{Database: "shop", User: "app", Hist: hist(execs, float64(execs)*1000)}}
		}
		return n
	}
	pool := func(nodes ...AlloyDBInstance) AlloyDBInstance {
		return AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "pool", ReadPool: true, VCPUs: 2, Nodes: 3,
			NodeReadings: nodes}
	}
	src := &fakeAlloyDB{instances: []AlloyDBInstance{pool(node("n0", true, 0, 1<<30, 10, 0), node("n1", true, 0, 2<<30, 20, 0),
		node("n2", false, 0, 0, 0, 0))}}
	b := NewAlloyDBBuiltin(src, func() time.Time { return now })
	b.Sample()
	// Over a minute: node 0 used 60 s of CPU (50% of 2 vCPUs), node 1 12 s
	// (10%); 5 and 7 commits; 2 and 4 executions.
	src.instances = []AlloyDBInstance{pool(node("n0", true, 60, 1<<30, 15, 2), node("n1", true, 12, 2<<30, 27, 4),
		node("n2", false, 0, 0, 0, 0))}
	now = t0.Add(time.Minute)
	b.Sample()

	series := func(metric string) []*monitoringpb.TimeSeries {
		t.Helper()
		ts, err := b.Series("p1", metric, t0.Add(-time.Hour), now)
		if err != nil {
			t.Fatal(err)
		}
		return ts
	}
	lastOf := func(ts *monitoringpb.TimeSeries) *monitoringpb.TypedValue {
		return ts.GetPoints()[len(ts.GetPoints())-1].GetValue()
	}
	one := func(metric string) *monitoringpb.TypedValue {
		t.Helper()
		ts := series(metric)
		if len(ts) != 1 {
			t.Fatalf("%s: %d series, want 1", metric, len(ts))
		}
		return lastOf(ts[0])
	}
	byNode := func(metric string) map[string]*monitoringpb.TypedValue {
		out := map[string]*monitoringpb.TypedValue{}
		for _, ts := range series(metric) {
			out[ts.GetResource().GetLabels()["node_id"]] = lastOf(ts)
		}
		return out
	}

	cpu := byNode(AlloyDBNodeCPU)
	if len(cpu) != 2 || cpu["n0"].GetDoubleValue() != 50 || cpu["n1"].GetDoubleValue() != 10 {
		t.Fatalf("node cpu = %v", cpu)
	}
	if up := byNode(AlloyDBNodeUptime); len(up) != 3 || up["n0"].GetDoubleValue() != 1 || up["n2"].GetDoubleValue() != 0 {
		t.Fatalf("node uptime = %v", up)
	}
	if v := one(AlloyDBCPUMax).GetDoubleValue(); v != 50 {
		t.Fatalf("instance max cpu = %v", v)
	}
	if v := one(AlloyDBCPUAvg).GetDoubleValue(); v != 30 {
		t.Fatalf("instance mean cpu = %v", v)
	}
	if v := one(AlloyDBMemAvailable).GetInt64Value(); v != 14<<30 {
		t.Fatalf("instance min available memory = %d", v)
	}
	if v := one(AlloyDBCommits).GetInt64Value(); v != 12 {
		t.Fatalf("instance commits = %d, want 12", v)
	}
	if v := one(AlloyDBConnections).GetInt64Value(); v != 2 {
		t.Fatalf("instance connections = %d, want 2", v)
	}
	if d := one(AlloyDBLatencies).GetDistributionValue(); d.GetCount() != 6 || d.GetBucketCounts()[20] != 6 || d.GetMean() != 1000 {
		t.Fatalf("instance latencies = %v", d)
	}
	nc := byNode(AlloyDBPrefix + "node/database/postgresql/committed_transactions_for_top_databases")
	if nc["n0"].GetInt64Value() != 5 || nc["n1"].GetInt64Value() != 7 {
		t.Fatalf("node commits = %v", nc)
	}
	for _, ts := range series(AlloyDBNodes) {
		want := map[string]int64{"up": 2, "down": 1}[ts.GetMetric().GetLabels()["status"]]
		if v := lastOf(ts).GetInt64Value(); v != want {
			t.Fatalf("nodes %s = %d, want %d", ts.GetMetric().GetLabels()["status"], v, want)
		}
	}
}
