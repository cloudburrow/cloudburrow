package monitoring

import (
	"testing"
	"time"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	metricpb "google.golang.org/genproto/googleapis/api/metric"
)

// TestAlloyDBReplicationMetrics2261: a primary's standbys give
// replication/replicas by state and read pool, a secondary's
// maximum_secondary_lag and network_lag with its secondary_* labels; every
// instance has its version (a STRING gauge) and its mean connections over
// its serving nodes; a node's written tuples mirror its instance's.
func TestAlloyDBReplicationMetrics2261(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	now := t0
	db := func(ins int64) AlloyDBDatabase {
		return AlloyDBDatabase{Name: "app", Inserted: ins, Updated: 1, Deleted: 1}
	}
	primary := AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "primary", VCPUs: 2, Nodes: 1, Up: true,
		HasServer: true, NodeID: "n-primary", DatabaseVersion: "POSTGRES_16", ByState: map[string]int64{"active": 1, "idle": 3},
		Databases: []AlloyDBDatabase{db(10)},
		Standbys: []AlloyDBStandby{
			{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "pool", ApplicationName: "srv-pool", ClientAddr: "10.0.0.5", State: "streaming"},
			{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "pool", ApplicationName: "srv-pool-1", ClientAddr: "10.0.0.6", State: "catchup"},
			{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "pool", ApplicationName: "srv-pool-2", ClientAddr: "10.0.0.7", State: "streaming"},
			{Project: "p1", Location: "europe-west1", Cluster: "c2", Instance: "sec", Secondary: true, ApplicationName: "srv-sec",
				ClientAddr: "10.0.0.9", State: "streaming", FlushLagMs: 3, ReplayLagMs: 12},
		}}
	node := func(id string, conns int64, up bool) AlloyDBInstance {
		return AlloyDBInstance{NodeID: id, Up: up, HasServer: up, Replica: true, ByState: map[string]int64{"idle": conns}}
	}
	pool := AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "pool", ReadPool: true, VCPUs: 2, Nodes: 3, Up: true,
		DatabaseVersion: "POSTGRES_16", NodeReadings: []AlloyDBInstance{node("a", 4, true), node("b", 2, true), node("c", 0, false)}}
	src := &fakeAlloyDB{instances: []AlloyDBInstance{primary, pool}}
	b := NewAlloyDBBuiltin(src, func() time.Time { return now })
	b.Sample()
	p2 := primary
	p2.Databases = []AlloyDBDatabase{db(15)}
	src.instances = []AlloyDBInstance{p2, pool}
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
	last := func(ts *monitoringpb.TimeSeries) *monitoringpb.TypedValue {
		return ts.GetPoints()[len(ts.GetPoints())-1].GetValue()
	}

	reps := map[string]int64{}
	for _, s := range series(AlloyDBReplicas) {
		if s.GetResource().GetLabels()["instance_id"] != "primary" || s.GetMetricKind() != metricpb.MetricDescriptor_GAUGE {
			t.Errorf("replicas on %v", s.GetResource())
		}
		reps[s.GetMetric().GetLabels()["replica_instance_id"]+"/"+s.GetMetric().GetLabels()["state"]] = last(s).GetInt64Value()
	}
	if len(reps) != 2 || reps["pool/streaming"] != 2 || reps["pool/catchup"] != 1 {
		t.Errorf("replicas = %v, want pool streaming 2 and catchup 1 (no secondary)", reps)
	}
	for metric, want := range map[string]int64{AlloyDBSecondaryLag: 12, AlloyDBNetworkLag: 3} {
		ts := series(metric)
		if len(ts) != 1 {
			t.Fatalf("%s = %v", metric, ts)
		}
		l := ts[0].GetMetric().GetLabels()
		if last(ts[0]).GetInt64Value() != want || ts[0].GetResource().GetLabels()["instance_id"] != "primary" ||
			l["secondary_project"] != "p1" || l["secondary_location"] != "europe-west1" || l["secondary_cluster_id"] != "c2" ||
			l["secondary_instance_id"] != "sec" || l["application_name"] != "srv-sec" || l["client_addr"] != "10.0.0.9" {
			t.Errorf("%s = %v", metric, ts[0])
		}
	}
	vers := series(AlloyDBVersion)
	if len(vers) != 2 {
		t.Fatalf("version = %v", vers)
	}
	for _, s := range vers {
		if last(s).GetStringValue() != "POSTGRES_16" || s.GetValueType() != metricpb.MetricDescriptor_STRING {
			t.Errorf("version = %v", s)
		}
	}
	avg := map[string]float64{}
	for _, s := range series(AlloyDBAvgConnections) {
		avg[s.GetResource().GetLabels()["instance_id"]] = last(s).GetDoubleValue()
	}
	// The pool's two serving nodes have 6 connections; its down node is
	// not serving.
	if avg["primary"] != 4 || avg["pool"] != 3 {
		t.Errorf("average_connections = %v, want primary 4, pool 3", avg)
	}
	// Each node's own: the pool's nodes wrote none.
	written := map[string]int64{}
	for _, s := range series(AlloyDBNodeTuplesWritten) {
		if s.GetResource().GetType() != AlloyDBNodeResource {
			t.Errorf("node written_tuples_count on %v", s.GetResource())
		}
		written[s.GetResource().GetLabels()["node_id"]] = last(s).GetInt64Value()
	}
	if len(written) != 3 || written["n-primary"] != 5 || written["a"] != 0 || written["b"] != 0 {
		t.Errorf("node written_tuples_count = %v, want n-primary 5, a and b 0", written)
	}
	// The descriptors are Google's.
	ds := map[string]*metricpb.MetricDescriptor{}
	for _, d := range b.Descriptors("p1") {
		ds[d.GetType()] = d
	}
	if d := ds[AlloyDBVersion]; d == nil || d.GetValueType() != metricpb.MetricDescriptor_STRING || d.GetUnit() != "" ||
		d.GetDescription() != "The version of the Postgres database (e.g. POSTGRES_14, POSTGRES_15 etc)." {
		t.Errorf("version descriptor = %v", d)
	}
	if d := ds[AlloyDBNetworkLag]; d == nil || d.GetUnit() != "ms" || len(d.GetLabels()) != 6 || d.GetLabels()[0].GetKey() != "client_addr" {
		t.Errorf("network_lag descriptor = %v", d)
	}
	if d := ds[AlloyDBNodeTuplesWritten]; d == nil || d.GetMetricKind() != metricpb.MetricDescriptor_DELTA ||
		d.GetDescription() != "Number of rows written while processing the queries in the node since the last sample. Sampled every 60 seconds. After sampling, data is not visible for up to 60 seconds." {
		t.Errorf("node written_tuples_count descriptor = %v", d)
	}
	if ds[AlloyDBPrefix+"node/postgres/workload/distributed/tqf_query_count"] != nil {
		t.Error("tqf_query_count is served, but transparent query forwarding is not built")
	}
}
