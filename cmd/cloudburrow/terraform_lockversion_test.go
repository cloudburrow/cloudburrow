package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// TestTestablePermissionsPointable (#1578): google_iam_testable_permissions
// is refused unless the module's lock shows every hashicorp/google and
// google-beta provider at 8.11.0 or later, the first to build its URL from
// iam_beta_custom_endpoint; other providers in the lock do not count.
func TestTestablePermissionsPointable(t *testing.T) {
	block := func(registry, name, version string) string {
		return `provider "` + registry + `/hashicorp/` + name + `" {
  version     = "` + version + `"
  constraints = "` + version + `"
  hashes = [
    "h1:x=",
  ]
}
`
	}
	for _, c := range []struct {
		name, lock string
		want       bool
	}{
		{"no lock", "", false},
		{"8.12.0", block("registry.terraform.io", "google", "8.12.0"), true},
		{"8.11.0", block("registry.terraform.io", "google", "8.11.0"), true},
		{"8.10.0", block("registry.terraform.io", "google", "8.10.0"), false},
		{"7.30.0", block("registry.terraform.io", "google", "7.30.0"), false},
		{"9.0.0", block("registry.terraform.io", "google", "9.0.0"), true},
		{"OpenTofu 8.12.0", block("registry.opentofu.org", "google", "8.12.0"), true},
		{"google and an old google-beta", block("registry.terraform.io", "google", "8.12.0") + block("registry.terraform.io", "google-beta", "8.10.1"), false},
		{"google and google-beta", block("registry.terraform.io", "google", "8.12.0") + block("registry.terraform.io", "google-beta", "8.12.0"), true},
		{"random alone", block("registry.terraform.io", "random", "9.9.9"), false},
		{"pre-release 8.11.0-beta1", block("registry.terraform.io", "google", "8.11.0-beta1"), false},
		{"pre-release 8.12.0-beta1", block("registry.terraform.io", "google", "8.12.0-beta1"), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if c.lock != "" {
				if err := os.WriteFile(filepath.Join(dir, ".terraform.lock.hcl"), []byte(c.lock), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if got := testablePermissionsPointable(dir); got != c.want {
				t.Errorf("testablePermissionsPointable = %v, want %v", got, c.want)
			}
			if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(`data "google_iam_testable_permissions" "p" {}
data "google_storage_buckets" "b" {}
`), 0o600); err != nil {
				t.Fatal(err)
			}
			got := strings.Join(unpointed(dir, lockUnlocked(dir, unpointedResources(config.Default()))), "\n")
			if strings.Contains(got, "google_iam_testable_permissions (") == c.want {
				t.Errorf("refused:\n%s\nwant google_iam_testable_permissions refused = %v", got, !c.want)
			}
			if !strings.Contains(got, "google_storage_buckets (") {
				t.Errorf("google_storage_buckets is not refused without the intercept:\n%s", got)
			}
		})
	}
}
