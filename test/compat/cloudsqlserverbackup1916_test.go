//go:build compat

package compat

// Cloud SQL for SQL Server's backups, restores, clones and BAK files
// (#1916), on SQL Server's own BACKUP DATABASE and RESTORE. These start
// SQL Server, whose licence only the person running them can accept: they
// run only with CLOUDBURROW_ACCEPT_MSSQL_EULA=Y exported for `cloudburrow
// up` and for `go test` (docs/cloudsql.md#running-the-sql-server-tests),
// and skip otherwise. Nobody accepts it on that person's behalf.

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/cloudsqlconn"
	mssql "github.com/microsoft/go-mssqldb"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// mssqlRunnable creates a SQL Server instance of in and waits for it to
// be RUNNABLE, deleting it when the test ends.
func mssqlRunnable(t *testing.T, svc *sqladmin.Service, project string, in *sqladmin.DatabaseInstance) {
	t.Helper()
	op, err := svc.Instances.Insert(project, in).Do()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mssqlDelete(t, svc, project, in.Name) })
	waitSQLOp(t, svc, project, op)
	mssqlWaitRunnable(t, svc, project, in.Name)
}

func mssqlDelete(t *testing.T, svc *sqladmin.Service, project, name string) {
	if op, err := svc.Instances.Delete(project, name).Do(); err == nil {
		waitSQLOp(t, svc, project, op)
	}
}

func mssqlWaitRunnable(t *testing.T, svc *sqladmin.Service, project, name string) {
	t.Helper()
	// The image's first pull is about 460 MB.
	deadline := time.Now().Add(15 * time.Minute)
	for {
		in, err := svc.Instances.Get(project, name).Do()
		if err != nil {
			t.Fatal(err)
		}
		if in.State == "RUNNABLE" {
			return
		}
		if in.State == "FAILED" || time.Now().After(deadline) {
			t.Fatalf("instance %s is %s", name, in.State)
		}
		time.Sleep(5 * time.Second)
	}
}

// mssqlDB is database of instance name, signed in as user through the
// official Go connector.
func mssqlDB(t *testing.T, h *Harness, svc *sqladmin.Service, project, name, user, pw, database string) *sql.DB {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	d, err := cloudsqlconn.NewDialer(ctx, connectorOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	in, err := svc.Instances.Get(project, name).Do()
	if err != nil {
		t.Fatal(err)
	}
	u := &url.URL{Scheme: "sqlserver", User: url.UserPassword(user, pw), Host: "localhost",
		RawQuery: url.Values{"database": {database}, "encrypt": {"disable"}}.Encode()}
	c, err := mssql.NewConnector(u.String())
	if err != nil {
		t.Fatal(err)
	}
	c.Dialer = connDialer{d: d, name: in.ConnectionName}
	db := sql.OpenDB(c)
	t.Cleanup(func() { db.Close() })
	return db
}

func mssqlRows(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query("SELECT id, note FROM dbo.notes ORDER BY id")
	if err != nil {
		t.Fatalf("read dbo.notes: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id int
		var note string
		if err := rows.Scan(&id, &note); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%d=%s", id, note))
	}
	return strings.Join(out, ";")
}

func mssqlOpDone(t *testing.T, svc *sqladmin.Service, project, what string, op *sqladmin.Operation, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
		t.Fatalf("%s: %s", what, op.Error.Errors[0].Message)
	}
}

// TestCloudSQLServerBackupsAndBAK (#1916): only for a person who accepted
// Microsoft's licence. On a SQLSERVER_2022_EXPRESS instance with automated
// backups on, through the official sqladmin/v1 client and the official Go
// connector (as sqlserver and as a user made with users.insert): an
// on-demand backup, a restore of it over later rows, a BAK export of one
// database to Cloud Storage and its import as another, and a clone of
// one database (cloneContext.databaseNames) that a user of the source
// signs in to with their password.
func TestCloudSQLServerBackupsAndBAK(t *testing.T) {
	h := New(t)
	svc := sqlAdminService(t, h)
	if !mssqlOptedIn() {
		t.Skip("starts SQL Server, whose licence only you can accept: export " + EnvAcceptMSSQLEULA +
			"=Y for `cloudburrow up` and for this test to run it")
	}
	project := h.Project()
	name := fmt.Sprintf("msbak-%d", time.Now().UnixNano()%1e6)
	const pw, appPW = "Str0ng!Passw0rd", "An0ther!Passw0rd"
	mssqlRunnable(t, svc, project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "SQLSERVER_2022_EXPRESS", RootPassword: pw,
		Settings: &sqladmin.Settings{Tier: "db-custom-2-7680",
			BackupConfiguration: &sqladmin.BackupConfiguration{Enabled: true, StartTime: "03:00"}}})
	for _, d := range []string{"orders", "audit"} {
		op, err := svc.Databases.Insert(project, name, &sqladmin.Database{Name: d}).Do()
		mssqlOpDone(t, svc, project, "databases.insert "+d, op, err)
	}
	op, err := svc.Users.Insert(project, name, &sqladmin.User{Name: "app", Password: appPW}).Do()
	mssqlOpDone(t, svc, project, "users.insert app", op, err)
	db := mssqlDB(t, h, svc, project, name, "sqlserver", pw, "orders")
	for _, s := range []string{"CREATE TABLE dbo.notes (id int PRIMARY KEY, note nvarchar(40))", "INSERT dbo.notes VALUES (1, N'before')",
		"CREATE USER app FOR LOGIN app", "GRANT SELECT ON dbo.notes TO app"} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}

	// On-demand backup, then a restore over a later row.
	op, err = svc.BackupRuns.Insert(project, name, &sqladmin.BackupRun{Description: "before"}).Do()
	mssqlOpDone(t, svc, project, "backupRuns.insert", op, err)
	runs, err := svc.BackupRuns.List(project, name).Do()
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	for _, r := range runs.Items {
		if r.Type == "ON_DEMAND" && r.Status == "SUCCESSFUL" {
			id = r.Id
		}
	}
	if id == 0 {
		t.Fatalf("no SUCCESSFUL on-demand backup: %+v", runs.Items)
	}
	if _, err := db.Exec("INSERT dbo.notes VALUES (2, N'after')"); err != nil {
		t.Fatal(err)
	}
	op, err = svc.Instances.RestoreBackup(project, name, &sqladmin.InstancesRestoreBackupRequest{
		RestoreBackupContext: &sqladmin.RestoreBackupContext{BackupRunId: id, InstanceId: name}}).Do()
	mssqlOpDone(t, svc, project, "restoreBackup", op, err)
	db = mssqlDB(t, h, svc, project, name, "sqlserver", pw, "orders")
	if got := mssqlRows(t, db); got != "1=before" {
		t.Errorf("rows after the restore: %q, want 1=before", got)
	}

	// BAK export of orders, imported as orders_copy.
	bh := sqlTransferBucket(t, h, "msbak")
	uri := "gs://" + bh.BucketName() + "/orders.bak"
	op, err = svc.Instances.Export(project, name, &sqladmin.InstancesExportRequest{ExportContext: &sqladmin.ExportContext{
		Uri: uri, FileType: "BAK", Databases: []string{"orders"}}}).Do()
	mssqlOpDone(t, svc, project, "export BAK", op, err)
	op, err = svc.Instances.Import(project, name, &sqladmin.InstancesImportRequest{ImportContext: &sqladmin.ImportContext{
		Uri: uri, FileType: "BAK", Database: "orders_copy"}}).Do()
	mssqlOpDone(t, svc, project, "import BAK", op, err)
	if got := mssqlRows(t, mssqlDB(t, h, svc, project, name, "sqlserver", pw, "orders_copy")); got != "1=before" {
		t.Errorf("rows of the imported orders_copy: %q", got)
	}
	// A full import over an existing database fails its operation.
	op, err = svc.Instances.Import(project, name, &sqladmin.InstancesImportRequest{ImportContext: &sqladmin.ImportContext{
		Uri: uri, FileType: "BAK", Database: "orders_copy"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if op = waitSQLOpDone(t, svc, project, op); op.Error == nil {
		t.Error("a full BAK import over an existing database succeeded")
	}

	// A clone of orders only; app signs in to it with its password.
	clone := name + "-c"
	op, err = svc.Instances.Clone(project, name, &sqladmin.InstancesCloneRequest{CloneContext: &sqladmin.CloneContext{
		DestinationInstanceName: clone, DatabaseNames: []string{"orders"}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mssqlDelete(t, svc, project, clone) })
	mssqlOpDone(t, svc, project, "clone", op, nil)
	mssqlWaitRunnable(t, svc, project, clone)
	dbs, err := svc.Databases.List(project, clone).Do()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, d := range dbs.Items {
		names = append(names, d.Name)
	}
	if got := strings.Join(names, ","); got != "orders" {
		t.Errorf("the clone's databases: %s, want orders only", got)
	}
	if got := mssqlRows(t, mssqlDB(t, h, svc, project, clone, "app", appPW, "orders")); got != "1=before" {
		t.Errorf("rows app reads on the clone: %q", got)
	}
}
