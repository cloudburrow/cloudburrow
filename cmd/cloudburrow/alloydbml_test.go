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

// TestAlloyDBBackendML2285: a PostgreSQL server runs its version's
// google_ml_integration image, built once per version (over pgAudit's
// image when the server runs that), with the model gateway's settings; a
// build that fails leaves the server on its own image and is not retried;
// an Omni server keeps Omni's image and its own extension.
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
		e.ensureML(context.Background(), spec)
	}
	b := e.backend(spec)
	tag, _, _ := components.AlloyDBMLBuild("POSTGRES_16", components.CloudSQLPostgres16Image)
	args := strings.Join(b.Args, " ")
	if b.Image != tag || b.PullPolicy != "Never" || !strings.Contains(args, "-c cloudburrow.ml_gateway="+e.mlGateway) ||
		!strings.Contains(args, "-c cloudburrow.ml_server=alloydb-abc") || !strings.Contains(args, "-c cloudburrow.ml_project=p") ||
		!strings.Contains(args, "-c cloudburrow.ml_location=us-central1") || !strings.Contains(args, "-c cloudburrow.ml_vcpus=32") || !strings.Contains(args, "pg_stat_statements") {
		t.Errorf("POSTGRES_16: %s %q", b.Image, args)
	}
	spec.Flags = map[string]string{"alloydb.enable_pgaudit": "on"}
	if err := e.ensurePgAudit(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	e.ensureML(context.Background(), spec)
	b = e.backend(spec)
	if !strings.Contains(b.Image, ":16-pgaudit-ml1.6.5-") || !strings.Contains(strings.Join(b.Args, " "), "pgaudit") {
		t.Errorf("POSTGRES_16 with pgAudit: %s %v", b.Image, b.Args)
	}
	spec15 := alloydb.ServerSpec{Server: "alloydb-def", Version: "POSTGRES_15", Flags: map[string]string{}}
	e.ensureML(context.Background(), spec15)
	e.ensureML(context.Background(), spec15)
	if b := e.backend(spec15); b.Image != components.CloudSQLVersionImages["POSTGRES_15"] || strings.Contains(strings.Join(b.Args, " "), "cloudburrow.ml_") {
		t.Errorf("a failed build: %s %v", b.Image, b.Args)
	}
	if len(built) != 3 || !strings.HasPrefix(built[1], "POSTGRES_16@dev.local/") {
		t.Errorf("built %v", built)
	}
	omni := alloydb.ServerSpec{Server: "alloydb-o", Version: "POSTGRES_16", Flags: map[string]string{},
		Omni: &alloydb.OmniAcceptance{AcceptedBy: "dev", AcceptedAt: "2026-11-24T00:00:00Z", Via: alloydb.OmniViaFlag}}
	e.ensureML(context.Background(), omni)
	if b := e.backend(omni); b.Image != components.AlloyDBOmni16Image || strings.Contains(strings.Join(b.Args, " "), "cloudburrow.ml_") {
		t.Errorf("Omni: %s %v", b.Image, b.Args)
	}
	if len(built) != 3 {
		t.Errorf("Omni built %v", built)
	}
}
