//go:build compat

package compat

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/alloydbconn"
	"cloud.google.com/go/iam/apiv1/iampb"
	vlogging "cloud.google.com/go/logging/apiv2"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	adbrest "google.golang.org/api/alloydb/v1"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	auditpb "google.golang.org/genproto/googleapis/cloud/audit"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/jackc/pgx/v5"
)

// alloyDBMonitoring is the official Cloud Monitoring client of this
// instance's AlloyDB metrics.
func alloyDBMonitoring(t *testing.T, h *Harness) *monitoring.MetricClient {
	t.Helper()
	mc, err := monitoring.NewMetricClient(h.Context(), option.WithEndpoint(h.Endpoint(envSQLMonitoring)), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mc.Close() })
	return mc
}

// alloyDBSeries reads the last hour of metric (its alloydb.googleapis.com/
// type) in project, whose filter is and-ed in.
func alloyDBSeries(ctx context.Context, t *testing.T, mc *monitoring.MetricClient, project, metric, filter string) []*monitoringpb.TimeSeries {
	t.Helper()
	now := time.Now()
	f := fmt.Sprintf(`metric.type = "alloydb.googleapis.com/%s"`, metric)
	if filter != "" {
		f += " AND " + filter
	}
	it := mc.ListTimeSeries(ctx, &monitoringpb.ListTimeSeriesRequest{Name: "projects/" + project, Filter: f,
		Interval: &monitoringpb.TimeInterval{StartTime: timestamppb.New(now.Add(-time.Hour)), EndTime: timestamppb.New(now.Add(time.Minute))},
		View:     monitoringpb.ListTimeSeriesRequest_FULL})
	var out []*monitoringpb.TimeSeries
	for {
		ts, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return out
		}
		if err != nil {
			t.Fatalf("ListTimeSeries %s: %v", f, err)
		}
		out = append(out, ts)
	}
}

// pointSum is the sum of a series' INT64 points.
func pointSum(ts []*monitoringpb.TimeSeries) int64 {
	n := int64(0)
	for _, s := range ts {
		for _, p := range s.GetPoints() {
			n += p.GetValue().GetInt64Value()
		}
	}
	return n
}

// TestAlloyDBPgAudit2278 (#2278): AlloyDB's pgAudit as Google documents it
// (docs.cloud.google.com/alloydb/docs/pgaudit/enable-audit,
// configure-log-behavior, view-audit-log). In a project whose IAM policy
// enables Data Access audit logs for alloydb.googleapis.com, the official
// AlloyDB client creates a primary with alloydb.enable_pgaudit on and
// pgaudit.log read,write,ddl; through the official Go connector,
// CREATE EXTENSION pgaudit makes Google's pgaudit 16.0 for POSTGRES_16,
// and a table's creation, an insert and a select are audited: the
// official Logging client reads each as a Data Access entry
// (cloudaudit.googleapis.com%2Fdata_access) on alloydb.googleapis.com/Instance,
// an AuditLog of method alloydb.instances.query whose request is a
// google.cloud.alloydb.audit.v1.PgAuditEntry with its class, command,
// statement, database, user and "[not logged]" parameter; no AUDIT line
// reaches postgres.log; and pgaudit.role's object logging audits a
// select of the table the role is granted. The official Cloud Monitoring
// client reads node/database/logging/audit/processed_entries_count and
// processed_bytes_count above zero and backlog_bytes_count on the
// primary's node. An unknown pgaudit.log class is refused.
//
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/UpdateInstance, google.logging.v2.LoggingServiceV2/ListLogEntries, google.monitoring.v3.MetricService/ListTimeSeries, google.cloud.resourcemanager.v3.Projects/SetIamPolicy
func TestAlloyDBPgAudit2278(t *testing.T) {
	h := New(t)
	// The sql shards' Logging and Resource Manager, which they export as
	// SQL_LOGGING and SQL_RESOURCEMANAGER.
	shardEndpoint(h, envSQLLogging, EnvLogging)
	shardEndpoint(h, envSQLResourceManager, EnvResourceManager)
	c := alloyDBClients(t, h)["grpc"]
	mc := alloyDBMonitoring(t, h)
	lc, err := vlogging.NewClient(h.Context(), loggingClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lc.Close() })
	project := iamProject(t, h, "pga")
	if _, err := rmProjects(t, h).SetIamPolicy(h.Context(), &iampb.SetIamPolicyRequest{Resource: "projects/" + project, Policy: &iampb.Policy{
		AuditConfigs: []*iampb.AuditConfig{{Service: "alloydb.googleapis.com", AuditLogConfigs: []*iampb.AuditLogConfig{
			{LogType: iampb.AuditLogConfig_DATA_READ}, {LogType: iampb.AuditLogConfig_DATA_WRITE}}}}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"bindings", "etag", "audit_configs"}}}); err != nil {
		t.Fatalf("SetIamPolicy with audit configs: %v", err)
	}
	loc := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("pga-%d", time.Now().UnixNano()%1e6)
	name := loc + "/clusters/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteCluster(context.Background(), &alloydbpb.DeleteClusterRequest{Name: name, Force: true}); err == nil {
			_ = op.Wait(alloyDBWait(t))
		}
	})
	ctx := alloyDBWait(t)
	// POSTGRES_16, named (#2291): pgaudit's version is 16's below;
	// TestAlloyDBPgAudit18Default2291 has 18's.
	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &alloydbpb.Cluster{
		DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_16,
		PscConfig:       &alloydbpb.Cluster_PscConfig{PscEnabled: true},
		InitialUser:     &alloydbpb.UserPassword{User: "postgres", Password: "burrow-pw"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatal(err)
	}

	// An unknown class would keep the server from starting: refused.
	if _, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: name, InstanceId: "bad", Instance: &alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
		DatabaseFlags: map[string]string{"alloydb.enable_pgaudit": "on", "pgaudit.log": "read,everything"}}}); alloyDBCode(err).String() != "InvalidArgument" {
		t.Fatalf("pgaudit.log read,everything: %v, want InvalidArgument", err)
	}

	iop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: name, InstanceId: "primary", Instance: &alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
		DatabaseFlags: map[string]string{"alloydb.enable_pgaudit": "on", "pgaudit.log": "read,write,ddl"}}})
	if err != nil {
		t.Fatal(err)
	}
	primary, err := waitLRO(ctx, iop)
	if err != nil {
		t.Fatal(err)
	}
	d := alloyDBDialer(t, h)
	pg := alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw", alloydbconn.WithPSC())
	if _, err := pg.Exec(ctx, "CREATE EXTENSION pgaudit"); err != nil {
		t.Fatalf("CREATE EXTENSION pgaudit: %v", err)
	}
	var ver string
	if err := pg.QueryRow(ctx, "SELECT extversion FROM pg_extension WHERE extname = 'pgaudit'").Scan(&ver); err != nil || ver != "16.0" {
		t.Fatalf("pgaudit's version = %q, %v; Google's for PostgreSQL 16 is 16.0", ver, err)
	}
	for _, q := range []string{"CREATE TABLE revenue (id int, amount int)", "INSERT INTO revenue VALUES (1, 100)", "SELECT * FROM revenue"} {
		if _, err := pg.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// Object logging: a role pgaudit.role names, granted SELECT on a
	// table, audits every select of it (configure-log-behavior).
	for _, q := range []string{"CREATE TABLE salary (name text, income int)", "CREATE ROLE auditor NOLOGIN",
		"ALTER DATABASE postgres SET pgaudit.role = 'auditor'", "GRANT SELECT ON salary TO auditor"} {
		if _, err := pg.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	pg2 := alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw", alloydbconn.WithPSC())
	if _, err := pg2.Exec(ctx, "SELECT income FROM salary"); err != nil {
		t.Fatal(err)
	}

	type rec struct{ class, typ, command, statement string }
	want := []rec{
		{"DDL", "SESSION", "CREATE TABLE", "CREATE TABLE revenue (id int, amount int)"},
		{"WRITE", "SESSION", "INSERT", "INSERT INTO revenue VALUES (1, 100)"},
		{"READ", "SESSION", "SELECT", "SELECT * FROM revenue"},
		{"READ", "OBJECT", "SELECT", "SELECT income FROM salary"},
	}
	filter := `resource.type="alloydb.googleapis.com/Instance" AND logName="projects/` + project +
		`/logs/cloudaudit.googleapis.com%2Fdata_access" AND protoPayload.request.@type="type.googleapis.com/google.cloud.alloydb.audit.v1.PgAuditEntry"`
	var got []rec
	var entries []*loggingpb.LogEntry
	for deadline := time.Now().Add(2 * time.Minute); ; {
		entries = nil
		it := lc.ListLogEntries(h.Context(), &loggingpb.ListLogEntriesRequest{ResourceNames: []string{"projects/" + project}, Filter: filter})
		for {
			e, err := it.Next()
			if errors.Is(err, iterator.Done) {
				break
			}
			if err != nil {
				t.Fatalf("ListLogEntries: %v", err)
			}
			entries = append(entries, e)
		}
		got = nil
		for _, e := range entries {
			var al auditpb.AuditLog
			if err := e.GetProtoPayload().UnmarshalTo(&al); err != nil {
				t.Fatalf("protoPayload: %v", err)
			}
			if al.GetMethodName() != "alloydb.instances.query" {
				t.Errorf("methodName = %q", al.GetMethodName())
			}
			if l := e.GetResource().GetLabels(); l["cluster_id"] != id || l["instance_id"] != "primary" {
				t.Errorf("an entry's resource = %v", e.GetResource())
			}
			f := al.GetRequest().GetFields()
			if f["database"].GetStringValue() != "postgres" || f["user"].GetStringValue() != "postgres" ||
				f["chunkCount"].GetStringValue() != "1" || f["chunkIndex"].GetStringValue() != "1" ||
				f["parameter"].GetStringValue() != "[not logged]" || f["statementId"].GetNumberValue() < 1 ||
				f["databaseSessionId"].GetNumberValue() < 1 {
				t.Errorf("an entry's request = %v", al.GetRequest())
			}
			got = append(got, rec{f["auditClass"].GetStringValue(), f["auditType"].GetStringValue(), f["command"].GetStringValue(),
				f["statement"].GetStringValue()})
		}
		missing := 0
		for _, w := range want {
			found := false
			for _, g := range got {
				found = found || g == w
			}
			if !found {
				missing++
			}
		}
		if missing == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the pgAudit entries = %v, want %v among them", got, want)
		}
		time.Sleep(5 * time.Second)
	}
	// pgAudit's lines are audit logs, not the server's postgres.log.
	it := lc.ListLogEntries(h.Context(), &loggingpb.ListLogEntriesRequest{ResourceNames: []string{"projects/" + project},
		Filter: `logName="projects/` + project + `/logs/alloydb.googleapis.com%2Fpostgres.log" AND textPayload:"AUDIT:"`})
	if e, err := it.Next(); !errors.Is(err, iterator.Done) {
		t.Errorf("postgres.log has a pgAudit line: %v %v", e, err)
	}

	// The pipeline's metrics on the primary's node.
	node := fmt.Sprintf(`resource.labels.cluster_id = %q AND resource.labels.instance_id = "primary"`, id)
	for deadline := time.Now().Add(4 * time.Minute); ; {
		entriesN := pointSum(alloyDBSeries(ctx, t, mc, project, "node/database/logging/audit/processed_entries_count", node))
		bytesN := pointSum(alloyDBSeries(ctx, t, mc, project, "node/database/logging/audit/processed_bytes_count", node))
		backlog := alloyDBSeries(ctx, t, mc, project, "node/database/logging/audit/backlog_bytes_count", node)
		if entriesN >= int64(len(want)) && bytesN > 0 && len(backlog) == 1 {
			if r := backlog[0].GetResource(); r.GetType() != "alloydb.googleapis.com/InstanceNode" || r.GetLabels()["node_id"] == "" {
				t.Errorf("backlog_bytes_count's resource = %v", r)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("audit metrics: %d entries, %d bytes, backlog %v", entriesN, bytesN, backlog)
		}
		time.Sleep(10 * time.Second)
	}

	// alloydb.enable_pgaudit off stops the audit records (disable-audit).
	uop, err := c.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: primary.GetName(),
		DatabaseFlags: map[string]string{"alloydb.enable_pgaudit": "off", "pgaudit.log": "read,write,ddl"}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"database_flags"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, uop); err != nil {
		t.Fatal(err)
	}
	pg3 := alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw", alloydbconn.WithPSC())
	if _, err := pg3.Exec(ctx, "SELECT amount FROM revenue WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Second)
	it = lc.ListLogEntries(h.Context(), &loggingpb.ListLogEntriesRequest{ResourceNames: []string{"projects/" + project},
		Filter: filter + ` AND protoPayload.request.statement:"WHERE id = 1"`})
	if e, err := it.Next(); !errors.Is(err, iterator.Done) {
		t.Errorf("with alloydb.enable_pgaudit off, a select was audited: %v %v", e, err)
	}
}

// TestAlloyDBReadPoolAutoscaling2278 (#2278): read pool autoscaling, the
// REST API's ReadPoolConfig.autoScalingConfig (Google's discovery
// documents; the gRPC protos have no such field yet), through the official
// REST client (google.golang.org/api/alloydb/v1), as Google documents it
// (docs.cloud.google.com/alloydb/docs/instance-read-pool-scale). A read
// pool of node_count 1 with a connections policy of 2 a node, at most 3
// nodes and no cool-down, is answered with its autoScalingConfig; three
// connections held through the official Go connector scale it to 2 nodes
// (instance.nodes), node_count left at 1, while the official Cloud
// Monitoring client reads instance/postgres/autoscaler_total_connections
// on generic_node; a policy turned off returns it to its node_count; a
// schedule's window (every minute, an hour long, at least 2 nodes) scales
// it to 2. A max_node_count of 21, and autoscaling a primary, are refused.
//
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/UpdateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/GetInstance, google.monitoring.v3.MetricService/ListTimeSeries
func TestAlloyDBReadPoolAutoscaling2278(t *testing.T) {
	h := New(t)
	c := alloyDBClients(t, h)["grpc"]
	mc := alloyDBMonitoring(t, h)
	rs, err := adbrest.NewService(h.Context(), option.WithEndpoint("http://"+h.Endpoint(EnvAlloyDB)+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	project := h.Project()
	loc := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("asc-%d", time.Now().UnixNano()%1e6)
	name := loc + "/clusters/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteCluster(context.Background(), &alloydbpb.DeleteClusterRequest{Name: name, Force: true}); err == nil {
			_ = op.Wait(alloyDBWait(t))
		}
	})
	// Each node added starts a server: longer than alloyDBWait's 6 minutes.
	ctx, cancel := context.WithTimeout(context.Background(), 13*time.Minute)
	defer cancel()
	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &alloydbpb.Cluster{
		// Private Service Connect: each instance its own DNS name, so the
		// connector reaches the pool, not the cluster's shared address.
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
	restWait := func(op *adbrest.Operation, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(6 * time.Minute); !op.Done; {
			if time.Now().After(deadline) {
				t.Fatalf("operation %s did not finish", op.Name)
			}
			time.Sleep(2 * time.Second)
			if op, err = rs.Projects.Locations.Operations.Get(op.Name).Context(ctx).Do(); err != nil {
				t.Fatal(err)
			}
		}
		if op.Error != nil {
			t.Fatalf("operation %s: %v", op.Name, op.Error.Message)
		}
	}
	policy := func(enabled bool) *adbrest.Policy {
		return &adbrest.Policy{Enabled: enabled, MaxNodeCount: 3, CoolDownPeriodSec: 0, ForceSendFields: []string{"CoolDownPeriodSec", "Enabled"},
			ConnectionsCount: &adbrest.ConnectionsCount{TargetCount: 2}}
	}

	// Refused: more than 20 nodes, and a primary's autoscaling.
	bad := &adbrest.Instance{InstanceType: "READ_POOL", MachineConfig: &adbrest.MachineConfig{CpuCount: 2},
		ReadPoolConfig: &adbrest.ReadPoolConfig{NodeCount: 1, AutoScalingConfig: &adbrest.AutoScalingConfig{Policy: &adbrest.Policy{Enabled: true, MaxNodeCount: 21}}}}
	if _, err := rs.Projects.Locations.Clusters.Instances.Create(name, bad).InstanceId("bad").Context(ctx).Do(); err == nil ||
		!strings.Contains(err.Error(), "400") {
		t.Errorf("max_node_count 21: %v, want 400", err)
	}
	bad.InstanceType = "PRIMARY"
	bad.ReadPoolConfig.AutoScalingConfig.Policy.MaxNodeCount = 3
	if _, err := rs.Projects.Locations.Clusters.Instances.Create(name, bad).InstanceId("bad").Context(ctx).Do(); err == nil ||
		!strings.Contains(err.Error(), "400") {
		t.Errorf("a primary's autoscaling: %v, want 400", err)
	}

	pool := name + "/instances/pool"
	restWait(rs.Projects.Locations.Clusters.Instances.Create(name, &adbrest.Instance{InstanceType: "READ_POOL",
		MachineConfig:  &adbrest.MachineConfig{CpuCount: 2},
		ReadPoolConfig: &adbrest.ReadPoolConfig{NodeCount: 1, AutoScalingConfig: &adbrest.AutoScalingConfig{Policy: policy(true)}}}).
		InstanceId("pool").Context(ctx).Do())
	get := func() *adbrest.Instance {
		t.Helper()
		in, err := rs.Projects.Locations.Clusters.Instances.Get(pool).Context(ctx).Do()
		if err != nil {
			t.Fatal(err)
		}
		return in
	}
	in := get()
	if in.ReadPoolConfig == nil || in.ReadPoolConfig.AutoScalingConfig == nil {
		t.Fatalf("the pool's readPoolConfig = %+v", in.ReadPoolConfig)
	}
	if p := in.ReadPoolConfig.AutoScalingConfig.Policy; p == nil || !p.Enabled || p.MaxNodeCount != 3 ||
		p.ConnectionsCount == nil || p.ConnectionsCount.TargetCount != 2 {
		t.Fatalf("the pool's autoScalingConfig = %+v", in.ReadPoolConfig.AutoScalingConfig)
	}
	waitNodes := func(n int) *adbrest.Instance {
		t.Helper()
		for deadline := time.Now().Add(8 * time.Minute); ; {
			in := get()
			if len(in.Nodes) == n && !in.Reconciling && in.State == "READY" {
				return in
			}
			if time.Now().After(deadline) {
				t.Fatalf("the pool has %d nodes (reconciling %v, %s), want %d", len(in.Nodes), in.Reconciling, in.State, n)
			}
			time.Sleep(5 * time.Second)
		}
	}

	// Three connections for a target of 2 a node: two nodes.
	d := alloyDBDialer(t, h)
	var held []*pgx.Conn
	for i := 0; i < 3; i++ {
		conn := alloyDBConn(ctx, t, d, pool, "postgres", "burrow-pw", alloydbconn.WithPSC())
		held = append(held, conn)
	}
	in = waitNodes(2)
	if in.ReadPoolConfig.NodeCount != 1 {
		t.Errorf("node_count = %d, want 1 as set", in.ReadPoolConfig.NodeCount)
	}
	gi, err := c.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: pool})
	if err != nil || len(gi.GetNodes()) != 2 {
		t.Errorf("the gRPC client's nodes = %v, %v", gi.GetNodes(), err)
	}
	filter := fmt.Sprintf(`resource.type = "generic_node" AND resource.labels.namespace = %q AND resource.labels.node_id = "pool"`, id)
	for deadline := time.Now().Add(3 * time.Minute); ; {
		ts := alloyDBSeries(ctx, t, mc, project, "instance/postgres/autoscaler_total_connections", filter)
		if len(ts) == 1 && ts[0].GetPoints()[0].GetValue().GetInt64Value() >= 3 {
			if l := ts[0].GetResource().GetLabels(); l["project_id"] != project || l["location"] != "us-central1" {
				t.Errorf("autoscaler_total_connections' resource = %v", ts[0].GetResource())
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("autoscaler_total_connections = %v", ts)
		}
		time.Sleep(10 * time.Second)
	}
	for _, conn := range held {
		_ = conn.Close(context.Background())
	}

	// Turned off: back to node_count.
	off := &adbrest.Instance{ReadPoolConfig: &adbrest.ReadPoolConfig{AutoScalingConfig: &adbrest.AutoScalingConfig{Policy: policy(false)}}}
	restWait(rs.Projects.Locations.Clusters.Instances.Patch(pool, off).UpdateMask("readPoolConfig.autoScalingConfig").Context(ctx).Do())
	waitNodes(1)

	// A schedule whose window is open: at least 2 nodes, with no
	// connections.
	on := &adbrest.Instance{ReadPoolConfig: &adbrest.ReadPoolConfig{AutoScalingConfig: &adbrest.AutoScalingConfig{
		Policy: &adbrest.Policy{Enabled: true, MaxNodeCount: 3},
		Schedules: []*adbrest.Schedule{{Name: "always", CronExpression: "* * * * *", DurationSec: 3600, MinNodeCount: 2,
			TimeZone: "America/New_York", Description: "every minute, for an hour"}}}}}
	restWait(rs.Projects.Locations.Clusters.Instances.Patch(pool, on).UpdateMask("readPoolConfig.autoScalingConfig").Context(ctx).Do())
	in = waitNodes(2)
	if in.ReadPoolConfig.AutoScalingConfig == nil {
		t.Fatal("no autoScalingConfig after the schedule's patch")
	}
	if sc := in.ReadPoolConfig.AutoScalingConfig.Schedules; len(sc) != 1 || sc[0].Name != "always" || sc[0].MinNodeCount != 2 {
		t.Errorf("schedules = %+v", sc)
	}
	_ = primary
}
