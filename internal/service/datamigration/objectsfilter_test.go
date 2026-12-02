package datamigration

import (
	"context"
	"net/http"
	"strings"
	"testing"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
)

func dbFilter(dbs ...string) string {
	var cfgs []string
	for _, d := range dbs {
		cfgs = append(cfgs, `{"objectIdentifier":{"database":"`+d+`","type":"DATABASE"}}`)
	}
	return `{"objectsFilter":{"sourceObjectsConfig":{"objectsSelectionType":"SPECIFIED_OBJECTS","objectConfigs":[` + strings.Join(cfgs, ",") + `]}}}`
}

// TestPromoteAndRestartSelectedDatabases (#2257): promote's and restart's
// objectsFilter act on an AlloyDB destination's selected databases alone.
func TestPromoteAndRestartSelectedDatabases(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	f.existing["cl1"] = "POSTGRES_16"
	s := testServer(t, "", f)
	h := NewRESTHandler(s)
	mustOK(t, wait(t, s)(s.CreateConnectionProfile(ctx, pgSource("src", "pw"))))
	mustOK(t, wait(t, s)(s.CreateConnectionProfile(ctx, &dmspb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: "dst",
		ConnectionProfile: &dmspb.ConnectionProfile{ConnectionProfile: &dmspb.ConnectionProfile_Alloydb{Alloydb: &dmspb.AlloyDbConnectionProfile{ClusterId: "cl1"}}}})))
	job := parent + "/migrationJobs/j"
	mustOK(t, wait(t, s)(s.CreateMigrationJob(ctx, &dmspb.CreateMigrationJobRequest{Parent: parent, MigrationJobId: "j",
		MigrationJob: &dmspb.MigrationJob{Type: dmspb.MigrationJob_CONTINUOUS, Source: parent + "/connectionProfiles/src",
			Destination: parent + "/connectionProfiles/dst"}})))
	_, m := restCall(t, h, http.MethodPost, "/v1/"+job+":demoteDestination", `{}`)
	if done := waitJSONOp(t, s, m); done["error"] != nil {
		t.Fatalf("demoteDestination: %v", done)
	}
	mustOK(t, wait(t, s)(s.StartMigrationJob(ctx, &dmspb.StartMigrationJobRequest{Name: job})))
	eventually(t, "CDC", func() bool {
		st, ph := jobState(t, s, job)
		return st == dmspb.MigrationJob_RUNNING && ph == dmspb.MigrationJob_CDC
	})

	// A database the job does not migrate is refused by the operation,
	// and the job is left as it was.
	c, m := restCall(t, h, http.MethodPost, "/v1/"+job+":promote", dbFilter("nope"))
	if c != 200 {
		t.Fatalf("promote nope: %d %v", c, m)
	}
	if done := waitJSONOp(t, s, m); done["error"] == nil {
		t.Fatalf("promote of an unknown database: %v", done)
	}
	if st, ph := jobState(t, s, job); st != dmspb.MigrationJob_RUNNING || ph != dmspb.MigrationJob_CDC {
		t.Fatalf("after a refused promote: %v %v", st, ph)
	}

	// Promoting app: only its subscription goes, the job goes on.
	_, m = restCall(t, h, http.MethodPost, "/v1/"+job+":promote", dbFilter("app"))
	if done := waitJSONOp(t, s, m); done["error"] != nil {
		t.Fatalf("promote app: %v", done)
	}
	f.mu.Lock()
	pd, whole, setvals := append([]string(nil), f.promotedDBs["cl1"]...), f.promoted["cl1"], append([]string(nil), f.setvals...)
	f.mu.Unlock()
	if len(pd) != 1 || pd[0] != "app" || whole {
		t.Fatalf("promoted databases %v, whole %v", pd, whole)
	}
	if len(setvals) != 1 || !strings.Contains(setvals[0], "orders_id_seq") {
		t.Fatalf("app's sequences: %v", setvals)
	}
	if st, ph := jobState(t, s, job); st != dmspb.MigrationJob_RUNNING || ph != dmspb.MigrationJob_CDC {
		t.Fatalf("after promoting app: %v %v", st, ph)
	}
	_, m = restCall(t, h, http.MethodPost, "/v1/"+job+"/objects:lookup", `{"sourceObjectIdentifier":{"database":"app"}}`)
	if m["state"] != "COMPLETED" {
		t.Fatalf("app's object: %v", m)
	}
	// postgres has no object until fetchSourceObjects; once fetched it
	// runs on.
	_, m = restCall(t, h, http.MethodGet, "/v1/"+job+":fetchSourceObjects", "")
	if done := waitJSONOp(t, s, m); done["error"] != nil {
		t.Fatalf("fetchSourceObjects: %v", done)
	}
	_, m = restCall(t, h, http.MethodPost, "/v1/"+job+"/objects:lookup", `{"sourceObjectIdentifier":{"database":"postgres"}}`)
	if m["state"] != "RUNNING" {
		t.Fatalf("postgres's object: %v", m)
	}

	// app is promoted: a restart of it is refused; one of postgres drops
	// and copies postgres alone, with subscriptions of its own.
	_, m = restCall(t, h, http.MethodPost, "/v1/"+job+":restart", dbFilter("app"))
	if done := waitJSONOp(t, s, m); done["error"] == nil {
		t.Fatalf("restart of a promoted database: %v", done)
	}
	_, m = restCall(t, h, http.MethodPost, "/v1/"+job+":restart", dbFilter("postgres"))
	if done := waitJSONOp(t, s, m); done["error"] != nil {
		t.Fatalf("restart postgres: %v", done)
	}
	eventually(t, "CDC again", func() bool {
		st, ph := jobState(t, s, job)
		return st == dmspb.MigrationJob_RUNNING && ph == dmspb.MigrationJob_CDC
	})
	f.mu.Lock()
	rd, mig, resets := append([]string(nil), f.resetDBs["cl1"]...), f.migrations["cl1"], f.resets["cl1"]
	f.mu.Unlock()
	if len(rd) != 1 || rd[0] != "postgres" || !mig.Partial || len(mig.Databases) != 1 || mig.Databases[0] != "postgres" || resets != nil {
		t.Fatalf("partial restart: reset %v, migration %+v, whole resets %v", rd, mig, resets)
	}

	// Promoting the last database completes the job.
	_, m = restCall(t, h, http.MethodPost, "/v1/"+job+":promote", dbFilter("postgres"))
	if done := waitJSONOp(t, s, m); done["error"] != nil {
		t.Fatalf("promote postgres: %v", done)
	}
	if st, _ := jobState(t, s, job); st != dmspb.MigrationJob_COMPLETED {
		t.Fatalf("after promoting every database: %v", st)
	}
}

// TestObjectsFilterCloudSQL (#2257): a Cloud SQL destination's databases
// are promoted and restarted alone, its replica promoted (promoteReplica)
// only with its last database; schemas and tables are not a homogeneous
// job's objects.
func TestObjectsFilterCloudSQL(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	s := testServer(t, "", f)
	h := NewRESTHandler(s)
	mustOK(t, wait(t, s)(s.CreateConnectionProfile(ctx, pgSource("src", "pw"))))
	dst := cloudSQLDest("dst", "src", "")
	setStr(dst.ConnectionProfile.GetCloudsql().GetSettings(), "database_version_name", "POSTGRES_16")
	mustOK(t, wait(t, s)(s.CreateConnectionProfile(ctx, dst)))
	job := parent + "/migrationJobs/j"
	mustOK(t, wait(t, s)(s.CreateMigrationJob(ctx, &dmspb.CreateMigrationJobRequest{Parent: parent, MigrationJobId: "j",
		MigrationJob: &dmspb.MigrationJob{Type: dmspb.MigrationJob_CONTINUOUS, Source: parent + "/connectionProfiles/src",
			Destination: parent + "/connectionProfiles/dst"}})))
	mustOK(t, wait(t, s)(s.StartMigrationJob(ctx, &dmspb.StartMigrationJobRequest{Name: job, SkipValidation: true})))
	eventually(t, "CDC", func() bool { _, ph := jobState(t, s, job); return ph == dmspb.MigrationJob_CDC })
	table := `{"objectsFilter":{"sourceObjectsConfig":{"objectsSelectionType":"SPECIFIED_OBJECTS","objectConfigs":[{"objectIdentifier":{"database":"app","schema":"public","table":"t","type":"TABLE"}}]}}}`
	if c, m := restCall(t, h, http.MethodPost, "/v1/"+job+":promote", table); c != 501 {
		t.Fatalf("a table filter: %d %v", c, m)
	}
	if c, m := restCall(t, h, http.MethodPost, "/v1/"+job+":promote", `{"objectsFilter":{"sourceObjectsConfig":{"objectsSelectionType":"SPECIFIED_OBJECTS"}}}`); c != 400 {
		t.Fatalf("an empty SPECIFIED_OBJECTS filter: %d %v", c, m)
	}

	// Promoting app: its subscription alone, the replica stays one.
	_, m := restCall(t, h, http.MethodPost, "/v1/"+job+":promote", dbFilter("app"))
	if done := waitJSONOp(t, s, m); done["error"] != nil {
		t.Fatalf("promote app: %v", done)
	}
	f.mu.Lock()
	pd, whole := append([]string(nil), f.promotedDBs["dst"]...), f.promoted["dst"]
	f.mu.Unlock()
	if len(pd) != 1 || pd[0] != "app" || whole {
		t.Fatalf("promoted databases %v, whole %v", pd, whole)
	}
	if st, ph := jobState(t, s, job); st != dmspb.MigrationJob_RUNNING || ph != dmspb.MigrationJob_CDC {
		t.Fatalf("after promoting app: %v %v", st, ph)
	}

	// Restarting postgres: dropped and copied again alone, through the
	// replica's server (Partial), the replica not created again. Its
	// verification does not take the promoted app's tables for a
	// conflict.
	f.mu.Lock()
	f.pgTables = map[string]string{"app": "3"}
	f.mu.Unlock()
	_, m = restCall(t, h, http.MethodPost, "/v1/"+job+":restart", dbFilter("postgres"))
	if done := waitJSONOp(t, s, m); done["error"] != nil {
		t.Fatalf("restart postgres: %v", done)
	}
	eventually(t, "CDC again", func() bool {
		st, ph := jobState(t, s, job)
		return st == dmspb.MigrationJob_RUNNING && ph == dmspb.MigrationJob_CDC
	})
	f.mu.Lock()
	rd, mig, deleted := append([]string(nil), f.resetDBs["dst"]...), f.migrations["dst"], f.deleted["dst"]
	f.mu.Unlock()
	if len(rd) != 1 || rd[0] != "postgres" || !mig.Partial || len(mig.Databases) != 1 || mig.Databases[0] != "postgres" || deleted {
		t.Fatalf("partial restart: reset %v, migration %+v, replica deleted %v", rd, mig, deleted)
	}

	// An ALL_OBJECTS filter is the whole job: the rest is promoted and the
	// replica with it.
	_, m = restCall(t, h, http.MethodPost, "/v1/"+job+":promote", `{"objectsFilter":{"sourceObjectsConfig":{"objectsSelectionType":"ALL_OBJECTS"}}}`)
	if done := waitJSONOp(t, s, m); done["error"] != nil {
		t.Fatalf("promote ALL_OBJECTS: %v", done)
	}
	f.mu.Lock()
	whole = f.promoted["dst"]
	f.mu.Unlock()
	if st, _ := jobState(t, s, job); st != dmspb.MigrationJob_COMPLETED || !whole {
		t.Fatalf("after an ALL_OBJECTS promote: %v, replica promoted %v", st, whole)
	}
}

// TestObjectsFilterLastDatabasePromotesReplica (#2257): promoting a
// Cloud SQL job's last databases by filter promotes its replica.
func TestObjectsFilterLastDatabasePromotesReplica(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	s := testServer(t, "", f)
	h := NewRESTHandler(s)
	mustOK(t, wait(t, s)(s.CreateConnectionProfile(ctx, pgSource("src", "pw"))))
	dst := cloudSQLDest("dst", "src", "")
	setStr(dst.ConnectionProfile.GetCloudsql().GetSettings(), "database_version_name", "POSTGRES_16")
	mustOK(t, wait(t, s)(s.CreateConnectionProfile(ctx, dst)))
	job := parent + "/migrationJobs/j"
	mustOK(t, wait(t, s)(s.CreateMigrationJob(ctx, &dmspb.CreateMigrationJobRequest{Parent: parent, MigrationJobId: "j",
		MigrationJob: &dmspb.MigrationJob{Type: dmspb.MigrationJob_CONTINUOUS, Source: parent + "/connectionProfiles/src",
			Destination: parent + "/connectionProfiles/dst"}})))
	mustOK(t, wait(t, s)(s.StartMigrationJob(ctx, &dmspb.StartMigrationJobRequest{Name: job, SkipValidation: true})))
	eventually(t, "CDC", func() bool { _, ph := jobState(t, s, job); return ph == dmspb.MigrationJob_CDC })
	_, m := restCall(t, h, http.MethodPost, "/v1/"+job+":promote", dbFilter("app", "postgres"))
	if done := waitJSONOp(t, s, m); done["error"] != nil {
		t.Fatalf("promote app and postgres: %v", done)
	}
	f.mu.Lock()
	whole := f.promoted["dst"]
	f.mu.Unlock()
	if st, _ := jobState(t, s, job); st != dmspb.MigrationJob_COMPLETED || !whole {
		t.Fatalf("after promoting every database: %v, replica promoted %v", st, whole)
	}
}

// TestGcloudAlloyDBProfileBody (#2257): gcloud's `connection-profiles
// create alloydb` body, with its primary's instanceNetworkConfig and a
// customer-managed key, is a ConnectionProfile.
func TestGcloudAlloyDBProfileBody(t *testing.T) {
	f := newFake()
	s := testServer(t, "", f)
	h := NewRESTHandler(s)
	body := `{"alloydb": {"clusterId": "c1", "settings": {"encryptionConfig": {"kmsKeyName": "projects/p/locations/us-central1/keyRings/r/cryptoKeys/k"},
		"initialUser": {"password": "Adb-pass1", "user": "postgres"}, "primaryInstanceSettings": {"id": "primary",
		"instanceNetworkConfig": {"enableOutboundPublicIp": false, "enablePublicIp": true, "authorizedExternalNetworks": [{"cidrRange": "10.0.0.0/8"}]},
		"machineConfig": {"cpuCount": 2}}, "vpcNetwork": "projects/p1/global/networks/default"}}, "state": "CREATING"}`
	c, m := restCall(t, h, http.MethodPost, "/v1/"+parent+"/connectionProfiles?connectionProfileId=c1", body)
	if c != 200 {
		t.Fatalf("gcloud's alloydb profile: %d %v", c, m)
	}
	if done := waitJSONOp(t, s, m); done["error"] != nil {
		t.Fatalf("create: %v", done)
	}
	p, err := s.GetConnectionProfile(context.Background(), &dmspb.GetConnectionProfileRequest{Name: parent + "/connectionProfiles/c1"})
	if err != nil {
		t.Fatal(err)
	}
	nc, ok := PrimaryNetworkOf(p.GetAlloydb().GetSettings())
	if !ok || !nc.PublicIP || nc.OutboundPublicIP || len(nc.Authorized) != 1 || nc.Authorized[0] != "10.0.0.0/8" {
		t.Fatalf("the primary's network: %+v %v", nc, ok)
	}
	if k := p.GetAlloydb().GetSettings().GetEncryptionConfig().GetKmsKeyName(); !strings.HasSuffix(k, "/cryptoKeys/k") {
		t.Fatalf("the profile's key: %q", k)
	}
}
