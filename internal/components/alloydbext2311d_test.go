package components

import (
	"strings"
	"testing"
)

// TestAlloyDBExtPageOnly2311: every version's extensions image ends with
// the layer that keeps the page's extensions alone (and the two Google
// documents elsewhere), and its keep list has every extension the
// earlier layers build at Google's versions and none of PostgreSQL's
// that the page leaves out.
func TestAlloyDBExtPageOnly2311(t *testing.T) {
	if !strings.HasSuffix(AlloyDBExtDockerfile, alloyDBPageOnlyRun) {
		t.Error("the page-only layer is not the extensions image's last")
	}
	for _, v := range []string{"POSTGRES_14", "POSTGRES_15", "POSTGRES_16", "POSTGRES_17", "POSTGRES_18"} {
		_, args, ok := AlloyDBExtBuild(v)
		if !ok {
			t.Fatalf("%s: no image", v)
		}
		var listed string
		for _, a := range args {
			if l, ok := strings.CutPrefix(a, "ALLOYDB_EXT_LISTED="); ok {
				listed = " " + l + " "
			}
		}
		if listed == "" {
			t.Fatalf("%s: no ALLOYDB_EXT_LISTED", v)
		}
		keep := []string{"plpgsql", "parameterized_views", "vector_assist", "postgis_tiger_geocoder", "pgrouting"}
		for n := range AlloyDBExtVersions(v) {
			keep = append(keep, n)
		}
		for n := range AlloyDBMoreExtVersions {
			keep = append(keep, n)
		}
		for n := range AlloyDBContribVersions {
			keep = append(keep, n)
		}
		for _, n := range keep {
			if !strings.Contains(listed, " "+n+" ") {
				t.Errorf("%s: %s is not kept", v, n)
			}
		}
		for _, n := range []string{"seg", "xml2", "file_fdw", "adminpack", "dict_xsyn", "pg_surgery", "pg_walinspect", "old_snapshot",
			"plperl", "plpython3u", "pltcl", "hstore_plperl", "pglogical_origin", "pg_logicalinspect", "auto_explain"} {
			if strings.Contains(listed, " "+n+" ") {
				t.Errorf("%s: %s, not on the page, is kept", v, n)
			}
		}
	}
	if n := len(AlloyDBPageExtensions); n != 86 {
		t.Errorf("the page lists %d extensions here, want 86: 81 rows, less auto_explain and the PostGIS row, and PostGIS's seven (re-read 2026-12-02)", n)
	}
}
