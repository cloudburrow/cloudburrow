package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// TestAlloyDBBackendPgAudit2278: a server whose flags set
// alloydb.enable_pgaudit (on, or off after on) runs its version's pgAudit
// image with pgaudit preloaded beside Query insights' libraries and a
// shared_preload_libraries flag; one without the flag runs PostgreSQL's
// image as before and builds nothing; an Omni server keeps Omni's image.
func TestAlloyDBBackendPgAudit2278(t *testing.T) {
	e := newAlloyDBEngine(config.Config{}, nil)
	built := []string{}
	e.buildPgAudit = func(_ context.Context, v string) (string, error) {
		built = append(built, v)
		tag, _, _, _ := components.AlloyDBPgAuditBuild(v)
		return tag, nil
	}
	spec := alloydb.ServerSpec{Server: "alloydb-abc", Version: "POSTGRES_16", Flags: map[string]string{}}
	if err := e.ensurePgAudit(context.Background(), spec); err != nil || len(built) != 0 {
		t.Fatalf("no flag: built %v, %v", built, err)
	}
	if b := e.backend(spec); b.Image != components.CloudSQLPostgres16Image || strings.Contains(strings.Join(b.Args, " "), "pgaudit") {
		t.Errorf("no flag: %s %v", b.Image, b.Args)
	}
	for _, v := range []string{"on", "off"} {
		spec.Flags = map[string]string{"alloydb.enable_pgaudit": v, "shared_preload_libraries": "pg_cron"}
		if err := e.ensurePgAudit(context.Background(), spec); err != nil {
			t.Fatal(err)
		}
		b := e.backend(spec)
		tag, _, _, _ := components.AlloyDBPgAuditBuild("POSTGRES_16")
		if b.Image != tag || b.PullPolicy != "Never" || !strings.HasPrefix(tag, "dev.local/cloudburrow-alloydb-postgres:16-pgaudit16.0-") {
			t.Errorf("%s: image %s (%s)", v, b.Image, b.PullPolicy)
		}
		args := strings.Join(b.Args, " ")
		if !strings.Contains(args, "-c shared_preload_libraries=pg_cron,pgaudit,pg_stat_statements,auto_explain") {
			t.Errorf("%s: args %q", v, args)
		}
	}
	if len(built) != 1 {
		t.Errorf("built %v, want POSTGRES_16 once", built)
	}
	spec.Omni = &alloydb.OmniAcceptance{AcceptedBy: "dev", AcceptedAt: "2026-11-24T00:00:00Z", Via: alloydb.OmniViaFlag}
	if b := e.backend(spec); b.Image != components.AlloyDBOmni16Image || !strings.Contains(strings.Join(b.Args, " "), ",pgaudit") {
		t.Errorf("Omni: %s %v", b.Image, b.Args)
	}
}

// Every AlloyDB version has a pgAudit release, Google's, from its own
// pinned image.
func TestAlloyDBPgAuditReleases2278(t *testing.T) {
	want := map[string]string{"POSTGRES_14": "1.6.1", "POSTGRES_15": "1.7.0", "POSTGRES_16": "16.0", "POSTGRES_17": "17.0", "POSTGRES_18": "18.0"}
	for v, rel := range want {
		tag, base, args, ok := components.AlloyDBPgAuditBuild(v)
		if !ok || base != components.CloudSQLVersionImages[v] || !strings.Contains(tag, "-pgaudit"+rel+"-") || len(args) != 3 {
			t.Errorf("%s: %s %s %v %v", v, tag, base, args, ok)
		}
	}
	if _, _, _, ok := components.AlloyDBPgAuditBuild("POSTGRES_9_6"); ok {
		t.Error("POSTGRES_9_6 has no AlloyDB pgAudit")
	}
}

// TestAlloyDBPgAuditPrebuilt3331: with CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES
// (CI's AlloyDB parts) a server with alloydb.enable_pgaudit runs the
// pgAudit image tools/alloydbimages builds over its version's plv8 and
// rdkit image, loaded, never built at test time (#3331: main run
// 50855942941's alloydbmetrics 7/8 built it, apk add found no packages,
// and both pgAudit tests got a bare "internal error"); one not in Docker
// fails the start with FailedPrecondition naming the variable, and each
// start looks again. Without the variable a build that fails is
// Unavailable, saying why, and the next start builds again.
func TestAlloyDBPgAuditPrebuilt3331(t *testing.T) {
	ext, _, _ := components.AlloyDBExtBuild("POSTGRES_16")
	gis, _, _ := components.AlloyDBPostGISBuild("POSTGRES_16", ext)
	rdkit, _ := components.AlloyDBRDKitBuild("")
	chem, _, _ := components.AlloyDBPLV8RDKitBuild("POSTGRES_16", gis, rdkit)
	want, _, _, _ := components.AlloyDBPgAuditBuildFrom("POSTGRES_16", chem)
	spec := alloydb.ServerSpec{Server: "alloydb-a", Version: "POSTGRES_16", Flags: map[string]string{"alloydb.enable_pgaudit": "on"}}

	e := newAlloyDBEngine(config.Config{}, nil)
	e.prebuilt = true
	e.ext = map[string]string{"POSTGRES_16": chem}
	there := false
	looked, loaded := []string{}, []string{}
	e.prebuiltImage = func(_ context.Context, tag string) error {
		looked = append(looked, tag)
		if !there {
			return alloyDBNotPrebuilt(tag)
		}
		return nil
	}
	e.loadImage = func(_ context.Context, tag string) error {
		loaded = append(loaded, tag)
		return nil
	}
	for i := 0; i < 2; i++ {
		err := e.ensurePgAudit(context.Background(), spec)
		if e := apierror.From(err); err == nil || e.Code != codes.FailedPrecondition || !strings.Contains(e.Message, alloyDBPrebuiltEnv) ||
			!strings.Contains(e.Message, want) || !strings.Contains(e.Message, "POSTGRES_16") {
			t.Errorf("not loaded, start %d: %v, want FailedPrecondition naming %s, the image and the version", i+1, err, alloyDBPrebuiltEnv)
		}
	}
	if len(looked) != 2 || len(loaded) != 0 || e.pgauditImage("POSTGRES_16") != "" {
		t.Errorf("not loaded: looked for %v, loaded %v, the server runs %q", looked, loaded, e.pgauditImage("POSTGRES_16"))
	}
	there = true
	if err := e.ensurePgAudit(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if looked[len(looked)-1] != want || len(loaded) != 1 || loaded[0] != want || e.pgauditImage("POSTGRES_16") != want {
		t.Errorf("loaded: looked for %v, loaded %v, the server runs %q; want %s", looked, loaded, e.pgauditImage("POSTGRES_16"), want)
	}
	if b := e.backend(spec); b.Image != want || b.PullPolicy != "Never" {
		t.Errorf("the server's image %s (%s), want %s", b.Image, b.PullPolicy, want)
	}

	// A developer's instance builds it; a build that fails is Unavailable.
	e = newAlloyDBEngine(config.Config{}, nil)
	builds := 0
	e.buildPgAudit = func(context.Context, string) (string, error) {
		builds++
		return "", errors.New("docker build: exit status 1\nbuild-base (no such package)")
	}
	for i := 0; i < 2; i++ {
		err := e.ensurePgAudit(context.Background(), spec)
		if e := apierror.From(err); err == nil || e.Code != codes.Unavailable || !strings.Contains(e.Message, "POSTGRES_16") ||
			!strings.Contains(e.Message, "build-base (no such package)") {
			t.Errorf("a failed build, start %d: %v, want Unavailable saying why", i+1, err)
		}
	}
	if builds != 2 {
		t.Errorf("%d builds, want one a start", builds)
	}
}
