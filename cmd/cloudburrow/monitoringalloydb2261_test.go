package main

import (
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"

	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
	"github.com/cloudburrow/cloudburrow/internal/service/monitoring"
)

// TestAlloyDBStandbys2261: a server's WAL senders are named by the
// standby's server: a read pool node of its cluster, or a secondary
// cluster's instance; another cluster's read pool, the instance itself and
// a client's own WAL sender are left out.
func TestAlloyDBStandbys2261(t *testing.T) {
	mk := func(project, cluster, inst string, typ alloydbpb.Instance_InstanceType, servers ...string) alloydb.MetricInstance {
		return alloydb.MetricInstance{Name: "projects/" + project + "/locations/us-central1/clusters/" + cluster + "/instances/" + inst,
			Project: project, Location: "us-central1", Cluster: cluster, Instance: inst, Type: typ, Servers: servers}
	}
	primary := mk("p", "c1", "primary", alloydbpb.Instance_PRIMARY, "s-primary")
	byServer := map[string]alloydb.MetricInstance{}
	for _, mi := range []alloydb.MetricInstance{primary, mk("p", "c1", "pool", alloydbpb.Instance_READ_POOL, "s-pool", "s-pool-1"),
		mk("p", "c2", "sec", alloydbpb.Instance_SECONDARY, "s-sec"), mk("p", "c2", "secpool", alloydbpb.Instance_READ_POOL, "s-secpool")} {
		for _, s := range mi.Servers {
			byServer[s] = mi
		}
	}
	in := []monitoring.AlloyDBStandby{{ApplicationName: "s-pool", State: "streaming"}, {ApplicationName: "s-pool-1", State: "backup"},
		{ApplicationName: "s-sec", State: "streaming", ClientAddr: "10.1.2.3", ReplayLagMs: 7}, {ApplicationName: "s-secpool", State: "streaming"},
		{ApplicationName: "s-primary"}, {ApplicationName: "pg_receivewal", State: "streaming"}}
	got := alloyDBStandbys(primary, in, byServer)
	if len(got) != 3 {
		t.Fatalf("standbys = %+v", got)
	}
	if g := got[0]; g.Instance != "pool" || g.Secondary || g.State != "streaming" {
		t.Errorf("[0] = %+v", g)
	}
	if g := got[1]; g.Instance != "pool" || g.State != "backup" {
		t.Errorf("[1] = %+v", g)
	}
	if g := got[2]; g.Instance != "sec" || !g.Secondary || g.Cluster != "c2" || g.ClientAddr != "10.1.2.3" || g.ReplayLagMs != 7 {
		t.Errorf("[2] = %+v", g)
	}
}
