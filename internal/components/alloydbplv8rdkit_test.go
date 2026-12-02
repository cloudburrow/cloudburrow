package components

import (
	"strings"
	"testing"
)

// TestAlloyDBPLV8RDKitBuild2315: every PostgreSQL version AlloyDB supports
// has a plv8 and rdkit image over its PostGIS image, of plv8 3.2.3 and
// RDKit's cartridge 4.8.0, each pinned by hash, at the versions Google
// lists; its tag keeps ":<major>-ext-" and changes with its base; the
// Dockerfile builds no V8 and nothing under the GPL family (no Cairo,
// FreeType or the like), and marks both extensions trusted.
func TestAlloyDBPLV8RDKitBuild2315(t *testing.T) {
	rdkit, _ := AlloyDBRDKitBuild("x")
	tags := map[string]bool{}
	for _, v := range []string{"POSTGRES_14", "POSTGRES_15", "POSTGRES_16", "POSTGRES_17", "POSTGRES_18"} {
		ext, _, _ := AlloyDBExtBuild(v)
		gis, _, _ := AlloyDBPostGISBuild(v, ext)
		tag, args, ok := AlloyDBPLV8RDKitBuild(v, gis, rdkit)
		a := strings.Join(args, " ")
		major := strings.TrimPrefix(v, "POSTGRES_")
		if !ok || !strings.HasPrefix(tag, "dev.local/cloudburrow-alloydb-postgres:"+major+"-ext-plv8rdkit-") ||
			!strings.Contains(a, "BASE="+gis) || !strings.Contains(a, "RDKIT="+rdkit) ||
			!strings.Contains(a, "PLV8_URL=https://github.com/plv8/plv8/archive/refs/tags/v3.2.3.tar.gz") ||
			!strings.Contains(a, "PLV8_SHA256="+plv8Release.SHA256) {
			t.Errorf("%s: %s %v", v, tag, args)
		}
		tags[tag] = true
		if other, _, _ := AlloyDBPLV8RDKitBuild(v, ext, rdkit); other == tag {
			t.Errorf("%s: the tag does not change with its base", v)
		}
		if ml, _, _ := AlloyDBMLBuild(v, tag); !strings.Contains(ml, ":"+major+"-ext-ml") {
			t.Errorf("%s: ML over plv8 and rdkit: %s", v, ml)
		}
	}
	if len(tags) != 5 {
		t.Errorf("tags %v", tags)
	}
	for _, v := range []string{"POSTGRES_13", "MYSQL_8_0", ""} {
		if _, _, ok := AlloyDBPLV8RDKitBuild(v, "x", rdkit); ok {
			t.Errorf("%s has a plv8 and rdkit image", v)
		}
	}
	if _, _, ok := AlloyDBPLV8RDKitBuild("POSTGRES_17", "x", ""); ok {
		t.Error("a plv8 and rdkit image with no RDKit libraries' image")
	}
	if _, _, ok := AlloyDBPLV8RDKitBuild("POSTGRES_17", "", rdkit); ok {
		t.Error("a plv8 and rdkit image with no base")
	}
	if AlloyDBPLV8RDKitVersions["plv8"] != "3.2.3" || AlloyDBPLV8RDKitVersions["rdkit"] != "4.8.0" || len(AlloyDBPLV8RDKitVersions) != 2 {
		t.Errorf("versions %v", AlloyDBPLV8RDKitVersions)
	}
	d := AlloyDBPLV8RDKitDockerfile + AlloyDBRDKitStepDockerfile
	for _, s := range []string{"sha256sum -c -", "with_llvm=no", "-lnode", "nodejs-dev", "grep -q '^PLV8_VERSION = 3.2.3$' Makefile",
		`grep -q "^default_version = '4.8.0'" /opt/rdkit/Code/PgSQL/rdkit/rdkit.control`, "-DRDK_BUILD_PGSQL=ON", "-DRDK_PGSQL_STATIC=ON",
		"-DRDK_BUILD_INCHI_SUPPORT=ON", "-DRDK_BUILD_AVALON_SUPPORT=ON", "-DRDK_BUILD_CAIRO_SUPPORT=OFF", "-DRDK_BUILD_FREETYPE_SUPPORT=OFF",
		"--mount=type=bind,from=rdkit,source=/opt/rdkit,target=/opt/rdkit,rw", "test -f /opt/rdkit/build/.complete",
		"make -C /opt/rdkit/build/Code/PgSQL/rdkit -j\"$(nproc)\" rdkit/fast", "apk del --no-network .alloydb-plv8rdkit-build",
		`echo "trusted = true" >> "$ctl"`, "for e in plv8 rdkit; do", "((::Numeric) PG_DETOAST_DATUM(X))"} {
		if !strings.Contains(d, s) {
			t.Errorf("the Dockerfiles lack %q", s)
		}
	}
	// V8 is not built (plv8's own deps/v8-cmake), and no GPL-family
	// package is added.
	for _, s := range []string{"v8-cmake/build &&", "depot_tools", "cairo-dev", "freetype-dev", "-DRDK_BUILD_CAIRO_SUPPORT=ON"} {
		if strings.Contains(d, s) {
			t.Errorf("the Dockerfiles have %q", s)
		}
	}
}

// TestAlloyDBRDKitBuild2315: RDKit's libraries' image is one for every
// version, named for the release; its steps share a tag, start from the
// default PostgreSQL image and continue from the image given, with the
// budget given; the libraries' image's tag does not depend on the step it
// is built from.
func TestAlloyDBRDKitBuild2315(t *testing.T) {
	step, args := AlloyDBRDKitStepBuild("", 0)
	a := strings.Join(args, " ")
	if !strings.HasPrefix(step, "dev.local/cloudburrow-alloydb-rdkit-step:") || !strings.Contains(a, "BASE="+CloudSQLImage) ||
		!strings.Contains(a, "RDKIT_URL=https://github.com/rdkit/rdkit/archive/refs/tags/Release_2025_09_6.tar.gz") ||
		!strings.Contains(a, "RDKIT_SHA256="+rdkitRelease.SHA256) || !strings.HasSuffix(a, "BUDGET=0") {
		t.Errorf("first step: %s %v", step, args)
	}
	next, args := AlloyDBRDKitStepBuild(step, 600)
	a = strings.Join(args, " ")
	if next != step || !strings.Contains(a, "BASE="+step) || !strings.HasSuffix(a, "BUDGET=600") {
		t.Errorf("a later step: %s %v", next, args)
	}
	lib, args := AlloyDBRDKitBuild(step)
	if !strings.HasPrefix(lib, "dev.local/cloudburrow-alloydb-rdkit:2025.09.6-") || strings.Join(args, " ") != "STEP="+step {
		t.Errorf("libraries: %s %v", lib, args)
	}
	if other, _ := AlloyDBRDKitBuild("elsewhere"); other != lib {
		t.Errorf("the libraries' tag depends on the step: %s %s", other, lib)
	}
	for _, s := range []string{"setsid make", `kill -TERM -"$pid"`, "find /opt/rdkit/build -name '*.o' -delete", "touch /opt/rdkit/build/.complete"} {
		if !strings.Contains(AlloyDBRDKitStepDockerfile, s) {
			t.Errorf("the step Dockerfile lacks %q", s)
		}
	}
	if !strings.Contains(AlloyDBRDKitDockerfile, "RUN test -f /opt/rdkit/build/.complete") || !strings.Contains(AlloyDBRDKitDockerfile, "FROM scratch") {
		t.Error("the libraries' image does not require a complete build, or keeps the step's layers")
	}
}
