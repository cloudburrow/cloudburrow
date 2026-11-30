package main

import (
	"context"
	"strings"
	"testing"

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
