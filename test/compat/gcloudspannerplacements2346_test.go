//go:build compat

package compat

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
)

// TestGcloudSpannerPlacements2346 (#2346, round 2), in the emulators
// shard: geo-partitioning through gcloud, configured by `cloudburrow
// gcloud-setup` alone, over Spanner's REST API, on an Enterprise Plus
// instance the official client made:
//   - `gcloud spanner instance-partitions create` refuses a regional
//     configuration ("Your additional instance partition must be a
//     multi-region configuration") and creates one in eur3;
//   - `gcloud spanner databases ddl update` runs CREATE PLACEMENT with a
//     read_lease_regions, which `ddl describe` lists, and refuses ALTER
//     PLACEMENT;
//   - `gcloud spanner databases execute-sql` (a read-write transaction for
//     DML) refuses an UPDATE whose WHERE names the placement key ("The
//     read-write transaction mode lets you reference only the primary keys
//     of a placement table in the WHERE clause") and runs one by key;
//   - `gcloud spanner instance-partitions delete` is refused while the
//     placement uses the partition.
//
// covers: google.spanner.admin.instance.v1.InstanceAdmin/CreateInstancePartition, google.spanner.admin.database.v1.DatabaseAdmin/UpdateDatabaseDdl, google.spanner.v1.Spanner/ExecuteSql
func TestGcloudSpannerPlacements2346(t *testing.T) {
	f := newSpannerAdmin(t, "gc-place2346", "gcplace2346") // skips without CLOUDBURROW_TEST_SPANNER
	New(t).Endpoint(EnvSpannerREST)
	spannerEnterprisePlus(t, f.ctx, f.inst, f.instance)
	gc := gcloudAdminSession(t, f.project, "spanner")
	gcloud := gcloudBinary(t)
	gdir := t.TempDir()
	name := gcloudSetup(t, os.Getenv(EnvCLI), gdir)
	gcFails := func(args ...string) (string, bool) {
		cmd := exec.Command(gcloud, append(args, "--project", f.project, "--quiet")...)
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name)
		b, err := cmd.CombinedOutput()
		return string(b), err != nil
	}
	inst := strings.TrimPrefix(f.instance, "projects/"+f.project+"/instances/")
	db := f.database[strings.LastIndex(f.database, "/")+1:]

	if out, failed := gcFails("spanner", "instance-partitions", "create", "regional-part", "--instance="+inst,
		"--config=regional-us-central1", "--nodes=1", "--description=Regional"); !failed || !strings.Contains(out, "multi-region") {
		t.Errorf("instance-partitions create in a regional configuration = failed %v:\n%s", failed, out)
	}
	gc("spanner", "instance-partitions", "create", "eur3-part", "--instance="+inst, "--config=eur3", "--nodes=1", "--description=Europe")
	if _, err := f.inst.GetInstancePartition(f.ctx, &instancepb.GetInstancePartitionRequest{Name: f.instance + "/instancePartitions/eur3-part"}); err != nil {
		t.Fatalf("the partition gcloud made: %v", err)
	}

	gc("spanner", "databases", "ddl", "update", db, "--instance="+inst,
		`--ddl=CREATE PLACEMENT europeplacement OPTIONS (instance_partition="eur3-part", read_lease_regions="europe-west4")`)
	gc("spanner", "databases", "ddl", "update", db, "--instance="+inst,
		"--ddl=CREATE TABLE Singers (SingerId INT64 NOT NULL, SingerName STRING(1024), Location STRING(MAX) NOT NULL PLACEMENT KEY) PRIMARY KEY (SingerId)")
	if desc := gc("spanner", "databases", "ddl", "describe", db, "--instance="+inst); !strings.Contains(desc, "read_lease_regions = 'europe-west4'") {
		t.Errorf("ddl describe lacks the read_lease_regions:\n%s", desc)
	}
	if out, failed := gcFails("spanner", "databases", "ddl", "update", db, "--instance="+inst,
		`--ddl=ALTER PLACEMENT europeplacement SET OPTIONS (default_leader="europe-west1")`); !failed || !strings.Contains(out, "alter a placement") {
		t.Errorf("ALTER PLACEMENT through gcloud = failed %v:\n%s", failed, out)
	}

	gc("spanner", "databases", "execute-sql", db, "--instance="+inst,
		"--sql=INSERT INTO Singers (SingerId, SingerName, Location) VALUES (1, 'Marc Richards', 'europeplacement')")
	if out, failed := gcFails("spanner", "databases", "execute-sql", db, "--instance="+inst,
		"--sql=UPDATE Singers SET SingerName = 'x' WHERE Location = 'europeplacement'"); !failed || !strings.Contains(out, "primary key") {
		t.Errorf("an UPDATE whose WHERE names Location = failed %v:\n%s", failed, out)
	}
	gc("spanner", "databases", "execute-sql", db, "--instance="+inst, "--sql=UPDATE Singers SET SingerName = 'by key' WHERE SingerId = 1")
	if out := gc("spanner", "databases", "execute-sql", db, "--instance="+inst, "--sql=SELECT SingerName FROM Singers WHERE Location = 'europeplacement'"); !strings.Contains(out, "by key") {
		t.Errorf("a read-only query by Location reads %q; want the row updated by key", out)
	}

	if out, failed := gcFails("spanner", "instance-partitions", "delete", "eur3-part", "--instance="+inst); !failed || !strings.Contains(out, "in use") {
		t.Errorf("instance-partitions delete of a partition in use = failed %v:\n%s", failed, out)
	}
	got, err := f.db.GetDatabaseDdl(f.ctx, &databasepb.GetDatabaseDdlRequest{Database: f.database})
	if err != nil || !strings.Contains(strings.Join(got.GetStatements(), "\n"), "CREATE PLACEMENT europeplacement") {
		t.Errorf("the official client's GetDatabaseDdl = %v, %v", got.GetStatements(), err)
	}
}

// TestTerraformSpannerPlacements2346 (#2346, round 2), in the emulators
// shard: through `cloudburrow terraform` with the official hashicorp/google
// provider over Spanner's REST API, a google_spanner_instance_partition in
// a regional configuration is refused ("Your additional instance partition
// must be a multi-region configuration"); one in nam3 applies, with a
// google_spanner_database whose ddl creates a placement in it with a
// read_lease_regions and a placement table; the official admin client reads
// both back, the plan is clean, and destroy removes them.
//
// covers: google.spanner.admin.instance.v1.InstanceAdmin/CreateInstancePartition, google.spanner.admin.database.v1.DatabaseAdmin/GetDatabaseDdl
func TestTerraformSpannerPlacements2346(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvSpannerREST)                               // skips without the Spanner REST front
	f := newSpannerAdmin(t, "tf-place-fixture", "fixdb2346") // the clients
	m := newTFModule(t)
	const id, db = "tf-place2346", "tfplacedb"
	project := "projects/" + h.Project()
	module := func(config string) string {
		return fmt.Sprintf(`
resource "google_spanner_instance" "i" {
  project      = %[1]q
  name         = %[2]q
  config       = "emulator-config"
  display_name = "Placements"
  num_nodes    = 1
  edition      = "ENTERPRISE_PLUS"
}
resource "google_spanner_instance_partition" "p" {
  project      = google_spanner_instance.i.project
  instance     = google_spanner_instance.i.name
  name         = "tf-part"
  config       = "projects/%[1]s/instanceConfigs/%[4]s"
  display_name = "Placements partition"
  node_count   = 1
}
resource "google_spanner_database" "d" {
  project             = google_spanner_instance.i.project
  instance            = google_spanner_instance.i.name
  name                = %[3]q
  deletion_protection = false
  ddl = [
    "CREATE PLACEMENT europeplacement OPTIONS (instance_partition=\"tf-part\", read_lease_regions=\"us-east1\")",
    "CREATE TABLE Singers (SingerId INT64 NOT NULL, Location STRING(MAX) NOT NULL PLACEMENT KEY) PRIMARY KEY (SingerId)",
  ]
  depends_on = [google_spanner_instance_partition.p]
}
`, h.Project(), id, db, config)
	}
	m.write(module("regional-us-central1"))
	m.must("init", "-input=false", "-no-color")
	out, err := m.tf("apply", "-auto-approve", "-input=false", "-no-color")
	if err == nil || !strings.Contains(out, "multi-region") {
		t.Errorf("a partition in a regional configuration applied (err %v):\n%s", err, lastLines(out, 20))
	}
	m.write(module("nam3"))
	m.apply()
	p, err := f.inst.GetInstancePartition(f.ctx, &instancepb.GetInstancePartitionRequest{Name: project + "/instances/" + id + "/instancePartitions/tf-part"})
	if err != nil || !strings.HasSuffix(p.GetConfig(), "/instanceConfigs/nam3") {
		t.Errorf("the partition = %v, %v; want it in nam3", p, err)
	}
	got, err := f.db.GetDatabaseDdl(f.ctx, &databasepb.GetDatabaseDdlRequest{Database: project + "/instances/" + id + "/databases/" + db})
	if all := strings.Join(got.GetStatements(), "\n"); err != nil || !strings.Contains(all, "read_lease_regions = 'us-east1'") || !strings.Contains(all, "PLACEMENT KEY") {
		t.Errorf("the database's DDL = %v, %v; want the placement with its read_lease_regions and the placement table", got.GetStatements(), err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := f.inst.GetInstancePartition(f.ctx, &instancepb.GetInstancePartitionRequest{Name: project + "/instances/" + id + "/instancePartitions/tf-part"}); err == nil {
		t.Error("the partition is still there after destroy")
	}
}
