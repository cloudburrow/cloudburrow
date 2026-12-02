//go:build compat

package compat

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	"cloud.google.com/go/storage"
	sqladmin "google.golang.org/api/sqladmin/v1"

	"github.com/cloudburrow/cloudburrow/internal/components"
)

// dmsXtraBackup takes a full Percona XtraBackup backup of a MySQL source
// container and prepares it, as Google's guide has it ("xtrabackup
// --backup --target-dir=TARGET_DIR ... xtrabackup --prepare
// --target-dir=TARGET_DIR"), in a container beside the source's server
// (its data volume and its network namespace), and uploads every file to
// bh under folder, a folder of its own. XtraBackup 8.0's newest release
// is older than the source's 8.0 server, so its version check is skipped,
// as the Cloud SQL physical test does.
func dmsXtraBackup(t *testing.T, h *Harness, src *dmsSource, bh *storage.BucketHandle, folder string) {
	t.Helper()
	name := fmt.Sprintf("cb-dms-xb-%d", time.Now().UnixNano()%1e9)
	script := "set -e; xtrabackup --backup --no-server-version-check --datadir=/var/lib/mysql --target-dir=/backup " +
		"--host=127.0.0.1 --port=3306 --user=root --password=\"$SRC_PASSWORD\"; xtrabackup --prepare --target-dir=/backup"
	if out, err := exec.Command("docker", "create", "--name", name, "--user", "0", "--volumes-from", src.name,
		"--network", "container:"+src.name, "-e", "SRC_PASSWORD="+dmsSourcePass, "--entrypoint", "bash",
		components.XtraBackup80Image, "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("docker create XtraBackup: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
	if out, err := exec.Command("docker", "start", "-a", name).CombinedOutput(); err != nil {
		t.Fatalf("XtraBackup: %v\n%s", err, tail(string(out), 2000))
	}
	dir := t.TempDir()
	if out, err := exec.Command("docker", "cp", name+":/backup/.", dir).CombinedOutput(); err != nil {
		t.Fatalf("docker cp the backup: %v: %s", err, out)
	}
	n := 0
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		w := bh.Object(folder + "/" + filepath.ToSlash(rel)).NewWriter(h.Context())
		if _, err := w.Write(data); err != nil {
			return err
		}
		n++
		return w.Close()
	})
	if err != nil || n == 0 {
		t.Fatalf("upload the backup (%d files): %v", n, err)
	}
}

// TestDataMigrationMySQLPhysical (#2257), through gcloud: a continuous
// MySQL migration from a Percona XtraBackup physical backup, as Google's
// "Migrate your databases by using a Percona XtraBackup physical file"
// documents it: the source (MySQL 8.0, GTIDs on) is backed up and the
// backup prepared, its files uploaded to a Cloud Storage folder of their
// own, and `migration-jobs create --dump-type=PHYSICAL
// --dump-path=gs://BUCKET/FOLDER` makes the job (describe answers
// dumpType PHYSICAL). A physical job without --dump-path, or with
// --dump-flags or --databases-filter, is refused; the job, made with a
// folder that holds no backup, fails verification, and `migration-jobs
// update --dump-path` points it at the backup's folder. Its verification passes, its start
// restores the backup into the Cloud SQL destination (a table only the
// backup has arrives) and replicates by GTID from the backup's position,
// so a row written after the backup and one written in the CDC phase reach
// it; promote leaves the destination standalone and writable with its own
// root password.
// covers: google.cloud.clouddms.v1.DataMigrationService/CreateConnectionProfile, google.cloud.clouddms.v1.DataMigrationService/CreateMigrationJob, google.cloud.clouddms.v1.DataMigrationService/GetMigrationJob, google.cloud.clouddms.v1.DataMigrationService/UpdateMigrationJob, google.cloud.clouddms.v1.DataMigrationService/VerifyMigrationJob, google.cloud.clouddms.v1.DataMigrationService/StartMigrationJob, google.cloud.clouddms.v1.DataMigrationService/PromoteMigrationJob
func TestDataMigrationMySQLPhysical(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	c := dmsClient(t, h)
	ctx := dmsCtx(t)
	run, try, project := dmsGcloud(t, h)
	svc := sqlAdminService(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	n := time.Now().UnixNano() % 1e6
	bh := sqlTransferBucket(t, h, "dmsphys")
	src := startDMSSource(t, true)
	src.mustExec(t, "", "CREATE DATABASE shop")
	src.mustExec(t, "shop", "CREATE TABLE orders (id int AUTO_INCREMENT PRIMARY KEY, item varchar(64) NOT NULL) ENGINE=InnoDB",
		"INSERT INTO orders (item) VALUES ('a'), ('b')",
		"CREATE TABLE from_backup (id int PRIMARY KEY) ENGINE=InnoDB", "INSERT INTO from_backup VALUES (7)")
	dmsXtraBackup(t, h, src, bh, "xb")
	// What only the backup has: the table dropped without a GTID, so
	// nothing replicates its drop; and a row written after the backup,
	// which replication from the backup's GTIDs carries.
	src.mustExec(t, "shop", "SET SESSION sql_log_bin = 0; DROP TABLE from_backup")
	src.mustExec(t, "shop", "INSERT INTO orders (item) VALUES ('after-the-backup')")
	sqlWriteObject(t, h, bh, "empty/readme.txt", "no backup here")

	srcID, dstID, jobID := fmt.Sprintf("ph-src-%d", n), fmt.Sprintf("ph-dst-%d", n), fmt.Sprintf("ph-job-%d", n)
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
	})
	run("connection-profiles", "create", "mysql", srcID, "--host", src.ip, "--port", "3306", "--username", "root", "--password", dmsSourcePass, "--no-async")
	run("connection-profiles", "create", "cloudsql", dstID, "--source-id", srcID, "--database-version", "MYSQL_8_0",
		"--tier", "db-custom-1-3840", "--root-password", "Root-pass1", "--no-async")

	folder := "gs://" + bh.BucketName() + "/xb"
	base := []string{"migration-jobs", "create", jobID + "-x", "--source", srcID, "--destination", dstID, "--type", "CONTINUOUS", "--dump-type", "PHYSICAL"}
	for what, extra := range map[string][]string{
		"no --dump-path":     nil,
		"--dump-flags":       {"--dump-flags", "add-locks="},
		"--databases-filter": {"--dump-path", folder, "--databases-filter", "shop"},
	} {
		if out, err := try(append(append([]string{}, base...), append(extra, "--no-async")...)...); err == nil || !strings.Contains(out, "INVALID_ARGUMENT") {
			t.Errorf("a physical job with %s: %v\n%s", what, err, out)
		}
	}

	// A folder that holds no backup fails verification; the job's
	// --dump-path is then changed to the backup's folder.
	run("migration-jobs", "create", jobID, "--source", srcID, "--destination", dstID, "--type", "CONTINUOUS",
		"--dump-type", "PHYSICAL", "--dump-path", "gs://"+bh.BucketName()+"/empty", "--no-async")
	vop, err := c.VerifyMigrationJob(ctx, &dmspb.VerifyMigrationJobRequest{Name: job})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vop.Wait(ctx); err == nil || !strings.Contains(err.Error(), "Physical backup") {
		t.Errorf("verifying a job whose folder holds no backup: %v", err)
	}
	run("migration-jobs", "update", jobID, "--dump-path", folder, "--no-async")
	if out := run("migration-jobs", "describe", jobID, "--format", "value(dumpType,dumpPath)"); !strings.Contains(out, "PHYSICAL") || !strings.Contains(out, folder) {
		t.Errorf("migration-jobs describe: %s", out)
	}
	dmsOpDone(t, ctx, c, "verify", run("migration-jobs", "verify", jobID, "--format", "value(name)"))
	dmsOpDone(t, ctx, c, "start", run("migration-jobs", "start", jobID, "--format", "value(name)"))
	dmsWaitFor(t, ctx, c, job, "the CDC phase", inCDC)

	shop := mysqlOpen(t, h, project+":us-central1:"+dstID, "root", "Root-pass1", "shop")
	count := func(q string) (int, error) {
		var k int
		err := shop.QueryRowContext(ctx, q).Scan(&k)
		return k, err
	}
	eventually(t, "the backup's table", func() error {
		if k, err := count("SELECT id FROM from_backup"); err != nil || k != 7 {
			return fmt.Errorf("from_backup: %d %v", k, err)
		}
		return nil
	})
	eventually(t, "the row written after the backup", func() error {
		if k, err := count("SELECT count(*) FROM orders"); err != nil || k != 3 {
			return fmt.Errorf("%d rows, %v", k, err)
		}
		return nil
	})
	src.mustExec(t, "shop", "INSERT INTO orders (item) VALUES ('in-cdc')")
	eventually(t, "the row written in the CDC phase", func() error {
		if k, err := count("SELECT count(*) FROM orders"); err != nil || k != 4 {
			return fmt.Errorf("%d rows, %v", k, err)
		}
		return nil
	})

	run("migration-jobs", "promote", jobID)
	dmsWaitFor(t, ctx, c, job, "COMPLETED", func(j *dmspb.MigrationJob) bool { return j.GetState() == dmspb.MigrationJob_COMPLETED })
	var in *sqladmin.DatabaseInstance
	eventually(t, "the destination standalone", func() error {
		var err error
		if in, err = svc.Instances.Get(project, dstID).Do(); err != nil {
			return err
		}
		if in.MasterInstanceName != "" || in.State != "RUNNABLE" {
			return fmt.Errorf("master %q, %s", in.MasterInstanceName, in.State)
		}
		return nil
	})
	eventually(t, "a write on the promoted destination", func() error {
		_, err := shop.ExecContext(ctx, "INSERT INTO orders (item) VALUES ('on-destination')")
		return err
	})
}
