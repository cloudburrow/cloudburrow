//go:build compat

package compat

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/cloudsqlconn"
	cloudsqlmysql "cloud.google.com/go/cloudsqlconn/mysql/mysql"
	"cloud.google.com/go/cloudsqlconn/postgres/pgxv5"
	"google.golang.org/api/googleapi"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// readPoolEngine is one engine a read pool test runs on.
type readPoolEngine struct {
	version, table, create, whoami string
	dsn                            func(drv, conn string) string
	register                       func(string, ...cloudsqlconn.Option) (func() error, error)
}

func readPoolEngines() []readPoolEngine {
	var out []readPoolEngine
	if os.Getenv(EnvCloudSQL) != "" {
		out = append(out, readPoolEngine{version: "POSTGRES_17", table: "t", create: "CREATE TABLE t (v text)",
			// Each node's own server: its start time (inet_server_addr is
			// the tunnel's loopback, the same for every node).
			whoami: "SELECT pg_postmaster_start_time()::text",
			dsn: func(_, conn string) string {
				return fmt.Sprintf("host=%s user=postgres password=%s dbname=postgres sslmode=disable", conn, pgRootPassword)
			},
			register: func(n string, o ...cloudsqlconn.Option) (func() error, error) { return pgxv5.RegisterDriver(n, o...) }})
	}
	if os.Getenv(EnvMySQL) != "" {
		out = append(out, readPoolEngine{version: "MYSQL_8_4", table: "app.t", create: "CREATE TABLE app.t (v varchar(20))",
			whoami: "SELECT @@hostname",
			dsn:    func(drv, conn string) string { return fmt.Sprintf("root:Root-pass1@%s(%s)/mysql", drv, conn) },
			register: func(n string, o ...cloudsqlconn.Option) (func() error, error) {
				return cloudsqlmysql.RegisterDriver(n, o...)
			}})
	}
	return out
}

// readPoolDB opens a database/sql pool through the official connector.
func readPoolDB(t *testing.T, h *Harness, e readPoolEngine, connName string) *sql.DB {
	t.Helper()
	drv := fmt.Sprintf("cloudsql-rp-%d", time.Now().UnixNano())
	cleanup, err := e.register(drv, connectorOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cleanup() })
	db, err := sql.Open(drv, e.dsn(drv, connName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// deleteReadPoolInstance deletes name, waiting out an operation still
// running on it (an autoscaling one: a delete meanwhile is 409, as
// Google's is), and nothing when it does not exist.
func deleteReadPoolInstance(t *testing.T, svc *sqladmin.Service, project, name string) {
	t.Helper()
	for end := time.Now().Add(3 * time.Minute); ; time.Sleep(3 * time.Second) {
		d, err := svc.Instances.Delete(project, name).Do()
		if err == nil {
			waitSQLOp(t, svc, project, d)
			return
		}
		if strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "409") || time.Now().After(end) {
			if !strings.Contains(err.Error(), "404") {
				t.Errorf("delete %s: %v", name, err)
			}
			return
		}
	}
}

// waitReadPool polls instances.get until ok holds of the pool.
func waitReadPool(t *testing.T, svc *sqladmin.Service, project, name, what string, within time.Duration, ok func(*sqladmin.DatabaseInstance) bool) *sqladmin.DatabaseInstance {
	t.Helper()
	var in *sqladmin.DatabaseInstance
	var err error
	for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(2 * time.Second) {
		if in, err = svc.Instances.Get(project, name).Do(); err == nil && ok(in) {
			return in
		}
	}
	t.Fatalf("%s: %s: %+v, %v", name, what, in, err)
	return nil
}

// TestCloudSQLReadPools (#1524): through the official Go client, on an
// Enterprise Plus primary of each engine, a read pool is created with
// instanceType READ_POOL_INSTANCE and nodeCount 2, and answered with its
// two nodes (read-pool-node names, alternating zones, each its own IP
// address and DNS name, RUNNABLE). Through the official connector the
// pool's connection name is its read endpoint: a row written on the
// primary is read there, a write is refused, and new connections land on
// both nodes. A second pool's create while the first is being made is
// refused as Google refuses it; promoteReplica and restart are refused;
// nodeCount scales the pool out to 3 and in to 1, each node again
// serving the primary's rows. The pool is made a read replica (instanceType
// READ_REPLICA_INSTANCE, availabilityType ZONAL) and a read pool again.
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.promoteReplica, sql.instances.restart, sql.instances.delete, sql.connect.get, sql.connect.generateEphemeral
func TestCloudSQLReadPools(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" && os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql or cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	for _, e := range readPoolEngines() {
		t.Run(e.version, func(t *testing.T) {
			h := h.For(t)
			short := strings.ToLower(strings.SplitN(e.version, "_", 2)[0])
			primary, pool, pool2 := short+"-rpp-"+suffix, short+"-rp-"+suffix, short+"-rp2-"+suffix
			del := func(n string) { deleteReadPoolInstance(t, svc, project, n) }
			defer del(primary)
			defer del(pool)
			defer del(pool2)
			op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: primary, DatabaseVersion: e.version,
				RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
			if err != nil {
				t.Fatal(err)
			}
			waitSQLOp(t, svc, project, op)
			p, err := svc.Instances.Get(project, primary).Do()
			if err != nil {
				t.Fatal(err)
			}
			pdb := readPoolDB(t, h, e, p.ConnectionName)
			if strings.HasPrefix(e.version, "MYSQL") {
				if _, err := pdb.Exec("CREATE DATABASE app"); err != nil {
					t.Fatal(err)
				}
			}
			for _, q := range []string{e.create, "INSERT INTO " + e.table + " VALUES ('before')"} {
				if _, err := pdb.Exec(q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}

			op, err = svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: pool, MasterInstanceName: primary,
				InstanceType: "READ_POOL_INSTANCE", NodeCount: 2,
				Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
			if err != nil {
				t.Fatal(err)
			}
			// about-read-pools: one pool operation of a primary at a time.
			_, err = svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: pool2, MasterInstanceName: primary,
				InstanceType: "READ_POOL_INSTANCE", NodeCount: 1,
				Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
			if err == nil || !strings.Contains(err.Error(), "another operation was already in progress") {
				t.Errorf("a second pool while the first is created: %v", err)
			}
			waitSQLOp(t, svc, project, op)
			rp, err := svc.Instances.Get(project, pool).Do()
			if err != nil {
				t.Fatal(err)
			}
			if rp.InstanceType != "READ_POOL_INSTANCE" || rp.NodeCount != 2 || len(rp.Nodes) != 2 || rp.State != "RUNNABLE" ||
				rp.MasterInstanceName != project+":"+primary {
				t.Fatalf("pool: %+v", rp)
			}
			ips := map[string]bool{}
			for i, n := range rp.Nodes {
				want := fmt.Sprintf("%s-node-%02d", pool, i+1)
				if n.Name != want || n.State != "RUNNABLE" || n.GceZone == "" || len(n.IpAddresses) == 0 || n.DnsName == "" {
					t.Errorf("node %d: %+v", i+1, n)
				}
				for _, ip := range n.IpAddresses {
					ips[ip.IpAddress] = true
				}
			}
			if rp.Nodes[0].GceZone == rp.Nodes[1].GceZone {
				t.Errorf("both nodes in %s", rp.Nodes[0].GceZone)
			}
			// Each node has an address of its own, except where every
			// instance shares the host's one loopback address (macOS
			// without aliases: docs/gaps.md), as the primary's then shows.
			shared := len(p.IpAddresses) > 0 && ips[p.IpAddresses[0].IpAddress] && len(ips) == 1
			if len(ips) < 2 && !shared {
				t.Errorf("the nodes' addresses: %v, want one each", ips)
			}
			if p, err = svc.Instances.Get(project, primary).Do(); err != nil || len(p.ReplicaNames) != 1 || p.ReplicaNames[0] != pool {
				t.Errorf("the primary's replicaNames: %v (%v)", p.ReplicaNames, err)
			}

			// The read endpoint: the primary's rows, no writes, both nodes.
			rdb := readPoolDB(t, h, e, rp.ConnectionName)
			rdb.SetMaxIdleConns(0)
			read := func(what, want string) {
				t.Helper()
				deadline := time.Now().Add(2 * time.Minute)
				for {
					var n int
					err := rdb.QueryRow("SELECT count(*) FROM " + e.table + " WHERE v = '" + want + "'").Scan(&n)
					if err == nil && n == 1 {
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("%s: reading %q through the read endpoint: %d, %v", what, want, n, err)
					}
					time.Sleep(time.Second)
				}
			}
			read("after the create", "before")
			if _, err := rdb.Exec("INSERT INTO " + e.table + " VALUES ('nope')"); err == nil {
				t.Error("a write through the read endpoint was taken")
			}
			servers := func() map[string]bool {
				t.Helper()
				seen := map[string]bool{}
				for range 8 {
					var who string
					if err := rdb.QueryRow(e.whoami).Scan(&who); err != nil {
						t.Fatalf("%s: %v", e.whoami, err)
					}
					seen[who] = true
				}
				return seen
			}
			if seen := servers(); len(seen) != 2 {
				t.Errorf("8 connections through the read endpoint reached %v, want both nodes", seen)
			}

			for _, call := range []struct {
				what string
				do   func() error
			}{
				{"promoteReplica", func() error { _, err := svc.Instances.PromoteReplica(project, pool).Do(); return err }},
				{"restart", func() error { _, err := svc.Instances.Restart(project, pool).Do(); return err }},
			} {
				if err := call.do(); err == nil || !strings.Contains(err.Error(), "400") {
					t.Errorf("%s on a read pool: %v, want 400", call.what, err)
				}
			}

			// Scale out to 3, then in to 1.
			if _, err := pdb.Exec("INSERT INTO " + e.table + " VALUES ('scaled')"); err != nil {
				t.Fatal(err)
			}
			op, err = svc.Instances.Patch(project, pool, &sqladmin.DatabaseInstance{NodeCount: 3}).Do()
			if err != nil {
				t.Fatal(err)
			}
			waitSQLOp(t, svc, project, op)
			if rp, _ = svc.Instances.Get(project, pool).Do(); rp.NodeCount != 3 || len(rp.Nodes) != 3 || rp.Nodes[2].State != "RUNNABLE" {
				t.Errorf("after scaling out: %+v", rp)
			}
			read("after scaling out", "scaled")
			if seen := servers(); len(seen) != 3 {
				t.Errorf("after scaling out, 8 connections reached %v, want 3 nodes", seen)
			}
			op, err = svc.Instances.Patch(project, pool, &sqladmin.DatabaseInstance{NodeCount: 1}).Do()
			if err != nil {
				t.Fatal(err)
			}
			waitSQLOp(t, svc, project, op)
			if rp, _ = svc.Instances.Get(project, pool).Do(); rp.NodeCount != 1 || len(rp.Nodes) != 1 {
				t.Errorf("after scaling in: %+v", rp)
			}
			if seen := servers(); len(seen) != 1 {
				t.Errorf("after scaling in, 8 connections reached %v, want 1 node", seen)
			}
			read("after scaling in", "scaled")

			// A read replica again, and a read pool again (create-read-pool).
			op, err = svc.Instances.Patch(project, pool, &sqladmin.DatabaseInstance{InstanceType: "READ_REPLICA_INSTANCE",
				Settings: &sqladmin.Settings{AvailabilityType: "ZONAL"}}).Do()
			if err != nil {
				t.Fatal(err)
			}
			waitSQLOp(t, svc, project, op)
			if rp, _ = svc.Instances.Get(project, pool).Do(); rp.InstanceType != "READ_REPLICA_INSTANCE" || len(rp.Nodes) != 0 {
				t.Errorf("the pool made a replica: %+v", rp)
			}
			read("as a read replica", "scaled")
			op, err = svc.Instances.Patch(project, pool, &sqladmin.DatabaseInstance{InstanceType: "READ_POOL_INSTANCE", NodeCount: 2}).Do()
			if err != nil {
				t.Fatal(err)
			}
			waitSQLOp(t, svc, project, op)
			if rp, _ = svc.Instances.Get(project, pool).Do(); rp.InstanceType != "READ_POOL_INSTANCE" || len(rp.Nodes) != 2 {
				t.Errorf("the replica made a pool: %+v", rp)
			}
			read("a read pool again", "scaled")
		})
	}
}

// TestCloudSQLReadPoolAutoscaling (#1524, read-pool-autoscaling): a
// PostgreSQL read pool of one node with readPoolAutoScaleConfig (1 to 2
// nodes, AVERAGE_DB_CONNECTIONS 10, cooldowns of 60 s), through the
// official Go client and connector. 25 connections held open through the
// read endpoint scale it out to 2 nodes by an UPDATE operation; with them
// closed, and the scale-in cooldown passed (clock:advance, a CloudBurrow
// extension), it scales in to 1. The scale-out writes a system event
// audit log entry of cloudsql.instances.readPoolAutoScale with the old and
// new node counts, read with the official Logging client (#2345). While
// the scale-out runs, a patch of the primary and a user's insert on it
// are 409, and once it is done the primary's patch runs (#2345).
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.users.insert, sql.operations.list, sql.instances.delete, google.logging.v2.LoggingServiceV2/ListLogEntries
func TestCloudSQLReadPoolAutoscaling(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	e := readPoolEngines()[0]
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	primary, pool := "pg-asp-"+suffix, "pg-as-"+suffix
	del := func(n string) { deleteReadPoolInstance(t, svc, project, n) }
	defer del(primary)
	defer del(pool)
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: primary, DatabaseVersion: "POSTGRES_17",
		RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, project, op)
	op, err = svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: pool, MasterInstanceName: primary,
		InstanceType: "READ_POOL_INSTANCE", NodeCount: 1, Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2",
			ReadPoolAutoScaleConfig: &sqladmin.ReadPoolAutoScaleConfig{Enabled: true, MinNodeCount: 1, MaxNodeCount: 2,
				ScaleInCooldownSeconds: 60, ScaleOutCooldownSeconds: 60,
				TargetMetrics: []*sqladmin.TargetMetric{{Metric: "AVERAGE_DB_CONNECTIONS", TargetValue: 10}}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, project, op)
	rp, err := svc.Instances.Get(project, pool).Do()
	if err != nil {
		t.Fatal(err)
	}
	if c := rp.Settings.ReadPoolAutoScaleConfig; c == nil || !c.Enabled || c.MaxNodeCount != 2 || c.ScaleInCooldownSeconds != 60 {
		t.Fatalf("readPoolAutoScaleConfig: %+v", rp.Settings.ReadPoolAutoScaleConfig)
	}
	db := readPoolDB(t, h, e, rp.ConnectionName)
	ctx := context.Background()
	var held []*sql.Conn
	for range 25 {
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.PingContext(ctx); err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	// While the scale-out runs, the primary is blocked (#2345): "All other
	// operations on the read pool and the primary instance are blocked
	// until read pool autoscaling completes" (read-pool-autoscaling).
	t.Run("PrimaryBlocked", func(t *testing.T) { wantPrimaryBlockedWhileAutoscaling(t, svc, project, primary, pool) })
	waitReadPool(t, svc, project, pool, "scaled out to 2 nodes by 25 connections", 4*time.Minute, func(in *sqladmin.DatabaseInstance) bool {
		return in.NodeCount == 2 && len(in.Nodes) == 2 && in.Nodes[1].State == "RUNNABLE" && in.State == "RUNNABLE"
	})
	ops, err := svc.Operations.List(project).Instance(pool).Do()
	if err != nil {
		t.Fatal(err)
	}
	if len(ops.Items) == 0 || ops.Items[0].OperationType != "UPDATE" {
		t.Errorf("the scale-out's operation: %+v", ops.Items)
	}
	// Its system event audit log entry (#2345), where Cloud Logging is
	// served.
	t.Run("AuditLog", func(t *testing.T) { wantReadPoolAutoScaleAudit(t, h.For(t), project, pool, 1, 2) })
	// The scale done, the primary's changes run again.
	op, err = svc.Instances.Patch(project, primary, &sqladmin.DatabaseInstance{
		Settings: &sqladmin.Settings{UserLabels: map[string]string{"scaled": "yes"}}}).Do()
	if err != nil {
		t.Fatalf("a patch of the primary after the scale-out: %v", err)
	}
	waitSQLOp(t, svc, project, op)
	for _, c := range held {
		_ = c.Close()
	}
	_ = db.Close()
	advanceSQLClock(t, h, 2*time.Minute)
	waitReadPool(t, svc, project, pool, "scaled in to 1 node", 4*time.Minute, func(in *sqladmin.DatabaseInstance) bool {
		return in.NodeCount == 1 && len(in.Nodes) == 1 && in.State == "RUNNABLE"
	})
}

// TestGcloudSQLReadPools (#1524): `gcloud sql instances create
// --instance-type=READ_POOL_INSTANCE --node-count=2` makes a read pool of
// an Enterprise Plus primary, describe shows its nodeCount and nodes;
// `gcloud sql instances patch --node-count=1` scales it in, and patch's
// --auto-scale-* flags set readPoolAutoScaleConfig, through the
// configuration `cloudburrow gcloud-setup` writes, with egress to Google
// blocked.
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete, sql.operations.get
func TestGcloudSQLReadPools(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	g := newGcloudSession(t, h)
	suffix := time.Now().UnixNano() % 1e6
	primary, pool := fmt.Sprintf("gcloud-rpp-%d", suffix), fmt.Sprintf("gcloud-rp-%d", suffix)
	g.must("sql", "instances", "create", primary, "--project", g.project, "--database-version=POSTGRES_17",
		"--edition=ENTERPRISE_PLUS", "--root-password=Root-pass1", "--tier=db-perf-optimized-N-2", "--region=us-central1", "--quiet")
	defer g.run(nil, "sql", "instances", "delete", primary, "--project", g.project, "--quiet")
	g.must("sql", "instances", "create", pool, "--project", g.project, "--master-instance-name="+primary,
		"--instance-type=READ_POOL_INSTANCE", "--node-count=2", "--edition=ENTERPRISE_PLUS", "--tier=db-perf-optimized-N-2",
		"--region=us-central1", "--quiet")
	defer g.run(nil, "sql", "instances", "delete", pool, "--project", g.project, "--quiet")
	desc := func(format string) string {
		t.Helper()
		return strings.TrimSpace(g.must("sql", "instances", "describe", pool, "--project", g.project, "--format="+format))
	}
	if got := desc("value(instanceType,nodeCount,nodes.len())"); strings.Join(strings.Fields(got), " ") != "READ_POOL_INSTANCE 2 2" {
		t.Errorf("describe: %q, want READ_POOL_INSTANCE 2 2", got)
	}
	if got := desc("value(nodes[0].name)"); got != pool+"-node-01" {
		t.Errorf("the first node: %q", got)
	}
	g.must("sql", "instances", "patch", pool, "--project", g.project, "--node-count=1", "--quiet")
	if got := desc("value(nodeCount,nodes.len())"); strings.Join(strings.Fields(got), " ") != "1 1" {
		t.Errorf("after --node-count=1: %q", got)
	}
	g.must("sql", "instances", "patch", pool, "--project", g.project, "--auto-scale-enabled", "--auto-scale-min-node-count=1",
		"--auto-scale-max-node-count=3", "--auto-scale-target-metrics=AVERAGE_CPU_UTILIZATION=0.5",
		"--auto-scale-in-cooldown-seconds=120", "--auto-scale-out-cooldown-seconds=90", "--quiet")
	got := desc("value(settings.readPoolAutoScaleConfig.enabled,settings.readPoolAutoScaleConfig.minNodeCount," +
		"settings.readPoolAutoScaleConfig.maxNodeCount,settings.readPoolAutoScaleConfig.scaleInCooldownSeconds," +
		"settings.readPoolAutoScaleConfig.scaleOutCooldownSeconds,settings.readPoolAutoScaleConfig.targetMetrics[0].metric)")
	if strings.Join(strings.Fields(got), " ") != "True 1 3 120 90 AVERAGE_CPU_UTILIZATION" {
		t.Errorf("readPoolAutoScaleConfig: %q", got)
	}
	if out, err := g.run(nil, "sql", "instances", "patch", pool, "--project", g.project, "--node-count=21", "--quiet"); err == nil {
		t.Errorf("--node-count=21 was taken: %s", out)
	}
	g.must("sql", "instances", "delete", pool, "--project", g.project, "--quiet")
	g.must("sql", "instances", "delete", primary, "--project", g.project, "--quiet")
}

// wantPrimaryBlockedWhileAutoscaling waits for the autoscaler's UPDATE of
// pool to be running and checks that a patch of primary and a user's
// insert on it are refused meanwhile with 409, "Operation failed because
// another operation was already in progress" (#2345).
func wantPrimaryBlockedWhileAutoscaling(t *testing.T, svc *sqladmin.Service, project, primary, pool string) {
	t.Helper()
	for end := time.Now().Add(4 * time.Minute); ; time.Sleep(time.Second) {
		if time.Now().After(end) {
			t.Fatal("the autoscaler's UPDATE operation was never seen running")
		}
		ops, err := svc.Operations.List(project).Instance(pool).Do()
		if err != nil {
			t.Fatal(err)
		}
		if len(ops.Items) > 0 && ops.Items[0].OperationType == "UPDATE" {
			if ops.Items[0].Status == "DONE" {
				t.Fatal("the scale-out finished before the primary could be tried: no window to check")
			}
			break
		}
	}
	_, err := svc.Instances.Patch(project, primary, &sqladmin.DatabaseInstance{
		Settings: &sqladmin.Settings{UserLabels: map[string]string{"blocked": "yes"}}}).Do()
	if ge, ok := err.(*googleapi.Error); !ok || ge.Code != 409 || !strings.Contains(ge.Message, "another operation was already in progress") {
		t.Errorf("a patch of the primary while its pool autoscales: %v, want 409", err)
	}
	_, err = svc.Users.Insert(project, primary, &sqladmin.User{Name: "blocked", Password: "Blocked-pass1"}).Do()
	if ge, ok := err.(*googleapi.Error); !ok || ge.Code != 409 {
		t.Errorf("a user's insert on the primary while its pool autoscales: %v, want 409", err)
	}
	if in, err := svc.Instances.Get(project, primary).Do(); err != nil || in.State != "RUNNABLE" {
		t.Errorf("a read of the primary while its pool autoscales: %v", err)
	}
}
