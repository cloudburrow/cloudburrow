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

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestDataMigrationMySQLPhysicalML3278 (#3278): a continuous Database
// Migration Service migration from a Percona XtraBackup physical backup of
// a MySQL 8.0 server that is not Cloud SQL's (so the backup holds no
// Cloud SQL function), into a MYSQL_8_0 destination the official Go
// client's destination profile creates with cloudsql_vector on. Google's
// destination is a Cloud SQL for MySQL instance like any other: while it
// replicates, and after promote, mysql.ml_embedding and
// mysql.ml_predict_row are there (without
// settings.enableGoogleMlIntegration a call fails "Failed to connect to
// remote host: Connection refused.", as Google's troubleshooting table
// gives it, #2454), the vector functions answer and the vector plugin's
// status variable is shown. Before the fix an ephemeral instance's
// physically synced replica (#1614) started through docker-entrypoint.sh,
// skipping its ML image's entrypoint, which makes those functions at every
// start, so the replica, and the instance promote made of it, had none:
// "FUNCTION mysql.ml_embedding does not exist". The backup's own table
// and a row replicated after the restore are there too, so the checks run
// on the restored copy.
// covers: google.cloud.clouddms.v1.DataMigrationService/CreateConnectionProfile, google.cloud.clouddms.v1.DataMigrationService/CreateMigrationJob, google.cloud.clouddms.v1.DataMigrationService/VerifyMigrationJob, google.cloud.clouddms.v1.DataMigrationService/StartMigrationJob, google.cloud.clouddms.v1.DataMigrationService/PromoteMigrationJob, sql.instances.get, sql.connect.get, sql.connect.generateEphemeral
func TestDataMigrationMySQLPhysicalML3278(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	c := dmsClient(t, h)
	ctx := dmsCtx(t)
	run, _, project := dmsGcloud(t, h)
	svc := sqlAdminService(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	n := time.Now().UnixNano() % 1e6
	bh := sqlTransferBucket(t, h, "dmsphml")
	src := startDMSSource(t, true)
	src.mustExec(t, "", "CREATE DATABASE shop")
	src.mustExec(t, "shop", "CREATE TABLE orders (id int AUTO_INCREMENT PRIMARY KEY, item varchar(64) NOT NULL) ENGINE=InnoDB",
		"INSERT INTO orders (item) VALUES ('a'), ('b')")
	// The source is no Cloud SQL server: the backup carries none of the
	// functions the destination's image makes.
	if out, err := src.exec("", "SELECT COUNT(*) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA = 'mysql' AND ROUTINE_NAME LIKE 'ml\\_%'"); err != nil || out != "0" {
		t.Fatalf("the source's ML routines: %q %v", out, err)
	}
	dmsXtraBackup(t, h, src, bh, "xb")

	srcID, dstID, jobID := fmt.Sprintf("phml-src-%d", n), fmt.Sprintf("phml-dst-%d", n), fmt.Sprintf("phml-job-%d", n)
	job := parent + "/migrationJobs/" + jobID
	t.Cleanup(func() {
		ctx := context.Background()
		if op, err := c.DeleteMigrationJob(ctx, &dmspb.DeleteMigrationJobRequest{Name: job, Force: true}); err == nil {
			_ = op.Wait(ctx)
		}
		for _, p := range []string{dstID, srcID} {
			if op, err := c.DeleteConnectionProfile(ctx, &dmspb.DeleteConnectionProfileRequest{Name: parent + "/connectionProfiles/" + p}); err == nil {
				_ = op.Wait(ctx)
			}
		}
		_, _ = svc.Instances.Delete(project, dstID).Do()
	})
	dmsCreateProfile(t, ctx, c, parent, srcID, dmsSourceProfile(src))
	dmsCreateProfile(t, ctx, c, parent, dstID, &dmspb.ConnectionProfile{ConnectionProfile: &dmspb.ConnectionProfile_Cloudsql{
		Cloudsql: &dmspb.CloudSqlConnectionProfile{Settings: &dmspb.CloudSqlSettings{SourceId: parent + "/connectionProfiles/" + srcID,
			DatabaseVersion: dmspb.CloudSqlSettings_MYSQL_8_0, Tier: "db-custom-1-3840", RootPassword: "Root-pass1",
			DatabaseFlags: map[string]string{"cloudsql_vector": "on"}}}}})
	// The Go client has no dumpType: gcloud's --dump-type makes the job.
	run("migration-jobs", "create", jobID, "--source", srcID, "--destination", dstID, "--type", "CONTINUOUS",
		"--dump-type", "PHYSICAL", "--dump-path", "gs://"+bh.BucketName()+"/xb", "--no-async")
	dmsOpDone(t, ctx, c, "verify", run("migration-jobs", "verify", jobID, "--format", "value(name)"))
	dmsOpDone(t, ctx, c, "start", run("migration-jobs", "start", jobID, "--format", "value(name)"))
	dmsWaitFor(t, ctx, c, job, "the CDC phase", inCDC)

	db := mysqlOpen(t, h, project+":us-central1:"+dstID, "root", "Root-pass1", "shop")
	db.SetMaxOpenConns(1)
	src.mustExec(t, "shop", "INSERT INTO orders (item) VALUES ('in-cdc')")
	eventually(t, "the backup's rows and the one replicated after", func() error {
		var k int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM orders").Scan(&k); err != nil || k != 3 {
			return fmt.Errorf("%d rows, %v", k, err)
		}
		return nil
	})

	functions := func(db *sql.DB, what string) {
		t.Helper()
		var k int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA = 'mysql' "+
			"AND ROUTINE_NAME IN ('ml_embedding', 'ml_predict_row')").Scan(&k); err != nil || k != 2 {
			t.Errorf("%s: %d of the integration's two functions, %v", what, k, err)
		}
		var reply sql.NullString
		for _, q := range []string{"SELECT mysql.ml_embedding('" + embeddingModel + "', 'x')",
			"SELECT mysql.ml_predict_row('publishers/google/models/gemini-2.0-flash:generateContent', '{}')"} {
			if err := db.QueryRowContext(ctx, q).Scan(&reply); err == nil || !strings.Contains(err.Error(), "Failed to connect to remote host: Connection refused.") {
				t.Errorf("%s: %s: %v %v", what, q, reply, err)
			}
		}
		var s sql.NullString
		if err := db.QueryRowContext(ctx, "SELECT vector_to_string(string_to_vector('[1,2,3]'))").Scan(&s); err != nil || s.String != "[1,2,3]" {
			t.Errorf("%s: vector_to_string(string_to_vector('[1,2,3]')) = %v, %v", what, s, err)
		}
		var d float64
		if err := db.QueryRowContext(ctx, "SELECT l2_squared_distance(string_to_vector('[1,2,3]'), string_to_vector('[1,2,2]'))").Scan(&d); err != nil || d != 1 {
			t.Errorf("%s: l2_squared_distance = %v, %v; want 1", what, d, err)
		}
		var name, v string
		if err := db.QueryRowContext(ctx, "SHOW GLOBAL STATUS LIKE 'cloudsql_vector_knn_fallback'").Scan(&name, &v); err != nil {
			t.Errorf("%s: the vector plugin's status variable: %v", what, err)
		}
	}
	functions(db, "the migration's destination, replicating")

	run("migration-jobs", "promote", jobID)
	dmsWaitFor(t, ctx, c, job, "COMPLETED", func(j *dmspb.MigrationJob) bool { return j.GetState() == dmspb.MigrationJob_COMPLETED })
	eventually(t, "the destination standalone and writable", func() error {
		in, err := svc.Instances.Get(project, dstID).Do()
		if err != nil {
			return err
		}
		if in.MasterInstanceName != "" || in.State != "RUNNABLE" {
			return fmt.Errorf("master %q, %s", in.MasterInstanceName, in.State)
		}
		_, err = db.ExecContext(ctx, "INSERT INTO orders (item) VALUES ('on-destination')")
		return err
	})
	functions(db, "the promoted destination")
	if t.Failed() {
		return
	}
	in, err := svc.Instances.Get(project, dstID).Do()
	if err != nil {
		t.Fatal(err)
	}
	var vec bool
	for _, f := range in.Settings.DatabaseFlags {
		vec = vec || (f.Name == "cloudsql_vector" && f.Value == "on")
	}
	if !vec || in.DatabaseVersion != "MYSQL_8_0" {
		t.Errorf("the promoted destination: %s, flags %v", in.DatabaseVersion, flagList3278(in.Settings.DatabaseFlags))
	}
}

func flagList3278(fs []*sqladmin.DatabaseFlags) []string {
	var out []string
	for _, f := range fs {
		out = append(out, f.Name+"="+f.Value)
	}
	return out
}
