package main

import (
	"context"
	"testing"
	"time"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"

	"github.com/cloudburrow/cloudburrow/internal/service/monitoring"
)

type fakeAlloyDBSource struct{ instances []monitoring.AlloyDBInstance }

func (f *fakeAlloyDBSource) AlloyDBSample() ([]monitoring.AlloyDBCluster, []monitoring.AlloyDBInstance) {
	return nil, f.instances
}

// TestConsoleAlloyDBNodeCharts2277: System insights draws a read pool of
// more than one node's Node CPU usage and Node database availability once
// per node, each named by its node ID and drawn from that node's series
// alone; a one-node instance keeps one chart of each.
func TestConsoleAlloyDBNodeCharts2277(t *testing.T) {
	metrics, _, api := monitoringAdminFixture(t)
	node := func(id string, up bool) monitoring.AlloyDBInstance {
		return monitoring.AlloyDBInstance{NodeID: id, Up: up}
	}
	src := &fakeAlloyDBSource{instances: []monitoring.AlloyDBInstance{{Project: "p1", Location: "us-central1", Cluster: "c1",
		Instance: "pool", ReadPool: true, VCPUs: 2, Nodes: 2, NodeReadings: []monitoring.AlloyDBInstance{node("pool-a0", true), node("pool-a1", false)}}}}
	b := monitoring.NewAlloyDBBuiltin(src, time.Now)
	api.AddBuiltin(b)
	b.Sample()
	in := &alloydbpb.Instance{Name: "projects/p1/locations/us-central1/clusters/c1/instances/pool", InstanceType: alloydbpb.Instance_READ_POOL,
		ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 2},
		Nodes:          []*alloydbpb.Instance_Node{{Id: "pool-a0"}, {Id: "pool-a1"}}}
	sc := alloyDBScope{project: "p1", location: "us-central1", cluster: "c1", instance: "pool"}
	got := alloyDBNodeSeries(context.Background(), metrics, sc, in)
	want := []string{"Node CPU usage - pool-a0", "Node CPU usage - pool-a1", "Node database availability - pool-a0", "Node database availability - pool-a1"}
	if len(got) != len(want) {
		t.Fatalf("node charts = %+v", got)
	}
	last := func(i int) *float64 {
		for j := len(got[i].Points) - 1; j >= 0; j-- {
			if got[i].Points[j].Value != nil {
				return got[i].Points[j].Value
			}
		}
		return nil
	}
	for i, w := range want {
		if got[i].Label != w || got[i].Unavailable != "" {
			t.Errorf("chart %d = %q (%s), want %q", i, got[i].Label, got[i].Unavailable, w)
		}
	}
	if v := last(2); v == nil || *v != 1 {
		t.Errorf("pool-a0's availability = %v, want 1", v)
	}
	if v := last(3); v == nil || *v != 0 {
		t.Errorf("pool-a1's availability = %v, want 0", v)
	}
	in.ReadPoolConfig.NodeCount, in.Nodes = 1, in.Nodes[:1]
	if one := alloyDBNodeSeries(context.Background(), metrics, sc, in); len(one) != 2 || one[0].Label != "Node CPU usage" {
		t.Errorf("one node's charts = %+v", one)
	}
}
