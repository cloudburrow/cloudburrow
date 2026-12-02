package datamigration

import (
	"context"
	"net/http"
	"strings"
	"testing"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// TestPhysicalDumpType (#2257): dumpType PHYSICAL is refused where Google
// documents it does not apply (a PostgreSQL source, no dumpPath folder,
// dump flags, selected databases, a value that is not a DumpType); a
// physical job's verification runs Cloud SQL's checks of the folder on
// its replica and answers their findings with Database Migration
// Service's codes; its start hands the folder to the backend as a
// physical migration, with every database.
func TestPhysicalDumpType(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	f.existing["cl1"] = "POSTGRES_16"
	s := testServer(t, "", f)
	mustOK(t, wait(t, s)(s.CreateConnectionProfile(ctx, mysqlSource("my"))))
	d := &dmspb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: "mydst",
		ConnectionProfile: &dmspb.ConnectionProfile{ConnectionProfile: &dmspb.ConnectionProfile_Cloudsql{Cloudsql: &dmspb.CloudSqlConnectionProfile{
			Settings: &dmspb.CloudSqlSettings{SourceId: parent + "/connectionProfiles/my", Tier: "db-n1-standard-1"}}}}}
	setStr(d.ConnectionProfile.GetCloudsql().GetSettings(), "database_version_name", "MYSQL_8_4")
	mustOK(t, wait(t, s)(s.CreateConnectionProfile(ctx, d)))
	mustOK(t, wait(t, s)(s.CreateConnectionProfile(ctx, pgSource("pg", "pw"))))
	mustOK(t, wait(t, s)(s.CreateConnectionProfile(ctx, &dmspb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: "adb",
		ConnectionProfile: &dmspb.ConnectionProfile{ConnectionProfile: &dmspb.ConnectionProfile_Alloydb{Alloydb: &dmspb.AlloyDbConnectionProfile{ClusterId: "cl1"}}}})))

	mk := func(id, src, dst, dumpType string, j *dmspb.MigrationJob) error {
		j.Type, j.Source, j.Destination = dmspb.MigrationJob_CONTINUOUS, parent+"/connectionProfiles/"+src, parent+"/connectionProfiles/"+dst
		SetDumpType(j, dumpType)
		_, err := s.CreateMigrationJob(ctx, &dmspb.CreateMigrationJobRequest{Parent: parent, MigrationJobId: id, MigrationJob: j})
		return err
	}
	const folder = "gs://bkt/backup"
	refused := map[string]func() error{
		"postgres": func() error { return mk("pg", "pg", "adb", "PHYSICAL", &dmspb.MigrationJob{DumpPath: folder}) },
		"nopath":   func() error { return mk("nopath", "my", "mydst", "PHYSICAL", &dmspb.MigrationJob{}) },
		"flags": func() error {
			return mk("flags", "my", "mydst", "PHYSICAL", &dmspb.MigrationJob{DumpFlags: &dmspb.MigrationJob_DumpFlags{
				DumpFlags: []*dmspb.MigrationJob_DumpFlag{{Name: "add-locks"}}}})
		},
		"selected": func() error {
			j := &dmspb.MigrationJob{DumpPath: folder}
			if err := SetObjectsConfig(j, []string{"shop"}); err != nil {
				t.Fatal(err)
			}
			return mk("selected", "my", "mydst", "PHYSICAL", j)
		},
		"badtype": func() error { return mk("badtype", "my", "mydst", "XTRABACKUP", &dmspb.MigrationJob{DumpPath: folder}) },
	}
	for name, try := range refused {
		if err := try(); apierror.From(err).Code != codes.InvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}

	if err := mk("phys", "my", "mydst", "PHYSICAL", &dmspb.MigrationJob{DumpPath: folder}); err != nil {
		t.Fatal(err)
	}
	job := parent + "/migrationJobs/phys"
	if j, err := s.GetMigrationJob(ctx, &dmspb.GetMigrationJobRequest{Name: job}); err != nil || DumpType(j) != "PHYSICAL" {
		t.Fatalf("the job's dumpType: %v %v", j, err)
	}
	// The JSON API answers dumpType, as gcloud reads it.
	if code, m := restCall(t, NewRESTHandler(s), http.MethodGet, "/v1/"+job, ""); code != http.StatusOK || m["dumpType"] != "PHYSICAL" {
		t.Fatalf("GET %s: %d %v", job, code, m)
	}

	// Cloud SQL's findings fail verification with DMS's codes.
	f.mu.Lock()
	f.physical = []PhysicalIssue{{Type: "UNSUPPORTED_MIGRATION_TYPE", Detail: "MySQL 5.6 and 8.4 are not supported"},
		{Type: "INVALID_FILE_INFO", Detail: "no backup in the folder"}, {Type: "UNSUPPORTED_GTID_MODE", Detail: "reported by DMS itself"}}
	f.mu.Unlock()
	op := wait(t, s)(s.VerifyMigrationJob(ctx, &dmspb.VerifyMigrationJobRequest{Name: job}))
	if op.GetError() == nil {
		t.Fatal("a physical job whose backup fails Cloud SQL's checks verified")
	}
	msg := op.GetError().GetMessage()
	if !strings.Contains(msg, "UNSUPPORTED_MIGRATION_TYPE") || !strings.Contains(msg, "ERROR_CODE_UNSPECIFIED") || strings.Contains(msg, "reported by DMS itself") {
		t.Errorf("verification: %s", msg)
	}
	f.mu.Lock()
	asked := strings.Join(f.physicalFolders, " ")
	f.physical = nil
	f.mu.Unlock()
	if asked != "mydst:"+folder {
		t.Errorf("VerifyPhysical was asked about %q", asked)
	}

	// The update mask takes dumpType before the job starts.
	upd := &dmspb.MigrationJob{Name: job}
	SetDumpType(upd, "LOGICAL")
	if _, err := s.UpdateMigrationJob(ctx, &dmspb.UpdateMigrationJobRequest{MigrationJob: upd, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"dump_type"}}}); err != nil {
		t.Fatal(err)
	}
	SetDumpType(upd, "PHYSICAL")
	if _, err := s.UpdateMigrationJob(ctx, &dmspb.UpdateMigrationJobRequest{MigrationJob: upd, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"dump_type"}}}); err != nil {
		t.Fatal(err)
	}

	mustOK(t, wait(t, s)(s.StartMigrationJob(ctx, &dmspb.StartMigrationJobRequest{Name: job})))
	eventually(t, "migrated", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.migrated["mydst"] })
	f.mu.Lock()
	m := f.migrations["mydst"]
	f.mu.Unlock()
	if !m.Physical || m.DumpPath != folder || m.Databases != nil || len(m.DumpFlags) != 0 {
		t.Fatalf("the migration: %+v", m)
	}
}
