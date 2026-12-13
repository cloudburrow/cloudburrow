package main

import (
	"context"
	"io"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
)

// The default on-demand mysql group stores MySQL 5.7's and 5.6's servers
// and XtraBackup 2.4 for linux/amd64, the one platform each is published
// for, on an arm64 host as on an amd64 one, where an arm64 node runs them
// through binfmt_misc; MySQL 8.0's is stored for the node's own (#2768).
func TestPrefetchStoresTheAMD64OnlyMySQLImagesForAMD64_2768(t *testing.T) {
	cfg, err := config.Load(config.Options{Args: []string{"--state-dir", t.TempDir(), "--name", "plan-2768",
		"--services", "cloudsql-mysql"}, Output: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	for _, arch := range []string{"amd64", "arm64"} {
		plan := offlinePlan(context.Background(), cfg, fixedArchRunner(arch))
		want, err := parseOnDemand("", false) // prefetch's default
		if err != nil {
			t.Fatal(err)
		}
		chooseOnDemand(&plan, want)
		got := map[string]string{}
		for _, a := range prefetch.OnDemandArtifacts(plan) {
			got[a.Ref] = a.Platform
		}
		for _, ref := range []string{components.CloudSQLMySQL56Image, components.CloudSQLMySQL57Image, components.XtraBackup24Image} {
			if p, ok := got[ref]; !ok || p != "linux/amd64" {
				t.Errorf("%s: %s is stored for %q (in the plan: %v), want linux/amd64", arch, ref, p, ok)
			}
		}
		if p, ok := got[components.CloudSQLMySQL80Image]; !ok || p != "" {
			t.Errorf("%s: MySQL 8.0's server is stored for %q (in the plan: %v), want the node's platform", arch, p, ok)
		}
	}
}
