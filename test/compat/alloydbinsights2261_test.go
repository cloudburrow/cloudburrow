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
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestAlloyDBInsightsExecutions2261 (#2261): the official AlloyDB client
// creates a cluster whose primary records client addresses and
// application tags; the official Go connector runs a sqlcommenter-tagged
// SELECT and an INSERT through pgx; and the official Cloud Monitoring
// client reads what every execution's plan gives:
//   - pertag row_count (the tagged SELECT's five rows an execution),
//     io_time (read and write) and shared_blk_access_count (hits), with
//     the tags as labels and the client's address;
//   - perquery row_count, execution_time and shared_blk_access_count with
//     client_addr set (pg_stat_statements has none), the INSERT's rows the
//     rows it wrote;
//   - the aggregate row_count with client_addr set;
//   - the primary, a C4A machine with local SSD (c4a-highmem-4-lssd),
//     has the Ultra Fast Cache hit rate, on the instance and its node, a
//     ratio from 0 to 1;
//   - the cluster's storage quota usage and its 16 TiB limit, on its
//     location;
//   - the three per-tag metrics' descriptors, as Google publishes them.
//
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.monitoring.v3.MetricService/ListTimeSeries, google.monitoring.v3.MetricService/GetMetricDescriptor
func TestAlloyDBInsightsExecutions2261(t *testing.T) {
	h := New(t)
	c := alloyDBClients(t, h)["grpc"]
	mc, err := monitoring.NewMetricClient(h.Context(), option.WithEndpoint(h.Endpoint(envSQLMonitoring)), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	ctx := alloyDBWait(t)
	project := h.Project()
	loc := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("qi-%d", time.Now().UnixNano()%1e6)
	name := loc + "/clusters/" + id

	for typ, want := range map[string]string{
		"pertag/io_time":                 "DELTA INT64 us io_type",
		"pertag/row_count":               "DELTA INT64 1 ",
		"pertag/shared_blk_access_count": "DELTA INT64 1 access_type",
	} {
		md, err := mc.GetMetricDescriptor(ctx, &monitoringpb.GetMetricDescriptorRequest{
			Name: "projects/" + project + "/metricDescriptors/alloydb.googleapis.com/database/postgresql/insights/" + typ})
		if err != nil {
			t.Fatalf("descriptor %s: %v", typ, err)
		}
		var keys []string
		for _, l := range md.GetLabels() {
			keys = append(keys, l.GetKey())
		}
		extra := ""
		if len(keys) == 10 {
			extra = keys[9]
		}
		got := fmt.Sprintf("%s %s %s %s", md.GetMetricKind(), md.GetValueType(), md.GetUnit(), extra)
		if got != want || len(keys) < 9 || strings.Join(keys[:9], ",") != "user,client_addr,action,application,controller,db_driver,framework,route,tag_hash" ||
			md.GetMonitoredResourceTypes()[0] != "alloydb.googleapis.com/Database" {
			t.Errorf("descriptor %s = %s labels %v on %v, want %s", typ, got, keys, md.GetMonitoredResourceTypes(), want)
		}
	}

	t.Cleanup(func() {
		if op, err := c.DeleteCluster(context.Background(), &alloydbpb.DeleteClusterRequest{Name: name, Force: true}); err == nil {
			_ = op.Wait(alloyDBWait(t))
		}
	})
	alloyDBPeered(t, h, project)
	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &alloydbpb.Cluster{
		NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: "projects/" + project + "/global/networks/default"},
		InitialUser:   &alloydbpb.UserPassword{User: "postgres", Password: "burrow-pw"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatal(err)
	}
	iop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: name, InstanceId: "primary", Instance: alloyDBPublic(&alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{MachineType: "c4a-highmem-4-lssd"},
		QueryInsightsConfig: &alloydbpb.Instance_QueryInsightsInstanceConfig{RecordApplicationTags: proto.Bool(true),
			RecordClientAddress: proto.Bool(true), QueryStringLength: 1024}})})
	if err != nil {
		t.Fatal(err)
	}
	primary, err := waitLRO(ctx, iop)
	if err != nil {
		t.Fatal(err)
	}
	if mc := primary.GetMachineConfig(); mc.GetCpuCount() != 4 || mc.GetMachineType() != "c4a-highmem-4-lssd" {
		t.Errorf("the C4A local SSD primary's machine = %v", mc)
	}
	pg := alloyDBConn(ctx, t, alloyDBDialer(t, h), primary.GetName(), "postgres", "burrow-pw")
	if _, err := pg.Exec(ctx, "CREATE TABLE e2e_items (id int PRIMARY KEY, name text)"); err != nil {
		t.Fatal(err)
	}
	const tagged = "/*application='e2e-shop',route='%2Fitems'*/ SELECT name FROM e2e_items WHERE id <= $1"
	insert := 0
	// workload runs the tagged SELECT (five rows each time) and inserts
	// ten rows.
	workload := func() {
		t.Helper()
		if _, err := pg.Exec(ctx, "INSERT INTO e2e_items SELECT n, 'item-' || n FROM generate_series($1::int, $1::int + 9) AS n", insert*10+1); err != nil {
			t.Fatal(err)
		}
		insert++
		for i := 0; i < 3; i++ {
			rows, err := pg.Query(ctx, tagged, 5)
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for rows.Next() {
				n++
			}
			rows.Close()
			if n != 5 {
				t.Fatalf("the tagged SELECT returned %d rows, want 5", n)
			}
		}
	}
	readType := func(metric, filter string) []*monitoringpb.TimeSeries {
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
	read := func(metric string) []*monitoringpb.TimeSeries {
		t.Helper()
		return readType("database/postgresql/insights/"+metric, fmt.Sprintf("resource.labels.cluster_id = %q", id))
	}
	sum := func(ts *monitoringpb.TimeSeries) int64 {
		var n int64
		for _, p := range ts.GetPoints() {
			n += p.GetValue().GetInt64Value()
		}
		return n
	}
	// The sampler takes a reading a minute (sooner when read); the per-tag
	// rows are there once two readings have every execution's figures.
	var tagRows *monitoringpb.TimeSeries
	for deadline := time.Now().Add(4 * time.Minute); tagRows == nil; {
		if time.Now().After(deadline) {
			t.Fatal("no pertag/row_count series for the tagged SELECT in 4 minutes")
		}
		workload()
		for _, ts := range read("pertag/row_count") {
			if ts.GetMetric().GetLabels()["application"] == "e2e-shop" && sum(ts) > 0 {
				tagRows = ts
			}
		}
		if tagRows == nil {
			time.Sleep(10 * time.Second)
		}
	}
	l := tagRows.GetMetric().GetLabels()
	if l["route"] != "/items" || l["user"] != "postgres" || l["client_addr"] == "" || l["tag_hash"] == "" ||
		tagRows.GetResource().GetLabels()["database"] != "postgres" || tagRows.GetResource().GetLabels()["instance_id"] != "primary" {
		t.Errorf("pertag/row_count's labels = %v on %v", l, tagRows.GetResource().GetLabels())
	}
	if n := sum(tagRows); n%5 != 0 {
		t.Errorf("pertag/row_count = %d, want five rows an execution", n)
	}
	var hits int64
	for _, ts := range read("pertag/shared_blk_access_count") {
		if ts.GetMetric().GetLabels()["application"] == "e2e-shop" && ts.GetMetric().GetLabels()["access_type"] == "hit" {
			hits += sum(ts)
		}
	}
	if hits == 0 {
		t.Error("pertag/shared_blk_access_count has no hits for the tagged SELECT")
	}
	ioTypes := map[string]bool{}
	for _, ts := range read("pertag/io_time") {
		if ts.GetMetric().GetLabels()["application"] == "e2e-shop" {
			ioTypes[ts.GetMetric().GetLabels()["io_type"]] = true
		}
	}
	if !ioTypes["read"] || !ioTypes["write"] {
		t.Errorf("pertag/io_time's io_type = %v, want read and write", ioTypes)
	}
	// Per query: the client's address, and the INSERT's written rows.
	var selectRows, insertRows int64
	for _, ts := range read("perquery/row_count") {
		l := ts.GetMetric().GetLabels()
		if l["client_addr"] == "" {
			t.Errorf("perquery/row_count has no client_addr: %v", l)
		}
		switch {
		case strings.Contains(l["querystring"], "SELECT name FROM e2e_items"):
			selectRows += sum(ts)
		case strings.Contains(l["querystring"], "INSERT INTO e2e_items"):
			insertRows += sum(ts)
		}
	}
	if selectRows == 0 || selectRows%5 != 0 || insertRows == 0 || insertRows%10 != 0 {
		t.Errorf("perquery/row_count: SELECT %d, INSERT %d; want multiples of 5 and 10", selectRows, insertRows)
	}
	// The Ultra Fast Cache hit rates are a rate between two samples, and
	// Google documents both as "Sampled every 60 seconds. After sampling,
	// data is not visible for up to 180 seconds"
	// (docs.cloud.google.com/monitoring/api/metrics_gcp_a_b). The tagged
	// rows can be there after the instance's first sample (#2723), so wait
	// up to that sampling period and that delay for them (main run
	// 49165304090 read them too early).
	ufcFilter := fmt.Sprintf("resource.labels.cluster_id = %q", id)
	for deadline := time.Now().Add(60*time.Second + 180*time.Second); ; {
		inst := readType("instance/postgres/ultrafastcache_hitrate", ufcFilter)
		node := readType("node/postgres/ultrafastcache_hitrate", ufcFilter)
		if len(inst) > 0 && len(node) > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Second)
	}
	for _, m := range []string{"instance/postgres/ultrafastcache_hitrate", "node/postgres/ultrafastcache_hitrate"} {
		ts := readType(m, ufcFilter)
		if len(ts) != 1 || len(ts[0].GetPoints()) == 0 {
			t.Errorf("%s = %v, want one series", m, ts)
			continue
		}
		for _, p := range ts[0].GetPoints() {
			if v := p.GetValue().GetDoubleValue(); v < 0 || v > 1 {
				t.Errorf("%s = %v, want a ratio", m, v)
			}
		}
	}
	for m, want := range map[string]int64{"quota/storage_usage_per_cluster/limit": 16 << 40, "quota/storage_usage_per_cluster/usage": -1} {
		ts := readType(m, fmt.Sprintf("metric.labels.cluster = %q", id))
		if len(ts) != 1 || len(ts[0].GetPoints()) == 0 || ts[0].GetResource().GetType() != "alloydb.googleapis.com/Location" ||
			ts[0].GetResource().GetLabels()["location"] != "us-central1" {
			t.Errorf("%s = %v", m, ts)
			continue
		}
		if v := ts[0].GetPoints()[0].GetValue().GetInt64Value(); want > 0 && v != want || want < 0 && v <= 0 {
			t.Errorf("%s = %d", m, v)
		}
	}
	for _, m := range []string{"perquery/execution_time", "perquery/shared_blk_access_count", "aggregate/row_count"} {
		ts := read(m)
		if len(ts) == 0 {
			t.Errorf("%s has no series", m)
		}
		for _, s := range ts {
			if s.GetMetric().GetLabels()["client_addr"] == "" {
				t.Errorf("%s has no client_addr: %v", m, s.GetMetric().GetLabels())
			}
		}
	}
}
