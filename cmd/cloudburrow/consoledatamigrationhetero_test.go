package main

import (
	"context"
	"strings"
	"testing"
	"time"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"

	"github.com/cloudburrow/cloudburrow/internal/service/datamigration"
)

type pgExistingDMSBackend struct{ unreachableDMSBackend }

func (*pgExistingDMSBackend) Existing(context.Context, datamigration.Target) (string, error) {
	return "POSTGRES_16", nil
}

// TestConsoleDataMigrationHeterogeneous (#2257 round 7): a SQL Server
// source at a host is created from the Connection profiles form and its
// page shows its host and database; the workspace offers Seed from the
// source; the Create migration job form, with PostgreSQL as the
// destination engine, offers the committed SQL Server workspace, and the
// job it creates shows its workspace, commit and settings.
func TestConsoleDataMigrationHeterogeneous(t *testing.T) {
	ctx := context.Background()
	const project = "dms-console-hs"
	api, err := datamigration.NewServer("", datamigration.Options{Backend: &pgExistingDMSBackend{}, CloudSQL: true, Poll: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	svc := &dataMigrationService{api: api}
	profiles, jobs, cws := dmsProfilesProvider{svc: svc}, dmsJobsProvider{svc: svc}, dmsConversionProvider{svc: svc}
	_, pf := profiles.CreateForm()
	src, err := profiles.Create(ctx, project, formDefaults(pf, map[string]string{"kind": "sqlserver-host", "profileId": "hs-src",
		"msHost": "10.0.0.9", "ssUsername": "sa", "ssPassword": "pw", "msDatabase": "shop"}))
	if err != nil {
		t.Fatalf("the SQL Server source: %v", err)
	}
	d, _ := profiles.Detail(ctx, project, []string{src})
	if text := consoleDetailText(d); !strings.Contains(text, "10.0.0.9") || !strings.Contains(text, "shop") || !strings.Contains(text, "1433") {
		t.Errorf("the source's page: %s", text)
	}
	if _, err := profiles.Create(ctx, project, formDefaults(pf, map[string]string{"kind": "sqlserver-host", "profileId": "hs-nodb",
		"msHost": "10.0.0.9", "ssUsername": "sa", "ssPassword": "pw"})); err == nil {
		t.Error("a source without its database was created")
	}
	dst, err := profiles.Create(ctx, project, formDefaults(pf, map[string]string{"kind": "cloudsql-existing", "profileId": "hs-dst",
		"existingId": "pg1", "existingEngine": "postgresql"}))
	if err != nil {
		t.Fatalf("the destination: %v", err)
	}
	parent := "projects/" + project + "/locations/us-central1"
	ws := parent + "/conversionWorkspaces/cw"
	if err := dmsWait(api)(api.CreateConversionWorkspace(ctx, &dmspb.CreateConversionWorkspaceRequest{Parent: parent, ConversionWorkspaceId: "cw",
		ConversionWorkspace: &dmspb.ConversionWorkspace{Source: &dmspb.DatabaseEngineInfo{Engine: dmspb.DatabaseEngine(3), Version: "2022"},
			Destination: &dmspb.DatabaseEngineInfo{Engine: dmspb.DatabaseEngine_POSTGRESQL, Version: "16"}}})); err != nil {
		t.Fatal(err)
	}
	seed := false
	for _, a := range cws.DetailActions(ctx, project, []string{ws}) {
		if a.ID == "seedSource" {
			seed = a.Unavailable == "" && len(a.Fields) > 0 && len(a.Fields[0].Options) == 1 && a.Fields[0].Options[0] == src
		}
	}
	if !seed {
		t.Error("the workspace does not offer Seed from the source")
	}
	if err := dmsWait(api)(api.CommitConversionWorkspace(ctx, &dmspb.CommitConversionWorkspaceRequest{Name: ws})); err != nil {
		t.Fatal(err)
	}
	jf := jobs.CreateFormFor(ctx, project)
	offered := false
	for _, f := range jf {
		if f.Name == "conversionWorkspace" {
			offered = len(f.Options) == 1 && f.Options[0] == ws
		}
	}
	if !offered {
		t.Fatal("the job form does not offer the committed workspace")
	}
	job, err := jobs.Create(ctx, project, formDefaults(jf, map[string]string{"sourceEngine": "SQLSERVER", "destinationEngine": "POSTGRESQL",
		"jobId": "hs", "source": src, "destination": dst, "conversionWorkspace": ws, "hsFilter": `parentEntity="dbo"`, "hsTimeout": "60"}))
	if err != nil {
		t.Fatalf("the job: %v", err)
	}
	d, _ = jobs.Detail(ctx, project, []string{job})
	text := consoleDetailText(d)
	for _, want := range []string{ws, `parentEntity="dbo"`, "shop", "60s", "128", "Managed by Database Migration Service"} {
		if !strings.Contains(text, want) {
			t.Errorf("the job's page lacks %q: %s", want, text)
		}
	}
	for _, a := range jobs.DetailActions(ctx, project, []string{job}) {
		if a.ID == "demote" {
			t.Error("a heterogeneous job offers Demote destination")
		}
	}
}
