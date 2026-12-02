//go:build compat

package compat

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLRegionalReadReplicaFailover1524 (#1524): through the official
// Go client and cloud.google.com/go/cloudsqlconn, a read replica with
// settings.availabilityType REGIONAL, as Google documents it ("Configuring
// a read replica for high availability is done the same way as for a
// primary instance", manage-replicas, re-read 2026-12-01), on PostgreSQL 17
// and MySQL 8.4: the replica reports REGIONAL with a secondaryGceZone; the
// primary's rows reach it; instances.failover of the replica swaps its
// zones and it stays the primary's read replica (masterInstanceName, read
// only), with the rows written before and a row written on the primary
// after the failover.
// covers: sql.instances.insert, sql.instances.get, sql.instances.failover, sql.instances.delete, sql.operations.get, sql.connect.get, sql.connect.generateEphemeral
func TestCloudSQLRegionalReadReplicaFailover1524(t *testing.T) {
	h := New(t)
	svc := sqlAdminService(t, h)
	project := h.Project()
	type eng struct {
		name, version, table, setup string
		e                           sqlEngine
		ph                          string
	}
	var engines []eng
	if os.Getenv(EnvCloudSQL) != "" {
		engines = append(engines, eng{"postgres", "POSTGRES_17", "orders", "", sqlEngine{}, "$1"})
	}
	if os.Getenv(EnvMySQL) != "" {
		engines = append(engines, eng{"mysql", "MYSQL_8_4", "shop.orders", "CREATE DATABASE shop", sqlEngine{mysql: true}, "?"})
	}
	if len(engines) == 0 {
		t.Skip("needs --services cloudsql or cloudsql-mysql")
	}
	n := time.Now().UnixNano() % 1e6
	for _, en := range engines {
		t.Run(en.name, func(t *testing.T) {
			h := h.For(t)
			pName, rName := fmt.Sprintf("rr-%s-p-%d", en.name[:2], n), fmt.Sprintf("rr-%s-r-%d", en.name[:2], n)
			p := createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: pName, DatabaseVersion: en.version,
				RootPassword: "Root-pass1", Region: "us-central1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
			pdb := en.e.root(t, h, p.ConnectionName)
			stmts := []string{"CREATE TABLE " + en.table + " (id int PRIMARY KEY, item varchar(40))",
				"INSERT INTO " + en.table + " VALUES (1, 'before the replica')"}
			if en.setup != "" {
				stmts = append([]string{en.setup}, stmts...)
			}
			for _, q := range stmts {
				q := q
				eventually(t, q, func() error { _, err := pdb.Exec(q); return err })
			}
			r := createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: rName, DatabaseVersion: en.version,
				MasterInstanceName: pName, InstanceType: "READ_REPLICA_INSTANCE", Region: "us-central1",
				Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", AvailabilityType: "REGIONAL"}})
			if r.Settings.AvailabilityType != "REGIONAL" || r.SecondaryGceZone == "" || r.SecondaryGceZone == r.GceZone ||
				r.MasterInstanceName != project+":"+pName {
				t.Fatalf("the REGIONAL replica: availability %s zones %s/%s master %s", r.Settings.AvailabilityType, r.GceZone,
					r.SecondaryGceZone, r.MasterInstanceName)
			}
			rdb := en.e.root(t, h, r.ConnectionName)
			seen := func(db *sql.DB, what string, id int, item string) {
				t.Helper()
				deadline := time.Now().Add(3 * time.Minute)
				for {
					var got string
					err := db.QueryRow("SELECT item FROM "+en.table+" WHERE id = "+en.ph, id).Scan(&got)
					if err == nil && got == item {
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("%s: %v (%q)", what, err, got)
					}
					time.Sleep(time.Second)
				}
			}
			seen(rdb, "the primary's row on the REGIONAL replica", 1, "before the replica")
			if _, err := pdb.Exec("INSERT INTO " + en.table + " VALUES (2, 'before the failover')"); err != nil {
				t.Fatal(err)
			}
			seen(rdb, "a row written before the failover", 2, "before the failover")

			op, err := svc.Instances.Failover(project, rName, &sqladmin.InstancesFailoverRequest{
				FailoverContext: &sqladmin.FailoverContext{SettingsVersion: r.Settings.SettingsVersion}}).Do()
			if err != nil {
				t.Fatalf("failover of the REGIONAL replica: %v", err)
			}
			if op = waitSQLOpDone(t, svc, project, op); op.Error != nil || op.OperationType != "FAILOVER" {
				t.Fatalf("failover of the REGIONAL replica: %s %+v", op.OperationType, op.Error)
			}
			after, err := svc.Instances.Get(project, rName).Do()
			if err != nil {
				t.Fatal(err)
			}
			if after.State != "RUNNABLE" || after.GceZone != r.SecondaryGceZone || after.SecondaryGceZone != r.GceZone ||
				after.MasterInstanceName != project+":"+pName || after.InstanceType != "READ_REPLICA_INSTANCE" {
				t.Errorf("after its failover the replica is %s in %s/%s, master %q type %s (zones were %s/%s)", after.State,
					after.GceZone, after.SecondaryGceZone, after.MasterInstanceName, after.InstanceType, r.GceZone, r.SecondaryGceZone)
			}
			rdb2 := en.e.root(t, h, r.ConnectionName)
			seen(rdb2, "a row written before the failover, on the replica's new server", 2, "before the failover")
			if _, err := pdb.Exec("INSERT INTO " + en.table + " VALUES (3, 'after the failover')"); err != nil {
				t.Fatal(err)
			}
			seen(rdb2, "a row the primary wrote after the replica's failover", 3, "after the failover")
			if _, err := rdb2.Exec("INSERT INTO " + en.table + " VALUES (100, 'on the replica')"); err == nil {
				t.Error("the replica took a write after its failover")
			}
		})
	}
}

// TestCloudSQLSwitchoverRegionalPrimary1524 (#1524): advanced disaster
// recovery with a REGIONAL primary, through the official Go client, on
// Enterprise Plus PostgreSQL 17 and MySQL 8.4: the REGIONAL primary
// designates its cross-region replica its DR replica, and
// instances.switchover reverses their roles with no data lost. The old
// primary keeps REGIONAL as the new primary's replica; rows written on
// the new primary reach it, and it refuses writes. A second switchover
// switches them back, and the original primary takes writes that reach its
// replica.
// covers: sql.instances.switchover, sql.instances.patch, sql.instances.insert, sql.instances.get, sql.instances.delete, sql.instances.promoteReplica, sql.operations.get, sql.connect.get, sql.connect.generateEphemeral
func TestCloudSQLSwitchoverRegionalPrimary1524(t *testing.T) {
	h := New(t)
	svc := sqlAdminService(t, h)
	project := h.Project()
	type eng struct {
		name, version, table, setup string
		e                           sqlEngine
		ph                          string
	}
	var engines []eng
	if os.Getenv(EnvCloudSQL) != "" {
		engines = append(engines, eng{"postgres", "POSTGRES_17", "orders", "", sqlEngine{}, "$1"})
	}
	if os.Getenv(EnvMySQL) != "" {
		engines = append(engines, eng{"mysql", "MYSQL_8_4", "shop.orders", "CREATE DATABASE shop", sqlEngine{mysql: true}, "?"})
	}
	if len(engines) == 0 {
		t.Skip("needs --services cloudsql or cloudsql-mysql")
	}
	n := time.Now().UnixNano() % 1e6
	plus := func(avail string) *sqladmin.Settings {
		return &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS", AvailabilityType: avail}
	}
	for _, en := range engines {
		t.Run(en.name, func(t *testing.T) {
			h := h.For(t)
			pName, rName := fmt.Sprintf("swr-%s-p-%d", en.name[:2], n), fmt.Sprintf("swr-%s-r-%d", en.name[:2], n)
			p := createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: pName, DatabaseVersion: en.version,
				RootPassword: "Root-pass1", Region: "us-central1", Settings: plus("REGIONAL")})
			pdb := en.e.root(t, h, p.ConnectionName)
			stmts := []string{"CREATE TABLE " + en.table + " (id int PRIMARY KEY, item varchar(40))",
				"INSERT INTO " + en.table + " VALUES (1, 'before the replica')"}
			if en.setup != "" {
				stmts = append([]string{en.setup}, stmts...)
			}
			for _, q := range stmts {
				q := q
				eventually(t, q, func() error { _, err := pdb.Exec(q); return err })
			}
			r := createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: rName, DatabaseVersion: en.version,
				MasterInstanceName: pName, InstanceType: "READ_REPLICA_INSTANCE", Region: "us-east1", Settings: plus("")})
			t.Cleanup(func() {
				for _, nm := range []string{pName, rName} {
					if in, err := svc.Instances.Get(project, nm).Do(); err == nil && in.MasterInstanceName != "" {
						if op, err := svc.Instances.PromoteReplica(project, nm).Do(); err == nil {
							waitSQLOpDone(t, svc, project, op)
						}
					}
				}
			})
			rdb := en.e.root(t, h, r.ConnectionName)
			seen := func(db *sql.DB, what string, id int, item string) {
				t.Helper()
				eventually(t, what, func() error {
					var got string
					if err := db.QueryRow("SELECT item FROM "+en.table+" WHERE id = "+en.ph, id).Scan(&got); err != nil {
						return err
					}
					if got != item {
						return fmt.Errorf("order %d is %q, want %q", id, got, item)
					}
					return nil
				})
			}
			if _, err := pdb.Exec("INSERT INTO " + en.table + " VALUES (2, 'before the switchover')"); err != nil {
				t.Fatal(err)
			}
			seen(rdb, "the REGIONAL primary's rows on its replica", 2, "before the switchover")
			op, err := svc.Instances.Patch(project, pName, &sqladmin.DatabaseInstance{
				ReplicationCluster: &sqladmin.ReplicationCluster{FailoverDrReplicaName: project + ":" + rName}}).Do()
			if err != nil {
				t.Fatalf("designate the DR replica of a REGIONAL primary: %v", err)
			}
			if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
				t.Fatalf("designate the DR replica: %+v", op.Error.Errors[0])
			}
			switchover := func(dr string) {
				t.Helper()
				op, err := svc.Instances.Switchover(project, dr).DbTimeout("600s").Do()
				if err != nil {
					t.Fatalf("switchover to %s: %v", dr, err)
				}
				if op = waitSQLOpDone(t, svc, project, op); op.Error != nil || op.OperationType != "SWITCHOVER" {
					t.Fatalf("switchover to %s: %s %+v", dr, op.OperationType, op.Error)
				}
			}
			roles := func(primary, replica, regional string) {
				t.Helper()
				pi, err := svc.Instances.Get(project, primary).Do()
				if err != nil {
					t.Fatal(err)
				}
				ri, err := svc.Instances.Get(project, replica).Do()
				if err != nil {
					t.Fatal(err)
				}
				if pi.MasterInstanceName != "" || pi.State != "RUNNABLE" || ri.MasterInstanceName != project+":"+primary || ri.State != "RUNNABLE" {
					t.Errorf("primary %s (master %q, %s), replica %s (master %q, %s)", primary, pi.MasterInstanceName, pi.State,
						replica, ri.MasterInstanceName, ri.State)
				}
				for _, in := range []*sqladmin.DatabaseInstance{pi, ri} {
					if want := in.Name == regional; (in.Settings.AvailabilityType == "REGIONAL") != want || (in.SecondaryGceZone != "") != want {
						t.Errorf("%s: availabilityType %s secondaryGceZone %q", in.Name, in.Settings.AvailabilityType, in.SecondaryGceZone)
					}
				}
			}
			switchover(rName)
			roles(rName, pName, pName)
			rdb, pdb = en.e.root(t, h, r.ConnectionName), en.e.root(t, h, p.ConnectionName)
			seen(pdb, "a row of before the switchover on the old (REGIONAL) primary", 2, "before the switchover")
			eventually(t, "a write on the new primary", func() error {
				_, err := rdb.Exec("INSERT INTO " + en.table + " VALUES (3, 'on the new primary')")
				return err
			})
			seen(pdb, "a row written on the new primary, on the old REGIONAL one", 3, "on the new primary")
			if _, err := pdb.Exec("INSERT INTO " + en.table + " VALUES (100, 'on the old primary')"); err == nil {
				t.Error("the old primary, now a replica, took a write")
			}

			switchover(pName)
			roles(pName, rName, pName)
			rdb, pdb = en.e.root(t, h, r.ConnectionName), en.e.root(t, h, p.ConnectionName)
			eventually(t, "a write on the REGIONAL primary, switched back", func() error {
				_, err := pdb.Exec("INSERT INTO " + en.table + " VALUES (4, 'switched back')")
				return err
			})
			seen(rdb, "a row written after switching back, on the replica", 4, "switched back")
			seen(rdb, "the row of the first switchover, on the replica", 3, "on the new primary")
		})
	}
}

// TestGcloudSQLRegionalReplica1524 (#1524): `gcloud sql instances create
// --master-instance-name=P --availability-type=regional` makes a REGIONAL
// read replica (describe shows REGIONAL, a secondaryGceZone and its
// master), and `gcloud sql instances failover` swaps its zones.
// covers: sql.instances.insert, sql.instances.get, sql.instances.failover, sql.instances.delete, sql.operations.get
func TestGcloudSQLRegionalReplica1524(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	g := newGcloudSession(t, h)
	n := time.Now().UnixNano() % 1e6
	p, r := fmt.Sprintf("gcloud-rrp-%d", n), fmt.Sprintf("gcloud-rrr-%d", n)
	g.must("sql", "instances", "create", p, "--project", g.project, "--database-version=POSTGRES_17",
		"--root-password=Root-pass1", "--tier=db-custom-1-3840", "--region=us-central1", "--quiet")
	defer g.run(nil, "sql", "instances", "delete", p, "--project", g.project, "--quiet")
	g.must("sql", "instances", "create", r, "--project", g.project, "--master-instance-name="+p,
		"--tier=db-custom-1-3840", "--region=us-central1", "--availability-type=regional", "--quiet")
	defer g.run(nil, "sql", "instances", "delete", r, "--project", g.project, "--quiet")
	desc := func() []string {
		t.Helper()
		f := strings.Fields(g.must("sql", "instances", "describe", r, "--project", g.project,
			"--format=value(settings.availabilityType,gceZone,secondaryGceZone,masterInstanceName)"))
		if len(f) != 4 {
			t.Fatalf("describe: %q, want availabilityType, gceZone, secondaryGceZone and masterInstanceName", f)
		}
		return f
	}
	d := desc()
	if d[0] != "REGIONAL" || d[1] == d[2] || d[3] != g.project+":"+p {
		t.Fatalf("describe: %v", d)
	}
	g.must("sql", "instances", "failover", r, "--project", g.project, "--quiet")
	if d2 := desc(); d2[0] != "REGIONAL" || d2[1] != d[2] || d2[2] != d[1] || d2[3] != d[3] {
		t.Errorf("after failover: %v, want the zones of %v swapped", d2, d)
	}
	g.must("sql", "instances", "delete", r, "--project", g.project, "--quiet")
}

// TestTerraformSQLRegionalReplica1524 (#1524): a google_sql_database_instance
// read replica (master_instance_name) with availability_type = "REGIONAL"
// applies through `cloudburrow terraform` with the official hashicorp/google
// provider beside its primary, its plan is then empty; destroy removes both.
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete, sql.operations.get
func TestTerraformSQLRegionalReplica1524(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	svc := sqlAdminService(t, h)
	m := newTFModule(t)
	n := time.Now().UnixNano() % 1e6
	p, r := fmt.Sprintf("tf-rrp-%d", n), fmt.Sprintf("tf-rrr-%d", n)
	m.write(fmt.Sprintf(`
resource "google_sql_database_instance" "primary" {
  project             = %[1]q
  name                = %[2]q
  region              = "us-central1"
  database_version    = "POSTGRES_17"
  root_password       = "Root-pass1"
  deletion_protection = false
  settings {
    tier = "db-custom-1-3840"
  }
}

resource "google_sql_database_instance" "replica" {
  project              = %[1]q
  name                 = %[3]q
  region               = "us-central1"
  database_version     = "POSTGRES_17"
  master_instance_name = google_sql_database_instance.primary.name
  deletion_protection  = false
  settings {
    tier              = "db-custom-1-3840"
    availability_type = "REGIONAL"
  }
}
`, m.project, p, r))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	in, err := svc.Instances.Get(m.project, r).Do()
	if err != nil || in.Settings.AvailabilityType != "REGIONAL" || in.SecondaryGceZone == "" || in.MasterInstanceName != m.project+":"+p {
		t.Fatalf("after apply: %+v %v", in, err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	_, err = svc.Instances.Get(m.project, r).Do()
	wantHTTP(t, "instances.get of the replica after destroy", err, 404)
}
