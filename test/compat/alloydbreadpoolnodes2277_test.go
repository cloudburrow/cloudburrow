//go:build compat

package compat

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/alloydbconn"
	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestAlloyDBReadPoolNodes2277 (#2277): a read pool of more than one node
// runs a server per node, as Google runs a VM per node. The official
// AlloyDB client creates a Private Service Connect cluster (whose
// instances each have a DNS name, on any host) with a two-node read pool, whose instance.nodes has
// two node IDs; the official Go connector's connections to the pool's
// one instance are handed to both nodes' servers in turn (each server's
// own pg_postmaster_start_time), each serving the primary's rows; the
// official Cloud Monitoring client reads node/cpu/usage_time and
// node/postgres/uptime for each node by its node_id, and instance/postgres/instances has two nodes up; then
// UpdateInstance scales node_count to 3 (a third server joins, the pool
// READY throughout) and down to 1 (every connection then reaches the one
// node left).
//
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/UpdateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/GetInstance, google.monitoring.v3.MetricService/ListTimeSeries
func TestAlloyDBReadPoolNodes2277(t *testing.T) {
	h := New(t)
	c := alloyDBClients(t, h)["grpc"]
	mc, err := monitoring.NewMetricClient(h.Context(), option.WithEndpoint(h.Endpoint(envSQLMonitoring)), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	project := h.Project()
	loc := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("rp-%d", time.Now().UnixNano()%1e6)
	name := loc + "/clusters/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteCluster(context.Background(), &alloydbpb.DeleteClusterRequest{Name: name, Force: true}); err == nil {
			_ = op.Wait(alloyDBWait(t))
		}
	})
	ctx := alloyDBWait(t)
	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &alloydbpb.Cluster{
		PscConfig:   &alloydbpb.Cluster_PscConfig{PscEnabled: true},
		InitialUser: &alloydbpb.UserPassword{User: "postgres", Password: "burrow-pw"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatal(err)
	}
	iop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: name, InstanceId: "primary", Instance: &alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}}})
	if err != nil {
		t.Fatal(err)
	}
	primary, err := waitLRO(ctx, iop)
	if err != nil {
		t.Fatal(err)
	}
	d := alloyDBDialer(t, h)
	pg := alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw", alloydbconn.WithPSC())
	if _, err := pg.Exec(ctx, "CREATE TABLE nodes_items (id int PRIMARY KEY); INSERT INTO nodes_items SELECT generate_series(1, 7)"); err != nil {
		t.Fatal(err)
	}

	ctx = alloyDBWait(t)
	iop, err = c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: name, InstanceId: "pool", Instance: &alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_READ_POOL, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
		ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 2}}})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := waitLRO(ctx, iop)
	if err != nil {
		t.Fatal(err)
	}
	nodeIDs := func(in *alloydbpb.Instance) []string {
		var out []string
		for _, n := range in.GetNodes() {
			out = append(out, n.GetId())
		}
		return out
	}
	ids := nodeIDs(pool)
	if len(ids) != 2 || ids[0] == ids[1] || pool.GetState() != alloydbpb.Instance_READY {
		t.Fatalf("the two-node pool = %v, nodes %v", pool.GetState(), ids)
	}

	// servers are the distinct servers n new connections to the pool
	// reach, each counting the primary's rows: a server is told apart by
	// its start time (every connection comes from its tunnel, so
	// inet_server_addr is the loopback address on each).
	servers := func(n int) []string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		seen := map[string]bool{}
		for i := 0; i < n; i++ {
			conn := alloyDBConn(ctx, t, d, pool.GetName(), "postgres", "burrow-pw", alloydbconn.WithPSC())
			var addr string
			var rows int
			deadline := time.Now().Add(2 * time.Minute)
			for {
				err := conn.QueryRow(ctx, "SELECT pg_postmaster_start_time()::text, (SELECT count(*) FROM nodes_items)").Scan(&addr, &rows)
				if err == nil && rows == 7 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("a pool connection: %d rows, %v", rows, err)
				}
				// A node that has just joined may not have replayed the
				// table yet.
				time.Sleep(2 * time.Second)
			}
			_ = conn.Close(ctx)
			seen[addr] = true
		}
		var out []string
		for a := range seen {
			out = append(out, a)
		}
		sort.Strings(out)
		return out
	}
	if got := servers(4); len(got) != 2 {
		t.Fatalf("four connections to the two-node pool reached %v, want both nodes", got)
	}

	// Each node's series, by its node_id.
	read := func(metric string) []*monitoringpb.TimeSeries {
		t.Helper()
		now := time.Now()
		it := mc.ListTimeSeries(ctx, &monitoringpb.ListTimeSeriesRequest{Name: "projects/" + project,
			Filter: fmt.Sprintf(`metric.type = "alloydb.googleapis.com/%s" AND resource.labels.cluster_id = %q AND resource.labels.instance_id = "pool"`,
				metric, id),
			Interval: &monitoringpb.TimeInterval{StartTime: timestamppb.New(now.Add(-time.Hour)), EndTime: timestamppb.New(now.Add(time.Minute))},
			View:     monitoringpb.ListTimeSeriesRequest_FULL})
		var out []*monitoringpb.TimeSeries
		for {
			ts, err := it.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				t.Fatalf("ListTimeSeries %s: %v", metric, err)
			}
			out = append(out, ts)
		}
		return out
	}
	byNode := func(metric string) map[string]*monitoringpb.TimeSeries {
		out := map[string]*monitoringpb.TimeSeries{}
		for _, ts := range read(metric) {
			if ts.GetResource().GetType() == "alloydb.googleapis.com/InstanceNode" {
				out[ts.GetResource().GetLabels()["node_id"]] = ts
			}
		}
		return out
	}
	ctx = alloyDBWait(t)
	var cpu map[string]*monitoringpb.TimeSeries
	for deadline := time.Now().Add(4 * time.Minute); ; {
		cpu = byNode("node/cpu/usage_time")
		if len(cpu) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("node/cpu/usage_time's nodes = %v after 4 minutes, want %v", nodeKeys(cpu), ids)
		}
		time.Sleep(10 * time.Second)
	}
	for _, nid := range ids {
		ts := cpu[nid]
		if ts == nil {
			t.Fatalf("node/cpu/usage_time has no series for node %s: %v", nid, nodeKeys(cpu))
		}
		for _, p := range ts.GetPoints() {
			if v := p.GetValue().GetDoubleValue(); v < 0 || v > 100 {
				t.Errorf("node %s's CPU usage = %v", nid, v)
			}
		}
	}
	up := byNode("node/postgres/uptime")
	for _, nid := range ids {
		ts := up[nid]
		if ts == nil || ts.GetPoints()[0].GetValue().GetDoubleValue() != 1 {
			t.Errorf("node %s's node/postgres/uptime = %v", nid, ts)
		}
	}
	for _, ts := range read("instance/postgres/instances") {
		want := map[string]int64{"up": 2, "down": 0}[ts.GetMetric().GetLabels()["status"]]
		if v := ts.GetPoints()[0].GetValue().GetInt64Value(); v != want {
			t.Errorf("instance/postgres/instances %s = %d, want %d", ts.GetMetric().GetLabels()["status"], v, want)
		}
	}

	// Scaling node_count up adds a node; down leaves one.
	scale := func(n int32) *alloydbpb.Instance {
		t.Helper()
		ctx := alloyDBWait(t)
		op, err := c.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: pool.GetName(),
			ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: n}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"read_pool_config.node_count"}}})
		if err != nil {
			t.Fatal(err)
		}
		if in, err := c.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: pool.GetName()}); err != nil || in.GetState() != alloydbpb.Instance_READY {
			t.Errorf("while scaling: %v, %v", in.GetState(), err)
		}
		in, err := waitLRO(ctx, op)
		if err != nil {
			t.Fatal(err)
		}
		if got := nodeIDs(in); len(got) != int(n) || in.GetState() != alloydbpb.Instance_READY {
			t.Fatalf("after scaling to %d: %v, nodes %v", n, in.GetState(), got)
		}
		return in
	}
	three := scale(3)
	if got := nodeIDs(three); got[0] != ids[0] || got[1] != ids[1] {
		t.Errorf("scaling up renamed the nodes: %v, were %v", got, ids)
	}
	if got := servers(6); len(got) != 3 {
		t.Fatalf("six connections to the three-node pool reached %v, want three nodes", got)
	}
	scale(1)
	if got := servers(3); len(got) != 1 {
		t.Fatalf("three connections to the one-node pool reached %v, want one node", got)
	}
}

func nodeKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
