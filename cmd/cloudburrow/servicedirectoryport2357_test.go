package main

import (
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// TestServiceDirectoryOwnPortSettings (#2357 round 4): with Compute
// Engine served, gcloud-setup, Terraform and `cloudburrow env` point
// Service Directory at its own port, at the paths Google's host takes.
func TestServiceDirectoryOwnPortSettings(t *testing.T) {
	cfg := config.Default()
	cfg.BindAddress = "127.0.0.1"
	cfg.Services = append(cfg.Services, config.ServiceCompute)
	if !computeEnabled(cfg) {
		t.Skip("compute is not enabled by the default configuration")
	}
	if cfg.Endpoints.ServiceDirectory != 9079 {
		t.Fatalf("default port %d, want 9079", cfg.Endpoints.ServiceDirectory)
	}
	if g := gcloudConfiguration(cfg, ""); !strings.Contains(g, "\nservicedirectory = http://127.0.0.1:9079/\n") {
		t.Errorf("gcloud-setup's servicedirectory override is not the port's root:\n%s", g)
	}
	set, _ := terraformSettings(cfg)
	found := false
	for _, s := range set {
		if s.attr == "service_directory_custom_endpoint" {
			found = true
			if s.url != "http://127.0.0.1:9079/v1/" {
				t.Errorf("service_directory_custom_endpoint = %s", s.url)
			}
		}
	}
	if !found {
		t.Error("Terraform sets no service_directory_custom_endpoint")
	}
	env := map[string]string{}
	for _, v := range envVars(cfg, "p", "") {
		env[v.Name] = v.Value
	}
	if env["CLOUDBURROW_SERVICEDIRECTORY_ENDPOINT"] != "127.0.0.1:9079" || env["CLOUDSDK_API_ENDPOINT_OVERRIDES_SERVICEDIRECTORY"] != "http://127.0.0.1:9079/" {
		t.Errorf("env: %q, %q", env["CLOUDBURROW_SERVICEDIRECTORY_ENDPOINT"], env["CLOUDSDK_API_ENDPOINT_OVERRIDES_SERVICEDIRECTORY"])
	}
	if hostPorts(cfg)["servicedirectory"] != 9079 {
		t.Errorf("hostPorts has no servicedirectory: %v", hostPorts(cfg))
	}
}
