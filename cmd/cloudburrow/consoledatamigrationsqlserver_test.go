package main

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/service/datamigration"
)

// sqlServerDMSBackend serves SQL Server migrations from a fixed bucket: a
// full backup and a final log backup of crm.
type sqlServerDMSBackend struct {
	unreachableDMSBackend
	ssmu  sync.Mutex
	state map[string]string
}

func (*sqlServerDMSBackend) Existing(_ context.Context, t datamigration.Target) (string, error) {
	return "SQLSERVER_2022_STANDARD", nil
}

func (*sqlServerDMSBackend) ListBackupObjects(_ context.Context, bucket, prefix string) ([]string, error) {
	var out []string
	for _, n := range []string{"crm/full/crm.1700000000.bak", "crm/log/crm.1700000100.trn.final"} {
		if strings.HasPrefix(n, prefix) {
			out = append(out, n)
		}
	}
	return out, nil
}

func (b *sqlServerDMSBackend) TargetDatabases(context.Context, datamigration.Target) ([]string, error) {
	b.ssmu.Lock()
	defer b.ssmu.Unlock()
	var out []string
	for d := range b.state {
		out = append(out, d)
	}
	return out, nil
}

func (b *sqlServerDMSBackend) RestoreBackup(_ context.Context, _ datamigration.Target, r datamigration.BackupRestore) (datamigration.BackupSet, error) {
	b.ssmu.Lock()
	defer b.ssmu.Unlock()
	if r.RecoveryOnly {
		b.state[r.Database] = "ONLINE"
		return datamigration.BackupSet{}, nil
	}
	b.state[r.Database] = "RESTORING"
	return datamigration.BackupSet{Kind: r.Kind, FirstLSN: "1", LastLSN: "2"}, nil
}

func (b *sqlServerDMSBackend) DropDatabase(_ context.Context, _ datamigration.Target, db string) error {
	b.ssmu.Lock()
	defer b.ssmu.Unlock()
	delete(b.state, db)
	return nil
}

// TestConsoleDataMigrationSQLServer (#2257): a SQL Server source (its
// backups' bucket) and a Cloud SQL for SQL Server destination are created
// from the Connection profiles form; the Create migration job form offers
// them with the SQL Server fields; the job is started, its Databases tab
// shows crm ready to promote, Promote of the checked database brings it
// online and completes the job.
func TestConsoleDataMigrationSQLServer(t *testing.T) {
	ctx := context.Background()
	const project = "dms-console-ss"
	be := &sqlServerDMSBackend{state: map[string]string{}}
	api, err := datamigration.NewServer("", datamigration.Options{Backend: be, CloudSQL: true, Poll: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	svc := &dataMigrationService{api: api}
	profiles, jobs := dmsProfilesProvider{svc: svc}, dmsJobsProvider{svc: svc}
	_, pf := profiles.CreateForm()
	src, err := profiles.Create(ctx, project, formDefaults(pf, map[string]string{"kind": "sqlserver", "profileId": "ss-src", "gcsBucket": "gs://backups/prod"}))
	if err != nil {
		t.Fatalf("the SQL Server source: %v", err)
	}
	d, _ := profiles.Detail(ctx, project, []string{src})
	if text := consoleDetailText(d); !strings.Contains(text, "backups") || !strings.Contains(text, "prod/") || !strings.Contains(text, "SQL Server") {
		t.Errorf("the source's page: %s", text)
	}
	dst, err := profiles.Create(ctx, project, formDefaults(pf, map[string]string{"kind": "cloudsql-sqlserver", "profileId": "ss-dst", "ssInstance": "mssql", "ssPassword": "pw"}))
	if err != nil {
		t.Fatalf("the SQL Server destination: %v", err)
	}
	d, _ = profiles.Detail(ctx, project, []string{dst})
	if text := consoleDetailText(d); !strings.Contains(text, "Cloud SQL for SQL Server") || !strings.Contains(text, "mssql") {
		t.Errorf("the destination's page: %s", text)
	}
	// Edit moves the source's prefix.
	if err := profiles.ActAt(ctx, project, []string{src}, "edit", map[string]string{"gcsBucket": "backups", "gcsPrefix": ""}); err != nil {
		t.Fatalf("edit: %v", err)
	}
	jf := jobs.CreateFormFor(ctx, project)
	var srcOffered, dstOffered bool
	for _, f := range jf {
		for _, o := range f.Options {
			srcOffered = srcOffered || (f.Name == "source" && o == src)
			dstOffered = dstOffered || (f.Name == "destination" && o == dst)
		}
	}
	if !srcOffered || !dstOffered {
		t.Fatalf("the job form offers the source %v and destination %v", srcOffered, dstOffered)
	}
	if _, err := jobs.Create(ctx, project, formDefaults(jf, map[string]string{"sourceEngine": "SQLSERVER", "jobId": "bad", "source": src, "destination": dst,
		"ssDatabases": "crm", "ssEncrypted": `[{"database":"shop","encryptionOptions":{}}]`})); err == nil {
		t.Error("an encrypted database not migrated was accepted")
	}
	job, err := jobs.Create(ctx, project, formDefaults(jf, map[string]string{"sourceEngine": "SQLSERVER", "jobId": "ss", "source": src, "destination": dst,
		"ssDatabases": "crm", "ssDiff": "true", "startNow": "true"}))
	if err != nil {
		t.Fatalf("the SQL Server job: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	var text string
	for time.Now().Before(deadline) {
		d, _ = jobs.Detail(ctx, project, []string{job})
		if text = consoleDetailText(d); strings.Contains(text, "Ready to promote") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(text, "Ready to promote") || !strings.Contains(text, dmsSQLServerPattern) {
		t.Errorf("the job's page: %s", text)
	}
	var rows []string
	for _, s := range d.Sections {
		if s.ID != "objects" {
			continue
		}
		for _, r := range s.Listing.Items {
			rows = append(rows, r.Name+" "+r.Fields["Status"]+" "+r.Fields["Phase"]+" "+r.Fields["Last backup restored"])
		}
	}
	if len(rows) != 1 || rows[0] != "crm RUNNING READY_FOR_PROMOTE crm.1700000100.trn.final" {
		t.Errorf("the Databases tab: %q", rows)
	}
	promote := false
	for _, a := range jobs.DetailActions(ctx, project, []string{job}) {
		if a.ID == "promote" {
			promote = a.Unavailable == ""
		}
		if a.ID == "fetchObjects" || a.ID == dmsActSSHScript || a.ID == "demote" {
			t.Errorf("a SQL Server job offers %s", a.ID)
		}
	}
	if !promote {
		t.Error("Promote is unavailable on a job ready to promote")
	}
	if err := jobs.ActAt(ctx, project, []string{job}, "promotedbs", map[string]string{dmsDatabasesField: "crm\n"}); err != nil {
		t.Fatalf("promote crm: %v", err)
	}
	be.ssmu.Lock()
	st := be.state["crm"]
	be.ssmu.Unlock()
	if st != "ONLINE" {
		t.Errorf("crm after Promote: %s", st)
	}
	d, _ = jobs.Detail(ctx, project, []string{job})
	if text := consoleDetailText(d); !strings.Contains(text, "Completed") && !strings.Contains(text, "COMPLETED") {
		t.Errorf("the job after Promote: %s", text)
	}
}
