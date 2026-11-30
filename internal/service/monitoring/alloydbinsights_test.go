package monitoring

import (
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
)

// TestAlloyDBInsights2253: the latency distributions are the executions
// between two samples, per query and per tag too; lock time comes from the
// collector's samples, per query and in aggregate; wait events are
// DELTAs; per-query pg_stat_statements totals are DELTAs with no
// client_addr; and an instance whose node is its server has node/* on
// InstanceNode and NodeDatabase.
func TestAlloyDBInsights2253(t *testing.T) {
	t0 := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	now := t0
	hist := func(counts map[int]int64, sum float64) AlloyDBHistogram {
		h := AlloyDBHistogram{Buckets: make([]int64, AlloyDBLatencyBuckets.Count+2), Sum: sum}
		for i, c := range counts {
			h.Buckets[i] = c
			h.Count += c
		}
		return h
	}
	tags := AlloyDBTags{Application: "shop", Route: "/items"}
	base := AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "primary", VCPUs: 2, Nodes: 1, Up: true,
		HasPod: true, CPUSeconds: 10, MemoryUsed: 1 << 30, MemoryMachine: 16 << 30, NodeID: "alloydb-x-1-2", HasNet: true, RxBytes: 100, TxBytes: 200,
		HasServer: true, MaxConnections: 100, ByState: map[string]int64{"active": 1}, HasLoad: true,
		Databases:    []AlloyDBDatabase{{Name: "shop", Backends: 1, Commits: 10}},
		Load:         []AlloyDBLoad{{User: "app", Database: "shop", ExecUs: 1000}},
		Queries:      []AlloyDBQuery{{QueryHash: "42", QueryString: "SELECT $1", User: "app", Database: "shop", ExecUs: 100, Rows: 1}},
		HasTelemetry: true,
		Latencies: []AlloyDBLatency{
			{Database: "shop", User: "app", Client: "10.0.0.7", Hist: hist(map[int]int64{20: 2}, 2000)},
			{Database: "shop", User: "app", Client: "10.0.0.7", QueryHash: "42", QueryString: "SELECT $1", Hist: hist(map[int]int64{20: 2}, 2000)},
			{Database: "shop", User: "app", Client: "10.0.0.7", TagHash: "t1", Tags: tags, Hist: hist(map[int]int64{20: 1}, 1000)}},
		Locks:      []AlloyDBLockWait{{Database: "shop", User: "app", Client: "10.0.0.7", LockType: "hw", QueryHash: "42", QueryString: "SELECT $1", TagHash: "t1", Tags: tags, Us: 1e6}},
		WaitEvents: []AlloyDBWaitEvent{{Type: "Lock", Name: "transactionid", Count: 1, Us: 1e6}}}
	src := &fakeAlloyDB{instances: []AlloyDBInstance{base}}
	b := NewAlloyDBBuiltin(src, func() time.Time { return now })
	b.Sample()
	next := base
	next.CPUSeconds, next.RxBytes, next.TxBytes = 40, 1100, 2200
	next.Databases = []AlloyDBDatabase{{Name: "shop", Backends: 1, Commits: 15}}
	next.Queries = []AlloyDBQuery{{QueryHash: "42", QueryString: "SELECT $1", User: "app", Database: "shop", ExecUs: 700, Rows: 4}}
	next.Latencies = []AlloyDBLatency{
		{Database: "shop", User: "app", Client: "10.0.0.7", Hist: hist(map[int]int64{20: 5, 30: 1}, 8000)},
		{Database: "shop", User: "app", Client: "10.0.0.7", QueryHash: "42", QueryString: "SELECT $1", Hist: hist(map[int]int64{20: 5, 30: 1}, 8000)},
		{Database: "shop", User: "app", Client: "10.0.0.7", TagHash: "t1", Tags: tags, Hist: hist(map[int]int64{20: 3}, 3000)}}
	next.Locks = []AlloyDBLockWait{{Database: "shop", User: "app", Client: "10.0.0.7", LockType: "hw", QueryHash: "42", QueryString: "SELECT $1", TagHash: "t1", Tags: tags, Us: 3e6}}
	next.WaitEvents = []AlloyDBWaitEvent{{Type: "Lock", Name: "transactionid", Count: 3, Us: 3e6}}
	src.instances = []AlloyDBInstance{next}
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
	last := func(metric string) *monitoringpb.TimeSeries {
		t.Helper()
		ts := series(metric)
		if len(ts) != 1 {
			t.Fatalf("%s: %d series, want 1", metric, len(ts))
		}
		return ts[0]
	}
	d := last(AlloyDBLatencies).GetPoints()[0].GetValue().GetDistributionValue()
	if d.GetCount() != 4 || d.GetBucketCounts()[20] != 3 || d.GetBucketCounts()[30] != 1 || d.GetMean() != 1500 {
		t.Fatalf("aggregate latencies = %v", d)
	}
	if e := d.GetBucketOptions().GetExponentialBuckets(); e.GetNumFiniteBuckets() != 64 || e.GetGrowthFactor() != 1.4 {
		t.Fatalf("bucket options = %v", e)
	}
	q := last(AlloyDBQueryLatencies)
	if q.GetMetric().GetLabels()["query_hash"] != "42" || q.GetMetric().GetLabels()["client_addr"] != "10.0.0.7" ||
		q.GetMetric().GetLabels()["querystring"] != "SELECT $1" {
		t.Fatalf("perquery latencies labels = %v", q.GetMetric().GetLabels())
	}
	tg := last(AlloyDBTagLatencies)
	if tg.GetMetric().GetLabels()["application"] != "shop" || tg.GetMetric().GetLabels()["route"] != "/items" ||
		tg.GetPoints()[0].GetValue().GetDistributionValue().GetCount() != 2 {
		t.Fatalf("pertag latencies = %v", tg)
	}
	if v := last(AlloyDBTagExecTime).GetPoints()[0].GetValue().GetInt64Value(); v != 2000 {
		t.Fatalf("pertag execution_time = %d, want 2000", v)
	}
	for _, m := range []string{AlloyDBLockTime, AlloyDBQueryLockTime, AlloyDBTagLockTime} {
		if v := last(m).GetPoints()[0].GetValue().GetInt64Value(); v != 2e6 {
			t.Fatalf("%s = %d, want 2e6", m, v)
		}
	}
	if v := last(AlloyDBWaitCount).GetPoints()[0].GetValue().GetInt64Value(); v != 2 {
		t.Fatalf("wait_count = %d", v)
	}
	if v := last(AlloyDBWaitTime).GetPoints()[0].GetValue().GetDoubleValue(); v != 2e6 {
		t.Fatalf("wait_time = %v", v)
	}
	qe := last(AlloyDBQueryExecTime)
	if qe.GetPoints()[0].GetValue().GetInt64Value() != 600 || qe.GetMetric().GetLabels()["client_addr"] != "" {
		t.Fatalf("perquery execution_time = %v", qe)
	}
	if v := last(AlloyDBQueryRowCount).GetPoints()[0].GetValue().GetInt64Value(); v != 3 {
		t.Fatalf("perquery row_count = %d", v)
	}
	// node/*: the primary's one node.
	cpu := last(AlloyDBNodeCPU)
	if cpu.GetResource().GetType() != AlloyDBNodeResource || cpu.GetResource().GetLabels()["node_id"] != "alloydb-x-1-2" ||
		cpu.GetPoints()[0].GetValue().GetDoubleValue() != 25 {
		t.Fatalf("node cpu = %v", cpu)
	}
	if up := series(AlloyDBNodeUptime); len(up) != 1 || up[0].GetPoints()[len(up[0].GetPoints())-1].GetValue().GetDoubleValue() != 1 {
		t.Fatalf("node uptime = %v", up)
	}
	if v := last(AlloyDBNodeReceived).GetPoints()[0].GetValue().GetInt64Value(); v != 1000 {
		t.Fatalf("node received = %d", v)
	}
	nl := last(AlloyDBPrefix + "node/database/postgresql/insights/aggregate/latencies")
	if nl.GetResource().GetType() != AlloyDBNodeDBResource || nl.GetResource().GetLabels()["database"] != "shop" {
		t.Fatalf("node latencies = %v", nl)
	}
	if v := last(AlloyDBPrefix + "node/database/postgresql/committed_transactions_for_top_databases").GetPoints()[0].GetValue().GetInt64Value(); v != 5 {
		t.Fatalf("node committed = %d", v)
	}
	if ts := series(AlloyDBPrefix + "node/postgres/wait_time"); len(ts) != 1 {
		t.Fatalf("node wait_time = %v", ts)
	}
	// The descriptors are listed, with InstanceNode's resources.
	found := 0
	for _, md := range b.Descriptors("p1") {
		if md.GetType() == AlloyDBNodeCPU && md.GetMonitoredResourceTypes()[0] == AlloyDBNodeResource {
			found++
		}
		if md.GetType() == AlloyDBQueryLatencies && md.GetValueType().String() == "DISTRIBUTION" {
			found++
		}
	}
	if found != 2 {
		t.Fatalf("descriptors: found %d of 2", found)
	}
}

// TestAlloyDBNoNodeForAReadPoolOfMany2253: a read pool of several nodes is
// one server, so no node/* is published for it.
func TestAlloyDBNoNodeForAReadPoolOfMany2253(t *testing.T) {
	now := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	pool := AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "pool", ReadPool: true, VCPUs: 2, Nodes: 3, Up: true,
		HasServer: true, Replica: true, MaxConnections: 100}
	b := NewAlloyDBBuiltin(&fakeAlloyDB{instances: []AlloyDBInstance{pool}}, func() time.Time { return now })
	b.Sample()
	for _, m := range []string{AlloyDBNodeUptime, AlloyDBNodeBackends} {
		if ts, _ := b.Series("p1", m, now.Add(-time.Hour), now); len(ts) != 0 {
			t.Fatalf("%s published for a read pool of 3 nodes: %v", m, ts)
		}
	}
}

// TestAlloyDBExecutions2261 (#2261): with every execution's figures, the
// insights execution_time, io_time, row_count and shared_blk_access_count
// are their DELTAs in aggregate, per query and per tag, each with its
// client_addr, in place of pg_stat_statements' (whose per-query and
// aggregate totals have no client and are not recorded beside them); a
// key with no execution in the span records nothing; and the per-tag
// metrics' descriptors are Google's.
func TestAlloyDBExecutions2261(t *testing.T) {
	t0 := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	now := t0
	tags := AlloyDBTags{Application: "shop", Route: "/items"}
	exec := func(calls, rows, hit, miss int64, us, read, write float64) []AlloyDBExec {
		return []AlloyDBExec{
			{Database: "shop", User: "app", Client: "10.0.0.7", Calls: calls, ExecUs: us, Rows: rows, SharedHit: hit, SharedRead: miss, IOReadUs: read, IOWriteUs: write},
			{Database: "shop", User: "app", Client: "10.0.0.7", QueryHash: "42", QueryString: "SELECT $1", Calls: calls, ExecUs: us, Rows: rows,
				SharedHit: hit, SharedRead: miss, IOReadUs: read, IOWriteUs: write},
			{Database: "shop", User: "app", Client: "10.0.0.7", TagHash: "t1", Tags: tags, Calls: calls, ExecUs: us, Rows: rows,
				SharedHit: hit, SharedRead: miss, IOReadUs: read, IOWriteUs: write},
			// Idle since the first sample: nothing recorded.
			{Database: "shop", User: "app", Client: "10.0.0.9", QueryHash: "43", QueryString: "SELECT 2", Calls: 1, ExecUs: 5, Rows: 1},
		}
	}
	base := AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "primary", VCPUs: 2, Nodes: 1, Up: true,
		HasServer: true, MaxConnections: 100, HasLoad: true,
		Load:         []AlloyDBLoad{{User: "app", Database: "shop", ExecUs: 1000, Rows: 1}},
		Queries:      []AlloyDBQuery{{QueryHash: "42", QueryString: "SELECT $1", User: "app", Database: "shop", ExecUs: 100, Rows: 1}},
		HasTelemetry: true, HasExecutions: true, Executions: exec(2, 8, 10, 1, 2000, 100, 0)}
	src := &fakeAlloyDB{instances: []AlloyDBInstance{base}}
	b := NewAlloyDBBuiltin(src, func() time.Time { return now })
	b.Sample()
	next := base
	next.Load = []AlloyDBLoad{{User: "app", Database: "shop", ExecUs: 9000, Rows: 100}}
	next.Queries = []AlloyDBQuery{{QueryHash: "42", QueryString: "SELECT $1", User: "app", Database: "shop", ExecUs: 900, Rows: 100}}
	next.Executions = exec(5, 20, 25, 4, 5000, 400, 50)
	src.instances = []AlloyDBInstance{next}
	now = t0.Add(time.Minute)
	b.Sample()

	one := func(metric string, labels map[string]string) *monitoringpb.TimeSeries {
		t.Helper()
		ts, err := b.Series("p1", metric, t0.Add(-time.Hour), now)
		if err != nil {
			t.Fatal(err)
		}
		var found []*monitoringpb.TimeSeries
		for _, s := range ts {
			ok := true
			for k, v := range labels {
				ok = ok && s.GetMetric().GetLabels()[k] == v
			}
			if ok {
				found = append(found, s)
			}
		}
		if len(found) != 1 {
			t.Fatalf("%s %v: %d series, want 1: %v", metric, labels, len(found), ts)
		}
		return found[0]
	}
	val := func(s *monitoringpb.TimeSeries) int64 {
		return s.GetPoints()[len(s.GetPoints())-1].GetValue().GetInt64Value()
	}
	for _, f := range []struct {
		exec, io, rows, blks string
		labels               map[string]string
	}{
		{AlloyDBExecTime, AlloyDBIOTime, AlloyDBRowCount, AlloyDBSharedBlks, map[string]string{}},
		{AlloyDBQueryExecTime, AlloyDBQueryIOTime, AlloyDBQueryRowCount, AlloyDBQuerySharedBlks, map[string]string{"query_hash": "42", "querystring": "SELECT $1"}},
		{AlloyDBTagExecTime, AlloyDBTagIOTime, AlloyDBTagRowCount, AlloyDBTagSharedBlks, map[string]string{"tag_hash": "t1", "application": "shop", "route": "/items"}},
	} {
		lab := func(kv ...string) map[string]string {
			m := map[string]string{"client_addr": "10.0.0.7", "user": "app"}
			for k, v := range f.labels {
				m[k] = v
			}
			for i := 0; i+1 < len(kv); i += 2 {
				m[kv[i]] = kv[i+1]
			}
			return m
		}
		if v := val(one(f.exec, lab())); v != 3000 {
			t.Errorf("%s = %d, want 3000", f.exec, v)
		}
		if v := val(one(f.io, lab("io_type", "read"))); v != 300 {
			t.Errorf("%s read = %d, want 300", f.io, v)
		}
		if v := val(one(f.io, lab("io_type", "write"))); v != 50 {
			t.Errorf("%s write = %d, want 50", f.io, v)
		}
		if v := val(one(f.rows, lab())); v != 12 {
			t.Errorf("%s = %d, want 12", f.rows, v)
		}
		if v := val(one(f.blks, lab("access_type", "hit"))); v != 15 {
			t.Errorf("%s hit = %d, want 15", f.blks, v)
		}
		if v := val(one(f.blks, lab("access_type", "miss"))); v != 3 {
			t.Errorf("%s miss = %d, want 3", f.blks, v)
		}
	}
	// pg_stat_statements' totals, with no client, are not recorded beside
	// them, and the idle query records nothing.
	for _, m := range []string{AlloyDBExecTime, AlloyDBQueryExecTime, AlloyDBQueryRowCount, AlloyDBRowCount} {
		ts, _ := b.Series("p1", m, t0.Add(-time.Hour), now)
		for _, s := range ts {
			if s.GetMetric().GetLabels()["client_addr"] != "10.0.0.7" {
				t.Errorf("%s has a series from %q: %v", m, s.GetMetric().GetLabels()["client_addr"], s)
			}
		}
	}
	descs := map[string]string{}
	for _, md := range b.Descriptors("p1") {
		var labels []string
		for _, l := range md.GetLabels() {
			labels = append(labels, l.GetKey())
		}
		descs[md.GetType()] = md.GetDisplayName() + "|" + md.GetMetricKind().String() + "|" + md.GetValueType().String() + "|" + md.GetUnit() + "|" +
			strings.Join(labels, ",") + "|" + md.GetMonitoredResourceTypes()[0]
	}
	for typ, want := range map[string]string{
		AlloyDBTagIOTime:     "IO time per tag|DELTA|INT64|us|user,client_addr,action,application,controller,db_driver,framework,route,tag_hash,io_type|alloydb.googleapis.com/Database",
		AlloyDBTagRowCount:   "Affected rows per tag|DELTA|INT64|1|user,client_addr,action,application,controller,db_driver,framework,route,tag_hash|alloydb.googleapis.com/Database",
		AlloyDBTagSharedBlks: "Shared blocks cache accessed per tag|DELTA|INT64|1|user,client_addr,action,application,controller,db_driver,framework,route,tag_hash,access_type|alloydb.googleapis.com/Database",
	} {
		if descs[typ] != want {
			t.Errorf("descriptor %s = %s, want %s", typ, descs[typ], want)
		}
	}
}

// TestAlloyDBExecutionsWaitForTheQueryText2261: a query whose text is not
// read yet records nothing, and once it is, its first point has every
// execution since the baseline, under its querystring.
func TestAlloyDBExecutionsWaitForTheQueryText2261(t *testing.T) {
	t0 := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	now := t0
	in := func(calls int64, text string) AlloyDBInstance {
		return AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "primary", VCPUs: 2, Nodes: 1, Up: true,
			HasTelemetry: true, HasExecutions: true, Executions: []AlloyDBExec{{Database: "shop", User: "app", Client: "10.0.0.7",
				QueryHash: "42", QueryString: text, Calls: calls, ExecUs: float64(calls) * 10, Rows: calls}}}
	}
	src := &fakeAlloyDB{instances: []AlloyDBInstance{in(1, "")}}
	b := NewAlloyDBBuiltin(src, func() time.Time { return now })
	b.Sample()
	for i, s := range []AlloyDBInstance{in(2, ""), in(4, "SELECT $1")} {
		src.instances = []AlloyDBInstance{s}
		now = t0.Add(time.Duration(i+1) * time.Minute)
		b.Sample()
	}
	ts, _ := b.Series("p1", AlloyDBQueryRowCount, t0.Add(-time.Hour), now)
	if len(ts) != 1 || ts[0].GetMetric().GetLabels()["querystring"] != "SELECT $1" || len(ts[0].GetPoints()) != 1 ||
		ts[0].GetPoints()[0].GetValue().GetInt64Value() != 3 {
		t.Fatalf("perquery/row_count = %v, want one point of 3 under its querystring", ts)
	}
}

// TestAlloyDBUltraFastCacheAndQuota2261 (#2261): an instance with the
// Ultra Fast Cache has its hit rate, the share of its buffer cache misses
// its storage did not serve, on the instance and on its node, and none
// without the cache; a cluster's storage quota usage and its 16 TiB limit
// are on its Location, with the exceeded attempts (none) over the span.
func TestAlloyDBUltraFastCacheAndQuota2261(t *testing.T) {
	t0 := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	now := t0
	inst := func(id string, ufc bool, blksRead, readBytes int64) AlloyDBInstance {
		return AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: id, VCPUs: 4, Nodes: 1, Up: true,
			HasServer: true, MaxConnections: 100, NodeID: id + "-pod", UltraFastCache: ufc, HasStorageReads: true, BlockSize: 8192,
			StorageReadBytes: readBytes, Databases: []AlloyDBDatabase{{Name: "shop", BlksRead: blksRead}}}
	}
	cluster := AlloyDBCluster{Project: "p1", Location: "us-central1", Cluster: "c1", StorageBytes: 5 << 20, HasStorage: true}
	src := &fakeAlloyDB{clusters: []AlloyDBCluster{cluster}, instances: []AlloyDBInstance{inst("primary", true, 100, 1<<20), inst("plain", false, 100, 0)}}
	b := NewAlloyDBBuiltin(src, func() time.Time { return now })
	b.Sample()
	// 1,000 blocks missed the buffer cache (8,192,000 bytes), 2,048,000 of
	// them read from storage: a hit rate of 0.75.
	src.instances = []AlloyDBInstance{inst("primary", true, 1100, 1<<20+2048000), inst("plain", false, 1100, 2048000)}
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
	ufc := series(AlloyDBUFCHitRate)
	if len(ufc) != 1 || ufc[0].GetResource().GetLabels()["instance_id"] != "primary" || ufc[0].GetPoints()[0].GetValue().GetDoubleValue() != 0.75 {
		t.Fatalf("ultrafastcache_hitrate = %v", ufc)
	}
	if node := series(AlloyDBNodeUFCHitRate); len(node) != 1 || node[0].GetResource().GetLabels()["node_id"] != "primary-pod" {
		t.Fatalf("node ultrafastcache_hitrate = %v", node)
	}
	for metric, want := range map[string]int64{AlloyDBQuotaUsage: 5 << 20, AlloyDBQuotaLimit: 16 << 40, AlloyDBQuotaExceeded: 0} {
		ts := series(metric)
		if len(ts) != 1 {
			t.Fatalf("%s: %d series", metric, len(ts))
		}
		pts := ts[0].GetPoints()
		if ts[0].GetResource().GetType() != AlloyDBLocationResource || ts[0].GetResource().GetLabels()["location"] != "us-central1" ||
			ts[0].GetMetric().GetLabels()["cluster"] != "c1" || ts[0].GetMetric().GetLabels()["limit_name"] == "" || pts[len(pts)-1].GetValue().GetInt64Value() != want {
			t.Errorf("%s = %v, want %d", metric, ts[0], want)
		}
	}
	for _, md := range b.Descriptors("p1") {
		if md.GetType() == AlloyDBQuotaUsage && (md.GetDescription() != "Current usage on quota metric alloydb.googleapis.com/storage_usage_per_cluster. After sampling, data is not visible for up to 150 seconds." ||
			md.GetMonitoredResourceTypes()[0] != AlloyDBLocationResource) {
			t.Errorf("quota usage descriptor = %v", md)
		}
	}
}
