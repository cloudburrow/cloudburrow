//go:build compat

package compat

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLExternalReplicaRegionalByPatch1524 (#1524): a read replica
// of a source representation instance (an external MySQL server, here
// another CloudBurrow instance), created ZONAL and synced, is made
// REGIONAL by instances.patch (501 before): "Configuring a read replica
// for high availability is done the same way as for a primary instance"
// (manage-replicas, re-read 2026-12-02). Through the official Go client:
// the patch gives it a secondary zone, a row written on the source still
// reaches it, instances.failover swaps the zones and replication goes on;
// then gcloud sql instances patch --availability-type makes it ZONAL and
// REGIONAL again, and a row still arrives.
// covers: sql.instances.patch, sql.instances.failover, sql.instances.get, sql.projects.instances.startExternalSync, sql.operations.get
func TestCloudSQLExternalReplicaRegionalByPatch1524(t *testing.T) {
	h := New(t)
	svc := sqlAdminService(t, h)
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	project := h.Project()
	e := sqlEngine{mysql: true}
	n := time.Now().UnixNano() % 1e6
	srcName, repName, extName := fmt.Sprintf("xr-src-%d", n), fmt.Sprintf("xr-rep-%d", n), fmt.Sprintf("xr-rep-%d-r", n)
	src := createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: srcName, DatabaseVersion: "MYSQL_8_4",
		RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	db := e.root(t, h, src.ConnectionName)
	for _, q := range []string{"SET PERSIST enforce_gtid_consistency = ON", "SET PERSIST gtid_mode = OFF_PERMISSIVE",
		"SET PERSIST gtid_mode = ON_PERMISSIVE", "SET PERSIST gtid_mode = ON",
		"CREATE DATABASE shop", "CREATE TABLE shop.orders (id int primary key, item varchar(20))",
		"INSERT INTO shop.orders VALUES (1, 'before')",
		"CREATE USER 'migrator'@'%' IDENTIFIED BY 'Repl-pass1'",
		"GRANT REPLICATION SLAVE, REPLICATION CLIENT, SELECT, SHOW VIEW, RELOAD, TRIGGER, EVENT, EXECUTE, PROCESS ON *.* TO 'migrator'@'%'"} {
		q := q
		eventually(t, q, func() error { _, err := db.Exec(q); return err })
	}
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: repName, DatabaseVersion: "MYSQL_8_4",
		InstanceType: "ON_PREMISES_INSTANCE", Region: "us-central1",
		OnPremisesConfiguration: &sqladmin.OnPremisesConfiguration{HostPort: "sqlinst-" + srcName + ":3306",
			Username: "migrator", Password: "Repl-pass1"}}).Do()
	if err != nil {
		t.Fatalf("insert the source representation instance: %v", err)
	}
	t.Cleanup(func() {
		if d, err := svc.Instances.Delete(project, repName).Do(); err == nil {
			waitSQLOpDone(t, svc, project, d)
		}
	})
	if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
		t.Fatalf("create the source representation instance: %+v", op.Error.Errors[0])
	}
	rep := createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: extName, MasterInstanceName: repName,
		RootPassword: "Root-pass1", Region: "us-central1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	op, err = svc.Projects.Instances.StartExternalSync(project, extName,
		&sqladmin.SqlInstancesStartExternalSyncRequest{SyncMode: "ONLINE"}).Do()
	if err != nil {
		t.Fatalf("startExternalSync: %v", err)
	}
	if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
		t.Fatalf("startExternalSync: %+v", op.Error.Errors[0])
	}
	rdb := e.root(t, h, rep.ConnectionName)
	id := 1
	arrives := func(what string) {
		t.Helper()
		id++
		eventually(t, "write on the source "+what, func() error {
			_, err := db.Exec(fmt.Sprintf("INSERT IGNORE INTO shop.orders VALUES (%d, 'x')", id))
			return err
		})
		eventually(t, "the row on the replica "+what, func() error {
			var c int
			if err := rdb.QueryRow("SELECT count(*) FROM shop.orders WHERE id = ?", id).Scan(&c); err != nil {
				return err
			}
			if c != 1 {
				return fmt.Errorf("order %d not on the replica", id)
			}
			return nil
		})
	}
	arrives("before the patch")

	op, err = svc.Instances.Patch(project, extName, &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{AvailabilityType: "REGIONAL"}}).Do()
	if err != nil {
		t.Fatalf("patch a replica of an external server REGIONAL: %v", err)
	}
	if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
		t.Fatalf("patch REGIONAL: %+v", op.Error.Errors[0])
	}
	in, err := svc.Instances.Get(project, extName).Do()
	if err != nil || in.Settings.AvailabilityType != "REGIONAL" || in.SecondaryGceZone == "" || in.SecondaryGceZone == in.GceZone ||
		in.MasterInstanceName != project+":"+repName {
		t.Fatalf("the REGIONAL replica: %+v %v", in, err)
	}
	arrives("after the patch")

	op, err = svc.Instances.Failover(project, extName, &sqladmin.InstancesFailoverRequest{}).Do()
	if err != nil {
		t.Fatalf("failover: %v", err)
	}
	if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
		t.Fatalf("failover: %+v", op.Error.Errors[0])
	}
	if got, err := svc.Instances.Get(project, extName).Do(); err != nil || got.GceZone != in.SecondaryGceZone ||
		got.SecondaryGceZone != in.GceZone || got.MasterInstanceName != project+":"+repName {
		t.Errorf("after failover: %+v %v, want the zones of %s/%s swapped", got, err, in.GceZone, in.SecondaryGceZone)
	}
	arrives("after the failover")

	g := newGcloudSession(t, h)
	g.must("sql", "instances", "patch", extName, "--project", project, "--availability-type=zonal", "--quiet")
	if got, err := svc.Instances.Get(project, extName).Do(); err != nil || got.Settings.AvailabilityType != "ZONAL" || got.SecondaryGceZone != "" {
		t.Errorf("after gcloud --availability-type=zonal: %+v %v", got, err)
	}
	g.must("sql", "instances", "patch", extName, "--project", project, "--availability-type=regional", "--quiet")
	f := strings.Fields(g.must("sql", "instances", "describe", extName, "--project", project,
		"--format=value(settings.availabilityType,gceZone,secondaryGceZone)"))
	if len(f) != 3 || f[0] != "REGIONAL" || f[1] == f[2] {
		t.Errorf("after gcloud --availability-type=regional: %q", f)
	}
	arrives("after gcloud's patches")
}
