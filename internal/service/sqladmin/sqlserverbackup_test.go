package sqladmin

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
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
	// failVersion is a databaseVersion whose servers do not start.
	failVersion string
}

func (p *msProv) Start(ctx context.Context, s Spec) error {
	p.mu.Lock()
	fail := p.failVersion != "" && p.failVersion == s.DatabaseVersion
	p.mu.Unlock()
	if fail {
		return errFakeStart
	}
	return p.legacyProv.Start(ctx, s)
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
	// A read pool's nodes are servers of their own (#2345), by the
	// server's name.
	key := s.Name
	if s.PoolServer != "" {
		key = s.ServerName()
	}
	if e := p.engines[key]; e != nil {
		// The same server's fake, at the version it now runs.
		e.mu.Lock()
		e.version = s.DatabaseVersion
		e.mu.Unlock()
		return e
	}
	e := &msFake{prov: p, name: s.Name, server: s.ServerName(), version: s.DatabaseVersion, dbs: map[string]string{},
		logins: []MSLogin{{Name: "sqlserver", PasswordHash: "0x0200AA", SID: "0x01" + fmt.Sprintf("%X", len(p.engines)+1), RootRole: true}}}
	p.engines[key] = e
	return e
}

// Remove is the removal of a server and its volume: a SQL Server one's
// fake is left empty, as a new server is.
func (p *msProv) Remove(ctx context.Context, name string) error {
	p.mu.Lock()
	var f *msFake
	for _, e := range p.engines {
		if e.server == name {
			f = e
		}
	}
	delete(p.files, name)
	p.mu.Unlock()
	if f != nil {
		f.reset()
	}
	return p.legacyProv.Remove(ctx, name)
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
// "BAK|<type>|<database>|<content>"; a full backup's content ends with
// "\x00<lsn>", a log backup's (type 2) is the JSON of the writes it
// holds. Each set is a write with its own log sequence number and time.
type msFake struct {
	prov                  *msProv
	name, server, version string

	mu       sync.Mutex
	dbs      map[string]string
	logins   []MSLogin
	setups   int
	restores []BAKRestore
	backups  []BAKBackup

	// The log: each database's writes, the last log sequence number
	// written and backed up, whether a full backup started its chain, and
	// its state (ONLINE, RESTORING or STANDBY) and recovery model.
	hist       map[string][]msWrite
	lsn        map[string]int
	logged     map[string]int
	chained    map[string]bool
	state      map[string]string
	model      map[string]string
	logBackups int
	ineligible []string
	batches    map[string][]string
	failLogs   error
	// failRestores fails every restore on the server, as a server whose
	// log shipping is broken does, until it is rebuilt (reset).
	failRestores error

	// certs are master's certificates, each its thumbprint (its file's
	// content); tde is each encrypted database's certificate. An encrypted
	// database's backup's content starts "ENC:<thumbprint>:".
	certs map[string]string
	tde   map[string]string
}

type msWrite struct {
	LSN     int       `json:"lsn"`
	At      time.Time `json:"at"`
	Content string    `json:"content"`
}

type msLogFile struct {
	First, Last int
	Writes      []msWrite
}

func (f *msFake) init() {
	if f.hist == nil {
		f.hist, f.lsn, f.logged, f.chained = map[string][]msWrite{}, map[string]int{}, map[string]int{}, map[string]bool{}
		f.state, f.model, f.batches = map[string]string{}, map[string]string{}, map[string][]string{}
	}
	if f.certs == nil {
		f.certs, f.tde = map[string]string{}, map[string]string{}
	}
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
	f.set(d.Name, "")
	return nil
}
func (f *msFake) UpdateDatabase(context.Context, Database) error { return nil }
func (f *msFake) DeleteDatabase(_ context.Context, n string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	delete(f.dbs, n)
	delete(f.hist, n)
	delete(f.lsn, n)
	delete(f.logged, n)
	delete(f.chained, n)
	delete(f.state, n)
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
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]MSLogin(nil), f.logins...), nil
}
func (f *msFake) ReplaceLogins(_ context.Context, l []MSLogin) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logins = append([]MSLogin(nil), l...)
	return nil
}

func (f *msFake) BackupDatabase(ctx context.Context, db, path string, o BAKBackup) error {
	f.mu.Lock()
	f.init()
	content, ok := f.dbs[db]
	f.backups = append(f.backups, o)
	lsn := f.lsn[db]
	if ok && !o.CopyOnly && !o.Differential {
		f.chained[db] = true
	}
	if c := f.tde[db]; c != "" {
		content = "ENC:" + f.certs[c] + ":" + content
	}
	f.mu.Unlock()
	if !ok {
		return Errorf(404, "Database '%s' does not exist.", db)
	}
	typ := "1"
	if o.Differential {
		typ = "5"
	}
	// A stripe set: the first file holds the backup, each other one its
	// place in the set.
	for i, p := range o.Stripes {
		if err := f.prov.WriteServerFile(ctx, f.server, p, strings.NewReader(fmt.Sprintf("STRIPE|%s|%d|%d", db, i+2, len(o.Stripes)+1))); err != nil {
			return err
		}
	}
	head := "BAK|" + typ + "|" + db + "|"
	if len(o.Stripes) > 0 {
		head = fmt.Sprintf("BAK|%s|%s|STRIPES%d:", typ, db, len(o.Stripes)+1)
	}
	return f.prov.WriteServerFile(ctx, f.server, path, strings.NewReader(head+content+"\x00"+strconv.Itoa(lsn)))
}

func (f *msFake) BackupLog(ctx context.Context, db, path string, o BAKLog) error {
	f.mu.Lock()
	f.init()
	if f.failLogs != nil {
		f.mu.Unlock()
		return f.failLogs
	}
	if _, ok := f.dbs[db]; !ok {
		f.mu.Unlock()
		return Errorf(404, "Database '%s' does not exist.", db)
	}
	if !f.chained[db] {
		f.mu.Unlock()
		return Errorf(400, "BACKUP LOG cannot be performed because there is no current database backup.")
	}
	lf := msLogFile{First: f.logged[db], Last: f.lsn[db]}
	for _, w := range f.hist[db] {
		if w.LSN > f.logged[db] {
			lf.Writes = append(lf.Writes, w)
		}
	}
	f.logged[db] = f.lsn[db]
	f.logBackups++
	f.mu.Unlock()
	raw, _ := json.Marshal(lf)
	return f.prov.WriteServerFile(ctx, f.server, path, strings.NewReader("BAK|2|"+db+"|"+string(raw)))
}

// breakChain is someone else's BACKUP LOG of db: the log it took is not in
// the chain.
func (f *msFake) breakChain(db string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logged[db] = f.lsn[db] + 1
	f.lsn[db] += 2
}

func (f *msFake) PrepareLogChain(_ context.Context, db string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	f.model[db] = "FULL"
	return nil
}

func (f *msFake) ServerTime(context.Context) (time.Time, error) { return time.Now().UTC(), nil }

func (f *msFake) ReplicaIneligible(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ineligible...), nil
}

func (f *msFake) RunBatches(_ context.Context, db string, batches []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	if _, ok := f.dbs[db]; !ok {
		return Errorf(400, "Database '%s' does not exist.", db)
	}
	f.batches[db] = append(f.batches[db], batches...)
	return nil
}

func (f *msFake) read(path string, stripes ...string) ([]string, error) {
	var b bytes.Buffer
	if err := f.prov.ReadServerFile(context.Background(), f.server, path, &b); err != nil {
		return nil, err
	}
	p := strings.SplitN(b.String(), "|", 4)
	if len(p) != 4 || p[0] != "BAK" {
		return nil, Errorf(400, "not a backup")
	}
	// A stripe set is read whole: "The media set has N media families but
	// only M are provided."
	n := 1
	if rest, ok := strings.CutPrefix(p[3], "STRIPES"); ok {
		k, c, _ := strings.Cut(rest, ":")
		n, _ = strconv.Atoi(k)
		p[3] = c
	}
	if n != len(stripes)+1 {
		return nil, Errorf(400, "The media set has %d media families but only %d are provided. All members must be provided.", n, len(stripes)+1)
	}
	for _, sp := range stripes {
		var sb bytes.Buffer
		if err := f.prov.ReadServerFile(context.Background(), f.server, sp, &sb); err != nil || !strings.HasPrefix(sb.String(), "STRIPE|"+p[2]+"|") {
			return nil, Errorf(400, "%s is not a member of this media set.", sp)
		}
	}
	return p, nil
}

// A certificate file is "CER|<thumbprint>", its private key's
// "PVK|<password>".
func (f *msFake) ImportCertificate(ctx context.Context, name, cer, pvk, password string) error {
	var c, k bytes.Buffer
	if err := f.prov.ReadServerFile(ctx, f.server, cer, &c); err != nil || !strings.HasPrefix(c.String(), "CER|") {
		return Errorf(400, "Cannot read the certificate file %s.", cer)
	}
	if err := f.prov.ReadServerFile(ctx, f.server, pvk, &k); err != nil || k.String() != "PVK|"+password {
		return Errorf(400, "The private key password is invalid.")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	if _, ok := f.certs[name]; ok {
		return Errorf(400, "The certificate '%s' already exists.", name)
	}
	f.certs[name] = strings.TrimPrefix(c.String(), "CER|")
	return nil
}

func (f *msFake) BackupCertificate(ctx context.Context, name, cer, pvk, password string) error {
	f.mu.Lock()
	f.init()
	thumb, ok := f.certs[name]
	f.mu.Unlock()
	if !ok {
		return Errorf(400, "Cannot find the certificate '%s'.", name)
	}
	if err := f.prov.WriteServerFile(ctx, f.server, cer, strings.NewReader("CER|"+thumb)); err != nil {
		return err
	}
	return f.prov.WriteServerFile(ctx, f.server, pvk, strings.NewReader("PVK|"+password))
}

func (f *msFake) DropCertificate(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	for db, c := range f.tde {
		if c == name {
			return Errorf(400, "Cannot drop certificate '%s' because it is bound to a database encryption key in %s.", name, db)
		}
	}
	delete(f.certs, name)
	return nil
}

func (f *msFake) Certificates(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	var out []string
	for c := range f.certs {
		out = append(out, c)
	}
	sort.Strings(out)
	return out, nil
}

func (f *msFake) DecryptDatabase(_ context.Context, db string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	delete(f.tde, db)
	return nil
}

// fullContent is a full or differential backup's content and LSN.
func fullContent(payload string) (string, int) {
	c, lsn, ok := strings.Cut(payload, "\x00")
	if !ok {
		return payload, 0
	}
	n, _ := strconv.Atoi(lsn)
	return c, n
}

func (f *msFake) RestoreDatabase(_ context.Context, db, path string, o BAKRestore) error {
	f.mu.Lock()
	f.init()
	if err := f.failRestores; err != nil {
		f.mu.Unlock()
		return err
	}
	f.restores = append(f.restores, o)
	f.mu.Unlock()
	state := "ONLINE"
	switch {
	case o.Standby != "":
		state = "STANDBY"
	case o.NoRecovery:
		state = "RESTORING"
	}
	if o.RecoveryOnly {
		f.mu.Lock()
		defer f.mu.Unlock()
		if _, ok := f.dbs[db]; !ok {
			return Errorf(404, "Database '%s' does not exist.", db)
		}
		f.state[db] = "ONLINE"
		return nil
	}
	p, err := f.read(path, o.Stripes...)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if p[1] != "2" {
		content, lsn := fullContent(p[3])
		if rest, ok := strings.CutPrefix(content, "ENC:"); ok {
			thumb, c, _ := strings.Cut(rest, ":")
			name := ""
			for n, t := range f.certs {
				if t == thumb {
					name = n
				}
			}
			if name == "" {
				return Errorf(400, "Cannot find server certificate with thumbprint '%s'.", thumb)
			}
			f.tde[db], content = name, c
		} else {
			delete(f.tde, db)
		}
		f.dbs[db] = content
		f.lsn[db], f.logged[db] = lsn, lsn
		f.hist[db] = []msWrite{{LSN: lsn, At: time.Now().UTC(), Content: content}}
		f.chained[db] = true
		f.state[db] = state
		return nil
	}
	var lf msLogFile
	if err := json.Unmarshal([]byte(p[3]), &lf); err != nil {
		return err
	}
	if st := f.state[db]; st != "RESTORING" && st != "STANDBY" {
		return Errorf(400, "The database %s is not in the restoring state: the log cannot be restored.", db)
	}
	cur := f.lsn[db]
	if lf.First > cur {
		return Errorf(400, "The log in this backup set begins at LSN %d, which is too recent to apply to the database (%d).", lf.First, cur)
	}
	if lf.Last < cur {
		return Errorf(400, "The log in this backup set terminates at LSN %d, which is too early to apply to the database (%d).", lf.Last, cur)
	}
	var stop time.Time
	if o.StopAt != "" {
		stop, _ = time.Parse("2006-01-02T15:04:05.000", o.StopAt)
	}
	stopped := false
	for _, w := range lf.Writes {
		if w.LSN <= cur {
			continue
		}
		if !stop.IsZero() && w.At.Truncate(time.Millisecond).After(stop) {
			stopped = true
			break
		}
		f.dbs[db] = w.Content
		f.lsn[db] = w.LSN
		f.hist[db] = append(f.hist[db], w)
	}
	if !stopped {
		f.lsn[db] = lf.Last
	}
	f.logged[db] = f.lsn[db]
	f.state[db] = state
	return nil
}

func (f *msFake) BAKHeader(_ context.Context, path string, stripes ...string) ([]BAKSet, error) {
	p, err := f.read(path, stripes...)
	if err != nil {
		return nil, err
	}
	var n int
	fmt.Sscan(p[1], &n)
	set := BAKSet{Type: n, Database: p[2]}
	if n == 2 {
		var lf msLogFile
		_ = json.Unmarshal([]byte(p[3]), &lf)
		set.FirstLSN, set.LastLSN = strconv.Itoa(lf.First), strconv.Itoa(lf.Last)
	} else {
		_, lsn := fullContent(p[3])
		set.FirstLSN, set.LastLSN = strconv.Itoa(lsn), strconv.Itoa(lsn)
	}
	sets := []BAKSet{set}
	if strings.HasPrefix(p[3], "MULTI") {
		sets = append(sets, set)
	}
	return sets, nil
}

func (f *msFake) db(name string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.dbs[name]
	return v, ok
}

func (f *msFake) dbState(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	if _, ok := f.dbs[name]; !ok {
		return ""
	}
	if st := f.state[name]; st != "" {
		return st
	}
	return "ONLINE"
}

// set writes content into database name, a write of its own in its log.
func (f *msFake) set(name, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	f.lsn[name]++
	f.dbs[name] = content
	f.hist[name] = append(f.hist[name], msWrite{LSN: f.lsn[name], At: time.Now().UTC(), Content: content})
}

// reset is a new, empty server, as Remove leaves.
func (f *msFake) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dbs = map[string]string{}
	f.hist = nil
	f.failRestores = nil
	f.logins = []MSLogin{{Name: "sqlserver", PasswordHash: "0x0200AA", SID: "0x01FF", RootRole: true}}
	f.init()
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
	// src has no point-in-time recovery (sqlserverpitr_test.go has one
	// that does).
	call = svc.Instances.Clone("proj", "src", &sqladminapi.InstancesCloneRequest{
		CloneContext: &sqladminapi.CloneContext{DestinationInstanceName: "pitr", PointInTime: "2026-11-28T00:00:00Z"}})
	call.Header().Set(EULAHeader, "Y")
	if _, err := call.Do(); code(err) != 400 || !strings.Contains(err.Error(), "not enabled") {
		t.Errorf("a point-in-time clone of an instance without it: %v, want 400", err)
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
// clauses (striped files and encrypted ones in sqlservertde_test.go).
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
	if got, _ := fullContent(string(objs.objs["b/app.bak"])); got != "BAK|1|app|rows" {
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
	} else if raw, _ := io.ReadAll(zr); !strings.HasPrefix(string(raw), "BAK|1|app|rows\x00") {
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
		// Transaction logs are exported from an instance with point-in-time
		// recovery on (sqlserverpitr_test.go), which this is not.
		"TLOG":       {[]string{"app"}, &sqladminapi.ExportContextBakExportOptions{BakType: "TLOG"}, 400},
		"log window": {[]string{"app"}, &sqladminapi.ExportContextBakExportOptions{ExportLogStartTime: "2026-11-28T00:00:00Z"}, 400},
		"65 stripes": {[]string{"app"}, &sqladminapi.ExportContextBakExportOptions{StripeCount: 65}, 400},
	} {
		if _, err := export("gs://b/"+strings.ReplaceAll(name, " ", "")+".bak", c.dbs, c.o); code(err) != c.code {
			t.Errorf("export %s: %v, want %d", name, err, c.code)
		}
	}
	if _, err := svc.Instances.Export("proj", "ms", &sqladminapi.InstancesExportRequest{ExportContext: &sqladminapi.ExportContext{
		Uri: "gs://b/x.sql", FileType: "SQL", Databases: []string{"app"}}}).Do(); code(err) != 400 || !strings.Contains(err.Error(), "isn't supported") {
		// "Exporting from Cloud SQL to a SQL dump file isn't supported for
		// SQL Server."
		t.Errorf("a SQL export of SQL Server: %v, want 400", err)
	}
	if _, err := svc.Instances.Export("proj", "ms", &sqladminapi.InstancesExportRequest{ExportContext: &sqladminapi.ExportContext{
		Uri: "gs://b/x.csv", FileType: "CSV", Databases: []string{"app"},
		CsvExportOptions: &sqladminapi.ExportContextCsvExportOptions{SelectQuery: "SELECT 1"}}}).Do(); code(err) != 400 {
		// "CSV is not currently supported in Cloud SQL for SQL Server."
		t.Errorf("a CSV export of SQL Server: %v, want 400", err)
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
			EncryptionOptions: &sqladminapi.ImportContextBakImportOptionsEncryptionOptions{CertPath: "gs://b/c"}}, 400},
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
		Uri: "gs://b/x.csv", FileType: "CSV", Database: "app",
		CsvImportOptions: &sqladminapi.ImportContextCsvImportOptions{Table: "t"}}}).Do(); code(err) != 400 {
		t.Errorf("a CSV import into SQL Server: %v, want 400", err)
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
