package sqladmin

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/api/googleapi"
	sqladminapi "google.golang.org/api/sqladmin/v1"
)

// msProv is a provisioner whose SQL Server instances are msFakes, with
// the files of each server's container in memory (ServerFiles).
type msProv struct {
	legacyProv
	mu      sync.Mutex
	files   map[string]map[string][]byte
	engines map[string]*msFake
}

func newMSProv() *msProv {
	return &msProv{legacyProv: legacyProv{fakeProv: newFakeProv()}, files: map[string]map[string][]byte{}, engines: map[string]*msFake{}}
}

func (p *msProv) Engine(s Spec) Engine {
	if !IsSQLServer(s.DatabaseVersion) {
		return p.legacyProv.Engine(s)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := p.engines[s.Name]; e != nil {
		return e
	}
	e := &msFake{prov: p, name: s.Name, server: s.ServerName(), version: s.DatabaseVersion, dbs: map[string]string{},
		logins: []MSLogin{{Name: "sqlserver", PasswordHash: "0x0200AA", SID: "0x01" + fmt.Sprintf("%X", len(p.engines)+1), RootRole: true}}}
	p.engines[s.Name] = e
	return e
}

func (p *msProv) ReadServerFile(_ context.Context, server, path string, w io.Writer) error {
	p.mu.Lock()
	b, ok := p.files[server][path]
	p.mu.Unlock()
	if !ok {
		return fmt.Errorf("no %s in %s", path, server)
	}
	_, err := w.Write(b)
	return err
}

func (p *msProv) WriteServerFile(_ context.Context, server, path string, r io.Reader) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.files[server] == nil {
		p.files[server] = map[string][]byte{}
	}
	p.files[server][path] = b
	return nil
}

func (p *msProv) RemoveServerFile(_ context.Context, server, path string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.files[server], path)
	return nil
}

// leftFiles are the files left in server's container.
func (p *msProv) leftFiles(server string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for f := range p.files[server] {
		out = append(out, f)
	}
	return out
}

func (p *msProv) engine(name string) *msFake {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.engines[name]
}

// msFake is a SQL Server server: its databases' contents, its logins,
// and the statements' effects on its files. A .bak file is
// "BAK|<type>|<database>|<content>".
type msFake struct {
	prov                  *msProv
	name, server, version string

	mu       sync.Mutex
	dbs      map[string]string
	logins   []MSLogin
	setups   int
	restores []BAKRestore
	backups  []BAKBackup
}

func (f *msFake) Instance() string                                 { return f.name }
func (f *msFake) DatabaseVersion() string                          { return f.version }
func (f *msFake) InstalledVersion(context.Context) (string, error) { return f.version, nil }
func (f *msFake) Addr() string                                     { return "127.0.0.1:1433" }
func (f *msFake) ListDatabases(context.Context) ([]Database, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Database
	for n := range f.dbs {
		out = append(out, Database{Name: n})
	}
	return out, nil
}
func (f *msFake) CreateDatabase(_ context.Context, d Database) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dbs[d.Name] = ""
	return nil
}
func (f *msFake) UpdateDatabase(context.Context, Database) error { return nil }
func (f *msFake) DeleteDatabase(_ context.Context, n string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.dbs, n)
	return nil
}
func (f *msFake) ListUsers(context.Context) ([]User, error)      { return nil, nil }
func (f *msFake) CreateUser(context.Context, User, string) error { return nil }
func (f *msFake) UpdateUser(context.Context, User, string) error { return nil }
func (f *msFake) DeleteUser(context.Context, User) error         { return nil }
func (f *msFake) Setup(context.Context, string, []Flag) error {
	f.mu.Lock()
	f.setups++
	f.mu.Unlock()
	return nil
}
func (f *msFake) Logins(context.Context) ([]MSLogin, error) {
	return append([]MSLogin(nil), f.logins...), nil
}
func (f *msFake) ReplaceLogins(_ context.Context, l []MSLogin) error {
	f.logins = append([]MSLogin(nil), l...)
	return nil
}

func (f *msFake) BackupDatabase(ctx context.Context, db, path string, o BAKBackup) error {
	f.mu.Lock()
	content, ok := f.dbs[db]
	f.backups = append(f.backups, o)
	f.mu.Unlock()
	if !ok {
		return Errorf(404, "Database '%s' does not exist.", db)
	}
	typ := "1"
	if o.Differential {
		typ = "5"
	}
	return f.prov.WriteServerFile(ctx, f.server, path, strings.NewReader("BAK|"+typ+"|"+db+"|"+content))
}

func (f *msFake) read(path string) ([]string, error) {
	var b bytes.Buffer
	if err := f.prov.ReadServerFile(context.Background(), f.server, path, &b); err != nil {
		return nil, err
	}
	p := strings.SplitN(b.String(), "|", 4)
	if len(p) != 4 || p[0] != "BAK" {
		return nil, Errorf(400, "not a backup")
	}
	return p, nil
}

func (f *msFake) RestoreDatabase(_ context.Context, db, path string, o BAKRestore) error {
	f.mu.Lock()
	f.restores = append(f.restores, o)
	f.mu.Unlock()
	if o.RecoveryOnly {
		return nil
	}
	p, err := f.read(path)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dbs[db] = p[3]
	return nil
}

func (f *msFake) BAKHeader(_ context.Context, path string) ([]BAKSet, error) {
	p, err := f.read(path)
	if err != nil {
		return nil, err
	}
	var n int
	fmt.Sscan(p[1], &n)
	sets := []BAKSet{{Type: n, Database: p[2]}}
	if strings.HasPrefix(p[3], "MULTI") {
		sets = append(sets, BAKSet{Type: n, Database: p[2]})
	}
	return sets, nil
}

func (f *msFake) db(name string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.dbs[name]
	return v, ok
}

func (f *msFake) set(name, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dbs[name] = content
}

func msBackupServer(t *testing.T) (*Server, *sqladminapi.Service, *msProv, *fakeObjects) {
	t.Helper()
	prov := newMSProv()
	dir := t.TempDir()
	srv, svc := sqlServerClient(t, prov, filepath.Join(dir, "instances.json"))
	if err := srv.EnableBackups(&fakeDumper{data: map[string]string{}}, filepath.Join(dir, "backups"), true); err != nil {
		t.Fatal(err)
	}
	objs := &fakeObjects{objs: map[string][]byte{}}
	srv.EnableTransfers(&fakeTransferer{}, objs)
	return srv, svc, prov, objs
}

func msCreate(t *testing.T, svc *sqladminapi.Service, in *sqladminapi.DatabaseInstance, accept bool) {
	t.Helper()
	call := svc.Instances.Insert("proj", in)
	if accept {
		call.Header().Set(EULAHeader, "Y")
	}
	op, err := call.Do()
	if err != nil {
		t.Fatalf("insert %s: %v", in.Name, err)
	}
	if got := wait(t, svc, "proj", op); got.Error != nil {
		t.Fatalf("insert %s: %+v", in.Name, got.Error.Errors[0])
	}
}

func opErr(t *testing.T, svc *sqladminapi.Service, op *sqladminapi.Operation, err error) string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	got := wait(t, svc, "proj", op)
	if got.Error != nil && len(got.Error.Errors) > 0 {
		return got.Error.Errors[0].Message
	}
	return ""
}

func code(err error) int {
	if ge, ok := err.(*googleapi.Error); ok {
		return ge.Code
	}
	return 0
}

// A SQL Server instance's on-demand backup is a copy-only BACKUP DATABASE
// of each user database with its logins (#1916); restoring it, into the
// instance or another of its release, replaces the target's databases
// and logins and sets the target's sqlserver password and flags again; a
// backup of another release, or engine, is refused, and the files moved
// in and out of the servers are removed.
func TestSQLServerBackupAndRestore(t *testing.T) {
	srv, svc, prov, _ := msBackupServer(t)
	msCreate(t, svc, msInstance("ms", "SQLSERVER_2022_STANDARD"), true)
	msCreate(t, svc, msInstance("other", "SQLSERVER_2022_ENTERPRISE"), true)
	msCreate(t, svc, msInstance("old", "SQLSERVER_2019_STANDARD"), true)
	ms := prov.engine("ms")
	ms.set("app", "v1")
	ms.set("sales", "s1")
	ms.logins = append(ms.logins, MSLogin{Name: "app", PasswordHash: "0x0200BB", SID: "0xAB"})

	op, err := svc.BackupRuns.Insert("proj", "ms", &sqladminapi.BackupRun{Description: "before"}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("backup: %s", msg)
	}
	runs, err := svc.BackupRuns.List("proj", "ms").Do()
	if err != nil || len(runs.Items) != 1 || runs.Items[0].Status != "SUCCESSFUL" || runs.Items[0].Type != "ON_DEMAND" {
		t.Fatalf("backupRuns.list: %+v %v", runs, err)
	}
	id := runs.Items[0].Id
	if len(ms.backups) != 2 || !ms.backups[0].CopyOnly {
		t.Errorf("backups taken: %+v, want two copy-only", ms.backups)
	}
	if left := prov.leftFiles("ms"); len(left) != 0 {
		t.Errorf("files left in the server: %v", left)
	}

	ms.set("app", "v2")
	ms.set("scratch", "x")
	setups := ms.setups
	op, err = svc.Instances.RestoreBackup("proj", "ms", &sqladminapi.InstancesRestoreBackupRequest{
		RestoreBackupContext: &sqladminapi.RestoreBackupContext{BackupRunId: id}}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("restore: %s", msg)
	}
	if v, _ := ms.db("app"); v != "v1" {
		t.Errorf("app after the restore: %q, want v1", v)
	}
	if _, ok := ms.db("scratch"); ok {
		t.Error("a database made after the backup survived its restore")
	}
	if ms.setups <= setups {
		t.Error("the restore did not give the instance its sqlserver password and flags again")
	}
	if r := ms.restores[len(ms.restores)-1]; r.Kind != "FULL" || !r.Replace || r.NoRecovery {
		t.Errorf("restore ran with %+v", r)
	}

	// Into another instance of SQL Server 2022: its databases and logins.
	op, err = svc.Instances.RestoreBackup("proj", "other", &sqladminapi.InstancesRestoreBackupRequest{
		RestoreBackupContext: &sqladminapi.RestoreBackupContext{BackupRunId: id, InstanceId: "ms"}}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("restore into other: %s", msg)
	}
	other := prov.engine("other")
	if v, _ := other.db("sales"); v != "s1" || len(other.logins) != 2 || other.logins[1].SID != "0xAB" {
		t.Errorf("other after the restore: %v %+v", other.dbs, other.logins)
	}
	if left := prov.leftFiles("other"); len(left) != 0 {
		t.Errorf("files left in other's server: %v", left)
	}

	// "You can only restore from a backup to an instance with the same
	// database version as when the backup was taken."
	_, err = svc.Instances.RestoreBackup("proj", "old", &sqladminapi.InstancesRestoreBackupRequest{
		RestoreBackupContext: &sqladminapi.RestoreBackupContext{BackupRunId: id, InstanceId: "ms"}}).Do()
	if code(err) != 400 || !strings.Contains(err.Error(), "same database version") {
		t.Errorf("a 2022 backup into a 2019 instance: %v, want 400", err)
	}
	_ = srv
}

// Automated backups (backupConfiguration.enabled) are served on SQL
// Server, and a final backup is taken when the instance is deleted with
// one asked for (#1916).
func TestSQLServerAutomatedAndFinalBackups(t *testing.T) {
	srv, svc, prov, _ := msBackupServer(t)
	in := msInstance("auto", "SQLSERVER_2025_EXPRESS")
	in.Settings.BackupConfiguration = &sqladminapi.BackupConfiguration{Enabled: true, StartTime: "03:00"}
	msCreate(t, svc, in, true)
	got, err := svc.Instances.Get("proj", "auto").Do()
	if err != nil || got.Settings.BackupConfiguration == nil || !got.Settings.BackupConfiguration.Enabled {
		t.Fatalf("automated backups not on: %+v %v", got.Settings.BackupConfiguration, err)
	}
	prov.engine("auto").set("app", "a1")
	srv.automatedTick(mustTime(t, "2026-11-28T03:00:00Z"))
	waitRuns(t, svc, "auto", "AUTOMATED")

	op, err := svc.Instances.Delete("proj", "auto").EnableFinalBackup(true).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("delete with a final backup: %s", msg)
	}
	list, err := svc.Backups.ListBackups("projects/proj").Do()
	if err != nil {
		t.Fatal(err)
	}
	final := false
	for _, b := range list.Backups {
		final = final || (b.Type == "FINAL" && b.State == "SUCCESSFUL")
	}
	if !final {
		t.Errorf("no SUCCESSFUL FINAL backup: %+v", list.Backups)
	}
}

func waitRuns(t *testing.T, svc *sqladminapi.Service, instance, typ string) {
	t.Helper()
	for i := 0; i < 200; i++ {
		runs, err := svc.BackupRuns.List("proj", instance).Do()
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range runs.Items {
			if r.Type == typ && r.Status == "SUCCESSFUL" {
				return
			}
			if r.Type == typ && r.Status == "FAILED" {
				t.Fatalf("%s backup failed: %+v", typ, r.Error)
			}
		}
		sleepBriefly()
	}
	t.Fatalf("no %s backup of %s", typ, instance)
}

// A clone of a SQL Server instance is a new SQL Server instance, so its
// user accepts Microsoft's licence for it (412 otherwise); it gets an sa
// password of its own, and cloneContext.databaseNames ("(SQL Server only)
// Clone only the specified databases") copies only those (#1916).
func TestSQLServerClone(t *testing.T) {
	_, svc, prov, _ := msBackupServer(t)
	msCreate(t, svc, msInstance("src", "SQLSERVER_2019_ENTERPRISE"), true)
	src := prov.engine("src")
	src.set("app", "rows")
	src.set("logs", "lines")

	_, err := svc.Instances.Clone("proj", "src", &sqladminapi.InstancesCloneRequest{
		CloneContext: &sqladminapi.CloneContext{DestinationInstanceName: "noeula"}}).Do()
	if code(err) != 412 || !strings.Contains(err.Error(), "--accept-mssql-eula") {
		t.Fatalf("a clone with no acceptance: %v, want 412", err)
	}
	if _, err := svc.Instances.Get("proj", "noeula").Do(); code(err) != 404 {
		t.Errorf("the refused clone exists: %v", err)
	}

	call := svc.Instances.Clone("proj", "src", &sqladminapi.InstancesCloneRequest{
		CloneContext: &sqladminapi.CloneContext{DestinationInstanceName: "copy", DatabaseNames: []string{"app"}}})
	call.Header().Set(EULAHeader, "Y")
	op, err := call.Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("clone: %s", msg)
	}
	cp := prov.engine("copy")
	if v, _ := cp.db("app"); v != "rows" {
		t.Errorf("the clone's app: %q", v)
	}
	if _, ok := cp.db("logs"); ok {
		t.Error("databaseNames [app] cloned logs too")
	}
	srcSpec, cpSpec := prov.started["src"], prov.started["copy"]
	if cpSpec.SAPassword == "" || cpSpec.SAPassword == srcSpec.SAPassword || cpSpec.MSSQLEULA == nil || cpSpec.MSSQLEULA.Via != EULAViaConsole {
		t.Errorf("the clone's sa password and acceptance: %q %+v", cpSpec.SAPassword, cpSpec.MSSQLEULA)
	}

	call = svc.Instances.Clone("proj", "src", &sqladminapi.InstancesCloneRequest{
		CloneContext: &sqladminapi.CloneContext{DestinationInstanceName: "bad", DatabaseNames: []string{"master"}}})
	call.Header().Set(EULAHeader, "Y")
	if _, err := call.Do(); code(err) != 400 {
		t.Errorf("databaseNames [master]: %v, want 400", err)
	}
	call = svc.Instances.Clone("proj", "src", &sqladminapi.InstancesCloneRequest{
		CloneContext: &sqladminapi.CloneContext{DestinationInstanceName: "missing", DatabaseNames: []string{"nope"}}})
	call.Header().Set(EULAHeader, "Y")
	op, err = call.Do()
	if msg := opErr(t, svc, op, err); !strings.Contains(msg, "nope") {
		t.Errorf("databaseNames [nope]: %q, want the clone to fail naming it", msg)
	}
	// Point-in-time recovery is not built for SQL Server.
	call = svc.Instances.Clone("proj", "src", &sqladminapi.InstancesCloneRequest{
		CloneContext: &sqladminapi.CloneContext{DestinationInstanceName: "pitr", PointInTime: "2026-11-28T00:00:00Z"}})
	call.Header().Set(EULAHeader, "Y")
	if _, err := call.Do(); code(err) != 501 {
		t.Errorf("a point-in-time clone: %v, want 501", err)
	}
}

// A project-level backup of a SQL Server instance restores to a new
// instance only with the user's acceptance of Microsoft's licence.
func TestSQLServerRestoreToNewInstance(t *testing.T) {
	_, svc, prov, _ := msBackupServer(t)
	msCreate(t, svc, msInstance("src", "SQLSERVER_2022_EXPRESS"), true)
	prov.engine("src").set("app", "r1")
	op, err := svc.BackupRuns.Insert("proj", "src", &sqladminapi.BackupRun{}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatal(msg)
	}
	list, err := svc.Backups.ListBackups("projects/proj").Do()
	if err != nil || len(list.Backups) == 0 {
		t.Fatalf("backups.list: %+v %v", list, err)
	}
	name := list.Backups[0].Name
	_, err = svc.Instances.RestoreBackup("proj", "fresh", &sqladminapi.InstancesRestoreBackupRequest{Backup: name}).Do()
	if code(err) != 412 {
		t.Fatalf("a restore to a new instance with no acceptance: %v, want 412", err)
	}
	call := svc.Instances.RestoreBackup("proj", "fresh", &sqladminapi.InstancesRestoreBackupRequest{Backup: name})
	call.Header().Set(EULAHeader, "Y")
	op, err = call.Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("restore to a new instance: %s", msg)
	}
	if v, _ := prov.engine("fresh").db("app"); v != "r1" {
		t.Errorf("the new instance's app: %q", v)
	}
}

// instances.export and instances.import of fileType BAK (#1916): one
// database, written to and read from the instance's Cloud Storage through
// BACKUP and RESTORE, with bakExportOptions' and bakImportOptions'
// clauses; what is not built is 501.
func TestSQLServerBAKImportExport(t *testing.T) {
	_, svc, prov, objs := msBackupServer(t)
	msCreate(t, svc, msInstance("ms", "SQLSERVER_2022_WEB"), true)
	ms := prov.engine("ms")
	ms.set("app", "rows")

	export := func(uri string, dbs []string, o *sqladminapi.ExportContextBakExportOptions) (*sqladminapi.Operation, error) {
		return svc.Instances.Export("proj", "ms", &sqladminapi.InstancesExportRequest{ExportContext: &sqladminapi.ExportContext{
			Uri: uri, FileType: "BAK", Databases: dbs, BakExportOptions: o}}).Do()
	}
	exportMsg := func(uri string, dbs []string, o *sqladminapi.ExportContextBakExportOptions) string {
		op, err := export(uri, dbs, o)
		return opErr(t, svc, op, err)
	}
	if msg := exportMsg("gs://b/app.bak", []string{"app"}, nil); msg != "" {
		t.Fatalf("export: %s", msg)
	}
	if got := string(objs.objs["b/app.bak"]); got != "BAK|1|app|rows" {
		t.Errorf("exported %q", got)
	}
	if b := ms.backups[len(ms.backups)-1]; !b.CopyOnly || b.Differential {
		t.Errorf("a default BAK export ran %+v, want copy-only", b)
	}
	if msg := exportMsg("gs://b/app.bak", []string{"app"}, nil); !strings.Contains(msg, "exists") {
		t.Errorf("an export over an existing file: %q, want the operation to fail", msg)
	}
	if msg := exportMsg("gs://b/base.bak.gz", []string{"app"},
		&sqladminapi.ExportContextBakExportOptions{DifferentialBase: true}); msg != "" {
		t.Fatalf("a differential base export: %s", msg)
	}
	if b := ms.backups[len(ms.backups)-1]; b.CopyOnly {
		t.Error("differentialBase ran a copy-only backup")
	}
	if zr, err := gzip.NewReader(bytes.NewReader(objs.objs["b/base.bak.gz"])); err != nil {
		t.Errorf(".bak.gz is not gzip: %v", err)
	} else if raw, _ := io.ReadAll(zr); string(raw) != "BAK|1|app|rows" {
		t.Errorf(".bak.gz holds %q", raw)
	}
	if msg := exportMsg("gs://b/diff.bak", []string{"app"}, &sqladminapi.ExportContextBakExportOptions{BakType: "DIFF"}); msg != "" {
		t.Fatalf("a DIFF export: %s", msg)
	}
	if b := ms.backups[len(ms.backups)-1]; !b.Differential {
		t.Error("bakType DIFF ran a full backup")
	}
	for name, c := range map[string]struct {
		dbs  []string
		o    *sqladminapi.ExportContextBakExportOptions
		code int
	}{
		"two databases": {[]string{"app", "x"}, nil, 400},
		"none":          {nil, nil, 400},
		"TLOG":          {[]string{"app"}, &sqladminapi.ExportContextBakExportOptions{BakType: "TLOG"}, 501},
		"striped":       {[]string{"app"}, &sqladminapi.ExportContextBakExportOptions{Striped: true}, 501},
	} {
		if _, err := export("gs://b/"+strings.ReplaceAll(name, " ", "")+".bak", c.dbs, c.o); code(err) != c.code {
			t.Errorf("export %s: %v, want %d", name, err, c.code)
		}
	}
	if _, err := svc.Instances.Export("proj", "ms", &sqladminapi.InstancesExportRequest{ExportContext: &sqladminapi.ExportContext{
		Uri: "gs://b/x.sql", FileType: "SQL", Databases: []string{"app"}}}).Do(); code(err) != 501 {
		t.Errorf("a SQL export of SQL Server: %v, want 501", err)
	}

	imp := func(uri, db string, o *sqladminapi.ImportContextBakImportOptions) (*sqladminapi.Operation, error) {
		return svc.Instances.Import("proj", "ms", &sqladminapi.InstancesImportRequest{ImportContext: &sqladminapi.ImportContext{
			Uri: uri, FileType: "BAK", Database: db, BakImportOptions: o}}).Do()
	}
	importMsg := func(uri, db string, o *sqladminapi.ImportContextBakImportOptions) string {
		op, err := imp(uri, db, o)
		return opErr(t, svc, op, err)
	}
	if msg := importMsg("gs://b/app.bak", "copy", nil); msg != "" {
		t.Fatalf("import: %s", msg)
	}
	if v, _ := ms.db("copy"); v != "rows" {
		t.Errorf("imported copy: %q", v)
	}
	if r := ms.restores[len(ms.restores)-1]; r.Kind != "FULL" || r.Replace || r.NoRecovery {
		t.Errorf("a BAK import ran %+v", r)
	}
	if msg := importMsg("gs://b/base.bak.gz", "fromgz", nil); msg != "" {
		t.Fatalf("a .bak.gz import: %s", msg)
	}
	if msg := importMsg("gs://b/app.bak", "copy", nil); !strings.Contains(msg, "already exists") {
		t.Errorf("a full import over an existing database: %q", msg)
	}
	// A database left RESTORING, then a differential, then recovered.
	if msg := importMsg("gs://b/app.bak", "chain", &sqladminapi.ImportContextBakImportOptions{NoRecovery: true}); msg != "" {
		t.Fatal(msg)
	}
	if msg := importMsg("gs://b/diff.bak", "chain", &sqladminapi.ImportContextBakImportOptions{BakType: "DIFF", NoRecovery: true}); msg != "" {
		t.Fatal(msg)
	}
	if msg := importMsg("gs://b/diff.bak", "chain", &sqladminapi.ImportContextBakImportOptions{RecoveryOnly: true}); msg != "" {
		t.Fatal(msg)
	}
	if r := ms.restores[len(ms.restores)-1]; !r.RecoveryOnly {
		t.Errorf("recoveryOnly ran %+v", r)
	}
	if msg := importMsg("gs://b/diff.bak", "wrongtype", nil); !strings.Contains(msg, "not a FULL backup") {
		t.Errorf("a DIFF file imported as FULL: %q", msg)
	}
	objs.objs["b/multi.bak"] = []byte("BAK|1|app|MULTI")
	if msg := importMsg("gs://b/multi.bak", "multi", nil); !strings.Contains(msg, "single backup set") {
		t.Errorf("a file of two backup sets: %q", msg)
	}
	for name, c := range map[string]struct {
		uri, db string
		o       *sqladminapi.ImportContextBakImportOptions
		code    int
	}{
		"no database":   {"gs://b/app.bak", "", nil, 400},
		"system":        {"gs://b/app.bak", "msdb", nil, 400},
		"extension":     {"gs://b/app.txt", "z", nil, 400},
		"both recovery": {"gs://b/app.bak", "z", &sqladminapi.ImportContextBakImportOptions{NoRecovery: true, RecoveryOnly: true}, 400},
		"stopAt":        {"gs://b/app.bak", "z", &sqladminapi.ImportContextBakImportOptions{StopAt: "yesterday"}, 400},
		"encrypted": {"gs://b/app.bak", "z", &sqladminapi.ImportContextBakImportOptions{
			EncryptionOptions: &sqladminapi.ImportContextBakImportOptionsEncryptionOptions{CertPath: "gs://b/c"}}, 501},
		"striped": {"gs://b/app.bak", "z", &sqladminapi.ImportContextBakImportOptions{Striped: true}, 501},
	} {
		if _, err := imp(c.uri, c.db, c.o); code(err) != c.code {
			t.Errorf("import %s: %v, want %d", name, err, c.code)
		}
	}
	if _, err := svc.Instances.Import("proj", "ms", &sqladminapi.InstancesImportRequest{ImportContext: &sqladminapi.ImportContext{
		Uri: "gs://b/app.bak", FileType: "BAK", Database: "u", ImportUser: "someone"}}).Do(); code(err) != 400 {
		t.Errorf("importUser on SQL Server: %v, want 400", err)
	}
	if _, err := svc.Instances.Import("proj", "ms", &sqladminapi.InstancesImportRequest{ImportContext: &sqladminapi.ImportContext{
		Uri: "gs://b/x.sql", FileType: "SQL", Database: "app"}}).Do(); code(err) != 501 {
		t.Errorf("a SQL import into SQL Server: %v, want 501", err)
	}
	if left := prov.leftFiles("ms"); len(left) != 0 {
		t.Errorf("files left in the server: %v", left)
	}
}

// The statements SQL Server's backups and BAK files run.
func TestSQLServerBackupStatements(t *testing.T) {
	if got := BackupStatement("my]db", "/var/opt/mssql/cloudburrow/x.bak", BAKBackup{CopyOnly: true}); got !=
		"BACKUP DATABASE [my]]db] TO DISK = N'/var/opt/mssql/cloudburrow/x.bak' WITH COPY_ONLY, FORMAT, INIT, CHECKSUM" {
		t.Errorf("copy-only: %s", got)
	}
	if got := BackupStatement("d", "/p", BAKBackup{Differential: true}); !strings.Contains(got, "WITH DIFFERENTIAL, FORMAT") {
		t.Errorf("differential: %s", got)
	}
	got := RestoreStatement("sales db", "/p.bak", BAKRestore{Kind: "FULL", Replace: true}, []msFile{
		{Logical: "Sales", Type: "D"}, {Logical: "Sales_2", Type: "D"}, {Logical: "Sales_log", Type: "L"}, {Logical: "ft", Type: "F"}})
	for _, want := range []string{"RESTORE DATABASE [sales db] FROM DISK = N'/p.bak' WITH ",
		"MOVE N'Sales' TO N'/var/opt/mssql/data/sales_db_Sales_0.mdf'", "MOVE N'Sales_2' TO N'/var/opt/mssql/data/sales_db_Sales_2_1.ndf'",
		"MOVE N'Sales_log' TO N'/var/opt/mssql/data/sales_db_Sales_log_2.ldf'", "MOVE N'ft' TO N'/var/opt/mssql/data/sales_db_ft_3'",
		"REPLACE, RECOVERY"} {
		if !strings.Contains(got, want) {
			t.Errorf("full restore lacks %q:\n%s", want, got)
		}
	}
	got = RestoreStatement("d", "/l.bak", BAKRestore{Kind: "TLOG", NoRecovery: true, StopAt: "2026-11-28T10:00:00.000"}, nil)
	if got != "RESTORE LOG [d] FROM DISK = N'/l.bak' WITH NORECOVERY, STOPAT = N'2026-11-28T10:00:00.000'" {
		t.Errorf("log restore: %s", got)
	}
	if got := RestoreStatement("d", "", BAKRestore{RecoveryOnly: true}, nil); got != "RESTORE DATABASE [d] WITH RECOVERY" {
		t.Errorf("recovery only: %s", got)
	}

	have := []MSLogin{{Name: "sqlserver", SID: "0x01"}, {Name: "gone", SID: "0x02"}, {Name: "app", SID: "0x03"}}
	want := []MSLogin{{Name: "sqlserver", SID: "0x99", PasswordHash: "0x0200AB", RootRole: true},
		{Name: "app", SID: "0x03", PasswordHash: "0x0200CD", CheckPolicy: true, DefaultDatabase: "app", Disabled: true}}
	stmts, err := ReplaceLoginsStatements(have, want)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(stmts, "\n")
	for _, w := range []string{"DROP LOGIN [sqlserver]", "DROP LOGIN [gone]",
		"CREATE LOGIN [sqlserver] WITH PASSWORD = 0x0200AB HASHED, SID = 0x99, CHECK_POLICY = OFF",
		"ALTER LOGIN [app] WITH PASSWORD = 0x0200CD HASHED", "ALTER LOGIN [app] WITH CHECK_POLICY = ON",
		"IF DB_ID(N'app') IS NOT NULL ALTER LOGIN [app] WITH DEFAULT_DATABASE = [app]", "ALTER LOGIN [app] DISABLE",
		"ALTER SERVER ROLE [CustomerDbRootRole] ADD MEMBER [sqlserver]", "ALTER SERVER ROLE [CustomerDbRootRole] DROP MEMBER [app]",
		"ALTER AUTHORIZATION ON DATABASE::"} {
		if !strings.Contains(all, w) {
			t.Errorf("logins lack %q:\n%s", w, all)
		}
	}
	if strings.Contains(all, "DROP LOGIN [app]") {
		t.Errorf("a login of the same SID was dropped:\n%s", all)
	}
	if _, err := ReplaceLoginsStatements(nil, []MSLogin{{Name: "x", SID: "1; DROP"}}); err == nil {
		t.Error("a SID that is not hex was taken")
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func sleepBriefly() { time.Sleep(10 * time.Millisecond) }
