package components

import (
	"strings"
	"testing"
)

// TestAlloyDBPostGISBuild2310: every PostgreSQL version AlloyDB supports
// has a PostGIS image over its extensions image, of PostGIS 3.6.4 and
// Google's pgRouting release for it (3.3.0 on 14, 3.6.2 on 15 and
// later); its tag keeps the extensions image's ":<major>-ext-" and
// changes with its base.
func TestAlloyDBPostGISBuild2310(t *testing.T) {
	tags := map[string]bool{}
	for v, routing := range map[string]string{"POSTGRES_14": "3.3.0", "POSTGRES_15": "3.6.2", "POSTGRES_16": "3.6.2",
		"POSTGRES_17": "3.6.2", "POSTGRES_18": "3.6.2"} {
		ext, _, _ := AlloyDBExtBuild(v)
		tag, args, ok := AlloyDBPostGISBuild(v, ext)
		a := strings.Join(args, " ")
		major := strings.TrimPrefix(v, "POSTGRES_")
		if !ok || !strings.HasPrefix(tag, "dev.local/cloudburrow-alloydb-postgres:"+major+"-ext-postgis3.6.4-") ||
			!strings.Contains(a, "BASE="+ext) || !strings.Contains(a, "postgis-3.6.4.tar.gz") ||
			!strings.Contains(a, "pgRouting/pgrouting/archive/refs/tags/v"+routing+".tar.gz") {
			t.Errorf("%s: %s %v", v, tag, args)
		}
		want := AlloyDBPostGISVersions(v)
		if len(want) != 8 || want["pgrouting"] != routing || want["postgis_raster"] != "3.6.4" || want["address_standardizer_data_us"] != "3.6.4" {
			t.Errorf("%s: versions %v", v, want)
		}
		tags[tag] = true
		if other, _, _ := AlloyDBPostGISBuild(v, CloudSQLVersionImages[v]); other == tag {
			t.Errorf("%s: the tag does not change with its base", v)
		}
	}
	if len(tags) != 5 {
		t.Errorf("tags %v", tags)
	}
	for _, v := range []string{"POSTGRES_13", "MYSQL_8_0", ""} {
		if _, _, ok := AlloyDBPostGISBuild(v, "x"); ok {
			t.Errorf("%s has a PostGIS image", v)
		}
	}
	if _, _, ok := AlloyDBPostGISBuild("POSTGRES_17", ""); ok {
		t.Error("a PostGIS image with no base")
	}
	for _, s := range []string{"sha256sum -c -", "with_llvm=no", "--with-sfcgal", "--with-raster", "--with-topology", "--with-address-standardizer",
		"apk del --no-network .alloydb-postgis-build", `echo "trusted = true" >> "$ctl"`} {
		if !strings.Contains(AlloyDBPostGISDockerfile, s) {
			t.Errorf("the Dockerfile lacks %q", s)
		}
	}
	// The ML image built over it is named as built over the extensions
	// image.
	ext, _, _ := AlloyDBExtBuild("POSTGRES_16")
	gis, _, _ := AlloyDBPostGISBuild("POSTGRES_16", ext)
	if ml, _, _ := AlloyDBMLBuild("POSTGRES_16", gis); !strings.Contains(ml, ":16-ext-ml") {
		t.Errorf("ML over PostGIS: %s", ml)
	}
}
