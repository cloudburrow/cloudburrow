//go:build compat

package compat

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestGcloudFleetServiceDirectory2357 (#2357 round 5): gcloud's alpha
// container fleet service-directory enable, describe and disable, as
// "Configure Service Directory for GKE" runs them, through the gkehub
// override gcloud-setup writes, and container fleet memberships list.
func TestGcloudFleetServiceDirectory2357(t *testing.T) {
	h := New(t)
	hub := fleetClient(t, h)
	// enable checks and enables servicedirectory.googleapis.com through
	// Service Usage, which the served shard exports as GKE_SERVICEUSAGE:
	// without it gcloud-setup left serviceusage on its refusing
	// placeholder, 127.0.0.1:1, and enable failed with a connection
	// refused (PR #2456's run 47148810910, served 5/24).
	shardEndpoint(h, "CLOUDBURROW_TEST_GKE_SERVICEUSAGE", EnvServiceUsage)
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	gdir := t.TempDir()
	name := gcloudSetup(t, cli, gdir)
	conf, _ := os.ReadFile(filepath.Join(gdir, "configurations", "config_"+name))
	if !strings.Contains(string(conf), "gkehub = http://") || !strings.Contains(string(conf), "/gkehub/\n") {
		t.Fatalf("the configuration has no gkehub override:\n%s", conf)
	}
	p := h.Project()
	feature := "projects/" + p + "/locations/global/features/servicedirectory"
	t.Cleanup(func() { _, _ = hub.Projects.Locations.Features.Delete(feature).Do() })
	run := func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--project", p, "--quiet")...)
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	gc := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	// Not enabled yet.
	if out, err := run("alpha", "container", "fleet", "service-directory", "describe"); err == nil || !strings.Contains(out, "is not enabled") {
		t.Errorf("describe before enable: %v\n%s", err, out)
	}
	gc("alpha", "container", "fleet", "service-directory", "enable")
	if f, err := hub.Projects.Locations.Features.Get(feature).Do(); err != nil || f.ResourceState == nil || f.ResourceState.State != "ACTIVE" {
		t.Fatalf("the feature gcloud enabled: %+v %v", f, err)
	}
	out := gc("alpha", "container", "fleet", "service-directory", "describe", "--format=value(name,resourceState.state)")
	if !strings.Contains(out, feature) || !strings.Contains(out, "ACTIVE") {
		t.Errorf("describe = %q", out)
	}
	// Enabling again says so, as gcloud does on ALREADY_EXISTS.
	if out := gc("alpha", "container", "fleet", "service-directory", "enable"); !strings.Contains(out, "already enabled") {
		t.Errorf("second enable = %q", out)
	}
	if out := gc("container", "fleet", "memberships", "list", "--format=value(name)"); strings.TrimSpace(out) != "" {
		t.Errorf("memberships with no cluster registered = %q", out)
	}
	gc("alpha", "container", "fleet", "service-directory", "disable")
	if _, err := hub.Projects.Locations.Features.Get(feature).Do(); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("the feature after disable: %v", err)
	}
}

// TestTerraformFleetServiceDirectoryFeature2357 (#2357 round 5):
// google_gke_hub_feature's servicedirectory feature, through
// gke_hub2_custom_endpoint, applies, plans clean, changes its labels in
// place and destroys.
//
// covers: gkehub.projects.locations.features.patch
func TestTerraformFleetServiceDirectoryFeature2357(t *testing.T) {
	h := New(t)
	hub := fleetClient(t, h)
	m := newTFModule(t)
	feature := "projects/" + m.project + "/locations/global/features/servicedirectory"
	t.Cleanup(func() { _, _ = hub.Projects.Locations.Features.Delete(feature).Do() })
	conf := func(team string) string {
		return fmt.Sprintf(`
terraform {
  required_providers {
    google = { source = "hashicorp/google", version = %[3]q }
  }
}

resource "google_gke_hub_feature" "sd" {
  project  = %[1]q
  name     = "servicedirectory"
  location = "global"
  labels   = { team = %[2]q }
}
`, m.project, team, googleProviderVersion)
	}
	write := func(body string) {
		if err := os.WriteFile(filepath.Join(m.dir, "main.tf"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(conf("a"))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	f, err := hub.Projects.Locations.Features.Get(feature).Do()
	if err != nil || f.Labels["team"] != "a" {
		t.Fatalf("the feature Terraform made: %+v %v", f, err)
	}
	m.planClean()
	write(conf("b"))
	m.apply()
	if f, err := hub.Projects.Locations.Features.Get(feature).Do(); err != nil || f.Labels["team"] != "b" {
		t.Errorf("the feature after the update: %+v %v", f, err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := hub.Projects.Locations.Features.Get(feature).Do(); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("the feature after destroy: %v", err)
	}
}
