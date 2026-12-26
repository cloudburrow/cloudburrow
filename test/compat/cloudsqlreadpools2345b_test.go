//go:build compat

package compat

// Cloud SQL read pools, round 2 of #2345: the operations Google names for
// a pool (CREATE_READ_POOL, REPAIR_READ_POOL), the automatic repair of a
// node that is down or whose replication is broken, maintenance of a
// primary's pools before the primary, Terraform's
// google_sql_database_instance read pool, and SQL Server read pools: the
// licence refusal anybody can run, and the pool itself only for a person
// who accepted Microsoft's licence.

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/logging/logadmin"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"
	auditpb "google.golang.org/genproto/googleapis/cloud/audit"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// wantReadPoolAutoScaleAudit reads, with the official Logging client, the
// system event audit log entry of read pool pool's autoscaling from from
// to to nodes: cloudsql.googleapis.com's cloudsql.instances.readPoolAutoScale
// on the pool's cloudsql_database, "which contains the old and new node
// count" (read-pool-autoscaling). It skips where Cloud Logging is not
// served.
func wantReadPoolAutoScaleAudit(t *testing.T, h *Harness, project, pool string, from, to int) {
	t.Helper()
	logAddr := shardEndpoint(h, envSQLLogging, EnvLogging)
	ctx := h.Context()
	ac, err := logadmin.NewClient(ctx, "projects/"+project, option.WithEndpoint(logAddr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer ac.Close()
	filter := `logName = "projects/` + project + `/logs/cloudaudit.googleapis.com%2Fsystem_event" AND ` +
		`protoPayload.methodName = "cloudsql.instances.readPoolAutoScale" AND resource.labels.database_id = "` + project + ":" + pool + `"`
	var seen []string
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(2 * time.Second) {
		seen = nil
		it := ac.Entries(ctx, logadmin.Filter(filter))
		for {
			e, err := it.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				t.Fatalf("entries: %v", err)
			}
			a, ok := e.Payload.(*auditpb.AuditLog)
			if !ok {
				seen = append(seen, fmt.Sprintf("payload %T", e.Payload))
				continue
			}
			md := a.GetMetadata().AsMap()
			seen = append(seen, fmt.Sprintf("%s %s %v", e.Resource.GetType(), a.ServiceName, md))
			if e.Resource.GetType() == "cloudsql_database" && a.ServiceName == "cloudsql.googleapis.com" &&
				md["oldNodeCount"] == float64(from) && md["newNodeCount"] == float64(to) {
				return
			}
		}
	}
	t.Errorf("no readPoolAutoScale audit entry from %d to %d nodes for %s; entries: %v", from, to, pool, seen)
}

// poolOp waits for an operation of typ on instance name that is DONE, and
// answers it.
func poolOp(t *testing.T, svc *sqladmin.Service, project, name, typ string, within time.Duration) *sqladmin.Operation {
	t.Helper()
	for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(3 * time.Second) {
		ops, err := svc.Operations.List(project).Instance(name).Do()
		if err != nil {
			t.Fatal(err)
		}
		for _, op := range ops.Items {
			if op.OperationType == typ && op.Status == "DONE" {
				if op.Error != nil {
					t.Fatalf("%s operation on %s: %+v", typ, name, op.Error.Errors[0])
				}
				return op
			}
		}
	}
	t.Fatalf("%s has no finished %s operation after %s", name, typ, within)
	return nil
}

// countPoolOps is how many operations of typ instance name has.
func countPoolOps(t *testing.T, svc *sqladmin.Service, project, name, typ string) int {
	t.Helper()
	ops, err := svc.Operations.List(project).Instance(name).Do()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, op := range ops.Items {
		if op.OperationType == typ {
			n++
		}
	}
	return n
}

// TestCloudSQLReadPoolRepair (#2345), through the official Go client and
// connector: a read pool's create is a CREATE_READ_POOL operation. Its
// second node's server is taken down (its Deployment scaled to no pods,
// as a crashed node is): the node answers REPAIRING, and Cloud SQL
// repairs it in a REPAIR_READ_POOL operation, the node RUNNABLE again
// with the primary's rows. Then its first node's replication is broken
// (primary_conninfo pointed nowhere): it is rebuilt from the primary in a
// second REPAIR_READ_POOL operation and serves a row written since. The
// read endpoint reads the primary's rows throughout.
// covers: sql.instances.insert, sql.instances.get, sql.operations.list, sql.instances.delete, sql.connect.get, sql.connect.generateEphemeral
func TestCloudSQLReadPoolRepair(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	kubeconfig := strings.TrimSpace(os.Getenv(envKubeconfig))
	if kubeconfig == "" {
		t.Skipf("%s is not set: the test takes a node's server down in the instance's cluster", envKubeconfig)
	}
	kubectl := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("kubectl", append([]string{"--kubeconfig", kubeconfig, "-n", "cloudburrow"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("kubectl %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	n := time.Now().UnixNano() % 1e6
	primary, name := fmt.Sprintf("rpr-p-%d", n), fmt.Sprintf("rpr-%d", n)
	_, pdb := readPoolPrimary(t, h, svc, primary, "us-central1")
	t.Cleanup(func() { deleteReadPoolInstance(t, svc, project, name) })
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, MasterInstanceName: primary,
		InstanceType: "READ_POOL_INSTANCE", NodeCount: 2,
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if op.OperationType != "CREATE_READ_POOL" {
		t.Errorf("the pool's create is a %s operation, want CREATE_READ_POOL", op.OperationType)
	}
	waitSQLOp(t, svc, project, op)
	rp := waitReadPool(t, svc, project, name, "RUNNABLE", 5*time.Minute, func(in *sqladmin.DatabaseInstance) bool {
		return in.State == "RUNNABLE" && len(in.Nodes) == 2 && in.Nodes[0].State == "RUNNABLE" && in.Nodes[1].State == "RUNNABLE"
	})
	rdb := readPoolDB(t, h, readPoolEngines()[0], rp.ConnectionName)
	reads := func(what, want string) {
		t.Helper()
		eventually(t, what, func() error {
			var v string
			if err := rdb.QueryRow("SELECT string_agg(v, ',' ORDER BY v) FROM t").Scan(&v); err != nil {
				return err
			}
			if v != want {
				return fmt.Errorf("t holds %q, want %q", v, want)
			}
			return nil
		})
	}
	reads("the pool before any repair", "before")

	// A node that is down: REPAIRING, then repaired.
	kubectl("scale", "deployment/sqlinst-"+name+"-node-02", "--replicas=0")
	waitReadPool(t, svc, project, name, "node 2 REPAIRING", 3*time.Minute, func(in *sqladmin.DatabaseInstance) bool {
		return len(in.Nodes) == 2 && in.Nodes[1].State == "REPAIRING" && in.State == "RUNNABLE"
	})
	poolOp(t, svc, project, name, "REPAIR_READ_POOL", 6*time.Minute)
	waitReadPool(t, svc, project, name, "node 2 RUNNABLE again", 3*time.Minute, func(in *sqladmin.DatabaseInstance) bool {
		return len(in.Nodes) == 2 && in.Nodes[1].State == "RUNNABLE"
	})
	if got := kubectl("get", "deployment/sqlinst-"+name+"-node-02", "-o", "jsonpath={.spec.replicas}"); got != "1" {
		t.Errorf("node 2's Deployment after the repair has %s pods, want 1", got)
	}
	reads("the pool after node 2's repair", "before")

	// A node whose replication is broken: rebuilt from the primary.
	kubectl("exec", "deployment/sqlinst-"+name+"-node-01", "--", "sh", "-c",
		`psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d postgres -c "ALTER SYSTEM SET primary_conninfo = 'host=127.0.0.1 port=1'" -c "SELECT pg_reload_conf()"`)
	eventually(t, "a row on the primary", func() error { _, err := pdb.Exec("INSERT INTO t VALUES ('during')"); return err })
	for end := time.Now().Add(7 * time.Minute); countPoolOps(t, svc, project, name, "REPAIR_READ_POOL") < 2; time.Sleep(5 * time.Second) {
		if time.Now().After(end) {
			t.Fatalf("no second REPAIR_READ_POOL operation for the node whose replication is broken")
		}
	}
	waitReadPool(t, svc, project, name, "both nodes RUNNABLE after the rebuild", 5*time.Minute, func(in *sqladmin.DatabaseInstance) bool {
		return len(in.Nodes) == 2 && in.Nodes[0].State == "RUNNABLE" && in.Nodes[1].State == "RUNNABLE"
	})
	conninfo := kubectl("exec", "deployment/sqlinst-"+name+"-node-01", "--", "sh", "-c",
		`psql -qAt -U "$POSTGRES_USER" -d postgres -c "SHOW primary_conninfo"`)
	if strings.Contains(conninfo, "port=1 ") || strings.HasSuffix(conninfo, "port=1") {
		t.Errorf("node 1 still has the broken primary_conninfo %q: it was not rebuilt", conninfo)
	}
	got := kubectl("exec", "deployment/sqlinst-"+name+"-node-01", "--", "sh", "-c",
		`psql -qAt -U "$POSTGRES_USER" -d postgres -c "SELECT string_agg(v, ',' ORDER BY v) FROM t"`)
	if got != "before,during" {
		t.Errorf("node 1 after its rebuild holds %q, want before,during", got)
	}
	reads("the pool after node 1's rebuild", "before,during")
}

// TestCloudSQLReadPoolMaintenance (#2345), through the official Go
// client: a primary's maintenance event, run at once
// (rescheduleMaintenance IMMEDIATE), maintains its read pool first: the
// pool's MAINTENANCE operation ends before the primary's begins ("Cloud
// SQL always maintains read replicas before the primary instance"; "A
// read pool receives maintenance before its primary instance"). The pool
// is RUNNABLE after, its nodes serving the primary's rows.
// covers: sql.instances.insert, sql.instances.get, sql.projects.instances.rescheduleMaintenance, sql.operations.list, sql.instances.delete
func TestCloudSQLReadPoolMaintenance(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	n := time.Now().UnixNano() % 1e6
	primary, name := fmt.Sprintf("rpm-p-%d", n), fmt.Sprintf("rpm-%d", n)
	readPoolPrimary(t, h, svc, primary, "us-central1")
	t.Cleanup(func() { deleteReadPoolInstance(t, svc, project, name) })
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, MasterInstanceName: primary,
		InstanceType: "READ_POOL_INSTANCE", NodeCount: 2,
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, project, op)

	scheduleSQLMaintenance(t, h, project, primary, time.Time{})
	if _, err := svc.Projects.Instances.RescheduleMaintenance(project, primary, &sqladmin.SqlInstancesRescheduleMaintenanceRequestBody{
		Reschedule: &sqladmin.Reschedule{RescheduleType: "IMMEDIATE"}}).Do(); err != nil {
		t.Fatalf("IMMEDIATE: %v", err)
	}
	pm := poolOp(t, svc, project, primary, "MAINTENANCE", 8*time.Minute)
	rm := poolOp(t, svc, project, name, "MAINTENANCE", time.Minute)
	pStart, err1 := time.Parse(time.RFC3339Nano, pm.StartTime)
	rEnd, err2 := time.Parse(time.RFC3339Nano, rm.EndTime)
	if err1 != nil || err2 != nil || rEnd.After(pStart) {
		t.Errorf("the pool's maintenance ended at %s, the primary's began at %s: want the pool's first (%v %v)", rm.EndTime, pm.StartTime, err1, err2)
	}
	rp := waitReadPool(t, svc, project, name, "RUNNABLE after maintenance", 3*time.Minute, func(in *sqladmin.DatabaseInstance) bool {
		return in.State == "RUNNABLE" && len(in.Nodes) == 2 && in.Nodes[0].State == "RUNNABLE" && in.Nodes[1].State == "RUNNABLE"
	})
	rdb := readPoolDB(t, h, readPoolEngines()[0], rp.ConnectionName)
	eventually(t, "the pool's rows after maintenance", func() error {
		var v string
		if err := rdb.QueryRow("SELECT v FROM t").Scan(&v); err != nil {
			return err
		}
		if v != "before" {
			return fmt.Errorf("t holds %q", v)
		}
		return nil
	})
}

// TestTerraformSQLReadPool2345 (#2345): a google_sql_database_instance
// read pool (instance_type READ_POOL_INSTANCE and node_count, as
// create-read-pool's Terraform sample writes them) applies through
// `cloudburrow terraform` with the official hashicorp/google provider
// beside its Enterprise Plus primary, with 2 nodes; its plan is then
// empty; node_count = 3 scales it. settings.read_pool_auto_scale_config
// (read-pool-autoscaling's sample) then turns autoscaling on, the
// provider leaving node_count to the autoscaler, and the plan is empty
// again; destroy removes both.
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete, sql.operations.get
func TestTerraformSQLReadPool2345(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	svc := sqlAdminService(t, h)
	m := newTFModule(t)
	n := time.Now().UnixNano() % 1e6
	p, r := fmt.Sprintf("tf-rpp-%d", n), fmt.Sprintf("tf-rp-%d", n)
	module := func(nodes int, autoscale bool) string {
		as := ""
		if autoscale {
			as = `
    read_pool_auto_scale_config {
      enabled                    = true
      min_node_count             = 1
      max_node_count             = 3
      disable_scale_in           = true
      scale_in_cooldown_seconds  = 600
      scale_out_cooldown_seconds = 600
      target_metrics {
        metric       = "AVERAGE_DB_CONNECTIONS"
        target_value = 1000
      }
    }`
		}
		return fmt.Sprintf(`
resource "google_sql_database_instance" "primary" {
  project             = %[1]q
  name                = %[2]q
  region              = "us-central1"
  database_version    = "POSTGRES_17"
  root_password       = "Root-pass1"
  deletion_protection = false
  settings {
    tier    = "db-perf-optimized-N-2"
    edition = "ENTERPRISE_PLUS"
  }
}

resource "google_sql_database_instance" "pool" {
  project              = %[1]q
  name                 = %[3]q
  region               = "us-central1"
  database_version     = "POSTGRES_17"
  master_instance_name = google_sql_database_instance.primary.name
  instance_type        = "READ_POOL_INSTANCE"
  node_count           = %[4]d
  deletion_protection  = false
  settings {
    tier    = "db-perf-optimized-N-2"
    edition = "ENTERPRISE_PLUS"%[5]s
  }
}
`, m.project, p, r, nodes, as)
	}
	m.write(module(2, false))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	in, err := svc.Instances.Get(m.project, r).Do()
	if err != nil || in.InstanceType != "READ_POOL_INSTANCE" || in.NodeCount != 2 || len(in.Nodes) != 2 ||
		in.MasterInstanceName != m.project+":"+p {
		t.Fatalf("after apply: %+v %v", in, err)
	}
	m.planClean()
	m.write(module(3, false))
	m.apply()
	if in, err = svc.Instances.Get(m.project, r).Do(); err != nil || in.NodeCount != 3 || len(in.Nodes) != 3 {
		t.Fatalf("after node_count = 3: %+v %v", in, err)
	}
	m.planClean()
	m.write(module(3, true))
	m.apply()
	in, err = svc.Instances.Get(m.project, r).Do()
	if err != nil || in.Settings.ReadPoolAutoScaleConfig == nil || !in.Settings.ReadPoolAutoScaleConfig.Enabled ||
		in.Settings.ReadPoolAutoScaleConfig.MaxNodeCount != 3 || !in.Settings.ReadPoolAutoScaleConfig.DisableScaleIn ||
		len(in.Settings.ReadPoolAutoScaleConfig.TargetMetrics) != 1 {
		t.Fatalf("after read_pool_auto_scale_config: %+v %v", in.Settings, err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	_, err = svc.Instances.Get(m.project, r).Do()
	wantHTTP(t, "instances.get of the pool after destroy", err, 404)
}

// TestCloudSQLServerReadPoolRefusedWithoutEULA (#2345): with no
// acceptance of Microsoft's licence, a SQL Server read pool
// (SQLSERVER_2022_ENTERPRISE, READ_POOL_INSTANCE) is FAILED_PRECONDITION
// (412) saying how to accept, before its primary is looked up, and no
// instance is made.
// covers: sql.instances.insert, sql.instances.get
func TestCloudSQLServerReadPoolRefusedWithoutEULA(t *testing.T) {
	h := New(t)
	svc := sqlAdminService(t, h)
	if mssqlOptedIn() {
		t.Skip(EnvAcceptMSSQLEULA + "=Y: this instance was started accepting Microsoft's licence; TestCloudSQLServerReadPool runs instead")
	}
	project := h.Project()
	name := fmt.Sprintf("msrp-%d", time.Now().UnixNano()%1e6)
	_, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, MasterInstanceName: "ms-primary",
		DatabaseVersion: "SQLSERVER_2022_ENTERPRISE", InstanceType: "READ_POOL_INSTANCE", NodeCount: 2,
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
	wantHTTP(t, "a SQL Server read pool", err, 412)
	wantEULARefusal(t, "a SQL Server read pool", err, "")
	_, err = svc.Instances.Get(project, name).Do()
	wantHTTP(t, "get of the refused pool", err, 404)
}

// TestCloudSQLServerReadPool (#2345): only for a person who accepted
// Microsoft's licence (CLOUDBURROW_ACCEPT_MSSQL_EULA=Y for `cloudburrow
// up` and the test); no CloudBurrow run accepts it, so this has never run
// (UNVERIFIED, re-read 2026-12-02: docs/gaps.md). Through the official Go client
// and connector, a SQLSERVER_2022_ENTERPRISE Enterprise Plus primary
// with rows gets a read pool of two nodes (CREATE_READ_POOL), whose read
// endpoint, as sqlserver, reads them and refuses a write; a row written
// on the primary reaches the pool once its log is shipped; the pool
// scales to three nodes; eight nodes are refused.
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete, sql.connect.get, sql.connect.generateEphemeral
func TestCloudSQLServerReadPool(t *testing.T) {
	h := New(t)
	svc := sqlAdminService(t, h)
	mssqlSkip(t)
	project := h.Project()
	n := time.Now().UnixNano() % 1e6
	primary, name := fmt.Sprintf("msrp-p-%d", n), fmt.Sprintf("msrp-%d", n)
	const pw = "Str0ng!Passw0rd"
	mssqlRunnable(t, svc, project, &sqladmin.DatabaseInstance{Name: primary, DatabaseVersion: "SQLSERVER_2022_ENTERPRISE", RootPassword: pw,
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}})
	db := mssqlNotes(t, h, svc, project, primary, pw)
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, MasterInstanceName: primary,
		DatabaseVersion: "SQLSERVER_2022_ENTERPRISE", InstanceType: "READ_POOL_INSTANCE", NodeCount: 2,
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { deleteReadPoolInstance(t, svc, project, name) })
	if op.OperationType != "CREATE_READ_POOL" {
		t.Errorf("the pool's create is a %s operation, want CREATE_READ_POOL", op.OperationType)
	}
	mssqlOpDone(t, svc, project, "create the pool", op, nil)
	waitReadPool(t, svc, project, name, "RUNNABLE", 15*time.Minute, func(in *sqladmin.DatabaseInstance) bool {
		return in.State == "RUNNABLE" && len(in.Nodes) == 2 && in.Nodes[0].State == "RUNNABLE" && in.Nodes[1].State == "RUNNABLE"
	})
	rdb := mssqlDB(t, h, svc, project, name, "sqlserver", pw, "orders")
	if got := mssqlRows(t, rdb); got != "1=one" {
		t.Errorf("the pool's rows: %q", got)
	}
	if _, err := rdb.Exec("INSERT dbo.notes VALUES (9, N'no')"); err == nil {
		t.Error("a write through the read endpoint succeeded")
	}
	mssqlExec(t, db, "INSERT dbo.notes VALUES (2, N'two')")
	deadline := time.Now().Add(3 * time.Minute)
	for got := ""; got != "1=one;2=two"; got = mssqlRows(t, mssqlDB(t, h, svc, project, name, "sqlserver", pw, "orders")) {
		if time.Now().After(deadline) {
			t.Fatalf("the pool's rows %q never caught up", got)
		}
		time.Sleep(5 * time.Second)
	}
	op, err = svc.Instances.Patch(project, name, &sqladmin.DatabaseInstance{NodeCount: 3}).Do()
	mssqlOpDone(t, svc, project, "scale the pool to 3", op, err)
	waitReadPool(t, svc, project, name, "3 nodes", 15*time.Minute, func(in *sqladmin.DatabaseInstance) bool {
		return len(in.Nodes) == 3 && in.Nodes[2].State == "RUNNABLE"
	})
	_, err = svc.Instances.Patch(project, name, &sqladmin.DatabaseInstance{NodeCount: 8}).Do()
	wantHTTP(t, "a SQL Server pool of 8 nodes", err, 400)
}
