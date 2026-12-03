//go:build compat

package compat

// Database Migration Service's homogeneous SQL Server migrations (#2257):
// a source's backup files in Cloud Storage restored into a Cloud SQL for
// SQL Server instance. The profiles and the refusals run through the
// official REST Go client (google.golang.org/api/datamigration/v1, whose
// types carry sqlserver; the gRPC client's do not) and gcloud. The
// migration itself starts SQL Server, whose licence only the person
// running the tests can accept: it runs only with
// CLOUDBURROW_ACCEPT_MSSQL_EULA=Y, and skips otherwise.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	dmsrest "google.golang.org/api/datamigration/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

func dmsREST(t *testing.T, h *Harness) *dmsrest.Service {
	t.Helper()
	s, err := dmsrest.NewService(h.Context(), option.WithEndpoint("http://"+h.Endpoint(EnvDataMigration)+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// dmsRESTOp waits for a REST operation and fails the test on its error.
func dmsRESTOp(t *testing.T, s *dmsrest.Service, what string, op *dmsrest.Operation, err error) *dmsrest.Operation {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	deadline := time.Now().Add(5 * time.Minute)
	for !op.Done {
		if time.Now().After(deadline) {
			t.Fatalf("%s: operation %s never finished", what, op.Name)
		}
		time.Sleep(500 * time.Millisecond)
		if op, err = s.Projects.Locations.Operations.Get(op.Name).Do(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	if op.Error != nil {
		t.Fatalf("%s: %s", what, op.Error.Message)
	}
	return op
}

func dmsRESTCode(err error) int {
	if e, ok := err.(*googleapi.Error); ok {
		return e.Code
	}
	return 0
}

// TestDataMigrationSQLServerProfiles (#2257): a SQL Server source's
// connection profile is its backups' Cloud Storage bucket and prefix,
// created, read, listed and updated through the official REST client and
// gcloud's `connection-profiles create sqlserver --gcs-bucket
// --gcs-prefix`; a source at a host without its database (a
// heterogeneous migration's, round 7) is invalid, a Cloud SQL source of
// backups is refused as unimplemented, a profile with both backups and a
// host as invalid, and a destination naming no Cloud
// SQL for SQL Server instance is refused. Without the licence accepted,
// the Cloud SQL for SQL Server instance a destination needs is refused
// as #1916 refuses it.
// covers: google.cloud.clouddms.v1.DataMigrationService/CreateConnectionProfile, google.cloud.clouddms.v1.DataMigrationService/GetConnectionProfile, google.cloud.clouddms.v1.DataMigrationService/ListConnectionProfiles, google.cloud.clouddms.v1.DataMigrationService/UpdateConnectionProfile, google.cloud.clouddms.v1.DataMigrationService/DeleteConnectionProfile
func TestDataMigrationSQLServerProfiles(t *testing.T) {
	h := New(t)
	s := dmsREST(t, h)
	project := h.Project()
	parent := "projects/" + project + "/locations/us-central1"
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	id := "ss-src-" + suffix
	op, err := s.Projects.Locations.ConnectionProfiles.Create(parent, &dmsrest.ConnectionProfile{Role: "SOURCE",
		Sqlserver: &dmsrest.SqlServerConnectionProfile{Backups: &dmsrest.SqlServerBackups{GcsBucket: "dms-ss-" + suffix, GcsPrefix: "prod"}}}).
		ConnectionProfileId(id).Do()
	dmsRESTOp(t, s, "create the source", op, err)
	name := parent + "/connectionProfiles/" + id
	t.Cleanup(func() { _, _ = s.Projects.Locations.ConnectionProfiles.Delete(name).Do() })
	got, err := s.Projects.Locations.ConnectionProfiles.Get(name).Do()
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "READY" || got.Sqlserver == nil || got.Sqlserver.Backups == nil || got.Sqlserver.Backups.GcsBucket != "dms-ss-"+suffix ||
		got.Sqlserver.Backups.GcsPrefix != "prod/" || got.Role != "SOURCE" {
		t.Fatalf("the source: %+v %+v", got, got.Sqlserver)
	}
	list, err := s.Projects.Locations.ConnectionProfiles.List(parent).Do()
	if err != nil {
		t.Fatal(err)
	}
	listed := false
	for _, p := range list.ConnectionProfiles {
		listed = listed || (p.Name == name && p.Sqlserver != nil && p.Sqlserver.Backups != nil)
	}
	if !listed {
		t.Errorf("the source is not listed with its backups")
	}
	op, err = s.Projects.Locations.ConnectionProfiles.Patch(name, &dmsrest.ConnectionProfile{
		Sqlserver: &dmsrest.SqlServerConnectionProfile{Backups: &dmsrest.SqlServerBackups{GcsPrefix: "other/"}}}).UpdateMask("sqlserver.backups.gcsPrefix").Do()
	dmsRESTOp(t, s, "update the prefix", op, err)
	if got, err = s.Projects.Locations.ConnectionProfiles.Get(name).Do(); err != nil || got.Sqlserver.Backups.GcsPrefix != "other/" {
		t.Errorf("after the update: %+v %v", got, err)
	}

	for _, c := range []struct {
		why  string
		p    *dmsrest.SqlServerConnectionProfile
		role string
		code int
	}{
		// A heterogeneous source at a host names its database (round 7:
		// TestDataMigrationSQLServerHeterogeneous).
		{"a source at a host without its database", &dmsrest.SqlServerConnectionProfile{Host: "10.0.0.9", Port: 1433, Username: "sa", Password: "x"}, "SOURCE", 400},
		{"a Cloud SQL source of backups", &dmsrest.SqlServerConnectionProfile{CloudSqlId: "ms", Backups: &dmsrest.SqlServerBackups{GcsBucket: "b"}}, "SOURCE", 501},
		{"backups and a host", &dmsrest.SqlServerConnectionProfile{Host: "10.0.0.9", Port: 1433, Backups: &dmsrest.SqlServerBackups{GcsBucket: "b"}}, "", 400},
		{"a source with no bucket", &dmsrest.SqlServerConnectionProfile{Backups: &dmsrest.SqlServerBackups{GcsPrefix: "p"}}, "SOURCE", 400},
	} {
		_, err := s.Projects.Locations.ConnectionProfiles.Create(parent, &dmsrest.ConnectionProfile{Role: c.role, Sqlserver: c.p}).
			ConnectionProfileId("ss-bad-" + suffix).Do()
		if dmsRESTCode(err) != c.code {
			t.Errorf("%s: %v, want %d", c.why, err, c.code)
		}
	}
	// A destination is an existing Cloud SQL for SQL Server instance.
	op, err = s.Projects.Locations.ConnectionProfiles.Create(parent, &dmsrest.ConnectionProfile{Role: "DESTINATION",
		Sqlserver: &dmsrest.SqlServerConnectionProfile{CloudSqlId: "missing-" + suffix, Username: "sqlserver", Password: "x"}}).
		ConnectionProfileId("ss-dst-" + suffix).Do()
	if err == nil {
		for err == nil && !op.Done {
			time.Sleep(300 * time.Millisecond)
			op, err = s.Projects.Locations.Operations.Get(op.Name).Do()
		}
		if err == nil && op.Error == nil {
			t.Error("a destination naming a missing instance was created")
		}
	}
	if !mssqlOptedIn() {
		_, err := sqlAdminService(t, h).Instances.Insert(project, &sqladmin.DatabaseInstance{Name: "dms-ms-" + suffix, DatabaseVersion: "SQLSERVER_2022_STANDARD",
			RootPassword: "Str0ng!Passw0rd", Settings: &sqladmin.Settings{Tier: "db-custom-2-7680"}}).Do()
		wantHTTP(t, "the destination's SQL Server instance", err, 412)
		wantEULARefusal(t, "the destination's SQL Server instance", err, "")
	}

	// gcloud's `connection-profiles create sqlserver --gcs-bucket
	// --gcs-prefix`.
	run, try, _ := dmsGcloud(t, h)
	gid := "ss-gcloud-" + suffix
	run("connection-profiles", "create", "sqlserver", gid, "--gcs-bucket=dms-g-"+suffix, "--gcs-prefix=nightly/", "--display-name=SQL Server backups")
	t.Cleanup(func() { _, _ = try("connection-profiles", "delete", gid) })
	out := run("connection-profiles", "describe", gid, "--format=json")
	for _, w := range []string{`"gcsBucket": "dms-g-` + suffix + `"`, `"gcsPrefix": "nightly/"`, `"state": "READY"`, `"displayName": "SQL Server backups"`} {
		if !strings.Contains(out, w) {
			t.Errorf("gcloud describe lacks %s:\n%s", w, out)
		}
	}
	if out, err := try("connection-profiles", "create", "sqlserver", "ss-host-"+suffix, "--host=10.0.0.9", "--port=1433", "--username=sa", "--password=x"); err == nil {
		t.Errorf("gcloud created a SQL Server source at a host without its database:\n%s", out)
	}
	run("connection-profiles", "delete", gid)
}

// TestDataMigrationSQLServerMigration (#2257): only for a person who
// accepted Microsoft's licence. A database's copy-only full backup and
// its transaction log backups, exported from a source Cloud SQL for SQL
// Server instance with point-in-time recovery and laid out as Google's
// bucket layout names them (crm/full/crm.EPOCH.bak, crm/log/crm.EPOCH.trn,
// the last .trn.final), are restored by a migration job into a second
// instance: the job reaches READY_FOR_PROMOTE, its object for crm is
// ready, a second job into the instance is refused, and after promote
// the destination serves the source's rows.
// covers: google.cloud.clouddms.v1.DataMigrationService/CreateMigrationJob, google.cloud.clouddms.v1.DataMigrationService/VerifyMigrationJob, google.cloud.clouddms.v1.DataMigrationService/StartMigrationJob, google.cloud.clouddms.v1.DataMigrationService/PromoteMigrationJob, google.cloud.clouddms.v1.DataMigrationService/DeleteMigrationJob
func TestDataMigrationSQLServerMigration(t *testing.T) {
	h := New(t)
	sql := sqlAdminService(t, h)
	mssqlSkip(t)
	s := dmsREST(t, h)
	project := h.Project()
	parent := "projects/" + project + "/locations/us-central1"
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	const pw = "Str0ng!Passw0rd"
	src, dst := "dms-mssrc-"+suffix, "dms-msdst-"+suffix
	mssqlRunnable(t, sql, project, &sqladmin.DatabaseInstance{Name: src, DatabaseVersion: "SQLSERVER_2022_ENTERPRISE", RootPassword: pw,
		Settings: &sqladmin.Settings{Tier: "db-custom-2-7680", BackupConfiguration: &sqladmin.BackupConfiguration{Enabled: true,
			PointInTimeRecoveryEnabled: true, TransactionLogRetentionDays: 1}}})
	mssqlRunnable(t, sql, project, &sqladmin.DatabaseInstance{Name: dst, DatabaseVersion: "SQLSERVER_2022_STANDARD", RootPassword: pw,
		Settings: &sqladmin.Settings{Tier: "db-custom-2-7680"}})
	op, err := sql.Databases.Insert(project, src, &sqladmin.Database{Name: "crm"}).Do()
	mssqlOpDone(t, sql, project, "databases.insert crm", op, err)
	db := mssqlDB(t, h, sql, project, src, "sqlserver", pw, "crm")
	mssqlExec(t, db, "CREATE TABLE dbo.notes (id int PRIMARY KEY, note nvarchar(40))", "INSERT dbo.notes VALUES (1, N'one')")
	time.Sleep(75 * time.Second) // the log chain's base backup
	bh := sqlTransferBucket(t, h, "dmsms")
	op, err = sql.Instances.Export(project, src, &sqladmin.InstancesExportRequest{ExportContext: &sqladmin.ExportContext{
		Uri: "gs://" + bh.BucketName() + "/crm/full/crm.1700000000.bak", FileType: "BAK", Databases: []string{"crm"}}}).Do()
	mssqlOpDone(t, sql, project, "full export", op, err)
	mssqlExec(t, db, "INSERT dbo.notes VALUES (2, N'two')")
	op, err = sql.Instances.Export(project, src, &sqladmin.InstancesExportRequest{ExportContext: &sqladmin.ExportContext{
		Uri: "gs://" + bh.BucketName() + "/exported", FileType: "BAK", Databases: []string{"crm"},
		BakExportOptions: &sqladmin.ExportContextBakExportOptions{BakType: "TLOG"}}}).Do()
	mssqlOpDone(t, sql, project, "TLOG export", op, err)
	var logs []string
	it := bh.Objects(h.Context(), &storage.Query{Prefix: "exported/"})
	for {
		a, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		logs = append(logs, a.Name)
	}
	if len(logs) == 0 {
		t.Fatal("the TLOG export wrote no log backups")
	}
	for i, l := range logs {
		to := fmt.Sprintf("crm/log/crm.%d.trn", 1700000100+i)
		if i == len(logs)-1 {
			to += ".final"
		}
		if _, err := bh.Object(to).CopierFrom(bh.Object(l)).Run(h.Context()); err != nil {
			t.Fatal(err)
		}
	}

	create := func(id string, p *dmsrest.ConnectionProfile) string {
		op, err := s.Projects.Locations.ConnectionProfiles.Create(parent, p).ConnectionProfileId(id).Do()
		dmsRESTOp(t, s, "create "+id, op, err)
		return parent + "/connectionProfiles/" + id
	}
	srcProfile := create("ss-src-"+suffix, &dmsrest.ConnectionProfile{Role: "SOURCE",
		Sqlserver: &dmsrest.SqlServerConnectionProfile{Backups: &dmsrest.SqlServerBackups{GcsBucket: bh.BucketName()}}})
	dstProfile := create("ss-dst-"+suffix, &dmsrest.ConnectionProfile{Role: "DESTINATION",
		Sqlserver: &dmsrest.SqlServerConnectionProfile{CloudSqlId: dst, Username: "sqlserver", Password: pw}})
	jobID := "ss-job-" + suffix
	job := &dmsrest.MigrationJob{Type: "CONTINUOUS", Source: srcProfile, Destination: dstProfile,
		SqlserverHomogeneousMigrationJobConfig: &dmsrest.SqlServerHomogeneousMigrationJobConfig{
			BackupFilePattern: `.*(\.|_)(<epoch>\d*)\.(trn|bak|trn\.final)`,
			DatabaseBackups:   []*dmsrest.SqlServerDatabaseBackup{{Database: "crm"}}}}
	dop, err := s.Projects.Locations.MigrationJobs.Create(parent, job).MigrationJobId(jobID).Do()
	dmsRESTOp(t, s, "create the job", dop, err)
	name := parent + "/migrationJobs/" + jobID
	t.Cleanup(func() { _, _ = s.Projects.Locations.MigrationJobs.Delete(name).Do() })
	if _, err := s.Projects.Locations.MigrationJobs.Create(parent, job).MigrationJobId(jobID + "-b").Do(); dmsRESTCode(err) != 400 {
		t.Errorf("a second job into %s: %v, want 400", dst, err)
	}
	dop, err = s.Projects.Locations.MigrationJobs.Verify(name, &dmsrest.VerifyMigrationJobRequest{}).Do()
	dmsRESTOp(t, s, "verify", dop, err)
	dop, err = s.Projects.Locations.MigrationJobs.Start(name, &dmsrest.StartMigrationJobRequest{}).Do()
	dmsRESTOp(t, s, "start", dop, err)
	deadline := time.Now().Add(10 * time.Minute)
	for {
		j, err := s.Projects.Locations.MigrationJobs.Get(name).Do()
		if err != nil {
			t.Fatal(err)
		}
		if j.Phase == "READY_FOR_PROMOTE" {
			break
		}
		if j.State == "FAILED" || time.Now().After(deadline) {
			t.Fatalf("the job: %s %s %+v", j.State, j.Phase, j.Error)
		}
		time.Sleep(5 * time.Second)
	}
	objs, err := s.Projects.Locations.MigrationJobs.Objects.List(name).Do()
	if err != nil || len(objs.MigrationJobObjects) != 1 || objs.MigrationJobObjects[0].Phase != "READY_FOR_PROMOTE" {
		t.Fatalf("the job's objects: %+v %v", objs, err)
	}
	dop, err = s.Projects.Locations.MigrationJobs.Promote(name, &dmsrest.PromoteMigrationJobRequest{}).Do()
	dmsRESTOp(t, s, "promote", dop, err)
	if got := mssqlRows(t, mssqlDB(t, h, sql, project, dst, "sqlserver", pw, "crm")); got != "1=one;2=two" {
		t.Errorf("the destination's rows: %q", got)
	}
}
