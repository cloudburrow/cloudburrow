package monitoring

import (
	"testing"
	"time"

	metricpb "google.golang.org/genproto/googleapis/api/metric"
)

// TestAlloyDBTQFQueryCount2354: tqf_query_count's descriptor as Google
// publishes it; a node's counts since the last sample by status, every
// status each sample; none at the builtin's first sample, which has no
// interval; a node first read later (a cluster just made) counts from
// zero, as its server's counts start at zero; a server restarted (counts
// lower than before) counts from zero; a node without the library (a 14
// to 16 server) has none.
func TestAlloyDBTQFQueryCount2354(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	now := t0
	primary := func(c, f, d int64) AlloyDBInstance {
		return AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "primary", VCPUs: 2, Nodes: 1, Up: true,
			HasServer: true, NodeID: "n-primary", DatabaseVersion: "POSTGRES_17", HasTQF: true,
			TQF: map[string]int64{"completed": c, "fallback": f, "disqualified": d}}
	}
	old := AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c2", Instance: "primary", VCPUs: 2, Nodes: 1, Up: true,
		HasServer: true, NodeID: "n-old", DatabaseVersion: "POSTGRES_16"}
	src := &fakeAlloyDB{instances: []AlloyDBInstance{primary(3, 1, 7), old}}
	b := NewAlloyDBBuiltin(src, func() time.Time { return now })

	d := map[string]*metricpb.MetricDescriptor{}
	for _, x := range b.Descriptors("p1") {
		d[x.GetType()] = x
	}
	md := d[AlloyDBTQFQueries]
	if md == nil || md.GetType() != "alloydb.googleapis.com/node/postgres/workload/distributed/tqf_query_count" ||
		md.GetMetricKind() != metricpb.MetricDescriptor_DELTA || md.GetValueType() != metricpb.MetricDescriptor_INT64 || md.GetUnit() != "1" ||
		md.GetDisplayName() != "TQF query count" || len(md.GetLabels()) != 1 || md.GetLabels()[0].GetKey() != "status" ||
		md.GetMonitoredResourceTypes()[0] != AlloyDBNodeResource ||
		md.GetDescription() != "The cumulative count of queries handled by transparent query forwarding. Available on Postgres 16 and newer. "+
			"Sampled every 60 seconds. After sampling, data is not visible for up to 180 seconds." {
		t.Fatalf("descriptor = %v", md)
	}

	read := func() map[string][]int64 {
		t.Helper()
		ts, err := b.Series("p1", AlloyDBTQFQueries, t0.Add(-time.Hour), now)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string][]int64{}
		for _, s := range ts {
			if s.GetResource().GetType() != AlloyDBNodeResource || s.GetMetricKind() != metricpb.MetricDescriptor_DELTA {
				t.Errorf("tqf_query_count on %v (%v)", s.GetResource(), s.GetMetricKind())
			}
			if s.GetResource().GetLabels()["node_id"] != "n-primary" {
				continue
			}
			for _, p := range s.GetPoints() {
				out[s.GetMetric().GetLabels()["status"]] = append(out[s.GetMetric().GetLabels()["status"]], p.GetValue().GetInt64Value())
			}
		}
		return out
	}
	b.Sample()
	if got := read(); len(got) != 0 {
		t.Errorf("first sample = %v, want none (no interval yet)", got)
	}
	fresh := primary(4, 0, 1)
	fresh.Cluster, fresh.NodeID = "c3", "n-fresh"
	src.instances = []AlloyDBInstance{primary(8, 1, 9), old, fresh}
	now = t0.Add(time.Minute)
	b.Sample()
	got := read()
	if len(got) != 3 || got["completed"][0] != 5 || got["fallback"][0] != 0 || got["disqualified"][0] != 2 {
		t.Errorf("second sample = %v, want completed 5, fallback 0, disqualified 2", got)
	}
	// A node first read now (a cluster just made): its counts from zero.
	ts, _ := b.Series("p1", AlloyDBTQFQueries, t0.Add(-time.Hour), now)
	fromZero := map[string]int64{}
	for _, s := range ts {
		if s.GetResource().GetLabels()["node_id"] == "n-fresh" {
			fromZero[s.GetMetric().GetLabels()["status"]] += s.GetPoints()[0].GetValue().GetInt64Value()
		}
	}
	if len(fromZero) != 3 || fromZero["completed"] != 4 || fromZero["disqualified"] != 1 {
		t.Errorf("a node first read now = %v, want its counts from zero (completed 4, disqualified 1)", fromZero)
	}
	src.instances = []AlloyDBInstance{primary(8, 1, 9), old}
	// The server restarted: its counts start again.
	src.instances = []AlloyDBInstance{primary(2, 0, 1), old}
	now = t0.Add(2 * time.Minute)
	b.Sample()
	got = read()
	if n := len(got["completed"]); n != 2 || got["completed"][n-1] != 2 || got["disqualified"][n-1] != 1 {
		t.Errorf("after a restart = %v, want completed 2 and disqualified 1 last", got)
	}
}
