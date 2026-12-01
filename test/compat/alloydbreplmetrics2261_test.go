//go:build compat

package compat

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestAlloyDBReplicationMetrics2261 (#2261): AlloyDB's last metric
// families with a local reading, through the official AlloyDB and Cloud
// Monitoring clients. A cluster's primary with a one-node read pool, and
// a secondary cluster in another region with its secondary instance:
//   - instance/postgres/replication/replicas on the primary: the read
//     pool's node, streaming, by replica_instance_id (the secondary is not
//     a read replica);
//   - replication/maximum_secondary_lag and network_lag on the primary,
//     labelled with the secondary's project, location, cluster and
//     instance and its WAL receiver's application_name and client_addr;
//   - instance/postgresql/version, a STRING gauge, the cluster's
//     database_version, on every instance;
//   - instance/postgres/average_connections, a DOUBLE gauge;
//   - node/postgres/written_tuples_count on the primary's node after an
//     INSERT;
//   - the six descriptors as Google publishes them, and none for
//     tqf_query_count (transparent query forwarding, #2354);
//   - observability_config.enabled (advanced query insights, #2353) is
//     refused with UNIMPLEMENTED on update and on create.
//
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateSecondaryCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateSecondaryInstance, google.cloud.alloydb.v1.AlloyDBAdmin/UpdateInstance, google.monitoring.v3.MetricService/ListTimeSeries, google.monitoring.v3.MetricService/GetMetricDescriptor
func TestAlloyDBReplicationMetrics2261(t *testing.T) {
	h := New(t)
	clients := alloyDBClients(t, h)
	c := clients["grpc"]
	mc, err := monitoring.NewMetricClient(h.Context(), option.WithEndpoint(h.Endpoint(envSQLMonitoring)), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	project := h.Project()

	// The descriptors, as Google publishes them
	// (docs.cloud.google.com/monitoring/api/metrics_gcp_a_b, re-read 2026-12-01).
	for typ, want := range map[string]string{
		"instance/postgres/replication/replicas":              "GAUGE INT64 1 state,replica_instance_id alloydb.googleapis.com/Instance",
		"instance/postgres/replication/maximum_secondary_lag": "GAUGE INT64 ms application_name,client_addr,secondary_project,secondary_location,secondary_cluster_id,secondary_instance_id alloydb.googleapis.com/Instance",
		"instance/postgres/replication/network_lag":           "GAUGE INT64 ms client_addr,application_name,secondary_project,secondary_location,secondary_cluster_id,secondary_instance_id alloydb.googleapis.com/Instance",
		"instance/postgres/average_connections":               "GAUGE DOUBLE 1  alloydb.googleapis.com/Instance",
		"instance/postgresql/version":                         "GAUGE STRING   alloydb.googleapis.com/Instance",
		"node/postgres/written_tuples_count":                  "DELTA INT64 1  alloydb.googleapis.com/InstanceNode",
	} {
		md, err := mc.GetMetricDescriptor(ctx, &monitoringpb.GetMetricDescriptorRequest{
			Name: "projects/" + project + "/metricDescriptors/alloydb.googleapis.com/" + typ})
		if err != nil {
			t.Errorf("descriptor %s: %v", typ, err)
			continue
		}
		var keys []string
		for _, l := range md.GetLabels() {
			keys = append(keys, l.GetKey())
		}
		if got := fmt.Sprintf("%s %s %s %s %s", md.GetMetricKind(), md.GetValueType(), md.GetUnit(), strings.Join(keys, ","),
			strings.Join(md.GetMonitoredResourceTypes(), ",")); got != want {
			t.Errorf("descriptor %s = %q, want %q", typ, got, want)
		}
	}
	if _, err := mc.GetMetricDescriptor(ctx, &monitoringpb.GetMetricDescriptorRequest{
		Name: "projects/" + project + "/metricDescriptors/alloydb.googleapis.com/node/postgres/workload/distributed/tqf_query_count"}); alloyDBCode(err) != codes.NotFound {
		t.Errorf("tqf_query_count's descriptor: %v, want NOT_FOUND (transparent query forwarding is not built)", err)
	}

	pname, pinst := alloyDBCluster(ctx, t, h, c, "us-central1", "rm", nil)
	pid := pname[strings.LastIndex(pname, "/")+1:]
	// Advanced query insights are refused (#2353), on update and create.
	_, err = c.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: pinst.GetName(),
		ObservabilityConfig: &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true)}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"observability_config.enabled"}}})
	if alloyDBCode(err) != codes.Unimplemented {
		t.Errorf("observability_config.enabled on update: %v, want UNIMPLEMENTED", err)
	}
	if _, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: pname, InstanceId: "obs", Instance: &alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_READ_POOL, ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 1},
		ObservabilityConfig: &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true)}}}); alloyDBCode(err) != codes.Unimplemented {
		t.Errorf("observability_config.enabled on create: %v, want UNIMPLEMENTED", err)
	}

	rop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: pname, InstanceId: "pool", Instance: &alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_READ_POOL, ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 1},
		MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, rop); err != nil {
		t.Fatal(err)
	}
	sloc := "projects/" + project + "/locations/us-east1"
	sid := fmt.Sprintf("rms-%d", time.Now().UnixNano()%1e6)
	sname := sloc + "/clusters/" + sid
	sop, err := c.CreateSecondaryCluster(ctx, &alloydbpb.CreateSecondaryClusterRequest{Parent: sloc, ClusterId: sid, Cluster: &alloydbpb.Cluster{
		NetworkConfig:   &alloydbpb.Cluster_NetworkConfig{Network: "projects/" + project + "/global/networks/default"},
		SecondaryConfig: &alloydbpb.Cluster_SecondaryConfig{PrimaryClusterName: pname}}})
	if err != nil {
		t.Fatal(err)
	}
	sc, err := waitLRO(ctx, sop)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { alloyDBDelete(t, clients["grpc"], sname) })
	siop, err := c.CreateSecondaryInstance(ctx, &alloydbpb.CreateSecondaryInstanceRequest{Parent: sname, InstanceId: "secondary", Instance: &alloydbpb.Instance{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, siop); err != nil {
		t.Fatal(err)
	}
	pg := alloyDBConn(ctx, t, alloyDBDialer(t, h), pinst.GetName(), "postgres", "burrow-pw")

	read := func(metric, filter string) []*monitoringpb.TimeSeries {
		t.Helper()
		now := time.Now()
		it := mc.ListTimeSeries(ctx, &monitoringpb.ListTimeSeriesRequest{Name: "projects/" + project,
			Filter:   fmt.Sprintf(`metric.type = "alloydb.googleapis.com/%s" AND %s`, metric, filter),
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
	onPrimary := fmt.Sprintf(`resource.labels.cluster_id = %q AND resource.labels.instance_id = "primary"`, pid)
	last := func(ts *monitoringpb.TimeSeries) *monitoringpb.TypedValue { return ts.GetPoints()[0].GetValue() }

	// The sampler reads a minute apart (sooner when read): wait for the
	// read pool's node and the secondary to be streaming, and for a
	// sample of the primary's INSERTs.
	var reps, secLag, netLag []*monitoringpb.TimeSeries
	written := int64(0)
	for deadline, i := time.Now().Add(5*time.Minute), 0; ; i++ {
		alloyDBExec(ctx, t, pg, "CREATE TABLE IF NOT EXISTS rm_items (id int PRIMARY KEY)",
			fmt.Sprintf("INSERT INTO rm_items SELECT n FROM generate_series(%d, %d) AS n", i*10+1, i*10+10))
		reps = nil
		for _, ts := range read("instance/postgres/replication/replicas", onPrimary) {
			if l := ts.GetMetric().GetLabels(); l["replica_instance_id"] == "pool" && l["state"] == "streaming" && last(ts).GetInt64Value() == 1 {
				reps = append(reps, ts)
			}
		}
		secLag = read("instance/postgres/replication/maximum_secondary_lag", onPrimary)
		netLag = read("instance/postgres/replication/network_lag", onPrimary)
		written = 0
		for _, ts := range read("node/postgres/written_tuples_count", onPrimary) {
			for _, p := range ts.GetPoints() {
				written += p.GetValue().GetInt64Value()
			}
		}
		if len(reps) == 1 && len(secLag) == 1 && len(netLag) == 1 && written > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("in 5 minutes: replicas %v, maximum_secondary_lag %v, network_lag %v, node written tuples %d", reps, secLag, netLag, written)
		}
		time.Sleep(15 * time.Second)
	}
	for _, ts := range read("instance/postgres/replication/replicas", onPrimary) {
		if ts.GetMetric().GetLabels()["replica_instance_id"] != "pool" {
			t.Errorf("replicas names %v, want the read pool alone (the secondary is no read replica)", ts.GetMetric().GetLabels())
		}
	}
	for name, ts := range map[string]*monitoringpb.TimeSeries{"maximum_secondary_lag": secLag[0], "network_lag": netLag[0]} {
		l := ts.GetMetric().GetLabels()
		if l["secondary_project"] != project || l["secondary_location"] != "us-east1" || l["secondary_cluster_id"] != sid ||
			l["secondary_instance_id"] != "secondary" || l["application_name"] == "" || l["client_addr"] == "" ||
			ts.GetResource().GetType() != "alloydb.googleapis.com/Instance" {
			t.Errorf("%s = %v on %v", name, l, ts.GetResource())
		}
		if v := last(ts).GetInt64Value(); v < 0 {
			t.Errorf("%s = %d ms", name, v)
		}
	}
	for _, inst := range []struct{ cluster, instance string }{{pid, "primary"}, {pid, "pool"}, {sid, "secondary"}} {
		ts := read("instance/postgresql/version", fmt.Sprintf(`resource.labels.cluster_id = %q AND resource.labels.instance_id = %q`, inst.cluster, inst.instance))
		if len(ts) != 1 || ts[0].GetValueType().String() != "STRING" || last(ts[0]).GetStringValue() != sc.GetDatabaseVersion().String() {
			t.Errorf("%s/%s's version = %v, want %s", inst.cluster, inst.instance, ts, sc.GetDatabaseVersion())
		}
	}
	if ts := read("instance/postgres/average_connections", onPrimary); len(ts) != 1 || last(ts[0]).GetDoubleValue() < 1 {
		t.Errorf("the primary's average_connections = %v, want at least this test's connection", ts)
	}
}
