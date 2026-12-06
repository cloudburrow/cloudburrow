//go:build compat

package compat

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	betapb "cloud.google.com/go/alloydb/apiv1beta/alloydbpb"
	"google.golang.org/grpc/codes"
)

// TestTerraformAlloyDBObservability2353 (#2353): google_alloydb_instance's
// observability_config block, which only hashicorp/google-beta has, through
// alloydb_custom_endpoint, which the wrapper gives google-beta's v1beta base
// path: a PostgreSQL 18 cluster's primary applied with
// advanced query insights on, read back by the official client with
// Google's default plan rate and track_wait_event_types (the provider sends
// false for a boolean the block leaves out, so the block sets Wait event
// analysis); the plan is clean (the block's attributes are computed); a new query length and Active query
// analysis off change it in place; track_client_address (v1beta's) reads
// back through the official v1beta client, on and then off; destroy
// removes it.
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/GetInstance, google.cloud.alloydb.v1.AlloyDBAdmin/UpdateInstance
func TestTerraformAlloyDBObservability2353(t *testing.T) {
	h := New(t)
	c := alloyDBClients(t, h)["grpc"] // skips without CLOUDBURROW_TEST_ALLOYDB
	ctx := alloyDBWait(t)
	m := newTFModule(t)
	id := fmt.Sprintf("tfo-%d", time.Now().UnixNano()%1e6)
	conf := func(length int, active bool) string {
		return fmt.Sprintf(`
terraform {
  required_providers {
    google      = { source = "hashicorp/google", version = %[5]q }
    google-beta = { source = "hashicorp/google-beta", version = %[5]q }
  }
}

resource "google_alloydb_cluster" "c" {
  provider   = google-beta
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
  provider      = google-beta
  cluster       = google_alloydb_cluster.c.name
  instance_id   = "primary"
  instance_type = "PRIMARY"
  machine_config {
    cpu_count = 2
  }
  observability_config {
    enabled                 = true
    track_wait_events       = true
    track_active_queries    = %[4]t
    max_query_string_length = %[3]d
    track_client_address    = %[4]t
  }
}
`, m.project, id, length, active, googleProviderVersion)
	}
	// Its own terraform block, which names google-beta beside google.
	write := func(body string) {
		if err := os.WriteFile(filepath.Join(m.dir, "main.tf"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(conf(20000, true))
	m.must("init", "-input=false", "-no-color")
	alloyDBPeered(t, h, m.project)
	m.apply()
	name := "projects/" + m.project + "/locations/us-central1/clusters/" + id + "/instances/primary"
	in, err := c.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name})
	o := in.GetObservabilityConfig()
	if err != nil || in.GetState() != alloydbpb.Instance_READY || !o.GetEnabled() || !o.GetTrackActiveQueries() || o.GetMaxQueryStringLength() != 20000 ||
		!o.GetTrackWaitEvents() || !o.GetTrackWaitEventTypes() || o.GetQueryPlansPerMinute() != 20 {
		t.Fatalf("the instance Terraform made: %v, %v (%v)", in.GetState(), o, err)
	}
	alloyDBBetaClientAddress(t, h, name, true)
	m.planClean()
	write(conf(50000, false))
	if out := m.must("apply", "-auto-approve", "-input=false", "-no-color"); !tfInPlaceOnly(out) {
		t.Errorf("the observability_config change was not in place:\n%s", lastLines(out, 30))
	}
	in, err = c.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name})
	if o := in.GetObservabilityConfig(); err != nil || o.GetMaxQueryStringLength() != 50000 || o.GetTrackActiveQueries() || !o.GetEnabled() {
		t.Fatalf("after the update: %v (%v)", o, err)
	}
	alloyDBBetaClientAddress(t, h, name, false)
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := c.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name}); alloyDBCode(err) != codes.NotFound {
		t.Errorf("after destroy: %v; want NOT_FOUND", err)
	}
}

// alloyDBBetaClientAddress checks instance name's v1beta
// observability_config.track_client_address through the official v1beta
// client.
func alloyDBBetaClientAddress(t *testing.T, h *Harness, name string, want bool) {
	t.Helper()
	in, err := alloyDBBetaClients(t, h)["grpc"].GetInstance(alloyDBWait(t), &betapb.GetInstanceRequest{Name: name})
	if o := in.GetObservabilityConfig(); err != nil || o.TrackClientAddress == nil || o.GetTrackClientAddress() != want {
		t.Errorf("v1beta track_client_address = %v (%v), want %v", o, err, want)
	}
}
