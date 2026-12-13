package components

import (
	"slices"
	"testing"
)

// TestCloudSQLMLBuildRelease2432: the integration's image of a version's
// older maintenance version is built over that release's image, so its
// server keeps the release's minor version; the newest release's (and
// "") is CloudSQLMLBuild's own, the image CI prebuilds.
func TestCloudSQLMLBuildRelease2432(t *testing.T) {
	builds := 0
	for v, rs := range CloudSQLMaintenanceReleases {
		build := CloudSQLMLBuildRelease
		latest, _, ok := CloudSQLMLBuild(v)
		if !ok {
			build = CloudSQLMySQLMLBuildRelease
			latest, _, ok = CloudSQLMySQLMLBuild(v)
		}
		if !ok {
			continue
		}
		seen := map[string]bool{}
		for i, r := range rs {
			tag, args, ok := build(v, r.MaintenanceVersion)
			builds++
			if !ok || !slices.Contains(args, "BASE="+r.Image) {
				t.Errorf("%s %s: %s %v %v, want BASE=%s", v, r.MaintenanceVersion, tag, args, ok, r.Image)
			}
			if (i == len(rs)-1) != (tag == latest) || seen[tag] {
				t.Errorf("%s %s: tag %s (newest %s)", v, r.MaintenanceVersion, tag, latest)
			}
			seen[tag] = true
		}
		if tag, _, _ := build(v, ""); tag != latest {
			t.Errorf("%s with no maintenance version: %s, want %s", v, tag, latest)
		}
		if tag, _, _ := build(v, v+"_0.R20000101.00_00"); tag != latest {
			t.Errorf("%s with an unknown maintenance version: %s, want %s", v, tag, latest)
		}
	}
	if builds == 0 {
		t.Fatal("no version has an integration image")
	}
	for _, v := range []string{"POSTGRES_16", "POSTGRES_17", "POSTGRES_18", "MYSQL_8_4"} {
		if len(CloudSQLMaintenanceReleases[v]) < 2 {
			t.Errorf("%s has no older release to check", v)
		}
	}
}
