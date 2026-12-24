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

// TestAlloyDBAdvancedQueryInsights2353 (#2353): advanced query insights,
// Instance.observability_config, through the official AlloyDB client over
// gRPC and REST, the Go connector and the official Cloud Monitoring
// client, as Google documents them (docs re-read 2026-12-01:
// https://docs.cloud.google.com/alloydb/docs/using-advanced-query-insights):
//   - a PostgreSQL 16 cluster's primary created with them on: Google's
//     defaults for what the request left unset (Wait event analysis on,
//     20 query plans a minute, track_wait_event_types on), and its server
//     keeping each connection's query to the query length
//     (track_activity_query_size);
//   - Google's bounds: a query length of 1024 to 100000 bytes, 0 to 200
//     query plans a minute, refused with INVALID_ARGUMENT;
//   - observabilityConfig.preserveComments alone over REST: no restart,
//     the other settings kept;
//   - a new query length restarts the instance (MAINTENANCE, then READY)
//     with its server's new track_activity_query_size; turning them off
//     restarts it back to PostgreSQL's 1kB;
//   - standard Query insights' metrics still published
//     (database/postgresql/insights/aggregate/execution_time);
//   - a secondary cluster's instance cannot have them:
//     FAILED_PRECONDITION.
//
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/GetInstance, google.cloud.alloydb.v1.AlloyDBAdmin/UpdateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/CreateSecondaryCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateSecondaryInstance, google.monitoring.v3.MetricService/ListTimeSeries
func TestAlloyDBAdvancedQueryInsights2353(t *testing.T) {
	h := New(t)
	clients := alloyDBClients(t, h)
	c, rest := clients["grpc"], clients["rest"]
	mc, err := monitoring.NewMetricClient(h.Context(), option.WithEndpoint(h.Endpoint(envSQLMonitoring)), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	project := h.Project()
	loc := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("aqi-%d", time.Now().UnixNano()%1e6)
	cname := loc + "/clusters/" + id
	alloyDBPeered(t, h, project)
	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &alloydbpb.Cluster{
		NetworkConfig:   &alloydbpb.Cluster_NetworkConfig{Network: "projects/" + project + "/global/networks/default"},
		DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_16,
		InitialUser:     &alloydbpb.UserPassword{User: "postgres", Password: "burrow-pw"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { alloyDBDelete(t, c, cname) })
	iop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cname, InstanceId: "primary", Instance: alloyDBPublic(&alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
		ObservabilityConfig: &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true), TrackActiveQueries: proto.Bool(true),
			MaxQueryStringLength: proto.Int32(2048), TrackWaitEventTypes: proto.Bool(false)}})})
	if err != nil {
		t.Fatal(err)
	}
	in, err := waitLRO(ctx, iop)
	if err != nil {
		t.Fatal(err)
	}
	name := in.GetName()
	want := &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true), PreserveComments: proto.Bool(false),
		TrackWaitEvents: proto.Bool(true), TrackWaitEventTypes: proto.Bool(true), MaxQueryStringLength: proto.Int32(2048),
		RecordApplicationTags: proto.Bool(false), QueryPlansPerMinute: proto.Int32(20), TrackActiveQueries: proto.Bool(true)}
	for transport, cl := range clients {
		got, err := cl.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name})
		if err != nil || !proto.Equal(got.GetObservabilityConfig(), want) {
			t.Errorf("%s GetInstance's observability_config = %v (%v), want %v", transport, got.GetObservabilityConfig(), err, want)
		}
	}
	activitySize := func(want string) {
		t.Helper()
		pg := alloyDBConn(ctx, t, alloyDBDialer(t, h), name, "postgres", "burrow-pw")
		var got string
		if err := pg.QueryRow(ctx, "SHOW track_activity_query_size").Scan(&got); err != nil || got != want {
			t.Errorf("track_activity_query_size = %q (%v), want %q", got, err, want)
		}
		_ = pg.Close(ctx)
	}
	activitySize("2kB")

	// Google's bounds.
	for _, bad := range []*alloydbpb.Instance_ObservabilityInstanceConfig{
		{MaxQueryStringLength: proto.Int32(1023)}, {MaxQueryStringLength: proto.Int32(100001)},
		{QueryPlansPerMinute: proto.Int32(201)}, {QueryPlansPerMinute: proto.Int32(-1)},
	} {
		path := "observability_config.max_query_string_length"
		if bad.QueryPlansPerMinute != nil {
			path = "observability_config.query_plans_per_minute"
		}
		_, err := c.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: name, ObservabilityConfig: bad},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{path}}})
		if alloyDBCode(err) != codes.InvalidArgument {
			t.Errorf("%v: %v, want INVALID_ARGUMENT", bad, err)
		}
	}

	// Store query comments alone, over REST: no restart, the rest kept.
	uop, err := rest.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: name,
		ObservabilityConfig: &alloydbpb.Instance_ObservabilityInstanceConfig{PreserveComments: proto.Bool(true)}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"observability_config.preserve_comments"}}})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := c.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name}); err != nil || got.GetState() != alloydbpb.Instance_READY {
		t.Errorf("after preserve_comments the instance is %v (%v), want READY: no restart", got.GetState(), err)
	}
	got, err := waitLRO(ctx, uop)
	if err != nil {
		t.Fatal(err)
	}
	if o := got.GetObservabilityConfig(); !o.GetPreserveComments() || !o.GetEnabled() || !o.GetTrackActiveQueries() || o.GetMaxQueryStringLength() != 2048 {
		t.Errorf("after preserve_comments: %v", o)
	}

	// A new query length restarts the instance.
	restarted := func(o *alloydbpb.Instance_ObservabilityInstanceConfig, path, size string) {
		t.Helper()
		op, err := c.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: name, ObservabilityConfig: o},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{path}}})
		if err != nil {
			t.Fatal(err)
		}
		if got, err := c.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name}); err != nil || got.GetState() != alloydbpb.Instance_MAINTENANCE {
			t.Errorf("after %s the instance is %v (%v), want MAINTENANCE: a PostgreSQL 16 instance restarts", path, got.GetState(), err)
		}
		in, err := waitLRO(ctx, op)
		if err != nil {
			t.Fatal(err)
		}
		if in.GetState() != alloydbpb.Instance_READY {
			t.Errorf("after the restart: %v", in.GetState())
		}
		activitySize(size)
	}
	restarted(&alloydbpb.Instance_ObservabilityInstanceConfig{MaxQueryStringLength: proto.Int32(4096)},
		"observability_config.max_query_string_length", "4kB")

	// Standard Query insights' metrics stay published.
	pg := alloyDBConn(ctx, t, alloyDBDialer(t, h), name, "postgres", "burrow-pw")
	filter := fmt.Sprintf(`metric.type = "alloydb.googleapis.com/database/postgresql/insights/aggregate/execution_time" AND `+
		`resource.labels.cluster_id = %q AND resource.labels.instance_id = "primary"`, id)
	for deadline, i := time.Now().Add(4*time.Minute), 0; ; i++ {
		alloyDBExec(ctx, t, pg, "CREATE TABLE IF NOT EXISTS aqi_items (id int PRIMARY KEY, name text)",
			fmt.Sprintf("INSERT INTO aqi_items SELECT n, 'item-' || n FROM generate_series(%d, %d) AS n", i*20+1, i*20+20),
			"SELECT count(*) FROM aqi_items WHERE name LIKE 'item-1%'")
		now := time.Now()
		it := mc.ListTimeSeries(ctx, &monitoringpb.ListTimeSeriesRequest{Name: "projects/" + project, Filter: filter,
			Interval: &monitoringpb.TimeInterval{StartTime: timestamppb.New(now.Add(-10 * time.Minute)), EndTime: timestamppb.New(now)}})
		n := 0
		for {
			_, err := it.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				t.Fatalf("ListTimeSeries: %v", err)
			}
			n++
		}
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no insights/aggregate/execution_time for the instance in 4 minutes")
		}
		time.Sleep(15 * time.Second)
	}
	_ = pg.Close(ctx)

	// A secondary cluster's instance cannot have them.
	sloc := "projects/" + project + "/locations/us-east1"
	sid := id + "-s"
	sname := sloc + "/clusters/" + sid
	sop, err := c.CreateSecondaryCluster(ctx, &alloydbpb.CreateSecondaryClusterRequest{Parent: sloc, ClusterId: sid, Cluster: &alloydbpb.Cluster{
		NetworkConfig:   &alloydbpb.Cluster_NetworkConfig{Network: "projects/" + project + "/global/networks/default"},
		SecondaryConfig: &alloydbpb.Cluster_SecondaryConfig{PrimaryClusterName: cname}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, sop); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { alloyDBDelete(t, c, sname) })
	_, err = c.CreateSecondaryInstance(ctx, &alloydbpb.CreateSecondaryInstanceRequest{Parent: sname, InstanceId: "secondary", Instance: &alloydbpb.Instance{
		ObservabilityConfig: &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true)}}})
	if alloyDBCode(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "secondary") {
		t.Errorf("advanced query insights on a secondary cluster's instance: %v, want FAILED_PRECONDITION", err)
	}

	// Turned off: restarted, back to PostgreSQL's default.
	restarted(&alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(false)}, "observability_config.enabled", "1kB")
	got, err = c.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name})
	if err != nil || got.GetObservabilityConfig().GetEnabled() || got.GetObservabilityConfig().GetMaxQueryStringLength() != 4096 {
		t.Errorf("after turning them off: %v (%v), want enabled false with the settings kept", got.GetObservabilityConfig(), err)
	}
}
