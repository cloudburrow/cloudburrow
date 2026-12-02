//go:build compat

package compat

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	backupdr "google.golang.org/api/backupdr/v1"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLCrossProjectReplica1524 (#1524): through the official Go
// client and cloud.google.com/go/cloudsqlconn, a read replica in another
// project, its masterInstanceName "PROJECT:INSTANCE" naming the primary's
// project. Google documents no cross-project replica and no refusal of
// one (UNVERIFIED (re-read 2026-12-01)); here it is served as a same-
// project replica is: it reports the primary's project in
// masterInstanceName, the primary lists it in replicaNames, the primary's
// rows reach it and it refuses writes, and promoteReplica makes it a
// primary of its own project.
// covers: sql.instances.insert, sql.instances.get, sql.instances.promoteReplica, sql.instances.delete, sql.operations.get, sql.connect.get, sql.connect.generateEphemeral
func TestCloudSQLCrossProjectReplica1524(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	svc := sqlAdminService(t, h)
	a := h.Project()
	shardEndpoint(h, envSQLResourceManager, EnvResourceManager)
	b := iamProject(t, h, "sqlxp-")
	n := time.Now().UnixNano() % 1e6
	pName, rName := fmt.Sprintf("xp-p-%d", n), fmt.Sprintf("xp-r-%d", n)
	e := sqlEngine{}
	p := createSQLInstance(t, svc, a, &sqladmin.DatabaseInstance{Name: pName, DatabaseVersion: "POSTGRES_17", RootPassword: "Root-pass1",
		Region: "us-central1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	pdb := e.root(t, h, p.ConnectionName)
	for _, q := range []string{"CREATE TABLE orders (id int PRIMARY KEY, item text)", "INSERT INTO orders VALUES (1, 'in project a')"} {
		q := q
		eventually(t, q, func() error { _, err := pdb.Exec(q); return err })
	}
	r := createSQLInstance(t, svc, b, &sqladmin.DatabaseInstance{Name: rName, DatabaseVersion: "POSTGRES_17", MasterInstanceName: a + ":" + pName,
		InstanceType: "READ_REPLICA_INSTANCE", Region: "us-central1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	if r.MasterInstanceName != a+":"+pName || r.InstanceType != "READ_REPLICA_INSTANCE" || r.Project != b ||
		r.ConnectionName != b+":us-central1:"+rName {
		t.Fatalf("the replica in %s: master %q type %s project %s connection %s", b, r.MasterInstanceName, r.InstanceType, r.Project, r.ConnectionName)
	}
	if pi, err := svc.Instances.Get(a, pName).Do(); err != nil || strings.Join(pi.ReplicaNames, ",") != rName {
		t.Errorf("the primary's replicaNames: %v %+v", err, pi)
	}
	rdb := e.root(t, h, r.ConnectionName)
	if _, err := pdb.Exec("INSERT INTO orders VALUES (2, 'after the replica')"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the primary's rows on the replica in another project", func() error {
		var got string
		if err := rdb.QueryRow("SELECT string_agg(item, ',' ORDER BY id) FROM orders").Scan(&got); err != nil {
			return err
		}
		if got != "in project a,after the replica" {
			return fmt.Errorf("rows %q", got)
		}
		return nil
	})
	if _, err := rdb.Exec("INSERT INTO orders VALUES (100, 'on the replica')"); err == nil {
		t.Error("the replica took a write")
	}
	op, err := svc.Instances.PromoteReplica(b, rName).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, b, op)
	if ri, err := svc.Instances.Get(b, rName).Do(); err != nil || ri.MasterInstanceName != "" || ri.InstanceType != "CLOUD_SQL_INSTANCE" {
		t.Errorf("after promoteReplica: %v %+v", err, ri)
	}
	if pi, err := svc.Instances.Get(a, pName).Do(); err != nil || len(pi.ReplicaNames) != 0 {
		t.Errorf("the primary's replicaNames after the promotion: %v %+v", err, pi)
	}
	eventually(t, "a write on the promoted instance", func() error {
		_, err := rdb.Exec("INSERT INTO orders VALUES (3, 'promoted in project b')")
		return err
	})
}

// TestCloudSQLCrossProjectPointInTimeRestore1524 (#1524): through the
// official sqladmin/v1 and backupdr/v1 clients and the connector,
// instances.pointInTimeRestore with a parent in another project than the
// datasource's instance ("projects/{target project}", as the
// PointInTimeRestoreContext's parent is the target's project, re-read
// 2026-12-01) makes the target there, on PostgreSQL 17 and MySQL 8.4:
// the target is RUNNABLE in the other project with a public IP (the
// source's private network is its own project's) and preferredZone as
// its gceZone, and holds the rows of the noted time.
// covers: sql.instances.pointInTimeRestore, sql.instances.insert, sql.instances.get, sql.instances.delete, sql.operations.get, backupdr.projects.locations.backupVaults.create, backupdr.projects.locations.backupPlans.create, backupdr.projects.locations.backupPlanAssociations.create, backupdr.projects.locations.backupPlanAssociations.get
func TestCloudSQLCrossProjectPointInTimeRestore1524(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvBackupDR) == "" {
		t.Skip("needs --services backupdr")
	}
	if os.Getenv(EnvCloudSQL) == "" && os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql or cloudsql-mysql")
	}
	bdr := backupDRService(t, h)
	wait := backupDRWaiter(t, bdr)
	svc := sqlAdminService(t, h)
	project := h.Project()
	shardEndpoint(h, envSQLResourceManager, EnvResourceManager)
	other := iamProject(t, h, "sqlpitr-")
	loc := "projects/" + project + "/locations/us-central1"
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)
	vaultName := loc + "/backupVaults/xpv-" + sfx
	wait(bdr.Projects.Locations.BackupVaults.Create(loc, &backupdr.BackupVault{BackupMinimumEnforcedRetentionDuration: "0s"}).
		BackupVaultId("xpv-" + sfx).Do())
	defer func() {
		if op, err := bdr.Projects.Locations.BackupVaults.Delete(vaultName).Force(true).Do(); err == nil {
			wait(op, nil)
		}
	}()
	planName := loc + "/backupPlans/xpp-" + sfx
	wait(bdr.Projects.Locations.BackupPlans.Create(loc, &backupdr.BackupPlan{BackupVault: vaultName,
		ResourceType: "sqladmin.googleapis.com/Instance", BackupRules: dailyRule(), LogRetentionDays: 7}).BackupPlanId("xpp-" + sfx).Do())
	defer func() {
		if op, err := bdr.Projects.Locations.BackupPlans.Delete(planName).Do(); err == nil {
			wait(op, nil)
		}
	}()

	var cases []restoreCaseXP
	if os.Getenv(EnvCloudSQL) != "" {
		cases = append(cases, restoreCaseXP{sqlBackupCase{name: "postgres", version: "POSTGRES_17", instance: "xpr-pg-" + sfx, created: true,
			table: "xp_rows", dsn: func(_, conn string) string {
				return fmt.Sprintf("host=%s user=postgres password=%s dbname=postgres sslmode=disable", conn, pgRootPassword)
			}, register: pgRegister}, &sqladmin.BackupConfiguration{Enabled: true, StartTime: "03:00", PointInTimeRecoveryEnabled: true}})
	}
	if os.Getenv(EnvMySQL) != "" {
		cases = append(cases, restoreCaseXP{sqlBackupCase{name: "mysql", version: "MYSQL_8_4", instance: "xpr-my-" + sfx, created: true,
			table: "xp.xp_rows", setup: "CREATE DATABASE IF NOT EXISTS xp", dsn: func(drv, conn string) string {
				return fmt.Sprintf("root:Root-pass1@%s(%s)/mysql", drv, conn)
			}, register: mysqlRegister}, &sqladmin.BackupConfiguration{Enabled: true, StartTime: "03:00", BinaryLogEnabled: true}})
	}
	for _, rc := range cases {
		t.Run(rc.c.name, func(t *testing.T) {
			h := h.For(t)
			c := rc.c
			createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: c.instance, DatabaseVersion: c.version,
				RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", BackupConfiguration: rc.bc}})
			waitRecoverable(t, svc, project, c.instance)
			conn := project + ":us-central1:" + c.instance
			var stmts []string
			if c.setup != "" {
				stmts = append(stmts, c.setup)
			}
			stmts = append(stmts, "CREATE TABLE "+c.table+" (id INT PRIMARY KEY, name VARCHAR(20))", "INSERT INTO "+c.table+" VALUES (1, 'a'), (2, 'b')")
			sqlBackupExec(t, h, c, conn, stmts...)
			assocID := "xpa-" + c.instance
			wait(bdr.Projects.Locations.BackupPlanAssociations.Create(loc, &backupdr.BackupPlanAssociation{BackupPlan: planName,
				Resource: "projects/" + project + "/instances/" + c.instance, ResourceType: "sqladmin.googleapis.com/Instance"}).
				BackupPlanAssociationId(assocID).Do())
			assocName := loc + "/backupPlanAssociations/" + assocID
			defer func() {
				if op, err := bdr.Projects.Locations.BackupPlanAssociations.Delete(assocName).Do(); err == nil {
					wait(op, nil)
				}
			}()
			assoc, err := bdr.Projects.Locations.BackupPlanAssociations.Get(assocName).Do()
			if err != nil || assoc.DataSource == "" {
				t.Fatalf("backupPlanAssociations.get: %v %+v", err, assoc)
			}
			at := sqlServerTime(t, h, c, conn)
			if got := sqlBackupRows(t, h, c, conn, "DELETE FROM "+c.table+" WHERE id = 1"); !reflect.DeepEqual(got, []string{"2=b"}) {
				t.Fatalf("rows deleted: %v", got)
			}
			target := c.instance + "-x"
			pop, err := svc.Instances.PointInTimeRestore("projects/"+other, &sqladmin.PointInTimeRestoreContext{Datasource: assoc.DataSource,
				TargetInstance: target, PointInTime: at.Format(time.RFC3339Nano), PreferredZone: "us-central1-b"}).Do()
			if err != nil {
				t.Fatalf("pointInTimeRestore into %s: %v", other, err)
			}
			defer func() {
				if d, err := svc.Instances.Delete(other, target).Do(); err == nil {
					waitSQLOp(t, svc, other, d)
				}
			}()
			if pop = waitSQLOpDone(t, svc, other, pop); pop.Error != nil {
				t.Fatalf("pointInTimeRestore's operation: %+v", pop.Error.Errors[0])
			}
			got, err := svc.Instances.Get(other, target).Do()
			if err != nil || got.State != "RUNNABLE" || got.Project != other || got.GceZone != "us-central1-b" || len(got.IpAddresses) == 0 ||
				got.IpAddresses[0].Type != "PRIMARY" {
				t.Fatalf("the target in %s: %v %+v", other, err, got)
			}
			if _, err := svc.Instances.Get(project, target).Do(); err == nil {
				t.Errorf("the target is also in the source's project %s", project)
			}
			if rows := sqlBackupRows(t, h, c, other+":us-central1:"+target); !reflect.DeepEqual(rows, []string{"1=a", "2=b"}) {
				t.Errorf("rows in the target in %s: %v, want [1=a 2=b]", other, rows)
			}
		})
	}
}

type restoreCaseXP struct {
	c  sqlBackupCase
	bc *sqladmin.BackupConfiguration
}
