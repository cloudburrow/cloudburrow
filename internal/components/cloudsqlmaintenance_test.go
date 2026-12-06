package components

import (
	"regexp"
	"strings"
	"testing"
)

// TestCloudSQLMaintenanceReleases2416: every served databaseVersion has
// maintenance versions in Cloud SQL's format, oldest first, the newest on
// the version's own image, and each on a digest-pinned image.
func TestCloudSQLMaintenanceReleases2416(t *testing.T) {
	format := regexp.MustCompile(`^(POSTGRES|MYSQL)_[0-9_]+\.R[0-9]{8}\.[0-9]{2}_[0-9]{2}$`)
	for v, img := range CloudSQLVersionImages {
		rs := CloudSQLMaintenanceReleases[v]
		if len(rs) == 0 {
			t.Errorf("%s has no maintenance versions", v)
			continue
		}
		if last := rs[len(rs)-1]; last.Image != img || CloudSQLLatestMaintenance(v) != last.MaintenanceVersion {
			t.Errorf("%s: newest release %+v, want image %s", v, last, img)
		}
		for i, r := range rs {
			if !format.MatchString(r.MaintenanceVersion) || !strings.HasPrefix(r.MaintenanceVersion, v+"_") {
				t.Errorf("%s: maintenance version %q is not Cloud SQL's format", v, r.MaintenanceVersion)
			}
			if _, d, ok := strings.Cut(r.Image, "@sha256:"); !ok || len(d) != 64 {
				t.Errorf("%s: %s is not pinned by digest", r.MaintenanceVersion, r.Image)
			}
			if CloudSQLMaintenanceImage(v, r.MaintenanceVersion) != r.Image {
				t.Errorf("CloudSQLMaintenanceImage(%s, %s)", v, r.MaintenanceVersion)
			}
			if i > 0 && rs[i-1].MaintenanceVersion[strings.Index(rs[i-1].MaintenanceVersion, ".R"):] > r.MaintenanceVersion[strings.Index(r.MaintenanceVersion, ".R"):] {
				t.Errorf("%s: releases not oldest first: %s before %s", v, rs[i-1].MaintenanceVersion, r.MaintenanceVersion)
			}
		}
	}
	if got := CloudSQLMaintenanceMinor("POSTGRES_16_14.R20260708.00_00"); got != "POSTGRES_16_14" {
		t.Errorf("minor %q", got)
	}
	if CloudSQLMaintenanceImage("POSTGRES_16", "POSTGRES_16_13.R20260101.00_00") != "" {
		t.Error("an unknown maintenance version has an image")
	}
}
