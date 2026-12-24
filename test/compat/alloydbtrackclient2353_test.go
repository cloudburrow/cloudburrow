//go:build compat

package compat

import (
	"context"
	"fmt"
	"testing"
	"time"

	alloydbbeta "cloud.google.com/go/alloydb/apiv1beta"
	betapb "cloud.google.com/go/alloydb/apiv1beta/alloydbpb"
	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// alloyDBBetaClients are the official v1beta AlloyDB clients, over gRPC
// and REST.
func alloyDBBetaClients(t *testing.T, h *Harness) map[string]*alloydbbeta.AlloyDBAdminClient {
	t.Helper()
	addr := h.Endpoint(EnvAlloyDB)
	ctx := h.Context()
	g, err := alloydbbeta.NewAlloyDBAdminClient(ctx, option.WithEndpoint(addr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	r, err := alloydbbeta.NewAlloyDBAdminRESTClient(ctx, option.WithEndpoint("http://"+addr), instanceREST())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close(); _ = r.Close() })
	return map[string]*alloydbbeta.AlloyDBAdminClient{"grpc": g, "rest": r}
}

// TestAlloyDBTrackClientAddress2353 (#2353): v1beta's
// observability_config.track_client_address and
// assistive_experiences_enabled through the official v1beta AlloyDB
// client over gRPC and REST, the Go connector and the official Cloud
// Monitoring client (docs re-read 2026-12-02:
// https://docs.cloud.google.com/alloydb/docs/using-advanced-query-insights,
// "Enable to track client IP addresses and analyze that data"):
//   - a PostgreSQL 18 primary created through v1beta with advanced query
//     insights, track_client_address and assistive_experiences_enabled on,
//     and query_insights_config's record_client_address off: both read
//     back over gRPC and REST, and its Query insights record the
//     connector's client address (aggregate/execution_time's client_addr);
//   - track_client_address off by its update_mask path over REST: no
//     restart, assistive_experiences_enabled kept, and the executions
//     after it carry no client address.
//
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/GetInstance, google.cloud.alloydb.v1.AlloyDBAdmin/UpdateInstance, google.monitoring.v3.MetricService/ListTimeSeries
func TestAlloyDBTrackClientAddress2353(t *testing.T) {
	h := New(t)
	v1 := alloyDBClients(t, h)["grpc"] // skips without CLOUDBURROW_TEST_ALLOYDB
	clients := alloyDBBetaClients(t, h)
	c, rest := clients["grpc"], clients["rest"]
	mc, err := monitoring.NewMetricClient(h.Context(), option.WithEndpoint(h.Endpoint(envSQLMonitoring)), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	project := h.Project()
	loc := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("tca-%d", time.Now().UnixNano()%1e6)
	cname := loc + "/clusters/" + id
	alloyDBPeered(t, h, project)
	op, err := c.CreateCluster(ctx, &betapb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &betapb.Cluster{
		NetworkConfig:   &betapb.Cluster_NetworkConfig{Network: "projects/" + project + "/global/networks/default"},
		DatabaseVersion: betapb.DatabaseVersion_POSTGRES_18,
		InitialUser:     &betapb.UserPassword{User: "postgres", Password: "burrow-pw"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { alloyDBDelete(t, v1, cname) })
	iop, err := c.CreateInstance(ctx, &betapb.CreateInstanceRequest{Parent: cname, InstanceId: "primary", Instance: alloyDBPublicBeta(&betapb.Instance{
		InstanceType: betapb.Instance_PRIMARY, MachineConfig: &betapb.Instance_MachineConfig{CpuCount: 2},
		QueryInsightsConfig: &betapb.Instance_QueryInsightsInstanceConfig{RecordClientAddress: proto.Bool(false), QueryStringLength: 1024},
		ObservabilityConfig: &betapb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true), TrackClientAddress: proto.Bool(true),
			AssistiveExperiencesEnabled: proto.Bool(true)}})})
	if err != nil {
		t.Fatal(err)
	}
	in, err := iop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	name := in.GetName()
	for transport, cl := range clients {
		got, err := cl.GetInstance(ctx, &betapb.GetInstanceRequest{Name: name})
		o := got.GetObservabilityConfig()
		if err != nil || !o.GetEnabled() || o.TrackClientAddress == nil || !o.GetTrackClientAddress() || !o.GetAssistiveExperiencesEnabled() ||
			got.GetQueryInsightsConfig().GetRecordClientAddress() {
			t.Errorf("%s v1beta GetInstance: %v, %v (%v)", transport, o, got.GetQueryInsightsConfig(), err)
		}
	}

	// client_addr of the instance's executions since a time.
	addrs := func(since time.Time) map[string]bool {
		t.Helper()
		filter := fmt.Sprintf(`metric.type = "alloydb.googleapis.com/database/postgresql/insights/aggregate/execution_time" AND `+
			`resource.labels.cluster_id = %q AND resource.labels.instance_id = "primary"`, id)
		it := mc.ListTimeSeries(ctx, &monitoringpb.ListTimeSeriesRequest{Name: "projects/" + project, Filter: filter,
			Interval: &monitoringpb.TimeInterval{StartTime: timestamppb.New(since), EndTime: timestamppb.New(time.Now())}})
		out := map[string]bool{}
		for {
			ts, err := it.Next()
			if err == iterator.Done {
				return out
			}
			if err != nil {
				t.Fatalf("ListTimeSeries: %v", err)
			}
			if len(ts.GetPoints()) > 0 {
				out[ts.GetMetric().GetLabels()["client_addr"]] = true
			}
		}
	}
	pg := alloyDBConn(ctx, t, alloyDBDialer(t, h), name, "postgres", "burrow-pw")
	alloyDBExec(ctx, t, pg, "CREATE TABLE tca_items (id int PRIMARY KEY, name text)")
	work := func(i int) {
		alloyDBExec(ctx, t, pg, fmt.Sprintf("INSERT INTO tca_items SELECT n, 'item-' || n FROM generate_series(%d, %d) AS n", i*20+1, i*20+20),
			"SELECT count(*) FROM tca_items WHERE name LIKE 'item-1%'")
	}
	start := time.Now()
	recorded := ""
	for deadline, i := time.Now().Add(4*time.Minute), 0; recorded == ""; i++ {
		work(i)
		for a := range addrs(start) {
			if a != "" {
				recorded = a
			}
		}
		if recorded != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("with track_client_address on no execution carries a client address: %v", addrs(start))
		}
		time.Sleep(10 * time.Second)
	}
	t.Logf("client address recorded: %s", recorded)

	// Off, by its own path over REST: no restart, the rest kept.
	uop, err := rest.UpdateInstance(ctx, &betapb.UpdateInstanceRequest{Instance: &betapb.Instance{Name: name,
		ObservabilityConfig: &betapb.Instance_ObservabilityInstanceConfig{TrackClientAddress: proto.Bool(false)}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"observability_config.track_client_address"}}})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := c.GetInstance(ctx, &betapb.GetInstanceRequest{Name: name}); err != nil || got.GetState() != betapb.Instance_READY {
		t.Errorf("after track_client_address the instance is %v (%v), want READY: no restart", got.GetState(), err)
	}
	got, err := uop.Wait(ctx)
	if o := got.GetObservabilityConfig(); err != nil || o.TrackClientAddress == nil || o.GetTrackClientAddress() || !o.GetAssistiveExperiencesEnabled() || !o.GetEnabled() {
		t.Fatalf("after track_client_address off: %v (%v)", o, err)
	}
	// The collector follows the instance's configuration within seconds,
	// and Cloud Monitoring samples every 60 seconds: a sample taken soon
	// after the switch still holds executions from before it, so only the
	// points ending 90 seconds after it are looked at.
	off := time.Now().Add(90 * time.Second)
	for deadline, i := time.Now().Add(5*time.Minute), 100; ; i++ {
		work(i)
		if time.Now().Before(off) {
			time.Sleep(10 * time.Second)
			continue
		}
		seen := addrs(off)
		if len(seen) > 0 {
			if seen[recorded] || len(seen) > 1 || !seen[""] {
				t.Errorf("with track_client_address off the executions carry client addresses %v", seen)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no executions recorded after track_client_address off")
		}
		time.Sleep(10 * time.Second)
	}
}
