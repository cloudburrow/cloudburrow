//go:build compat

package compat

// Cloud SQL for SQL Server's point-in-time recovery, read replicas, high
// availability, major version upgrades and SQL file imports (#1916). These
// start SQL Server, whose licence only the person running them can
// accept: they run only with CLOUDBURROW_ACCEPT_MSSQL_EULA=Y exported for
// `cloudburrow up` and for `go test`
// (docs/cloudsql.md#running-the-sql-server-tests), and skip otherwise.
// Nobody accepts it on that person's behalf.

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/iterator"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

func mssqlSkip(t *testing.T) {
	t.Helper()
	if !mssqlOptedIn() {
		t.Skip("starts SQL Server, whose licence only you can accept: export " + EnvAcceptMSSQLEULA +
			"=Y for `cloudburrow up` and for this test to run it")
	}
}

func mssqlExec(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// mssqlNotes makes database orders with dbo.notes holding row 1.
func mssqlNotes(t *testing.T, h *Harness, svc *sqladmin.Service, project, name, pw string) *sql.DB {
	t.Helper()
	op, err := svc.Databases.Insert(project, name, &sqladmin.Database{Name: "orders"}).Do()
	mssqlOpDone(t, svc, project, "databases.insert orders", op, err)
	db := mssqlDB(t, h, svc, project, name, "sqlserver", pw, "orders")
	mssqlExec(t, db, "CREATE TABLE dbo.notes (id int PRIMARY KEY, note nvarchar(40))", "INSERT dbo.notes VALUES (1, N'one')")
	return db
}

// TestCloudSQLServerPITR (#1916): only for a person who accepted
// Microsoft's licence. A SQLSERVER_2022_ENTERPRISE instance with
// point-in-time recovery: a row written after a recorded time is not in
// a clone to that time, getLatestRecoveryTime's window holds it, and a
// transaction log export (bakType TLOG) writes log backups to a folder.
func TestCloudSQLServerPITR(t *testing.T) {
	h := New(t)
	svc := sqlAdminService(t, h)
	mssqlSkip(t)
	project := h.Project()
	name := fmt.Sprintf("mspitr-%d", time.Now().UnixNano()%1e6)
	const pw = "Str0ng!Passw0rd"
	mssqlRunnable(t, svc, project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "SQLSERVER_2022_ENTERPRISE", RootPassword: pw,
		Settings: &sqladmin.Settings{Tier: "db-custom-2-7680", BackupConfiguration: &sqladmin.BackupConfiguration{Enabled: true,
			PointInTimeRecoveryEnabled: true, TransactionLogRetentionDays: 1}}})
	db := mssqlNotes(t, h, svc, project, name, pw)
	// The new database's base is taken by the next cycle, at most a
	// minute after it is made.
	time.Sleep(75 * time.Second)
	mssqlExec(t, db, "INSERT dbo.notes VALUES (2, N'two')")
	time.Sleep(2 * time.Second)
	at := time.Now().UTC()
	time.Sleep(2 * time.Second)
	mssqlExec(t, db, "INSERT dbo.notes VALUES (3, N'three')")

	deadline := time.Now().Add(3 * time.Minute)
	for {
		lr, err := svc.Projects.Instances.GetLatestRecoveryTime(project, name).Do()
		if err != nil {
			t.Fatal(err)
		}
		latest, _ := time.Parse(time.RFC3339Nano, lr.LatestRecoveryTime)
		if latest.After(at) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the recovery window %s to %s never reached %s", lr.EarliestRecoveryTime, lr.LatestRecoveryTime, at)
		}
		time.Sleep(10 * time.Second)
	}
	clone := name + "-t"
	op, err := svc.Instances.Clone(project, name, &sqladmin.InstancesCloneRequest{CloneContext: &sqladmin.CloneContext{
		DestinationInstanceName: clone, PointInTime: at.Format(time.RFC3339Nano)}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mssqlDelete(t, svc, project, clone) })
	mssqlOpDone(t, svc, project, "point-in-time clone", op, nil)
	mssqlWaitRunnable(t, svc, project, clone)
	if got := mssqlRows(t, mssqlDB(t, h, svc, project, clone, "sqlserver", pw, "orders")); got != "1=one;2=two" {
		t.Errorf("rows at %s: %q, want 1=one;2=two", at.Format(time.RFC3339Nano), got)
	}

	bh := sqlTransferBucket(t, h, "mslog")
	op, err = svc.Instances.Export(project, name, &sqladmin.InstancesExportRequest{ExportContext: &sqladmin.ExportContext{
		Uri: "gs://" + bh.BucketName() + "/logs", FileType: "BAK", Databases: []string{"orders"},
		BakExportOptions: &sqladmin.ExportContextBakExportOptions{BakType: "TLOG"}}}).Do()
	mssqlOpDone(t, svc, project, "TLOG export", op, err)
	n := 0
	it := bh.Objects(h.Context(), &storage.Query{Prefix: "logs/"})
	for {
		_, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n == 0 {
		t.Error("the TLOG export wrote no log backups")
	}
}

// TestCloudSQLServerReadReplica (#1916): only for a person who accepted
// Microsoft's licence. A read replica of a SQLSERVER_2022_ENTERPRISE
// instance serves its primary's rows, read-only, with the primary's
// sqlserver password, follows later writes, and after promotion takes
// writes of its own.
func TestCloudSQLServerReadReplica(t *testing.T) {
	h := New(t)
	svc := sqlAdminService(t, h)
	mssqlSkip(t)
	project := h.Project()
	name := fmt.Sprintf("msrep-%d", time.Now().UnixNano()%1e6)
	const pw = "Str0ng!Passw0rd"
	mssqlRunnable(t, svc, project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "SQLSERVER_2022_ENTERPRISE", RootPassword: pw,
		Settings: &sqladmin.Settings{Tier: "db-custom-2-7680"}})
	db := mssqlNotes(t, h, svc, project, name, pw)
	rep := name + "-r"
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: rep, MasterInstanceName: name,
		Settings: &sqladmin.Settings{Tier: "db-custom-2-7680"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mssqlDelete(t, svc, project, rep) })
	mssqlOpDone(t, svc, project, "create the replica", op, nil)
	mssqlWaitRunnable(t, svc, project, rep)
	rdb := mssqlDB(t, h, svc, project, rep, "sqlserver", pw, "orders")
	if got := mssqlRows(t, rdb); got != "1=one" {
		t.Errorf("the replica's rows: %q", got)
	}
	if _, err := rdb.Exec("INSERT dbo.notes VALUES (9, N'no')"); err == nil {
		t.Error("a write to the read replica succeeded")
	}
	mssqlExec(t, db, "INSERT dbo.notes VALUES (2, N'two')")
	deadline := time.Now().Add(2 * time.Minute)
	for got := ""; got != "1=one;2=two"; got = mssqlRows(t, mssqlDB(t, h, svc, project, rep, "sqlserver", pw, "orders")) {
		if time.Now().After(deadline) {
			t.Fatalf("the replica's rows %q never caught up", got)
		}
		time.Sleep(5 * time.Second)
	}
	op, err = svc.Instances.PromoteReplica(project, rep).Do()
	mssqlOpDone(t, svc, project, "promote", op, err)
	mssqlExec(t, mssqlDB(t, h, svc, project, rep, "sqlserver", pw, "orders"), "INSERT dbo.notes VALUES (3, N'own')")
}

// TestCloudSQLServerHAUpgradeAndSQLImport (#1916): only for a person who
// accepted Microsoft's licence. A REGIONAL SQLSERVER_2019_EXPRESS
// instance: a SQL file imported into orders, a failover that keeps its
// rows, and a major version upgrade to SQLSERVER_2022_EXPRESS that keeps
// them too.
func TestCloudSQLServerHAUpgradeAndSQLImport(t *testing.T) {
	h := New(t)
	svc := sqlAdminService(t, h)
	mssqlSkip(t)
	project := h.Project()
	name := fmt.Sprintf("msha-%d", time.Now().UnixNano()%1e6)
	const pw = "Str0ng!Passw0rd"
	mssqlRunnable(t, svc, project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "SQLSERVER_2019_EXPRESS", RootPassword: pw,
		Settings: &sqladmin.Settings{Tier: "db-custom-2-7680", AvailabilityType: "REGIONAL"}})
	mssqlNotes(t, h, svc, project, name, pw)

	bh := sqlTransferBucket(t, h, "mssql")
	w := bh.Object("more.sql").NewWriter(h.Context())
	_, _ = w.Write([]byte("INSERT dbo.notes VALUES (2, N'two')\nGO\nINSERT dbo.notes VALUES (3, N'three')\nGO\n"))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	op, err := svc.Instances.Import(project, name, &sqladmin.InstancesImportRequest{ImportContext: &sqladmin.ImportContext{
		Uri: "gs://" + bh.BucketName() + "/more.sql", FileType: "SQL", Database: "orders"}}).Do()
	mssqlOpDone(t, svc, project, "SQL import", op, err)
	const want = "1=one;2=two;3=three"
	if got := mssqlRows(t, mssqlDB(t, h, svc, project, name, "sqlserver", pw, "orders")); got != want {
		t.Errorf("rows after the SQL import: %q", got)
	}

	in, err := svc.Instances.Get(project, name).Do()
	if err != nil {
		t.Fatal(err)
	}
	op, err = svc.Instances.Failover(project, name, &sqladmin.InstancesFailoverRequest{FailoverContext: &sqladmin.FailoverContext{
		SettingsVersion: in.Settings.SettingsVersion}}).Do()
	mssqlOpDone(t, svc, project, "failover", op, err)
	mssqlWaitRunnable(t, svc, project, name)
	if got := mssqlRows(t, mssqlDB(t, h, svc, project, name, "sqlserver", pw, "orders")); got != want {
		t.Errorf("rows after the failover: %q", got)
	}

	op, err = svc.Instances.Patch(project, name, &sqladmin.DatabaseInstance{DatabaseVersion: "SQLSERVER_2022_EXPRESS"}).Do()
	mssqlOpDone(t, svc, project, "upgrade", op, err)
	mssqlWaitRunnable(t, svc, project, name)
	if in, _ := svc.Instances.Get(project, name).Do(); in == nil || in.DatabaseVersion != "SQLSERVER_2022_EXPRESS" ||
		!strings.HasPrefix(in.DatabaseInstalledVersion, "SQLSERVER_2022") {
		t.Errorf("after the upgrade: %+v", in)
	}
	if got := mssqlRows(t, mssqlDB(t, h, svc, project, name, "sqlserver", pw, "orders")); got != want {
		t.Errorf("rows after the upgrade: %q", got)
	}
}
