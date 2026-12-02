package main

import (
	"context"
	"strings"
	"sync"
	"testing"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/datamigration"
)

// unreachableDMSBackend creates destinations and reaches no source: every
// source query is refused as a connection the source did not answer.
type unreachableDMSBackend struct {
	mu      sync.Mutex
	created []string
	deleted []string
}

func (b *unreachableDMSBackend) CreateCloudSQL(_ context.Context, t datamigration.Target, _ *dmspb.CloudSqlSettings, _ datamigration.Source) (datamigration.CloudSQLAddresses, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.created = append(b.created, t.ID)
	return datamigration.CloudSQLAddresses{PublicIP: "172.18.0.9"}, nil
}

func (b *unreachableDMSBackend) CreateAlloyDB(_ context.Context, t datamigration.Target, _ *dmspb.AlloyDbSettings) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.created = append(b.created, t.ID)
	return "POSTGRES_16", nil
}

func (b *unreachableDMSBackend) Delete(_ context.Context, t datamigration.Target) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.deleted = append(b.deleted, t.ID)
	return nil
}

func (*unreachableDMSBackend) QuerySource(context.Context, datamigration.Target, datamigration.Source, string, string) ([][]string, error) {
	return nil, &datamigration.ConnError{Msg: "could not connect to server: Connection refused"}
}

func (*unreachableDMSBackend) QueryTarget(context.Context, datamigration.Target, string, string) ([][]string, error) {
	return nil, nil
}

func (*unreachableDMSBackend) VerifyPhysical(context.Context, datamigration.Target, datamigration.Source, string) ([]datamigration.PhysicalIssue, error) {
	return nil, &datamigration.ConnError{Msg: "connection refused"}
}

func (*unreachableDMSBackend) Migrate(context.Context, datamigration.Target, datamigration.Source, datamigration.Migration) error {
	return nil
}
func (*unreachableDMSBackend) Existing(context.Context, datamigration.Target) (string, error) {
	return "POSTGRES_16", nil
}
func (*unreachableDMSBackend) Demote(context.Context, datamigration.Target, datamigration.Source) error {
	return nil
}
func (*unreachableDMSBackend) Release(context.Context, datamigration.Source) error     { return nil }
func (*unreachableDMSBackend) Pause(context.Context, datamigration.Target, bool) error { return nil }
func (*unreachableDMSBackend) PromoteDatabases(context.Context, datamigration.Target, []string) error {
	return nil
}
func (*unreachableDMSBackend) ResetDatabases(context.Context, datamigration.Target, []string) error {
	return nil
}
func (*unreachableDMSBackend) Promote(context.Context, datamigration.Target) error { return nil }
func (*unreachableDMSBackend) Reset(context.Context, datamigration.Target, datamigration.Source, []string) error {
	return nil
}

func formDefaults(fields []console.Field, over map[string]string) map[string]string {
	v := map[string]string{}
	for _, f := range fields {
		v[f.Name] = f.Default
	}
	for k, x := range over {
		v[k] = x
	}
	return v
}

// TestConsoleDataMigration (#2252): the Database Migration Service pages
// through their providers: a PostgreSQL source and a Cloud SQL destination
// profile are created and listed with their role, engine and host; the
// Create migration job form offers them as source and destination; the
// job is listed and opened, Test shows the source's refusal, Edit renames
// it, Start is offered only before it runs, Resume and Promote are not;
// Delete removes the job and the destination's profile; a private
// connection is created with a /29, a /28 refused, and deleted; the
// Conversion workspaces page says it is not served; AlloyDB's and Cloud
// SQL's pages carry Migrate only when the service runs.
func TestConsoleDataMigration(t *testing.T) {
	ctx := context.Background()
	const project = "dms-console"
	be := &unreachableDMSBackend{}
	api, err := datamigration.NewServer("", datamigration.Options{Backend: be, CloudSQL: true, AlloyDB: true,
		StaticIPs: func() []string { return []string{"172.18.0.2"} }})
	if err != nil {
		t.Fatal(err)
	}
	svc := &dataMigrationService{api: api}
	profiles, jobs, private := dmsProfilesProvider{svc: svc}, dmsJobsProvider{svc: svc}, dmsPrivateProvider{svc: svc}

	_, pf := profiles.CreateForm()
	src, err := profiles.Create(ctx, project, formDefaults(pf, map[string]string{"kind": "postgresql", "profileId": "pg-src",
		"displayName": "Orders source", "host": "10.1.2.3", "port": "5432", "username": "postgres", "password": "pw"}))
	if err != nil {
		t.Fatalf("create the source profile: %v", err)
	}
	fields := profiles.CreateFormFor(ctx, project)
	offered := false
	for _, f := range fields {
		if f.Name == "sourceId" {
			for _, o := range f.Options {
				offered = offered || o == src
			}
		}
	}
	if !offered {
		t.Error("the Cloud SQL destination form does not offer the source profile")
	}
	dst, err := profiles.Create(ctx, project, formDefaults(fields, map[string]string{"kind": "cloudsql", "profileId": "pg-dst",
		"sourceId": src, "version": "POSTGRES_16", "rootPassword": "Root-pass1"}))
	if err != nil {
		t.Fatalf("create the destination profile: %v", err)
	}
	if len(be.created) != 1 || be.created[0] != "pg-dst" {
		t.Errorf("the destination's Cloud SQL instance: %v", be.created)
	}
	l, err := profiles.List(ctx, project)
	if err != nil || len(l.Items) != 2 {
		t.Fatalf("Connection profiles = %+v, %v", l, err)
	}
	for _, r := range l.Items {
		want := map[string]string{"Role": "Source", "Hostname:Port": "10.1.2.3:5432"}
		if r.Name == dst {
			want = map[string]string{"Role": "Destination"}
		}
		for k, v := range want {
			if r.Fields[k] != v {
				t.Errorf("%s: %s = %q, want %q", r.Name, k, r.Fields[k], v)
			}
		}
		if !strings.Contains(r.Fields["Database engine"], "PostgreSQL") {
			t.Errorf("%s: engine %q", r.Name, r.Fields["Database engine"])
		}
	}

	jf := jobs.CreateFormFor(ctx, project)
	for _, f := range jf {
		if f.Name == "source" && (len(f.Options) != 1 || f.Options[0] != src) {
			t.Errorf("the job form's sources: %v", f.Options)
		}
		if f.Name == "destination" && (len(f.Options) != 1 || f.Options[0] != dst) {
			t.Errorf("the job form's destinations: %v", f.Options)
		}
	}
	job, err := jobs.Create(ctx, project, formDefaults(jf, map[string]string{"jobId": "orders", "displayName": "Orders", "source": src, "destination": dst}))
	if err != nil {
		t.Fatalf("Create migration job: %v", err)
	}
	jl, err := jobs.List(ctx, project)
	if err != nil || len(jl.Items) != 1 || jl.Items[0].Fields["Status"] == "" || jl.Items[0].Fields["Type"] == "" ||
		jl.Items[0].Fields["Source"] != "pg-src" || jl.Items[0].Fields["Destination"] != "pg-dst" {
		t.Fatalf("Migration jobs = %+v, %v", jl, err)
	}
	d, err := jobs.Detail(ctx, project, []string{job})
	if err != nil || d.Unavailable != "" || !strings.Contains(consoleDetailText(d), "172.18.0.2") {
		t.Errorf("the job's page = %+v, %v", d, err)
	}
	acts := map[string]console.Action{}
	for _, a := range jobs.DetailActions(ctx, project, []string{job}) {
		acts[a.ID] = a
	}
	if acts["start"].Unavailable != "" || acts["resume"].Unavailable == "" || acts["promote"].Unavailable == "" {
		t.Errorf("a job not started: start %q, resume %q, promote %q", acts["start"].Unavailable, acts["resume"].Unavailable, acts["promote"].Unavailable)
	}
	if err := jobs.ActAt(ctx, project, []string{job}, "verify", nil); err == nil || !strings.Contains(err.Error(), "CONNECTION_FAILURE") {
		t.Errorf("Test job against an unreachable source: %v", err)
	}
	if err := jobs.ActAt(ctx, project, []string{job}, "resume", nil); err == nil {
		t.Error("Resume was allowed on a job not started")
	}
	if err := jobs.ActAt(ctx, project, []string{job}, "edit", map[string]string{"displayName": "Orders v2"}); err != nil {
		t.Fatal(err)
	}
	if jl, _ := jobs.List(ctx, project); jl.Items[0].Fields["Migration job name"] != "Orders v2" {
		t.Errorf("after Edit: %+v", jl.Items[0].Fields)
	}
	if err := jobs.ActAt(ctx, project, []string{job}, "delete", map[string]string{"force": "on"}); err != nil {
		t.Fatal(err)
	}
	if l, _ := profiles.List(ctx, project); len(l.Items) != 1 || l.Items[0].Name != src {
		t.Errorf("profiles after the job's delete: %+v", l.Items)
	}
	if err := profiles.ActAt(ctx, project, []string{src}, "delete", nil); err != nil {
		t.Fatal(err)
	}

	// Full dump method (#2257): Physical based takes Provide your
	// folder as the job's dumpPath, for a MySQL source only.
	mySrc, err := profiles.Create(ctx, project, formDefaults(pf, map[string]string{"kind": "mysql", "profileId": "my-src",
		"host": "10.1.2.4", "port": "3306", "username": "root", "password": "pw"}))
	if err != nil {
		t.Fatal(err)
	}
	myDst, err := profiles.Create(ctx, project, formDefaults(profiles.CreateFormFor(ctx, project), map[string]string{"kind": "cloudsql",
		"profileId": "my-dst", "sourceId": mySrc, "version": "MYSQL_8_0", "rootPassword": "Root-pass1"}))
	if err != nil {
		t.Fatal(err)
	}
	jf = jobs.CreateFormFor(ctx, project)
	method := false
	for _, f := range jf {
		method = method || f.Name == "dumpFolder" && f.ShowWhen == "dumpType=PHYSICAL" && f.Browse == "storage"
	}
	if !method {
		t.Error("the job form has no Provide your folder for Physical based")
	}
	phys, err := jobs.Create(ctx, project, formDefaults(jf, map[string]string{"jobId": "phys", "source": mySrc, "destination": myDst,
		"dumpType": "PHYSICAL", "dumpFolder": "gs://backups/xb", "dumpFlags": "add-locks="}))
	if err != nil {
		t.Fatalf("Create a Physical based job: %v", err)
	}
	if d, err := jobs.Detail(ctx, project, []string{phys}); err != nil || !strings.Contains(consoleDetailText(d), "Physical based") ||
		!strings.Contains(consoleDetailText(d), "gs://backups/xb") {
		t.Errorf("the Physical based job's page = %+v, %v", d, err)
	}
	if err := jobs.ActAt(ctx, project, []string{phys}, "delete", map[string]string{"force": "on"}); err != nil {
		t.Fatal(err)
	}

	_, cf := private.CreateForm()
	vpc := "projects/" + project + "/global/networks/default"
	if _, err := private.Create(ctx, project, formDefaults(cf, map[string]string{"id": "wide", "vpc": vpc, "subnet": "10.20.0.0/28"})); err == nil {
		t.Error("a /28 private connection was created")
	}
	pc, err := private.Create(ctx, project, formDefaults(cf, map[string]string{"id": "peer", "vpc": vpc, "subnet": "10.20.0.0/29"}))
	if err != nil {
		t.Fatal(err)
	}
	if pl, err := private.List(ctx, project); err != nil || len(pl.Items) != 1 || pl.Items[0].Fields["IP range"] != "10.20.0.0/29" {
		t.Errorf("Private connectivity = %+v, %v", pl, err)
	}
	if err := private.Delete(ctx, project, pc); err != nil {
		t.Fatal(err)
	}

	// Conversion workspaces (#2257): created, a rule added and imported,
	// committed and rolled back, and deleted from the page.
	conv := dmsConversionProvider{svc: svc}
	_, cwf := conv.CreateForm()
	cw, err := conv.Create(ctx, project, formDefaults(cwf, map[string]string{"id": "cw", "displayName": "Ora to PG"}))
	if err != nil {
		t.Fatal(err)
	}
	if cl, err := conv.List(ctx, project); err != nil || len(cl.Items) != 1 || cl.Items[0].Fields["Source"] != "Oracle 19" {
		t.Errorf("Conversion workspaces = %+v, %v", cl, err)
	}
	cwPath := []string{cw}
	cwActs := map[string]bool{}
	for _, a := range conv.DetailActions(ctx, project, cwPath) {
		cwActs[a.ID] = true
	}
	for _, want := range []string{"seed", "convert", "apply", "commit", "rollback", "import", "addRule", "deleteRule", "edit", "delete"} {
		if !cwActs[want] {
			t.Errorf("the workspace page has no %s", want)
		}
	}
	if err := conv.ActAt(ctx, project, cwPath, "addRule", map[string]string{"id": "r1", "kind": "Rename", "scope": "Table",
		"entity": "HR.EMP", "value": "employees", "order": "10"}); err != nil {
		t.Fatal(err)
	}
	if err := conv.ActAt(ctx, project, cwPath, "import", map[string]string{"filename": "m.conf", "content": "EXPORT_SCHEMA 1\nSCHEMA HR\nMOVE_TABLES dept:org\n", "autoCommit": "true"}); err != nil {
		t.Fatal(err)
	}
	if err := conv.ActAt(ctx, project, cwPath, "deleteRule", map[string]string{"id": "r1"}); err != nil {
		t.Fatal(err)
	}
	if err := conv.ActAt(ctx, project, cwPath, "rollback", nil); err != nil {
		t.Fatal(err)
	}
	cwd, err := conv.Detail(ctx, project, cwPath)
	if err != nil {
		t.Fatal(err)
	}
	var rules, revs console.Listing
	for _, sec := range cwd.Sections {
		switch sec.ID {
		case "rules":
			rules = sec.Listing
		case "revisions":
			revs = sec.Listing
		}
	}
	if rules.Total != 2 || revs.Total != 1 {
		t.Errorf("after the rollback: rules %+v, revisions %+v", rules, revs)
	}
	if err := conv.ActAt(ctx, project, cwPath, "delete", nil); err != nil {
		t.Fatal(err)
	}
	if a := (alloyDBProvider{migrate: true}).ListActions(ctx, project); len(a) != 1 || a[0].Href != dmsHref {
		t.Errorf("AlloyDB's Migrate: %+v", a)
	}
	if a := (cloudSQLInstancesProvider{}).ListActions(ctx, project); len(a) != 0 {
		t.Errorf("Cloud SQL without Database Migration Service offers %+v", a)
	}
}

// TestConsoleDataMigrationRound4 (#2257): Create connection profile's
// Multiple zones (Highly available) makes a REGIONAL Cloud SQL
// destination in its two zones, shown on its page; an existing instance's
// profile takes Private IP (a service attachment) and IAM database
// authentication, the latter refused for MySQL; a job's View script
// answers generateSshScript's script as the result's text.
func TestConsoleDataMigrationRound4(t *testing.T) {
	ctx := context.Background()
	const project = "dms-console4"
	attachment := "projects/123/regions/us-central1/serviceAttachments/a-1"
	api, err := datamigration.NewServer("", datamigration.Options{Backend: &unreachableDMSBackend{}, CloudSQL: true, AlloyDB: true,
		ServiceAttachment: func(link string) (datamigration.PSCInstance, bool) {
			return datamigration.PSCInstance{Project: project, Instance: "pg1", DNSName: "pg1.example.", DatabaseVersion: "POSTGRES_16"}, link == attachment
		},
		ScriptEnv: func() ([]string, error) { return []string{"CLOUDSDK_CORE_DISABLE_USAGE_REPORTING='true'"}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	svc := &dataMigrationService{api: api}
	profiles, jobs := dmsProfilesProvider{svc: svc}, dmsJobsProvider{svc: svc}
	_, pf := profiles.CreateForm()
	src, err := profiles.Create(ctx, project, formDefaults(pf, map[string]string{"kind": "mysql", "profileId": "my-src",
		"host": "10.1.2.3", "port": "3306", "username": "root", "password": "pw"}))
	if err != nil {
		t.Fatal(err)
	}
	dst, err := profiles.Create(ctx, project, formDefaults(pf, map[string]string{"kind": "cloudsql", "profileId": "ha-dst", "sourceId": src,
		"version": "MYSQL_8_0", "rootPassword": "Root-pass1", "availability": "REGIONAL", "zone": "us-central1-a", "secondaryZone": "us-central1-c"}))
	if err != nil {
		t.Fatalf("a REGIONAL destination: %v", err)
	}
	d, err := profiles.Detail(ctx, project, []string{dst})
	if err != nil || !strings.Contains(consoleDetailText(d), "Multiple zones (Highly available): primary us-central1-a, secondary us-central1-c") {
		t.Errorf("the REGIONAL profile's page: %s %v", consoleDetailText(d), err)
	}
	if _, err := profiles.Create(ctx, project, formDefaults(pf, map[string]string{"kind": "cloudsql-existing", "profileId": "my-iam",
		"existingId": "my1", "existingEngine": "mysql", "iamAuth": "true"})); err == nil || !strings.Contains(err.Error(), "only supported for PostgreSQL") {
		t.Errorf("IAM authentication on a MySQL destination: %v", err)
	}
	psc, err := profiles.Create(ctx, project, formDefaults(pf, map[string]string{"kind": "cloudsql-existing", "profileId": "pg-psc",
		"existingId": "pg1", "existingEngine": "postgresql", "dstConnectivity": "psc", "dstHost": "pg1.example.", "serviceAttachment": attachment, "iamAuth": "true"}))
	if err != nil {
		t.Fatalf("a Private IP, IAM destination: %v", err)
	}
	d, err = profiles.Detail(ctx, project, []string{psc})
	text := consoleDetailText(d)
	for _, w := range []string{"Private IP", attachment, "IAM database authentication", datamigration.ServiceAgent(project)} {
		if err != nil || !strings.Contains(text, w) {
			t.Errorf("the PSC profile's page lacks %q: %s %v", w, text, err)
		}
	}

	jf := jobs.CreateFormFor(ctx, project)
	job, err := jobs.Create(ctx, project, formDefaults(jf, map[string]string{"jobId": "ha", "source": src, "destination": dst}))
	if err != nil {
		t.Fatal(err)
	}
	var view *console.Action
	for _, a := range jobs.DetailActions(ctx, project, []string{job}) {
		if a.ID == dmsActSSHScript {
			view = &a
		}
	}
	if view == nil {
		t.Fatal("the job's page has no View script")
	}
	res, err := jobs.ActAtResult(ctx, project, []string{job}, dmsActSSHScript, formDefaults(view.Fields, map[string]string{"vm": "bastion", "vmPort": "2222"}))
	if err != nil || res == nil || !strings.Contains(res.Text, "gcloud compute instances create") || !strings.Contains(res.Text, "export VM_PORT=2222") {
		t.Fatalf("View script: %+v %v", res, err)
	}
}
