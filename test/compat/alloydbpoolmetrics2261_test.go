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
	"github.com/jackc/pgx/v5"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestAlloyDBPoolMetrics2261 (#2261): managed connection pooling's
// metrics, through the official AlloyDB and Cloud Monitoring clients and
// the AlloyDB Go connector. A primary with connection_pool_config on
// (transaction mode, max_pool_size 1):
//   - the four database/conn_pool descriptors as Google publishes them
//     (docs.cloud.google.com/monitoring/api/metrics_gcp_a_b, re-read
//     2026-12-02): GAUGE INT64 on alloydb.googleapis.com/Database, each
//     labelled with its pooler;
//   - two clients through the connector, pooled in the connectors' pooler:
//     one holds a transaction, so the other's query waits for the one
//     server connection: client_connections ACTIVE and WAITING, server
//     connections ACTIVE, num_pools, and then a non-zero
//     client_connections_avg_wait_time, on the postgres database;
//   - a client on port 6432 (where the instance has its own address) is
//     the direct clients' pooler's, a pooler label of its own.
//
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/UpdateInstance, google.monitoring.v3.MetricService/ListTimeSeries, google.monitoring.v3.MetricService/GetMetricDescriptor
func TestAlloyDBPoolMetrics2261(t *testing.T) {
	h := New(t)
	c := alloyDBClients(t, h)["grpc"]
	mc, err := monitoring.NewMetricClient(h.Context(), option.WithEndpoint(h.Endpoint(envSQLMonitoring)), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	project := h.Project()

	for typ, want := range map[string]string{
		"database/conn_pool/client_connections":               "GAUGE INT64 1 status,pooler alloydb.googleapis.com/Database",
		"database/conn_pool/server_connections":               "GAUGE INT64 1 status,pooler alloydb.googleapis.com/Database",
		"database/conn_pool/num_pools":                        "GAUGE INT64 1 pooler alloydb.googleapis.com/Database",
		"database/conn_pool/client_connections_avg_wait_time": "GAUGE INT64 us pooler alloydb.googleapis.com/Database",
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

	name, primary := alloyDBCluster(ctx, t, h, c, "us-central1", "cp", nil)
	cid := name[strings.LastIndex(name, "/")+1:]
	op, err := c.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: primary.GetName(),
		ConnectionPoolConfig: &alloydbpb.Instance_ConnectionPoolConfig{Enabled: true,
			Flags: map[string]string{"pool_mode": "transaction", "max_pool_size": "1"}}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"connection_pool_config"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatalf("enable pooling: %v", err)
	}

	read := func(metric string) []*monitoringpb.TimeSeries {
		t.Helper()
		now := time.Now()
		it := mc.ListTimeSeries(ctx, &monitoringpb.ListTimeSeriesRequest{Name: "projects/" + project,
			Filter: fmt.Sprintf(`metric.type = "alloydb.googleapis.com/%s" AND resource.labels.cluster_id = %q AND resource.labels.instance_id = "primary"`,
				metric, cid),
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
	// value is the newest point of metric's series on database postgres
	// of pooler (and status, where given).
	value := func(metric, pooler, status string) (int64, bool) {
		t.Helper()
		for _, ts := range read(metric) {
			l := ts.GetMetric().GetLabels()
			if ts.GetResource().GetType() != "alloydb.googleapis.com/Database" {
				t.Errorf("%s on %v", metric, ts.GetResource())
			}
			if ts.GetResource().GetLabels()["database"] == "postgres" && l["pooler"] == pooler && l["status"] == status {
				return ts.GetPoints()[0].GetValue().GetInt64Value(), true
			}
		}
		return 0, false
	}

	// Two clients through the connector: the first holds the one server
	// connection in a transaction, the second's query waits for it.
	d := alloyDBDialer(t, h)
	a := alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw")
	b := alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw")
	tx, err := a.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "SELECT 1", pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() {
		var n int
		waited <- b.QueryRow(ctx, "SELECT 1", pgx.QueryExecModeSimpleProtocol).Scan(&n)
	}()
	const connectors = "authproxy_pooler1"
	for deadline := time.Now().Add(4 * time.Minute); ; {
		waiting, ok1 := value("database/conn_pool/client_connections", connectors, "WAITING")
		active, ok2 := value("database/conn_pool/client_connections", connectors, "ACTIVE")
		sv, ok3 := value("database/conn_pool/server_connections", connectors, "ACTIVE")
		pools, ok4 := value("database/conn_pool/num_pools", connectors, "")
		if ok1 && ok2 && ok3 && ok4 && waiting >= 1 && active >= 1 && sv == 1 && pools >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("in 4 minutes, the connectors' pooler: client_connections WAITING %d (%v) ACTIVE %d (%v), server_connections ACTIVE %d (%v), num_pools %d (%v)",
				waiting, ok1, active, ok2, sv, ok3, pools, ok4)
		}
		time.Sleep(10 * time.Second)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-waited; err != nil {
		t.Fatalf("the waiting client's query: %v", err)
	}
	// PgBouncer's average wait is its last stats period's (a minute).
	for deadline := time.Now().Add(3 * time.Minute); ; {
		if w, ok := value("database/conn_pool/client_connections_avg_wait_time", connectors, ""); ok && w > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("in 3 minutes the connectors' pooler's client_connections_avg_wait_time is not above 0: %v",
				read("database/conn_pool/client_connections_avg_wait_time"))
		}
		time.Sleep(10 * time.Second)
	}

	// A direct client on 6432: the other pooler.
	if !alloyDBOwnAddress(primary) {
		t.Logf("the primary shares the host's address %s (no spare loopback address here): port 6432's pooler not checked", primary.GetPublicIpAddress())
		return
	}
	x := alloyDBDirect(ctx, t, primary.GetPublicIpAddress(), 6432, "postgres", "burrow-pw", "require")
	var one int
	if err := x.QueryRow(ctx, "SELECT 1", pgx.QueryExecModeSimpleProtocol).Scan(&one); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Minute); ; {
		if n, ok := value("database/conn_pool/num_pools", "1", ""); ok && n >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("in 3 minutes no num_pools of the direct clients' pooler (1): %v", read("database/conn_pool/num_pools"))
		}
		time.Sleep(10 * time.Second)
	}
}
