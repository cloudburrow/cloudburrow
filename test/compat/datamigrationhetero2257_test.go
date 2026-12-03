//go:build compat

package compat

// Database Migration Service's heterogeneous SQL Server to PostgreSQL
// migrations (#2257 round 7): a SQL Server source at a host or a Cloud
// SQL for SQL Server instance, a conversion workspace seeded from it,
// converted and applied to an existing Cloud SQL for PostgreSQL instance,
// and a migration job of the workspace (conversionWorkspace, filter,
// sqlserverToPostgresConfig). The profiles, the workspace and the job's
// checks run through the official REST Go client
// (google.golang.org/api/datamigration/v1, whose types carry sqlserver
// and sqlserverToPostgresConfig; the gRPC client's do not) and gcloud,
// against a source that does not answer. The migration itself reads a
// SQL Server, whose licence only the person running the tests can
// accept: it runs only with CLOUDBURROW_ACCEPT_MSSQL_EULA=Y.
// hashicorp/google has no sqlserver connection profile and no conversion
// workspace job fields (provider 8.12.0, read 2026-12-02), so Terraform
// does not apply.

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/cloudsqlconn/postgres/pgxv5"
	dmsrest "google.golang.org/api/datamigration/v1"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// dmsRESTOpErr waits for a REST operation and answers its error message,
// "" when it succeeded.
func dmsRESTOpErr(t *testing.T, s *dmsrest.Service, what string, op *dmsrest.Operation, err error) string {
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
		return op.Error.Message
	}
	return ""
}

// TestDataMigrationSQLServerHeterogeneous (#2257 round 7): a SQL Server
// source profile at a host (host, port, username, password and database,
// static IP) is created READY through the official REST client and
// gcloud's `connection-profiles create sqlserver --host --port
// --username --password --database --role=SOURCE`, its password not
// answered; one without its database, with SERVER_CLIENT SSL, or as a
// destination is refused. A SQLSERVER conversion workspace's seed from
// it fails while the source does not answer; a job of the workspace is
// refused before a commit, and for each out-of-range
// sqlserverToPostgresConfig setting, a skipped full dump with no CDC
// start position, and a destination that is not PostgreSQL. A Cloud SQL
// destination profile asking for a data cache outside MySQL Enterprise
// Plus is refused.
// covers: google.cloud.clouddms.v1.DataMigrationService/CreateConnectionProfile, google.cloud.clouddms.v1.DataMigrationService/GetConnectionProfile, google.cloud.clouddms.v1.DataMigrationService/DeleteConnectionProfile, google.cloud.clouddms.v1.DataMigrationService/CreateConversionWorkspace, google.cloud.clouddms.v1.DataMigrationService/SeedConversionWorkspace, google.cloud.clouddms.v1.DataMigrationService/CommitConversionWorkspace, google.cloud.clouddms.v1.DataMigrationService/DeleteConversionWorkspace, google.cloud.clouddms.v1.DataMigrationService/CreateMigrationJob
func TestDataMigrationSQLServerHeterogeneous(t *testing.T) {
	h := New(t)
	s := dmsREST(t, h)
	parent := "projects/" + h.Project() + "/locations/us-central1"
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)
	// Nothing listens on the discard port: the source does not answer.
	src := func() *dmsrest.SqlServerConnectionProfile {
		return &dmsrest.SqlServerConnectionProfile{Host: "127.0.0.1", Port: 9, Username: "sa", Password: "Str0ng!Passw0rd", Database: "shop",
			StaticIpConnectivity: &dmsrest.StaticIpConnectivity{}}
	}
	for _, c := range []struct {
		why  string
		role string
		edit func(*dmsrest.SqlServerConnectionProfile)
	}{
		{"no database", "SOURCE", func(p *dmsrest.SqlServerConnectionProfile) { p.Database = "" }},
		{"SERVER_CLIENT SSL", "SOURCE", func(p *dmsrest.SqlServerConnectionProfile) { p.Ssl = &dmsrest.SslConfig{Type: "SERVER_CLIENT"} }},
		{"a destination at a host", "DESTINATION", func(*dmsrest.SqlServerConnectionProfile) {}},
	} {
		p := src()
		c.edit(p)
		_, err := s.Projects.Locations.ConnectionProfiles.Create(parent, &dmsrest.ConnectionProfile{Role: c.role, Sqlserver: p}).
			ConnectionProfileId("hs-bad-" + sfx).Do()
		if dmsRESTCode(err) != 400 {
			t.Errorf("%s: %v, want 400", c.why, err)
		}
	}
	srcID := "hs-src-" + sfx
	op, err := s.Projects.Locations.ConnectionProfiles.Create(parent, &dmsrest.ConnectionProfile{Role: "SOURCE", Sqlserver: src()}).
		ConnectionProfileId(srcID).Do()
	dmsRESTOp(t, s, "create the source", op, err)
	srcName := parent + "/connectionProfiles/" + srcID
	t.Cleanup(func() { _, _ = s.Projects.Locations.ConnectionProfiles.Delete(srcName).Do() })
	got, err := s.Projects.Locations.ConnectionProfiles.Get(srcName).Do()
	if err != nil || got.State != "READY" || got.Sqlserver == nil || got.Sqlserver.Database != "shop" || got.Sqlserver.Host != "127.0.0.1" ||
		got.Sqlserver.Password != "" || !got.Sqlserver.PasswordSet || got.Sqlserver.StaticIpConnectivity == nil {
		t.Fatalf("the source: %+v %v", got, err)
	}

	// The conversion workspace: a seed from a source that does not answer
	// fails; the job's checks.
	wsID := "hs-cw-" + sfx
	ws := parent + "/conversionWorkspaces/" + wsID
	op, err = s.Projects.Locations.ConversionWorkspaces.Create(parent, &dmsrest.ConversionWorkspace{
		Source:      &dmsrest.DatabaseEngineInfo{Engine: "SQLSERVER", Version: "2022"},
		Destination: &dmsrest.DatabaseEngineInfo{Engine: "POSTGRESQL", Version: "16"}}).ConversionWorkspaceId(wsID).Do()
	dmsRESTOp(t, s, "create the workspace", op, err)
	t.Cleanup(func() { _, _ = s.Projects.Locations.ConversionWorkspaces.Delete(ws).Do() })
	op, err = s.Projects.Locations.ConversionWorkspaces.Seed(ws, &dmsrest.SeedConversionWorkspaceRequest{SourceConnectionProfile: srcName}).Do()
	if msg := dmsRESTOpErr(t, s, "seed", op, err); !strings.Contains(msg, "cannot be reached") {
		t.Errorf("a seed from a source that does not answer: %q", msg)
	}
	job := func(id string, j *dmsrest.MigrationJob) error {
		_, err := s.Projects.Locations.MigrationJobs.Create(parent, j).MigrationJobId(id).Do()
		return err
	}
	base := func() *dmsrest.MigrationJob {
		return &dmsrest.MigrationJob{Type: "CONTINUOUS", Source: srcName, Destination: srcName,
			ConversionWorkspace: &dmsrest.ConversionWorkspaceInfo{Name: ws}}
	}
	for _, c := range []struct {
		why  string
		edit func(*dmsrest.MigrationJob)
	}{
		{"too many destination connections", func(j *dmsrest.MigrationJob) {
			j.SqlserverToPostgresConfig = &dmsrest.SqlServerToPostgresConfig{PostgresDestinationConfig: &dmsrest.PostgresDestinationConfig{MaxConcurrentConnections: 300}}
		}},
		{"a 10s transaction timeout", func(j *dmsrest.MigrationJob) {
			j.SqlserverToPostgresConfig = &dmsrest.SqlServerToPostgresConfig{PostgresDestinationConfig: &dmsrest.PostgresDestinationConfig{TransactionTimeout: "10s"}}
		}},
		{"too many CDC connections", func(j *dmsrest.MigrationJob) {
			j.SqlserverToPostgresConfig = &dmsrest.SqlServerToPostgresConfig{SqlserverSourceConfig: &dmsrest.SqlServerSourceConfig{MaxConcurrentCdcConnections: 51}}
		}},
		{"a skipped full dump without its LSN", func(j *dmsrest.MigrationJob) {
			j.SqlserverToPostgresConfig = &dmsrest.SqlServerToPostgresConfig{SqlserverSourceConfig: &dmsrest.SqlServerSourceConfig{SkipFullDump: true}}
		}},
		{"a one-time job's CDC start", func(j *dmsrest.MigrationJob) {
			j.Type = "ONE_TIME"
			j.SqlserverToPostgresConfig = &dmsrest.SqlServerToPostgresConfig{SqlserverSourceConfig: &dmsrest.SqlServerSourceConfig{CdcStartPosition: "0x0000002A000001F00003"}}
		}},
		{"a destination that is not PostgreSQL", func(*dmsrest.MigrationJob) {}},
	} {
		j := base()
		c.edit(j)
		if err := job("hs-bad-"+sfx, j); dmsRESTCode(err) != 400 {
			t.Errorf("%s: %v, want 400", c.why, err)
		}
	}
	op, err = s.Projects.Locations.ConversionWorkspaces.Commit(ws, &dmsrest.CommitConversionWorkspaceRequest{CommitName: "first"}).Do()
	dmsRESTOp(t, s, "commit", op, err)
	if cw, err := s.Projects.Locations.ConversionWorkspaces.Get(ws).Do(); err != nil || cw.LatestCommitId == "" {
		t.Fatalf("the committed workspace: %+v %v", cw, err)
	}

	// A data cache is MySQL Enterprise Plus's.
	_, err = s.Projects.Locations.ConnectionProfiles.Create(parent, &dmsrest.ConnectionProfile{Cloudsql: &dmsrest.CloudSqlConnectionProfile{
		Settings: &dmsrest.CloudSqlSettings{SourceId: srcName, DatabaseVersionName: "MYSQL_8_4", Edition: "ENTERPRISE", Tier: "db-custom-1-3840",
			RootPassword: "r", DataCacheConfig: &dmsrest.DataCacheConfig{DataCacheEnabled: true}}}}).ConnectionProfileId("hs-cache-" + sfx).Do()
	if dmsRESTCode(err) != 400 {
		t.Errorf("a data cache outside Enterprise Plus: %v, want 400", err)
	}

	// gcloud's `connection-profiles create sqlserver --host ... --database`.
	run, try, _ := dmsGcloud(t, h)
	gid := "hs-gcloud-" + sfx
	run("connection-profiles", "create", "sqlserver", gid, "--host=127.0.0.1", "--port=9", "--username=sa", "--password=Str0ng!Passw0rd",
		"--database=shop", "--role=SOURCE", "--static-ip-connectivity")
	t.Cleanup(func() { _, _ = try("connection-profiles", "delete", gid) })
	out := run("connection-profiles", "describe", gid, "--format=json")
	for _, w := range []string{`"database": "shop"`, `"host": "127.0.0.1"`, `"state": "READY"`, `"role": "SOURCE"`} {
		if !strings.Contains(out, w) {
			t.Errorf("gcloud describe lacks %s:\n%s", w, out)
		}
	}
	if strings.Contains(out, "Str0ng!Passw0rd") {
		t.Errorf("gcloud describe answers the password:\n%s", out)
	}
	run("connection-profiles", "delete", gid)
}

// TestDataMigrationSQLServerToPostgres (#2257 round 7): only for a person
// who accepted Microsoft's licence. A Cloud SQL for SQL Server source
// with change data capture (msdb.dbo.gcloudsql_cdc_enable_db, then
// sys.sp_cdc_enable_table) and snapshot isolation is seeded into a
// conversion workspace, converted and applied to an existing Cloud SQL
// for PostgreSQL instance, and committed; a continuous job of the
// workspace verifies, copies the table's rows, replicates a row written
// after, and is promoted, leaving the rows on the destination.
// covers: google.cloud.clouddms.v1.DataMigrationService/ConvertConversionWorkspace, google.cloud.clouddms.v1.DataMigrationService/ApplyConversionWorkspace, google.cloud.clouddms.v1.DataMigrationService/VerifyMigrationJob, google.cloud.clouddms.v1.DataMigrationService/StartMigrationJob, google.cloud.clouddms.v1.DataMigrationService/PromoteMigrationJob, google.cloud.clouddms.v1.DataMigrationService/DeleteMigrationJob
func TestDataMigrationSQLServerToPostgres(t *testing.T) {
	h := New(t)
	sqlSvc := sqlAdminService(t, h)
	mssqlSkip(t)
	s := dmsREST(t, h)
	project := h.Project()
	parent := "projects/" + project + "/locations/us-central1"
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)
	const pw = "Str0ng!Passw0rd"
	msName, pgName := "hs-ms-"+sfx, "hs-pg-"+sfx
	mssqlRunnable(t, sqlSvc, project, &sqladmin.DatabaseInstance{Name: msName, DatabaseVersion: "SQLSERVER_2022_STANDARD", RootPassword: pw,
		Settings: &sqladmin.Settings{Tier: "db-custom-2-7680"}})
	op, err := sqlSvc.Databases.Insert(project, msName, &sqladmin.Database{Name: "shop"}).Do()
	mssqlOpDone(t, sqlSvc, project, "databases.insert shop", op, err)
	db := mssqlDB(t, h, sqlSvc, project, msName, "sqlserver", pw, "shop")
	mssqlExec(t, db, "EXEC msdb.dbo.gcloudsql_cdc_enable_db 'shop'", "ALTER DATABASE shop SET ALLOW_SNAPSHOT_ISOLATION ON",
		"CREATE TABLE dbo.Orders (Id int IDENTITY PRIMARY KEY, Name nvarchar(40), Price money)",
		"INSERT dbo.Orders (Name, Price) VALUES (N'tea', 2.5), (N'it''s', NULL)",
		"EXEC sys.sp_cdc_enable_table @source_schema = N'dbo', @source_name = N'Orders', @role_name = NULL")
	pg := createSQLInstance(t, sqlSvc, project, &sqladmin.DatabaseInstance{Name: pgName, DatabaseVersion: "POSTGRES_16", RootPassword: pw,
		Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	sop, err := sqlSvc.Databases.Insert(project, pgName, &sqladmin.Database{Name: "shop"}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOpDone(t, sqlSvc, project, sop)

	create := func(id string, p *dmsrest.ConnectionProfile) string {
		op, err := s.Projects.Locations.ConnectionProfiles.Create(parent, p).ConnectionProfileId(id).Do()
		dmsRESTOp(t, s, "create "+id, op, err)
		return parent + "/connectionProfiles/" + id
	}
	srcProfile := create("hs-src-"+sfx, &dmsrest.ConnectionProfile{Role: "SOURCE",
		Sqlserver: &dmsrest.SqlServerConnectionProfile{CloudSqlId: msName, Username: "sqlserver", Password: pw, Database: "shop"}})
	dstProfile := create("hs-dst-"+sfx, &dmsrest.ConnectionProfile{Role: "DESTINATION",
		Postgresql: &dmsrest.PostgreSqlConnectionProfile{CloudSqlId: pgName, Database: "shop"}})
	wsID := "hs-cw-" + sfx
	ws := parent + "/conversionWorkspaces/" + wsID
	dop, err := s.Projects.Locations.ConversionWorkspaces.Create(parent, &dmsrest.ConversionWorkspace{
		Source:      &dmsrest.DatabaseEngineInfo{Engine: "SQLSERVER", Version: "2022"},
		Destination: &dmsrest.DatabaseEngineInfo{Engine: "POSTGRESQL", Version: "16"}}).ConversionWorkspaceId(wsID).Do()
	dmsRESTOp(t, s, "create the workspace", dop, err)
	dop, err = s.Projects.Locations.ConversionWorkspaces.Seed(ws, &dmsrest.SeedConversionWorkspaceRequest{SourceConnectionProfile: srcProfile}).Do()
	dmsRESTOp(t, s, "seed", dop, err)
	dop, err = s.Projects.Locations.ConversionWorkspaces.Convert(ws, &dmsrest.ConvertConversionWorkspaceRequest{}).Do()
	dmsRESTOp(t, s, "convert", dop, err)
	dop, err = s.Projects.Locations.ConversionWorkspaces.Apply(ws, &dmsrest.ApplyConversionWorkspaceRequest{ConnectionProfile: dstProfile}).Do()
	dmsRESTOp(t, s, "apply", dop, err)
	dop, err = s.Projects.Locations.ConversionWorkspaces.Commit(ws, &dmsrest.CommitConversionWorkspaceRequest{CommitName: "c1"}).Do()
	dmsRESTOp(t, s, "commit", dop, err)

	jobID := "hs-job-" + sfx
	name := parent + "/migrationJobs/" + jobID
	dop, err = s.Projects.Locations.MigrationJobs.Create(parent, &dmsrest.MigrationJob{Type: "CONTINUOUS", Source: srcProfile, Destination: dstProfile,
		ConversionWorkspace: &dmsrest.ConversionWorkspaceInfo{Name: ws}}).MigrationJobId(jobID).Do()
	dmsRESTOp(t, s, "create the job", dop, err)
	t.Cleanup(func() { _, _ = s.Projects.Locations.MigrationJobs.Delete(name).Do() })
	dop, err = s.Projects.Locations.MigrationJobs.Verify(name, &dmsrest.VerifyMigrationJobRequest{}).Do()
	dmsRESTOp(t, s, "verify", dop, err)
	dop, err = s.Projects.Locations.MigrationJobs.Start(name, &dmsrest.StartMigrationJobRequest{}).Do()
	dmsRESTOp(t, s, "start", dop, err)
	waitPhase := func(phase string) {
		deadline := time.Now().Add(5 * time.Minute)
		for {
			j, err := s.Projects.Locations.MigrationJobs.Get(name).Do()
			if err != nil {
				t.Fatal(err)
			}
			if j.Phase == phase {
				return
			}
			if j.State == "FAILED" || time.Now().After(deadline) {
				t.Fatalf("the job: %s %s %+v", j.State, j.Phase, j.Error)
			}
			time.Sleep(3 * time.Second)
		}
	}
	waitPhase("CDC")
	mssqlExec(t, db, "INSERT dbo.Orders (Name, Price) VALUES (N'cake', 4)")

	cleanup, err := pgxv5.RegisterDriver("hs-pg-"+sfx, connectorOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cleanup() })
	pgDB, err := sql.Open("hs-pg-"+sfx, fmt.Sprintf("host=%s user=postgres password=%s dbname=shop sslmode=disable", pg.ConnectionName, pw))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pgDB.Close() })
	rows := func() string {
		r, err := pgDB.QueryContext(h.Context(), `SELECT string_agg(id || '=' || coalesce(name, '') || '/' || coalesce(price::text, ''), ';' ORDER BY id) FROM dbo.orders`)
		if err != nil {
			return err.Error()
		}
		defer r.Close()
		var v sql.NullString
		for r.Next() {
			_ = r.Scan(&v)
		}
		return v.String
	}
	const want = "1=tea/2.5000;2=it's/;3=cake/4.0000"
	deadline := time.Now().Add(3 * time.Minute)
	for got := rows(); got != want; got = rows() {
		if time.Now().After(deadline) {
			t.Fatalf("the destination's rows: %q, want %q", got, want)
		}
		time.Sleep(3 * time.Second)
	}
	dop, err = s.Projects.Locations.MigrationJobs.Promote(name, &dmsrest.PromoteMigrationJobRequest{}).Do()
	dmsRESTOp(t, s, "promote", dop, err)
	if j, err := s.Projects.Locations.MigrationJobs.Get(name).Do(); err != nil || j.State != "COMPLETED" {
		t.Fatalf("after promote: %+v %v", j, err)
	}
}
