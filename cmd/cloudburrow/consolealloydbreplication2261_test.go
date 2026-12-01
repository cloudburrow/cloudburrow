package main

import (
	"context"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/service/monitoring"
)

// TestConsoleAlloyDBReplicaCharts2261: a read pool view's Nodes and
// replication status is drawn from its primary's replication/replicas, a
// chart for each state its nodes are in, in Google's order, counting that
// pool's nodes alone; with no readings it is one empty chart.
func TestConsoleAlloyDBReplicaCharts2261(t *testing.T) {
	metrics, _, api := monitoringAdminFixture(t)
	primary := monitoring.AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "primary", Nodes: 1, Up: true,
		HasServer: true, Standbys: []monitoring.AlloyDBStandby{
			{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "pool", State: "streaming"},
			{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "pool", State: "streaming"},
			{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "pool", State: "catchup"},
			{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "other", State: "backup"},
		}}
	b := monitoring.NewAlloyDBBuiltin(&fakeAlloyDBSource{instances: []monitoring.AlloyDBInstance{primary}}, time.Now)
	api.AddBuiltin(b)
	b.Sample()
	psc := alloyDBScope{project: "p1", location: "us-central1", cluster: "c1", instance: "primary"}
	got := alloyDBReplicaSeries(context.Background(), metrics, psc, "pool")
	if len(got) != 2 || got[0].Label != "Nodes and replication status - catchup" || got[1].Label != "Nodes and replication status - streaming" {
		t.Fatalf("charts = %+v", got)
	}
	last := func(i int) float64 {
		for j := len(got[i].Points) - 1; j >= 0; j-- {
			if v := got[i].Points[j].Value; v != nil {
				return *v
			}
		}
		return -1
	}
	if last(0) != 1 || last(1) != 2 || got[0].Unit != "nodes" {
		t.Errorf("catchup %v, streaming %v (unit %q), want 1 and 2", last(0), last(1), got[0].Unit)
	}
	if none := alloyDBReplicaSeries(context.Background(), metrics, psc, "absent"); len(none) != 1 || none[0].Label != "Nodes and replication status" {
		t.Errorf("no readings = %+v", none)
	}
}
