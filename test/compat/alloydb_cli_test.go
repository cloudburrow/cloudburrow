//go:build compat

package compat

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/grpc/codes"
)

// TestGcloudAlloyDB (#2191, #2291 for the default version): gcloud alloydb, through gcloud-setup's
// alloydb override alone, creates a cluster and its primary instance,
// lists and describes them, turns advanced query insights on and off with
// the --observability-config-* flags (#2353; gcloud beta's
// --observability-config-track-client-address and
// --observability-config-assistive-experiences-enabled too), creates a user and an
// on-demand backup, and deletes everything; the official client reads
// back what gcloud made.
func TestGcloudAlloyDB(t *testing.T) {
	h := New(t)
	c := alloyDBClients(t, h)["grpc"] // skips without CLOUDBURROW_TEST_ALLOYDB
	ctx := alloyDBWait(t)
	g := newGcloudSession(t, h)
	run := func(a ...string) string {
		t.Helper()
		out, err := g.run(nil, append(append([]string{"alloydb"}, a...), "--project", g.project, "--quiet")...)
		if err != nil {
			t.Fatalf("gcloud alloydb %s: %v\n%s", strings.Join(a, " "), err, out)
		}
		return out
	}
	id := fmt.Sprintf("gc-%d", time.Now().UnixNano()%1e6)
	name := "projects/" + g.project + "/locations/us-central1/clusters/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteCluster(h.Context(), &alloydbpb.DeleteClusterRequest{Name: name, Force: true}); err == nil {
			_ = op.Wait(alloyDBWait(t))
		}
	})
	alloyDBPeered(t, h, g.project)
	run("clusters", "create", id, "--region", "us-central1", "--password", "burrow-pw", "--network", "default")
	cl, err := c.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: name})
	if err != nil || cl.GetState() != alloydbpb.Cluster_READY || !strings.HasSuffix(cl.GetNetworkConfig().GetNetwork(), "/networks/default") {
		t.Fatalf("the cluster gcloud created: %v, %v", cl, err)
	}
	// No --database-version: the default, PostgreSQL 18 (#2291).
	if cl.GetDatabaseVersion() != alloydbpb.DatabaseVersion_POSTGRES_18 {
		t.Errorf("the cluster gcloud created is %s, want POSTGRES_18", cl.GetDatabaseVersion())
	}
	if out := run("clusters", "describe", id, "--region", "us-central1", "--format", "value(databaseVersion)"); strings.TrimSpace(out) != "POSTGRES_18" {
		t.Errorf("gcloud alloydb clusters describe: %q, want POSTGRES_18", out)
	}
	if out := run("clusters", "list", "--region", "us-central1", "--format", "value(name)"); !strings.Contains(out, id) {
		t.Errorf("gcloud alloydb clusters list: %s", out)
	}
	run("instances", "create", "primary", "--cluster", id, "--region", "us-central1", "--instance-type", "PRIMARY", "--cpu-count", "2")
	if out := run("instances", "describe", "primary", "--cluster", id, "--region", "us-central1", "--format", "value(state,instanceType)"); !strings.Contains(out, "READY") || !strings.Contains(out, "PRIMARY") {
		t.Errorf("gcloud alloydb instances describe: %s", out)
	}
	// Advanced query insights (#2353) with gcloud's --observability-config-*
	// flags: on a PostgreSQL 18 cluster without a restart ("A restart is
	// not required for clusters compatible with PostgreSQL 18 or later"),
	// so the instance is READY as soon as the update is accepted.
	run("instances", "update", "primary", "--cluster", id, "--region", "us-central1", "--async", "--observability-config-enabled",
		"--observability-config-track-active-queries", "--observability-config-max-query-string-length=20000",
		"--observability-config-query-plans-per-minute=50", "--observability-config-record-application-tags")
	in, err := c.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name + "/instances/primary"})
	if o := in.GetObservabilityConfig(); err != nil || in.GetState() != alloydbpb.Instance_READY || !o.GetEnabled() || !o.GetTrackActiveQueries() ||
		o.GetMaxQueryStringLength() != 20000 || o.GetQueryPlansPerMinute() != 50 || !o.GetRecordApplicationTags() || !o.GetTrackWaitEvents() {
		t.Errorf("after gcloud alloydb instances update --observability-config-enabled: %v, %v (%v)", in.GetState(), o, err)
	}
	if out := run("instances", "describe", "primary", "--cluster", id, "--region", "us-central1",
		"--format", "value(observabilityConfig.enabled,observabilityConfig.maxQueryStringLength,observabilityConfig.trackWaitEventTypes)"); strings.Join(strings.Fields(out), " ") != "True 20000 True" {
		t.Errorf("gcloud alloydb instances describe's observabilityConfig: %q", out)
	}
	// gcloud beta's Preview flags (v1beta's track_client_address and
	// assistive_experiences_enabled), kept beside the others.
	beta := func(a ...string) string {
		t.Helper()
		out, err := g.run(nil, append(append([]string{"beta", "alloydb"}, a...), "--project", g.project, "--quiet")...)
		if err != nil {
			t.Fatalf("gcloud beta alloydb %s: %v\n%s", strings.Join(a, " "), err, out)
		}
		return out
	}
	beta("instances", "update", "primary", "--cluster", id, "--region", "us-central1", "--async",
		"--observability-config-track-client-address", "--observability-config-assistive-experiences-enabled")
	if out := beta("instances", "describe", "primary", "--cluster", id, "--region", "us-central1",
		"--format", "value(observabilityConfig.trackClientAddress,observabilityConfig.assistiveExperiencesEnabled,observabilityConfig.maxQueryStringLength)"); strings.Join(strings.Fields(out), " ") != "True True 20000" {
		t.Errorf("gcloud beta alloydb instances describe's observabilityConfig: %q", out)
	}
	run("instances", "update", "primary", "--cluster", id, "--region", "us-central1", "--no-observability-config-enabled")
	if in, err := c.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name + "/instances/primary"}); err != nil || in.GetObservabilityConfig().GetEnabled() ||
		in.GetState() != alloydbpb.Instance_READY {
		t.Errorf("after --no-observability-config-enabled: %v (%v)", in.GetObservabilityConfig(), err)
	}
	run("users", "create", "app", "--cluster", id, "--region", "us-central1", "--password", "app-pw", "--db-roles", "alloydbsuperuser")
	if out := run("users", "list", "--cluster", id, "--region", "us-central1", "--format", "value(name)"); !strings.Contains(out, "/users/app") {
		t.Errorf("gcloud alloydb users list: %s", out)
	}
	run("backups", "create", id+"-b", "--cluster", id, "--region", "us-central1")
	b, err := c.GetBackup(ctx, &alloydbpb.GetBackupRequest{Name: "projects/" + g.project + "/locations/us-central1/backups/" + id + "-b"})
	if err != nil || b.GetState() != alloydbpb.Backup_READY {
		t.Errorf("the backup gcloud created: %v, %v", b, err)
	}
	run("backups", "delete", id+"-b", "--region", "us-central1")
	run("users", "delete", "app", "--cluster", id, "--region", "us-central1")
	run("instances", "delete", "primary", "--cluster", id, "--region", "us-central1")
	run("clusters", "delete", id, "--region", "us-central1")
	if _, err := c.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: name}); alloyDBCode(err) != codes.NotFound {
		t.Errorf("after gcloud delete: %v, want NOT_FOUND", err)
	}
}

// TestTerraformAlloyDB (#2191, #2291 for the default version): google_alloydb_cluster,
// google_alloydb_instance, google_alloydb_user and google_alloydb_backup
// apply against this instance through alloydb_custom_endpoint, plan
// clean, update the instance's flags in place and destroy; the official
// client reads back what Terraform made.
func TestTerraformAlloyDB(t *testing.T) {
	h := New(t)
	c := alloyDBClients(t, h)["grpc"] // skips without CLOUDBURROW_TEST_ALLOYDB
	ctx := alloyDBWait(t)
	m := newTFModule(t)
	id := fmt.Sprintf("tf-%d", time.Now().UnixNano()%1e6)
	conf := func(statementTimeout string) string {
		return fmt.Sprintf(`
resource "google_alloydb_cluster" "c" {
  project    = %[1]q
  cluster_id = %[2]q
  location   = "us-central1"
  network_config {
    network = "projects/%[1]s/global/networks/default"
  }
  initial_user {
    password = "burrow-pw"
  }
  deletion_protection = false
}

resource "google_alloydb_instance" "primary" {
  cluster       = google_alloydb_cluster.c.name
  instance_id   = "primary"
  instance_type = "PRIMARY"
  machine_config {
    cpu_count = 2
  }
  database_flags = {
    statement_timeout = %[3]q
  }
}

resource "google_alloydb_user" "app" {
  cluster        = google_alloydb_cluster.c.name
  user_id        = "app"
  user_type      = "ALLOYDB_BUILT_IN"
  password       = "app-pw"
  database_roles = ["alloydbsuperuser"]
  depends_on     = [google_alloydb_instance.primary]
}

resource "google_alloydb_backup" "b" {
  project      = %[1]q
  location     = "us-central1"
  backup_id    = "%[2]s-b"
  cluster_name = google_alloydb_cluster.c.name
  depends_on   = [google_alloydb_instance.primary]
}

output "database_version" {
  value = google_alloydb_cluster.c.database_version
}
`, m.project, id, statementTimeout)
	}
	m.write(conf("30000"))
	m.must("init", "-input=false", "-no-color")
	alloyDBPeered(t, h, m.project)
	m.apply()
	name := "projects/" + m.project + "/locations/us-central1/clusters/" + id
	in, err := c.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name + "/instances/primary"})
	if err != nil || in.GetState() != alloydbpb.Instance_READY || in.GetDatabaseFlags()["statement_timeout"] != "30000" {
		t.Fatalf("the instance Terraform made: %v, %v", in, err)
	}
	if u, err := c.GetUser(ctx, &alloydbpb.GetUserRequest{Name: name + "/users/app"}); err != nil || len(u.GetDatabaseRoles()) != 1 {
		t.Fatalf("the user Terraform made: %v, %v", u, err)
	}
	// No database_version: the API's default, PostgreSQL 18 (#2291),
	// which the provider reads back into the computed attribute and plans
	// clean with.
	if v := strings.TrimSpace(m.stdout("output", "-raw", "database_version")); v != "POSTGRES_18" {
		t.Errorf("database_version = %q, want POSTGRES_18", v)
	}
	if cl, err := c.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: name}); err != nil || cl.GetDatabaseVersion() != alloydbpb.DatabaseVersion_POSTGRES_18 {
		t.Errorf("the cluster Terraform made: %v, %v", cl, err)
	}
	m.planClean()
	m.write(conf("60000"))
	m.apply()
	if in, err := c.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name + "/instances/primary"}); err != nil || in.GetDatabaseFlags()["statement_timeout"] != "60000" {
		t.Fatalf("after the update: %v, %v", in, err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := c.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: name}); alloyDBCode(err) != codes.NotFound {
		t.Errorf("after destroy: %v; want NOT_FOUND", err)
	}
}
