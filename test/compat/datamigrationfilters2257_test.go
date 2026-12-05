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

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	kmspb "cloud.google.com/go/kms/apiv1/kmspb"
)

// dmsKey is a new ENCRYPT_DECRYPT CryptoKey of this instance's Cloud KMS
// in location.
func dmsKey(t *testing.T, h *Harness, location, prefix string) string {
	t.Helper()
	kc := kmsClients(t, h)["grpc"]
	ctx := h.Context()
	ring, err := kc.CreateKeyRing(ctx, &kmspb.CreateKeyRingRequest{Parent: "projects/" + h.Project() + "/locations/" + location,
		KeyRingId: fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano()%1e9)})
	if err != nil {
		t.Fatal(err)
	}
	ck, err := kc.CreateCryptoKey(ctx, &kmspb.CreateCryptoKeyRequest{Parent: ring.GetName(), CryptoKeyId: "dms",
		CryptoKey: &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT}})
	if err != nil {
		t.Fatal(err)
	}
	return ck.GetName()
}

// TestDataMigrationPostgresAlloyDBSelectedDatabasesCMEK (#2257), through
// gcloud and the official Go clients: a new AlloyDB destination created
// with a customer-managed key (`connection-profiles create alloydb
// --kms-key`) carries it on its cluster; a continuous migration of two
// the source's databases shop and crm (--databases-filter); `migration-jobs promote --databases-filter crm`
// promotes crm alone (its object COMPLETED, its slot on the source gone,
// a row written to the source's crm after it no longer arrives, and the
// destination's crm takes a row of its own), while shop goes on
// replicating and the job stays RUNNING in CDC; `migration-jobs restart
// --databases-filter shop` empties shop in the destination and copies it
// again, after which it replicates again; promoting shop then completes
// the job and leaves no slot on the source.
// covers: google.cloud.clouddms.v1.DataMigrationService/CreateConnectionProfile, google.cloud.clouddms.v1.DataMigrationService/CreateMigrationJob, google.cloud.clouddms.v1.DataMigrationService/StartMigrationJob, google.cloud.clouddms.v1.DataMigrationService/PromoteMigrationJob, google.cloud.clouddms.v1.DataMigrationService/RestartMigrationJob, google.cloud.clouddms.v1.DataMigrationService/GetMigrationJob, google.cloud.clouddms.v1.DataMigrationService/DeleteMigrationJob
func TestDataMigrationPostgresAlloyDBSelectedDatabasesCMEK(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvAlloyDB) == "" {
		t.Skip("needs --services alloydb,kms")
	}
	// The sql shard's Cloud KMS, which it exports as CMEK_KMS only (main
	// run 46636109120 found this test ran in no shard on KMS alone).
	shardEndpoint(h, envCMEKKMS, EnvKMS)
	c := dmsClient(t, h)
	adb := alloyDBClients(t, h)["grpc"]
	ctx := dmsCtx(t)
	run, _, project := dmsGcloud(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	n := time.Now().UnixNano() % 1e6
	key := dmsKey(t, h, "us-central1", "dms-adb")
	src := startDMSSource(t, false)
	dmsPostgresSeed(t, src)
	src.mustExec(t, "", "CREATE DATABASE crm")
	src.mustExec(t, "crm", "CREATE TABLE contacts (id serial PRIMARY KEY, name text NOT NULL)",
		"INSERT INTO contacts (name) SELECT 'contact-' || g FROM generate_series(1, 10) g")

	srcID, dstID, jobID := fmt.Sprintf("sel-src-%d", n), fmt.Sprintf("sel-dst-%d", n), fmt.Sprintf("sel-job-%d", n)
	cluster := dstID // gcloud's alloydb profile names its cluster after the profile
	job := parent + "/migrationJobs/" + jobID
	t.Cleanup(func() {
		ctx := context.Background()
		if op, err := c.DeleteMigrationJob(ctx, &dmspb.DeleteMigrationJobRequest{Name: job}); err == nil {
			_ = op.Wait(ctx)
		}
		for _, p := range []string{dstID, srcID} {
			if op, err := c.DeleteConnectionProfile(ctx, &dmspb.DeleteConnectionProfileRequest{Name: parent + "/connectionProfiles/" + p}); err == nil {
				_ = op.Wait(ctx)
			}
		}
		if op, err := adb.DeleteCluster(ctx, &alloydbpb.DeleteClusterRequest{Name: parent + "/clusters/" + cluster, Force: true}); err == nil {
			_ = op.Wait(ctx)
		}
	})
	run("connection-profiles", "create", "postgresql", srcID, "--host", src.ip, "--port", "5432", "--username", "postgres", "--password", dmsSourcePass, "--no-async")
	alloyDBPeered(t, h, project)
	run("connection-profiles", "create", "alloydb", dstID, "--password", "Adb-pass1", "--primary-id", "primary", "--cpu-count", "2",
		"--network", "projects/"+project+"/global/networks/default", "--kms-key", key, "--no-async")
	p, err := c.GetConnectionProfile(ctx, &dmspb.GetConnectionProfileRequest{Name: parent + "/connectionProfiles/" + dstID})
	if err != nil {
		t.Fatal(err)
	}
	cluster = p.GetAlloydb().GetClusterId()
	if p.GetAlloydb().GetSettings().GetEncryptionConfig().GetKmsKeyName() != key {
		t.Errorf("the destination profile's key: %v", p.GetAlloydb().GetSettings().GetEncryptionConfig())
	}
	cl, err := adb.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: parent + "/clusters/" + cluster})
	if err != nil {
		t.Fatalf("the destination's AlloyDB cluster: %v", err)
	}
	if cl.GetEncryptionConfig().GetKmsKeyName() != key || cl.GetEncryptionInfo().GetEncryptionType() != alloydbpb.EncryptionInfo_CUSTOMER_MANAGED_ENCRYPTION {
		t.Errorf("the cluster's encryption: %v %v", cl.GetEncryptionConfig(), cl.GetEncryptionInfo())
	}

	run("migration-jobs", "create", jobID, "--source", srcID, "--destination", dstID, "--type", "CONTINUOUS", "--use-postgres-native",
		"--databases-filter", "shop,crm", "--no-async")
	dmsOpDone(t, ctx, c, "start", run("migration-jobs", "start", jobID, "--skip-validation", "--format", "value(name)"))
	dmsWaitFor(t, ctx, c, job, "the CDC phase", inCDC)
	primary := parent + "/clusters/" + cluster + "/instances/primary"
	sqlq := func(db, q string) (string, error) {
		res, err := adb.ExecuteSql(ctx, &alloydbpb.ExecuteSqlRequest{Instance: primary, Database: db, User: "postgres",
			UserCredential: &alloydbpb.ExecuteSqlRequest_Password{Password: "Adb-pass1"}, SqlStatement: q})
		if err != nil {
			return "", err
		}
		if len(res.GetSqlResults()) != 1 || len(res.GetSqlResults()[0].GetRows()) != 1 {
			return "", fmt.Errorf("unexpected answer %v", res)
		}
		return res.GetSqlResults()[0].GetRows()[0].GetValues()[0].GetValue(), nil
	}
	waitCount := func(what, db, table, want string) {
		t.Helper()
		eventually(t, what, func() error {
			if k, err := sqlq(db, "SELECT count(*) FROM "+table); err != nil || k != want {
				return fmt.Errorf("%s rows, %v", k, err)
			}
			return nil
		})
	}
	waitCount("shop's full dump", "shop", "orders", "50")
	waitCount("crm's full dump", "crm", "contacts", "10")
	slots := func() string {
		k, err := src.exec("postgres", "SELECT count(*) FROM pg_replication_slots")
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	if k := slots(); k != "2" {
		t.Fatalf("the source's replication slots while both databases replicate: %s", k)
	}

	// Promote crm alone.
	dmsOpDone(t, ctx, c, "promote crm", run("migration-jobs", "promote", jobID, "--databases-filter", "crm", "--format", "value(name)"))
	if j := dmsJobState(t, ctx, c, job); !inCDC(j) {
		t.Fatalf("the job after promoting crm: %v %v", j.GetState(), j.GetPhase())
	}
	if out := run("objects", "lookup", "--migration-job", jobID, "--database", "crm", "--format", "value(state)"); !strings.Contains(out, "COMPLETED") {
		t.Errorf("crm's object after its promotion: %s", out)
	}
	if k := slots(); k != "1" {
		t.Errorf("the source's replication slots after promoting crm: %s", k)
	}
	src.mustExec(t, "crm", "INSERT INTO contacts (name) VALUES ('source-after-promote')")
	src.mustExec(t, "shop", "INSERT INTO orders (item) VALUES ('after-crm-promote')")
	waitCount("shop's CDC row after crm's promotion", "shop", "orders", "51")
	if k, err := sqlq("crm", "SELECT count(*) FROM contacts"); err != nil || k != "10" {
		t.Errorf("the promoted crm took a source row: %s %v", k, err)
	}
	// crm is the destination's own: its sequence was carried.
	if _, err := sqlq("crm", "INSERT INTO contacts (name) VALUES ('destination-own') RETURNING id"); err != nil {
		t.Errorf("a row of the promoted crm's own: %v", err)
	}

	// Restart shop alone: emptied and copied again, then it replicates.
	src.mustExec(t, "shop", "INSERT INTO orders (item) VALUES ('before-restart')")
	dmsOpDone(t, ctx, c, "restart shop", run("migration-jobs", "restart", jobID, "--databases-filter", "shop", "--skip-validation", "--format", "value(name)"))
	dmsWaitFor(t, ctx, c, job, "the CDC phase after restarting shop", inCDC)
	waitCount("shop copied again", "shop", "orders", "52")
	src.mustExec(t, "shop", "INSERT INTO orders (item) VALUES ('after-restart')")
	waitCount("shop's CDC row after its restart", "shop", "orders", "53")
	if k, err := sqlq("crm", "SELECT count(*) FROM contacts"); err != nil || k != "11" {
		t.Errorf("crm after shop's restart: %s %v", k, err)
	}

	// Promoting shop completes the job.
	dmsOpDone(t, ctx, c, "promote shop", run("migration-jobs", "promote", jobID, "--databases-filter", "shop", "--format", "value(name)"))
	if j := dmsJobState(t, ctx, c, job); j.GetState() != dmspb.MigrationJob_COMPLETED {
		t.Errorf("the job after promoting every database: %v %v", j.GetState(), j.GetPhase())
	}
	if k := slots(); k != "0" {
		t.Errorf("the source's replication slots after promoting both: %s", k)
	}
}

// TestDataMigrationCloudSQLDestinationCMEK (#2257), through the official
// Go clients and gcloud: a Cloud SQL destination profile with
// cmekKeyName creates its replica with that key
// (diskEncryptionConfiguration, which Cloud SQL checks with Cloud KMS);
// one whose key is in another region is refused by Cloud SQL and the
// profile's creation fails; a job is created into the destination.
// covers: google.cloud.clouddms.v1.DataMigrationService/CreateConnectionProfile, google.cloud.clouddms.v1.DataMigrationService/GetConnectionProfile, google.cloud.clouddms.v1.DataMigrationService/CreateMigrationJob, google.cloud.clouddms.v1.DataMigrationService/DeleteMigrationJob, google.cloud.clouddms.v1.DataMigrationService/DeleteConnectionProfile
func TestDataMigrationCloudSQLDestinationCMEK(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql,kms")
	}
	// The sql shard's Cloud KMS, exported as CMEK_KMS only (main run
	// 46636109120 found this test ran in no shard on KMS alone).
	shardEndpoint(h, envCMEKKMS, EnvKMS)
	c := dmsClient(t, h)
	sqlsvc := sqlAdminService(t, h)
	ctx := dmsCtx(t)
	project := h.Project()
	parent := "projects/" + project + "/locations/us-central1"
	n := time.Now().UnixNano() % 1e6
	key := dmsKey(t, h, "us-central1", "dms-sql")
	elsewhere := dmsKey(t, h, "europe-west1", "dms-sqlx")
	src := startDMSSource(t, false)
	srcID, dstID, badID, jobID := fmt.Sprintf("ck-src-%d", n), fmt.Sprintf("ck-dst-%d", n), fmt.Sprintf("ck-bad-%d", n), fmt.Sprintf("ck-job-%d", n)
	job := parent + "/migrationJobs/" + jobID
	t.Cleanup(func() {
		ctx := context.Background()
		if op, err := c.DeleteMigrationJob(ctx, &dmspb.DeleteMigrationJobRequest{Name: job, Force: true}); err == nil {
			_ = op.Wait(ctx)
		}
		for _, p := range []string{dstID, badID, srcID} {
			if op, err := c.DeleteConnectionProfile(ctx, &dmspb.DeleteConnectionProfileRequest{Name: parent + "/connectionProfiles/" + p, Force: true}); err == nil {
				_ = op.Wait(ctx)
			}
		}
	})
	dmsCreateProfile(t, ctx, c, parent, srcID, dmsSourceProfile(src))
	dest := func(id, k string) *dmspb.ConnectionProfile {
		return &dmspb.ConnectionProfile{ConnectionProfile: &dmspb.ConnectionProfile_Cloudsql{Cloudsql: &dmspb.CloudSqlConnectionProfile{
			Settings: &dmspb.CloudSqlSettings{SourceId: parent + "/connectionProfiles/" + srcID, Tier: "db-custom-1-3840", RootPassword: "Root-pass1",
				DatabaseVersion: dmspb.CloudSqlSettings_POSTGRES_15, CmekKeyName: k}}}}
	}
	op, err := c.CreateConnectionProfile(ctx, &dmspb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: badID, ConnectionProfile: dest(badID, elsewhere)})
	if err == nil {
		_, err = op.Wait(ctx)
	}
	if err == nil || !strings.Contains(err.Error(), "region") {
		t.Errorf("a destination whose key is in another region: %v", err)
	}
	dmsCreateProfile(t, ctx, c, parent, dstID, dest(dstID, key))
	in, err := sqlsvc.Instances.Get(project, dstID).Do()
	if err != nil {
		t.Fatalf("the destination instance: %v", err)
	}
	if in.DiskEncryptionConfiguration == nil || in.DiskEncryptionConfiguration.KmsKeyName != key ||
		in.DiskEncryptionStatus == nil || !strings.HasPrefix(in.DiskEncryptionStatus.KmsKeyVersionName, key+"/cryptoKeyVersions/") {
		t.Errorf("the destination instance's encryption: %+v %+v", in.DiskEncryptionConfiguration, in.DiskEncryptionStatus)
	}
	if in.MasterInstanceName == "" {
		t.Errorf("the destination is not a replica: %+v", in)
	}

	jop, err := c.CreateMigrationJob(ctx, &dmspb.CreateMigrationJobRequest{Parent: parent, MigrationJobId: jobID, MigrationJob: &dmspb.MigrationJob{
		Type: dmspb.MigrationJob_CONTINUOUS, Source: parent + "/connectionProfiles/" + srcID, Destination: parent + "/connectionProfiles/" + dstID}})
	if err != nil {
		t.Fatal(err)
	}
	if j, err := jop.Wait(ctx); err != nil || j.GetState() != dmspb.MigrationJob_NOT_STARTED {
		t.Fatalf("create the job into the CMEK destination: %v %v", j, err)
	}
}

// TestDataMigrationPostgresCloudSQLSelectedDatabases (#2257), through
// gcloud and the official Go clients: a continuous migration of a
// PostgreSQL source's shop and crm (--databases-filter) into a new Cloud
// SQL for PostgreSQL destination; `migration-jobs promote
// --databases-filter crm` promotes crm alone: its object is COMPLETED,
// its slot on the source goes, a row then written to the source's crm
// does not arrive, while shop goes on replicating, the job stays RUNNING
// in CDC and the destination is still a replica (Cloud SQL's
// masterInstanceName); `migration-jobs restart --databases-filter shop`
// empties shop in the destination and copies it again, through the
// replica's server, after which it replicates again and crm is left as it
// was; promoting shop completes the job, leaves no slot on the source,
// and the instance is standalone (promoteReplica) and takes writes.
// covers: google.cloud.clouddms.v1.DataMigrationService/CreateConnectionProfile, google.cloud.clouddms.v1.DataMigrationService/CreateMigrationJob, google.cloud.clouddms.v1.DataMigrationService/StartMigrationJob, google.cloud.clouddms.v1.DataMigrationService/PromoteMigrationJob, google.cloud.clouddms.v1.DataMigrationService/RestartMigrationJob, google.cloud.clouddms.v1.DataMigrationService/GetMigrationJob, google.cloud.clouddms.v1.DataMigrationService/DeleteMigrationJob
func TestDataMigrationPostgresCloudSQLSelectedDatabases(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	c := dmsClient(t, h)
	sqlsvc := sqlAdminService(t, h)
	ctx := dmsCtx(t)
	run, _, project := dmsGcloud(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	n := time.Now().UnixNano() % 1e6
	src := startDMSSource(t, false)
	dmsPostgresSeed(t, src)
	src.mustExec(t, "", "CREATE DATABASE crm")
	src.mustExec(t, "crm", "CREATE TABLE contacts (id serial PRIMARY KEY, name text NOT NULL)",
		"INSERT INTO contacts (name) SELECT 'contact-' || g FROM generate_series(1, 10) g")

	srcID, dstID, jobID := fmt.Sprintf("csel-src-%d", n), fmt.Sprintf("csel-dst-%d", n), fmt.Sprintf("csel-job-%d", n)
	job := parent + "/migrationJobs/" + jobID
	t.Cleanup(func() {
		ctx := context.Background()
		if op, err := c.DeleteMigrationJob(ctx, &dmspb.DeleteMigrationJobRequest{Name: job, Force: true}); err == nil {
			_ = op.Wait(ctx)
		}
		for _, p := range []string{dstID, srcID} {
			if op, err := c.DeleteConnectionProfile(ctx, &dmspb.DeleteConnectionProfileRequest{Name: parent + "/connectionProfiles/" + p, Force: true}); err == nil {
				_ = op.Wait(ctx)
			}
		}
		_, _ = sqlsvc.Instances.Delete(project, dstID).Do()
	})
	run("connection-profiles", "create", "postgresql", srcID, "--host", src.ip, "--port", "5432", "--username", "postgres", "--password", dmsSourcePass, "--no-async")
	dmsCreateProfile(t, ctx, c, parent, dstID, &dmspb.ConnectionProfile{ConnectionProfile: &dmspb.ConnectionProfile_Cloudsql{
		Cloudsql: &dmspb.CloudSqlConnectionProfile{Settings: &dmspb.CloudSqlSettings{SourceId: parent + "/connectionProfiles/" + srcID,
			DatabaseVersion: dmspb.CloudSqlSettings_POSTGRES_15, Tier: "db-custom-1-3840", RootPassword: pgRootPassword}}}})
	run("migration-jobs", "create", jobID, "--source", srcID, "--destination", dstID, "--type", "CONTINUOUS", "--use-postgres-native",
		"--databases-filter", "shop,crm", "--no-async")
	dmsOpDone(t, ctx, c, "start", run("migration-jobs", "start", jobID, "--skip-validation", "--format", "value(name)"))
	dmsWaitFor(t, ctx, c, job, "the CDC phase", inCDC)

	conn := project + ":us-central1:" + dstID
	shop := sqlEngine{}.open(t, h, conn, "postgres", pgRootPassword, "shop")
	crm := sqlEngine{}.open(t, h, conn, "postgres", pgRootPassword, "crm")
	count := func(db *sql.DB, table string) (string, error) {
		var k string
		err := db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&k)
		return k, err
	}
	waitCount := func(what string, db *sql.DB, table, want string) {
		t.Helper()
		eventually(t, what, func() error {
			if k, err := count(db, table); err != nil || k != want {
				return fmt.Errorf("%s rows, %v", k, err)
			}
			return nil
		})
	}
	waitCount("shop's full dump", shop, "orders", "50")
	waitCount("crm's full dump", crm, "contacts", "10")
	slots := func() string {
		k, err := src.exec("postgres", "SELECT count(*) FROM pg_replication_slots")
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	if k := slots(); k != "2" {
		t.Fatalf("the source's replication slots while both databases replicate: %s", k)
	}
	replica := func() string {
		in, err := sqlsvc.Instances.Get(project, dstID).Do()
		if err != nil {
			t.Fatalf("the destination instance: %v", err)
		}
		return in.MasterInstanceName
	}

	// Promote crm alone: the instance stays a replica, shop replicates.
	dmsOpDone(t, ctx, c, "promote crm", run("migration-jobs", "promote", jobID, "--databases-filter", "crm", "--format", "value(name)"))
	if j := dmsJobState(t, ctx, c, job); !inCDC(j) {
		t.Fatalf("the job after promoting crm: %v %v", j.GetState(), j.GetPhase())
	}
	if out := run("objects", "lookup", "--migration-job", jobID, "--database", "crm", "--format", "value(state)"); !strings.Contains(out, "COMPLETED") {
		t.Errorf("crm's object after its promotion: %s", out)
	}
	if k := slots(); k != "1" {
		t.Errorf("the source's replication slots after promoting crm: %s", k)
	}
	if m := replica(); m == "" {
		t.Errorf("the destination is no longer a replica after promoting crm alone")
	}
	src.mustExec(t, "crm", "INSERT INTO contacts (name) VALUES ('source-after-promote')")
	src.mustExec(t, "shop", "INSERT INTO orders (item) VALUES ('after-crm-promote')")
	waitCount("shop's CDC row after crm's promotion", shop, "orders", "51")
	if k, err := count(crm, "contacts"); err != nil || k != "10" {
		t.Errorf("the promoted crm took a source row: %s %v", k, err)
	}

	// Restart shop alone: emptied and copied again, then it replicates.
	src.mustExec(t, "shop", "INSERT INTO orders (item) VALUES ('before-restart')")
	dmsOpDone(t, ctx, c, "restart shop", run("migration-jobs", "restart", jobID, "--databases-filter", "shop", "--skip-validation", "--format", "value(name)"))
	dmsWaitFor(t, ctx, c, job, "the CDC phase after restarting shop", inCDC)
	shop.Close()
	shop = sqlEngine{}.open(t, h, conn, "postgres", pgRootPassword, "shop")
	waitCount("shop copied again", shop, "orders", "52")
	src.mustExec(t, "shop", "INSERT INTO orders (item) VALUES ('after-restart')")
	waitCount("shop's CDC row after its restart", shop, "orders", "53")
	if k, err := count(crm, "contacts"); err != nil || k != "10" {
		t.Errorf("crm after shop's restart: %s %v", k, err)
	}
	if k := slots(); k != "1" {
		t.Errorf("the source's replication slots after restarting shop: %s", k)
	}

	// Promoting shop completes the job: the instance is standalone.
	dmsOpDone(t, ctx, c, "promote shop", run("migration-jobs", "promote", jobID, "--databases-filter", "shop", "--format", "value(name)"))
	if j := dmsJobState(t, ctx, c, job); j.GetState() != dmspb.MigrationJob_COMPLETED {
		t.Errorf("the job after promoting every database: %v %v", j.GetState(), j.GetPhase())
	}
	if k := slots(); k != "0" {
		t.Errorf("the source's replication slots after promoting both: %s", k)
	}
	eventually(t, "the destination standalone", func() error {
		if m := replica(); m != "" {
			return fmt.Errorf("still a replica of %s", m)
		}
		return nil
	})
	// The sequences came with the data: rows of the destination's own.
	var id int
	if err := shop.QueryRowContext(ctx, "INSERT INTO orders (item) VALUES ('on-destination') RETURNING id").Scan(&id); err != nil || id != 54 {
		t.Errorf("a write on the promoted shop: id %d, %v", id, err)
	}
	if err := crm.QueryRowContext(ctx, "INSERT INTO contacts (name) VALUES ('destination-own') RETURNING id").Scan(&id); err != nil || id != 11 {
		t.Errorf("a write on the promoted crm: id %d, %v", id, err)
	}
}
