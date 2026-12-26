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

// TestAlloyDBBackendML2285: a PostgreSQL server runs its version's
// google_ml_integration image, built once per version (over pgAudit's
// image when the server runs that), with the model gateway's settings; a
// build that fails fails the start with Unavailable and is tried again at
// the next start (#3335: Google ships the extension on every instance, so
// a server never starts without it); an Omni server keeps Omni's image and
// its own extension.
func TestAlloyDBBackendML2285(t *testing.T) {
	e := newAlloyDBEngine(config.Config{}, nil)
	e.mlGateway = "http://cloudburrow-host.ns.svc.cluster.local:24001/tok"
	built := []string{}
	e.buildML = func(_ context.Context, v, base string) (string, error) {
		built = append(built, v+"@"+base)
		if v == "POSTGRES_15" {
			return "", errors.New("no compiler")
		}
		tag, _, _ := components.AlloyDBMLBuild(v, base)
		return tag, nil
	}
	e.buildPgAudit = func(_ context.Context, v string) (string, error) {
		tag, _, _, _ := components.AlloyDBPgAuditBuild(v)
		return tag, nil
	}
	spec := alloydb.ServerSpec{Server: "alloydb-abc", Version: "POSTGRES_16", Project: "p", Location: "us-central1", Flags: map[string]string{}, CPUs: 32}
	for i := 0; i < 2; i++ {
		if err := e.ensureML(context.Background(), spec); err != nil {
			t.Fatal(err)
		}
	}
	b := e.backend(spec)
	tag, _, _ := components.AlloyDBMLBuild("POSTGRES_16", components.CloudSQLPostgres16Image)
	args := strings.Join(b.Args, " ")
	if b.Image != tag || b.PullPolicy != "Never" || !strings.Contains(args, "-c cloudburrow.ml_gateway="+e.mlGateway+"/servers/alloydb-abc ") ||
		!strings.Contains(args, "-c cloudburrow.ml_server=alloydb-abc") || !strings.Contains(args, "-c cloudburrow.ml_project=p") ||
		!strings.Contains(args, "-c cloudburrow.ml_location=us-central1") || !strings.Contains(args, "-c cloudburrow.ml_vcpus=32") || !strings.Contains(args, "pg_stat_statements") {
		t.Errorf("POSTGRES_16: %s %q", b.Image, args)
	}
	spec.Flags = map[string]string{"alloydb.enable_pgaudit": "on"}
	if err := e.ensurePgAudit(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if err := e.ensureML(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	b = e.backend(spec)
	if !strings.Contains(b.Image, ":16-pgaudit-ml1.6.5-") || !strings.Contains(strings.Join(b.Args, " "), "pgaudit") {
		t.Errorf("POSTGRES_16 with pgAudit: %s %v", b.Image, b.Args)
	}
	spec15 := alloydb.ServerSpec{Server: "alloydb-def", Version: "POSTGRES_15", Flags: map[string]string{}}
	for i := 0; i < 2; i++ {
		err := e.ensureML(context.Background(), spec15)
		if e := apierror.From(err); err == nil || e.Code != codes.Unavailable || !strings.Contains(e.Message, "POSTGRES_15") ||
			!strings.Contains(e.Message, "no compiler") {
			t.Errorf("a failed build, start %d: %v, want Unavailable saying why", i+1, err)
		}
	}
	if img := e.mlImage("POSTGRES_15", false); img != "" {
		t.Errorf("a failed build: the server runs %s", img)
	}
	if len(built) != 4 || !strings.HasPrefix(built[1], "POSTGRES_16@dev.local/") || built[3] != built[2] {
		t.Errorf("built %v", built)
	}
	omni := alloydb.ServerSpec{Server: "alloydb-o", Version: "POSTGRES_16", Flags: map[string]string{},
		Omni: &alloydb.OmniAcceptance{AcceptedBy: "dev", AcceptedAt: "2026-11-24T00:00:00Z", Via: alloydb.OmniViaFlag}}
	if err := e.ensureML(context.Background(), omni); err != nil {
		t.Fatal(err)
	}
	if b := e.backend(omni); b.Image != components.AlloyDBOmni16Image || strings.Contains(strings.Join(b.Args, " "), "cloudburrow.ml_") {
		t.Errorf("Omni: %s %v", b.Image, b.Args)
	}
	if len(built) != 4 {
		t.Errorf("Omni built %v", built)
	}
}

// TestAlloyDBMLPrebuilt3335: with CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES (CI's
// AlloyDB parts) every server runs the google_ml_integration image
// tools/alloydbimages builds over its version's plv8 and rdkit image (or
// over its pgAudit image, with alloydb.enable_pgaudit), loaded, never built
// at test time (#3335: every part built it from Alpine's packages, and a
// failure was only logged, leaving the server without the extension); one
// not in Docker fails the start with FailedPrecondition naming the
// variable, and each start looks again. Start itself fails, so the
// operation says why. Without the variable a build that fails is
// Unavailable, saying why, and the next start builds again.
func TestAlloyDBMLPrebuilt3335(t *testing.T) {
	ext, _, _ := components.AlloyDBExtBuild("POSTGRES_17")
	gis, _, _ := components.AlloyDBPostGISBuild("POSTGRES_17", ext)
	rdkit, _ := components.AlloyDBRDKitBuild("")
	chem, _, _ := components.AlloyDBPLV8RDKitBuild("POSTGRES_17", gis, rdkit)
	audit, _, _, _ := components.AlloyDBPgAuditBuildFrom("POSTGRES_17", chem)
	want, _, _ := components.AlloyDBMLBuild("POSTGRES_17", chem)
	wantAudit, _, _ := components.AlloyDBMLBuild("POSTGRES_17", audit)
	if want == wantAudit || !strings.Contains(want, ":17-ext-ml") || !strings.Contains(wantAudit, ":17-pgaudit-ml") {
		t.Fatalf("the ML images' tags: %s and %s", want, wantAudit)
	}
	spec := alloydb.ServerSpec{Server: "alloydb-a", Version: "POSTGRES_17", Flags: map[string]string{}}

	e := newAlloyDBEngine(config.Config{}, nil)
	e.prebuilt = true
	e.mlGateway = "http://cloudburrow-host.ns.svc.cluster.local:24001/tok"
	e.ext = map[string]string{"POSTGRES_17": chem}
	there := map[string]bool{}
	looked, loaded := []string{}, []string{}
	e.prebuiltImage = func(_ context.Context, tag string) error {
		looked = append(looked, tag)
		if !there[tag] {
			return alloyDBNotPrebuilt(tag)
		}
		return nil
	}
	e.loadImage = func(_ context.Context, tag string) error {
		loaded = append(loaded, tag)
		return nil
	}
	for i := 0; i < 2; i++ {
		err := e.ensureML(context.Background(), spec)
		if e := apierror.From(err); err == nil || e.Code != codes.FailedPrecondition || !strings.Contains(e.Message, alloyDBPrebuiltEnv) ||
			!strings.Contains(e.Message, want) || !strings.Contains(e.Message, "POSTGRES_17") || !strings.Contains(e.Message, "google_ml_integration") {
			t.Errorf("not loaded, start %d: %v, want FailedPrecondition naming %s, the image and the version", i+1, err, alloyDBPrebuiltEnv)
		}
	}
	if len(looked) != 2 || len(loaded) != 0 || e.mlImage("POSTGRES_17", false) != "" {
		t.Errorf("not loaded: looked for %v, loaded %v, the server runs %q", looked, loaded, e.mlImage("POSTGRES_17", false))
	}
	// Start fails before the server's pod is applied (e.inst is nil here,
	// so reaching it would panic), with the same status.
	if err := e.Start(context.Background(), spec); apierror.From(err).Code != codes.FailedPrecondition {
		t.Errorf("Start, not loaded: %v, want FailedPrecondition", err)
	}

	there[want] = true
	if err := e.ensureML(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if looked[len(looked)-1] != want || len(loaded) != 1 || loaded[0] != want || e.mlImage("POSTGRES_17", false) != want {
		t.Errorf("loaded: looked for %v, loaded %v, the server runs %q; want %s", looked, loaded, e.mlImage("POSTGRES_17", false), want)
	}
	if b := e.backend(spec); b.Image != want || b.PullPolicy != "Never" || !strings.Contains(strings.Join(b.Args, " "), "cloudburrow.ml_gateway=") {
		t.Errorf("the server's image %s (%s), want %s with the gateway", b.Image, b.PullPolicy, want)
	}

	// With pgAudit: the ML image over the pgAudit image, also prebuilt.
	auditSpec := spec
	auditSpec.Flags = map[string]string{"alloydb.enable_pgaudit": "on"}
	there[audit] = true
	if err := e.ensurePgAudit(context.Background(), auditSpec); err != nil {
		t.Fatal(err)
	}
	if err := e.ensureML(context.Background(), auditSpec); apierror.From(err).Code != codes.FailedPrecondition || !strings.Contains(err.Error(), wantAudit) {
		t.Errorf("pgAudit's ML image not loaded: %v, want FailedPrecondition naming %s", err, wantAudit)
	}
	there[wantAudit] = true
	if err := e.ensureML(context.Background(), auditSpec); err != nil {
		t.Fatal(err)
	}
	if b := e.backend(auditSpec); b.Image != wantAudit || loaded[len(loaded)-1] != wantAudit {
		t.Errorf("with pgAudit: the server's image %s, loaded %v; want %s", b.Image, loaded, wantAudit)
	}

	// A load that fails is FailedPrecondition too, saying so.
	e = newAlloyDBEngine(config.Config{}, nil)
	e.prebuilt = true
	e.ext = map[string]string{"POSTGRES_17": chem}
	e.prebuiltImage = func(context.Context, string) error { return nil }
	e.loadImage = func(context.Context, string) error { return errors.New("kind load: no space left") }
	if err := e.ensureML(context.Background(), spec); apierror.From(err).Code != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), "no space left") {
		t.Errorf("a failed load: %v", err)
	}

	// A developer's instance builds it; a build that fails is Unavailable
	// with the build's output, and the next start builds again.
	e = newAlloyDBEngine(config.Config{}, nil)
	e.ext = map[string]string{"POSTGRES_17": chem}
	builds := 0
	e.buildML = func(_ context.Context, v, base string) (string, error) {
		builds++
		if builds < 3 {
			return "", errors.New("docker build: exit status 1\nERROR: unable to select packages: curl-dev (no such package)")
		}
		tag, _, _ := components.AlloyDBMLBuild(v, base)
		return tag, nil
	}
	for i := 0; i < 2; i++ {
		err := e.ensureML(context.Background(), spec)
		if e := apierror.From(err); err == nil || e.Code != codes.Unavailable || !strings.Contains(e.Message, "POSTGRES_17") ||
			!strings.Contains(e.Message, "curl-dev (no such package)") {
			t.Errorf("a failed build, start %d: %v, want Unavailable saying why", i+1, err)
		}
	}
	if err := e.ensureML(context.Background(), spec); err != nil || builds != 3 || e.mlImage("POSTGRES_17", false) != want {
		t.Errorf("the third start: %v after %d builds, the server runs %q; want %s", err, builds, e.mlImage("POSTGRES_17", false), want)
	}
}
