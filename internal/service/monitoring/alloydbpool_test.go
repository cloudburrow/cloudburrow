package monitoring

import (
	"strings"
	"testing"
	"time"

	metricpb "google.golang.org/genproto/googleapis/api/metric"
)

// TestAlloyDBPoolMetrics2261: each pooler's figures give the four
// database/conn_pool GAUGEs on the database's resource, labelled with
// the pooler; a read pool's nodes' poolers are series of their own, not
// combined; the descriptors are Google's, with no sampling sentence.
func TestAlloyDBPoolMetrics2261(t *testing.T) {
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	primary := AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "primary", VCPUs: 4, Nodes: 1, Up: true,
		Pools: []AlloyDBPool{
			{Pooler: "1", Database: "app", Pools: 2, ClientActive: 3, ClientWaiting: 1, ServerActive: 2, ServerIdle: 4, AvgWaitUs: 1500},
			{Pooler: "authproxy_pooler1", Database: "app", Pools: 1, ClientActive: 1, ServerIdle: 1},
		}}
	node := func(id, pooler string, active int64) AlloyDBInstance {
		return AlloyDBInstance{NodeID: id, Up: true, Pools: []AlloyDBPool{{Pooler: pooler, Database: "app", Pools: 1, ClientActive: active}}}
	}
	pool := AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "pool", ReadPool: true, VCPUs: 2, Nodes: 2, Up: true,
		NodeReadings: []AlloyDBInstance{node("a", "1", 5), node("b", "2", 7)}}
	b := NewAlloyDBBuiltin(&fakeAlloyDB{instances: []AlloyDBInstance{primary, pool}}, func() time.Time { return now })
	b.Sample()

	got := map[string]int64{}
	for _, metric := range []string{AlloyDBPoolClientConns, AlloyDBPoolServerConns, AlloyDBPoolNumPools, AlloyDBPoolClientAvgWait} {
		ts, err := b.Series("p1", metric, now.Add(-time.Hour), now)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range ts {
			r := s.GetResource()
			if r.GetType() != AlloyDBDatabaseResource || r.GetLabels()["database"] != "app" || s.GetMetricKind() != metricpb.MetricDescriptor_GAUGE {
				t.Errorf("%s on %v (%v)", metric, r, s.GetMetricKind())
			}
			l := s.GetMetric().GetLabels()
			got[metric[len(AlloyDBPrefix):]+"/"+r.GetLabels()["instance_id"]+"/"+l["pooler"]+"/"+l["status"]] = s.GetPoints()[0].GetValue().GetInt64Value()
		}
	}
	want := map[string]int64{
		"database/conn_pool/client_connections/primary/1/ACTIVE":                         3,
		"database/conn_pool/client_connections/primary/1/WAITING":                        1,
		"database/conn_pool/server_connections/primary/1/ACTIVE":                         2,
		"database/conn_pool/server_connections/primary/1/IDLE":                           4,
		"database/conn_pool/num_pools/primary/1/":                                        2,
		"database/conn_pool/client_connections_avg_wait_time/primary/1/":                 1500,
		"database/conn_pool/client_connections/primary/authproxy_pooler1/ACTIVE":         1,
		"database/conn_pool/client_connections/primary/authproxy_pooler1/WAITING":        0,
		"database/conn_pool/server_connections/primary/authproxy_pooler1/ACTIVE":         0,
		"database/conn_pool/server_connections/primary/authproxy_pooler1/IDLE":           1,
		"database/conn_pool/num_pools/primary/authproxy_pooler1/":                        1,
		"database/conn_pool/client_connections_avg_wait_time/primary/authproxy_pooler1/": 0,
		"database/conn_pool/client_connections/pool/1/ACTIVE":                            5,
		"database/conn_pool/client_connections/pool/2/ACTIVE":                            7,
	}
	for k, v := range want {
		if g, ok := got[k]; !ok || g != v {
			t.Errorf("%s = %d (%v), want %d", k, g, ok, v)
		}
	}

	for _, d := range b.Descriptors("p1") {
		switch d.GetType() {
		case AlloyDBPoolClientConns, AlloyDBPoolServerConns:
			if len(d.GetLabels()) != 2 || d.GetLabels()[0].GetKey() != "status" || d.GetLabels()[1].GetKey() != "pooler" {
				t.Errorf("%s labels = %v", d.GetType(), d.GetLabels())
			}
		case AlloyDBPoolNumPools, AlloyDBPoolClientAvgWait:
			if len(d.GetLabels()) != 1 || d.GetLabels()[0].GetKey() != "pooler" {
				t.Errorf("%s labels = %v", d.GetType(), d.GetLabels())
			}
		default:
			continue
		}
		if d.GetMonitoredResourceTypes()[0] != AlloyDBDatabaseResource || d.GetDescription() == "" ||
			!strings.HasSuffix(d.GetDescription(), ".") || strings.Contains(d.GetDescription(), "Sampled") {
			t.Errorf("%s descriptor = %v", d.GetType(), d)
		}
	}
}
