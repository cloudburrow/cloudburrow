package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// TestAlloyDBBackendExtensions2302: a PostgreSQL-engine server runs its
// version's extensions image, built once per version, preloading
// pg_cron, pg_hint_plan and pglogical only with their flags on and
// pg_textsearch on 17 and 18; pgAudit's and google_ml_integration's
// images are built over it; a failed build leaves the version's image
// with no preloads it lacks and is not retried; Omni keeps its image.
func TestAlloyDBBackendExtensions2302(t *testing.T) {
	e := newAlloyDBEngine(config.Config{}, nil)
	e.mlGateway = "http://cloudburrow-host.ns.svc.cluster.local:24001/tok"
	built := []string{}
	e.buildExt = func(_ context.Context, v string) (string, error) {
		built = append(built, v)
		if v == "POSTGRES_15" {
			return "", errors.New("offline")
		}
		tag, _, _ := components.AlloyDBExtBuild(v)
		return tag, nil
	}
	// The extensions image alone: its PostGIS image (#2310) is not built.
	e.buildPostGIS = func(context.Context, string, string) (string, error) { return "", errors.New("no PostGIS") }
	e.loadImage = func(context.Context, string) error { return nil }
	bases := map[string]string{}
	e.buildPgAudit = func(_ context.Context, v string) (string, error) {
		bases["pgaudit"] = e.baseImage(v)
		tag, _, _, _ := components.AlloyDBPgAuditBuildFrom(v, e.baseImage(v))
		return tag, nil
	}
	e.buildML = func(_ context.Context, v, base string) (string, error) {
		bases["ml"] = base
		tag, _, _ := components.AlloyDBMLBuild(v, base)
		return tag, nil
	}
	ext18, _, _ := components.AlloyDBExtBuild("POSTGRES_18")
	spec := alloydb.ServerSpec{Server: "alloydb-a", Version: "POSTGRES_18", Flags: map[string]string{}}
	for i := 0; i < 2; i++ {
		e.ensureExt(context.Background(), spec)
	}
	b := e.backend(spec)
	args := alloyDBPreloads(b.Args)
	if b.Image != ext18 || b.PullPolicy != "Never" || !strings.Contains(args, "pg_textsearch") || strings.Contains(args, "pg_cron") ||
		strings.Contains(args, "wal_level=logical") {
		t.Errorf("POSTGRES_18: %s %q", b.Image, args)
	}
	spec.Flags = map[string]string{"alloydb.enable_pg_cron": "on", "alloydb.enable_pg_hint_plan": "on", "alloydb.enable_pglogical": "on",
		"alloydb.logical_decoding": "on"}
	b = e.backend(spec)
	if got := alloyDBPreloads(b.Args); got != "pg_stat_statements,pg_cron,pg_hint_plan,pglogical,pg_textsearch,alloydb_extensions,pg_squeeze,alloydb_tqf,pg_prewarm,alloydb_insights_explain" {
		t.Errorf("flags on: preloads %s", got)
	}
	// alloydb.enable_auto_explain (#2311 round 5): auto_explain preloaded,
	// the instance's auto_explain.* flags the server's last word on them,
	// and Query insights' settings its own library's.
	ae := spec
	ae.Flags = map[string]string{"alloydb.enable_auto_explain": "on", "auto_explain.log_min_duration": "0", "auto_explain.log_format": "text"}
	aeb := e.backend(ae)
	joined := strings.Join(aeb.Args, " ")
	if got := alloyDBPreloads(aeb.Args); got != "pg_stat_statements,auto_explain,pg_textsearch,alloydb_extensions,pg_squeeze,alloydb_tqf,pg_prewarm,alloydb_insights_explain" ||
		strings.Count(joined, "auto_explain.") != 2 || !strings.Contains(joined, "-c auto_explain.log_min_duration=0") ||
		!strings.Contains(joined, "-c auto_explain.log_format=text") || !strings.Contains(joined, "-c alloydb_insights_explain.log_format=json") {
		t.Errorf("alloydb.enable_auto_explain on: %s", joined)
	}
	for _, want := range []string{"-c wal_level=logical", "-c cron.host=/var/run/postgresql"} {
		if !strings.Contains(strings.Join(b.Args, " "), want) {
			t.Errorf("flags on: %v lacks %s", b.Args, want)
		}
	}
	spec.Flags = map[string]string{"alloydb.enable_pg_cron": "off", "alloydb.enable_pgaudit": "on"}
	if err := e.ensurePgAudit(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if err := e.ensureML(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	b = e.backend(spec)
	args = alloyDBPreloads(b.Args)
	if bases["pgaudit"] != ext18 || !strings.Contains(bases["ml"], ":18-pgaudit18.0-") || !strings.Contains(b.Image, "-pgaudit-ml") ||
		args != "pg_stat_statements,pg_textsearch,alloydb_extensions,pg_squeeze,alloydb_tqf,pg_prewarm,alloydb_insights_explain,pgaudit,google_ml_integration,alloydb_scann,google_columnar_engine,google_plan_management,parameterized_views" {
		t.Errorf("pgAudit over the extensions: %v %s %q", bases, b.Image, args)
	}

	spec16 := alloydb.ServerSpec{Server: "alloydb-b", Version: "POSTGRES_16", Flags: map[string]string{"alloydb.enable_pg_hint_plan": "on"}}
	e.ensureExt(context.Background(), spec16)
	if err := e.ensureML(context.Background(), spec16); err != nil {
		t.Fatal(err)
	}
	ext16, _, _ := components.AlloyDBExtBuild("POSTGRES_16")
	b = e.backend(spec16)
	if bases["ml"] != ext16 || !strings.Contains(b.Image, ":16-ext-ml") ||
		alloyDBPreloads(b.Args) != "pg_stat_statements,pg_hint_plan,alloydb_extensions,pg_squeeze,pg_prewarm,alloydb_insights_explain,google_ml_integration,alloydb_scann,google_columnar_engine,google_plan_management,parameterized_views" {
		t.Errorf("POSTGRES_16: %s %v %v", b.Image, b.Args, bases)
	}

	spec15 := alloydb.ServerSpec{Server: "alloydb-c", Version: "POSTGRES_15", Flags: map[string]string{"alloydb.enable_pg_cron": "on"}}
	e.ensureExt(context.Background(), spec15)
	e.ensureExt(context.Background(), spec15)
	if b := e.backend(spec15); b.Image != components.CloudSQLVersionImages["POSTGRES_15"] || alloyDBPreloads(b.Args) != "pg_stat_statements,auto_explain" {
		t.Errorf("a failed build: %s %v", b.Image, b.Args)
	}

	omni := alloydb.ServerSpec{Server: "alloydb-o", Version: "POSTGRES_16", Flags: map[string]string{"alloydb.enable_pg_cron": "on"},
		Omni: &alloydb.OmniAcceptance{AcceptedBy: "dev", AcceptedAt: "2026-11-24T00:00:00Z", Via: alloydb.OmniViaFlag}}
	e.ensureExt(context.Background(), omni)
	if b := e.backend(omni); b.Image != components.AlloyDBOmni16Image || strings.Contains(strings.Join(b.Args, " "), "cron.host") {
		t.Errorf("Omni: %s %v", b.Image, b.Args)
	}
	if strings.Join(built, ",") != "POSTGRES_18,POSTGRES_16,POSTGRES_15" {
		t.Errorf("built %v", built)
	}
}

// alloyDBPreloads is the shared_preload_libraries args set last, which
// PostgreSQL applies.
func alloyDBPreloads(args []string) string {
	out := ""
	for i := 0; i+1 < len(args); i++ {
		if v, ok := strings.CutPrefix(args[i+1], "shared_preload_libraries="); ok && args[i] == "-c" {
			out = v
		}
	}
	return out
}

// TestAlloyDBBackendPostGIS2310: a PostgreSQL-engine server runs its
// version's PostGIS image, built over its extensions image once per
// version and loaded, when its plv8 and rdkit image (#2315) is not built,
// and pgAudit's and google_ml_integration's images are built over that; a
// PostGIS build that fails leaves the extensions image, loaded, and one
// whose load fails too the version's image.
func TestAlloyDBBackendPostGIS2310(t *testing.T) {
	e := newAlloyDBEngine(config.Config{}, nil)
	e.mlGateway = "http://cloudburrow-host.ns.svc.cluster.local:24001/tok"
	e.buildExt = func(_ context.Context, v string) (string, error) {
		tag, _, _ := components.AlloyDBExtBuild(v)
		return tag, nil
	}
	gis := []string{}
	e.buildPostGIS = func(_ context.Context, v, base string) (string, error) {
		gis = append(gis, v)
		if v != "POSTGRES_17" {
			return "", errors.New("offline")
		}
		tag, _, _ := components.AlloyDBPostGISBuild(v, base)
		return tag, nil
	}
	// The PostGIS image alone: its plv8 and rdkit image (#2315) is not
	// built.
	e.buildPLV8RDKit = func(context.Context, string, string) (string, error) { return "", errors.New("no plv8") }
	loaded := []string{}
	e.loadImage = func(_ context.Context, tag string) error {
		loaded = append(loaded, tag)
		if strings.Contains(tag, ":15-") {
			return errors.New("kind load")
		}
		return nil
	}
	bases := map[string]string{}
	e.buildPgAudit = func(_ context.Context, v string) (string, error) {
		bases["pgaudit"] = e.baseImage(v)
		tag, _, _, _ := components.AlloyDBPgAuditBuildFrom(v, e.baseImage(v))
		return tag, nil
	}
	e.buildML = func(_ context.Context, v, base string) (string, error) {
		bases["ml"] = base
		tag, _, _ := components.AlloyDBMLBuild(v, base)
		return tag, nil
	}

	ext17, _, _ := components.AlloyDBExtBuild("POSTGRES_17")
	gis17, _, _ := components.AlloyDBPostGISBuild("POSTGRES_17", ext17)
	spec := alloydb.ServerSpec{Server: "alloydb-a", Version: "POSTGRES_17", Flags: map[string]string{}}
	for i := 0; i < 2; i++ {
		e.ensureExt(context.Background(), spec)
	}
	if b := e.backend(spec); b.Image != gis17 || b.PullPolicy != "Never" || alloyDBPreloads(b.Args) != "pg_stat_statements,pg_textsearch,alloydb_extensions,pg_squeeze,alloydb_tqf,pg_prewarm,alloydb_insights_explain" {
		t.Errorf("POSTGRES_17: %s %v", b.Image, b.Args)
	}
	if err := e.ensureML(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if b := e.backend(spec); bases["ml"] != gis17 || !strings.Contains(b.Image, ":17-ext-ml") {
		t.Errorf("google_ml_integration over PostGIS: %s %v", b.Image, bases)
	}
	spec.Flags = map[string]string{"alloydb.enable_pgaudit": "on"}
	if err := e.ensurePgAudit(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if bases["pgaudit"] != gis17 {
		t.Errorf("pgAudit over %s, want %s", bases["pgaudit"], gis17)
	}

	ext16, _, _ := components.AlloyDBExtBuild("POSTGRES_16")
	spec16 := alloydb.ServerSpec{Server: "alloydb-b", Version: "POSTGRES_16", Flags: map[string]string{}}
	e.ensureExt(context.Background(), spec16)
	if b := e.backend(spec16); b.Image != ext16 {
		t.Errorf("a failed PostGIS build: %s, want the extensions image %s", b.Image, ext16)
	}
	spec15 := alloydb.ServerSpec{Server: "alloydb-c", Version: "POSTGRES_15", Flags: map[string]string{}}
	e.ensureExt(context.Background(), spec15)
	e.ensureExt(context.Background(), spec15)
	if b := e.backend(spec15); b.Image != components.CloudSQLVersionImages["POSTGRES_15"] {
		t.Errorf("a failed PostGIS build and load: %s", b.Image)
	}
	ext15, _, _ := components.AlloyDBExtBuild("POSTGRES_15")
	if strings.Join(gis, ",") != "POSTGRES_17,POSTGRES_16,POSTGRES_15" || strings.Join(loaded, ",") != gis17+","+ext16+","+ext15 {
		t.Errorf("built %v, loaded %v", gis, loaded)
	}
}

// TestAlloyDBBackendPLV8RDKit2315: a PostgreSQL-engine server runs its
// version's plv8 and rdkit image, built over its PostGIS image once per
// version, and only it is loaded; google_ml_integration's image is built
// over it; a plv8 and rdkit build that fails leaves the PostGIS image,
// loaded, as does one whose load fails; a failed PostGIS build builds no
// plv8 and rdkit image.
func TestAlloyDBBackendPLV8RDKit2315(t *testing.T) {
	e := newAlloyDBEngine(config.Config{}, nil)
	e.mlGateway = "http://cloudburrow-host.ns.svc.cluster.local:24001/tok"
	e.buildExt = func(_ context.Context, v string) (string, error) {
		tag, _, _ := components.AlloyDBExtBuild(v)
		return tag, nil
	}
	e.buildPostGIS = func(_ context.Context, v, base string) (string, error) {
		if v == "POSTGRES_15" {
			return "", errors.New("offline")
		}
		tag, _, _ := components.AlloyDBPostGISBuild(v, base)
		return tag, nil
	}
	chem := map[string]string{}
	e.buildPLV8RDKit = func(_ context.Context, v, base string) (string, error) {
		chem[v] = base
		if v == "POSTGRES_17" {
			return "", errors.New("offline")
		}
		rdkit, _ := components.AlloyDBRDKitBuild("")
		tag, _, _ := components.AlloyDBPLV8RDKitBuild(v, base, rdkit)
		return tag, nil
	}
	loaded := []string{}
	e.loadImage = func(_ context.Context, tag string) error {
		loaded = append(loaded, tag)
		if strings.Contains(tag, ":16-ext-plv8rdkit-") {
			return errors.New("kind load")
		}
		return nil
	}
	mlBase := ""
	e.buildML = func(_ context.Context, v, base string) (string, error) {
		mlBase = base
		tag, _, _ := components.AlloyDBMLBuild(v, base)
		return tag, nil
	}
	rdkit, _ := components.AlloyDBRDKitBuild("")
	image := func(v string) (ext, gis, chem string) {
		ext, _, _ = components.AlloyDBExtBuild(v)
		gis, _, _ = components.AlloyDBPostGISBuild(v, ext)
		chem, _, _ = components.AlloyDBPLV8RDKitBuild(v, gis, rdkit)
		return ext, gis, chem
	}

	_, gis18, chem18 := image("POSTGRES_18")
	spec := alloydb.ServerSpec{Server: "alloydb-a", Version: "POSTGRES_18", Flags: map[string]string{}}
	for i := 0; i < 2; i++ {
		e.ensureExt(context.Background(), spec)
	}
	if b := e.backend(spec); b.Image != chem18 || b.PullPolicy != "Never" ||
		alloyDBPreloads(b.Args) != "pg_stat_statements,pg_textsearch,alloydb_extensions,pg_squeeze,alloydb_tqf,pg_prewarm,alloydb_insights_explain" {
		t.Errorf("POSTGRES_18: %s %v", b.Image, b.Args)
	}
	if chem["POSTGRES_18"] != gis18 {
		t.Errorf("plv8 and rdkit over %s, want the PostGIS image %s", chem["POSTGRES_18"], gis18)
	}
	if err := e.ensureML(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if b := e.backend(spec); mlBase != chem18 || !strings.Contains(b.Image, ":18-ext-ml") {
		t.Errorf("google_ml_integration over plv8 and rdkit: %s over %s", b.Image, mlBase)
	}

	_, gis17, _ := image("POSTGRES_17")
	spec17 := alloydb.ServerSpec{Server: "alloydb-b", Version: "POSTGRES_17", Flags: map[string]string{}}
	e.ensureExt(context.Background(), spec17)
	if b := e.backend(spec17); b.Image != gis17 {
		t.Errorf("a failed plv8 and rdkit build: %s, want the PostGIS image %s", b.Image, gis17)
	}
	_, gis16, chem16 := image("POSTGRES_16")
	spec16 := alloydb.ServerSpec{Server: "alloydb-c", Version: "POSTGRES_16", Flags: map[string]string{}}
	e.ensureExt(context.Background(), spec16)
	if b := e.backend(spec16); b.Image != gis16 {
		t.Errorf("a failed plv8 and rdkit load: %s, want the PostGIS image %s", b.Image, gis16)
	}
	ext15, _, _ := image("POSTGRES_15")
	spec15 := alloydb.ServerSpec{Server: "alloydb-d", Version: "POSTGRES_15", Flags: map[string]string{}}
	e.ensureExt(context.Background(), spec15)
	if b := e.backend(spec15); b.Image != ext15 {
		t.Errorf("a failed PostGIS build: %s, want the extensions image %s", b.Image, ext15)
	}
	if _, ok := chem["POSTGRES_15"]; ok {
		t.Error("a plv8 and rdkit image built with no PostGIS image under it")
	}
	if got, want := strings.Join(loaded, ","), strings.Join([]string{chem18, gis17, chem16, gis16, ext15}, ","); got != want {
		t.Errorf("loaded %s, want %s", got, want)
	}
}

// TestAlloyDBPrebuiltImagesFailLoudly2621: with
// CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES (CI's AlloyDB parts, which load only
// their tests' versions) a version whose extensions, PostGIS, or plv8 and
// rdkit image is not there, or does not load, fails the server's start,
// naming the variable for an image not in Docker, instead of building it
// or falling back to the image under it; each call checks again. Without
// it the same failures leave the server on the image before, as ever.
func TestAlloyDBPrebuiltImagesFailLoudly2621(t *testing.T) {
	t.Setenv(alloyDBPrebuiltEnv, "1")
	if e := newAlloyDBEngine(config.Config{}, nil); !e.prebuilt {
		t.Fatalf("%s=1: the engine builds images", alloyDBPrebuiltEnv)
	}
	t.Setenv(alloyDBPrebuiltEnv, "0")
	if e := newAlloyDBEngine(config.Config{}, nil); e.prebuilt {
		t.Fatalf("%s=0: the engine builds no images", alloyDBPrebuiltEnv)
	}
	t.Setenv(alloyDBPrebuiltEnv, "")
	if e := newAlloyDBEngine(config.Config{}, nil); e.prebuilt {
		t.Fatalf("%s unset: the engine builds no images", alloyDBPrebuiltEnv)
	}

	tag := func(stage, v string) string {
		ext, _, _ := components.AlloyDBExtBuild(v)
		if stage == "ext" {
			return ext
		}
		gis, _, _ := components.AlloyDBPostGISBuild(v, ext)
		if stage == "gis" {
			return gis
		}
		rdkit, _ := components.AlloyDBRDKitBuild("")
		chem, _, _ := components.AlloyDBPLV8RDKitBuild(v, gis, rdkit)
		return chem
	}
	missing := errors.New("missing")
	for _, c := range []struct {
		name, fail, want string
	}{
		{"no extensions image", "ext", "extensions image"},
		{"no PostGIS image", "gis", "PostGIS image"},
		{"no plv8 and rdkit image", "chem", "plv8 and rdkit image"},
		{"a load that fails", "load", "loading it into the cluster"},
	} {
		for _, prebuilt := range []bool{true, false} {
			e := newAlloyDBEngine(config.Config{}, nil)
			e.prebuilt = prebuilt
			e.buildExt = func(_ context.Context, v string) (string, error) {
				if c.fail == "ext" {
					return "", missing
				}
				return tag("ext", v), nil
			}
			e.buildPostGIS = func(_ context.Context, v, _ string) (string, error) {
				if c.fail == "gis" {
					return "", missing
				}
				return tag("gis", v), nil
			}
			e.buildPLV8RDKit = func(_ context.Context, v, _ string) (string, error) {
				if c.fail == "chem" {
					return "", missing
				}
				return tag("chem", v), nil
			}
			e.loadImage = func(_ context.Context, tag string) error {
				if c.fail == "load" && strings.Contains(tag, "-plv8rdkit-") {
					return missing
				}
				return nil
			}
			spec := alloydb.ServerSpec{Server: "alloydb-a", Version: "POSTGRES_17", Flags: map[string]string{}}
			for i := 0; i < 2; i++ {
				err := e.ensureExt(context.Background(), spec)
				if prebuilt && (err == nil || !errors.Is(err, missing) || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "POSTGRES_17")) {
					t.Errorf("%s, prebuilt, call %d: %v, want an error naming POSTGRES_17's %s", c.name, i+1, err, c.want)
				}
				if !prebuilt && err != nil {
					t.Errorf("%s, not prebuilt: %v, want the server left on the image before", c.name, err)
				}
			}
			if img := e.extImage("POSTGRES_17"); prebuilt && img != "" {
				t.Errorf("%s, prebuilt: the server runs %s", c.name, img)
			}
		}
	}

	// All three there: the last is the server's, as without the variable.
	e := newAlloyDBEngine(config.Config{}, nil)
	e.prebuilt = true
	e.buildExt = func(_ context.Context, v string) (string, error) { return tag("ext", v), nil }
	e.buildPostGIS = func(_ context.Context, v, _ string) (string, error) { return tag("gis", v), nil }
	e.buildPLV8RDKit = func(_ context.Context, v, _ string) (string, error) { return tag("chem", v), nil }
	e.loadImage = func(context.Context, string) error { return nil }
	if err := e.ensureExt(context.Background(), alloydb.ServerSpec{Server: "alloydb-a", Version: "POSTGRES_16"}); err != nil || e.extImage("POSTGRES_16") != tag("chem", "POSTGRES_16") {
		t.Errorf("every image there: %v, %s", err, e.extImage("POSTGRES_16"))
	}

	// The default builders look in Docker only (alloyDBPrebuilt): an image
	// that is not there is an error naming the variable, never a build.
	if err := alloyDBNotPrebuilt("dev.local/cloudburrow-alloydb-postgres:17-ext-x"); err == nil ||
		!strings.Contains(err.Error(), alloyDBPrebuiltEnv) || !strings.Contains(err.Error(), "test/alloydb-versions.tsv") {
		t.Errorf("an image not in Docker: %v", err)
	}
}
