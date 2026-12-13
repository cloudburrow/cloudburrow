package sqladmin

// SQL Server's backups, restores, clones and BAK files (#1916).
//
// Cloud SQL's backups "encompass the entire disk of the instance"
// (docs.cloud.google.com/sql/docs/sqlserver/backup-recovery/backups, read
// 2026-11-28). Here a SQL Server instance's backup is what SQL Server itself
// writes: a BACKUP DATABASE ... WITH COPY_ONLY of each user database (a
// copy-only backup leaves the user's own differential and log chains as
// they were, as Cloud SQL's disk snapshot does), with the server's SQL
// logins, their password hashes and SIDs (so the restored databases' users
// keep their logins) and their CustomerDbRootRole membership. A restore
// drops the target's user databases and logins, logs them in from the
// backup, and gives the instance its own sqlserver password and flags again,
// as each start does: "The restore process overwrites all of the current
// data on the instance" (backup-recovery/restoring).
//
// BACKUP and RESTORE read and write the server's own disk, so the .bak
// files are moved in and out of its container through the provisioner
// (ServerFiles), into msScratch in its volume, and removed afterwards.
//
// instances.export and instances.import of fileType BAK
// (docs.cloud.google.com/sql/docs/sqlserver/import-export/import-export-bak)
// run BACKUP DATABASE and RESTORE DATABASE or LOG on the one database
// named, with bakExportOptions' and bakImportOptions' clauses.

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ServerFiles moves files in and out of a SQL Server instance's server,
// whose BACKUP and RESTORE statements read and write its own disk. The
// provisioner implements it; server is the instance's server name
// (Spec.ServerName).
type ServerFiles interface {
	// ReadServerFile copies the file at path in the server's container to w.
	ReadServerFile(ctx context.Context, server, path string, w io.Writer) error
	// WriteServerFile writes r to path in the server's container, making
	// its directory first.
	WriteServerFile(ctx context.Context, server, path string, r io.Reader) error
	// RemoveServerFile removes path, if it is there.
	RemoveServerFile(ctx context.Context, server, path string) error
}

// msScratch is where, in the server's volume, BACKUP writes and RESTORE
// reads the .bak files CloudBurrow moves.
const msScratch = "/var/opt/mssql/cloudburrow"

// msDataDir is where a restored database's files are put.
const msDataDir = "/var/opt/mssql/data"

// MSLogin is one SQL login as a backup carries it: its password hash and
// SID in SQL Server's 0x hex.
type MSLogin struct {
	Name            string `json:"name"`
	PasswordHash    string `json:"passwordHash"`
	SID             string `json:"sid"`
	DefaultDatabase string `json:"defaultDatabase,omitempty"`
	Disabled        bool   `json:"disabled,omitempty"`
	CheckPolicy     bool   `json:"checkPolicy,omitempty"`
	CheckExpiration bool   `json:"checkExpiration,omitempty"`
	RootRole        bool   `json:"rootRole,omitempty"`
}

// BAKBackup is how BACKUP is run: bakExportOptions' bakType (FULL or
// DIFF) and whether a full backup is copy-only.
type BAKBackup struct {
	Differential bool
	CopyOnly     bool
	// Stripes are the stripe set's other files, after the first: a
	// striped export writes one backup across them all.
	Stripes []string
}

// BAKRestore is how RESTORE is run: bakImportOptions.
type BAKRestore struct {
	// Kind is FULL, DIFF or TLOG.
	Kind string
	// Replace overwrites a database of that name (a backup's restore).
	Replace      bool
	NoRecovery   bool
	RecoveryOnly bool
	StopAt       string
	StopAtMark   string
	// Standby, a read replica's, leaves the database read-only between
	// log restores, with its undo file at this path (WITH STANDBY).
	Standby string
	// KillSessions ends the other sessions using the database first: a
	// read replica's readers, which RESTORE needs gone.
	KillSessions bool
	// Stripes are the stripe set's other files, after the first (a
	// striped import).
	Stripes []string
}

// BAKSet is one backup set of a .bak file, as RESTORE HEADERONLY lists it.
type BAKSet struct {
	// Type is HEADERONLY's BackupType: 1 a full backup, 5 a differential
	// one, 2 a transaction log backup.
	Type     int
	Database string
	// FirstLSN and LastLSN are the set's log sequence numbers.
	FirstLSN, LastLSN string
}

// bakTypeCode is a bakType's HEADERONLY BackupType.
var bakTypeCode = map[string]int{"FULL": 1, "DIFF": 5, "TLOG": 2}

// msServer is what SQL Server's backups and BAK files need of a server:
// *SQLServer, or a test's fake.
type msServer interface {
	Engine
	BackupDatabase(ctx context.Context, db, path string, o BAKBackup) error
	RestoreDatabase(ctx context.Context, db, path string, o BAKRestore) error
	BAKHeader(ctx context.Context, path string, stripes ...string) ([]BAKSet, error)
	// The certificates of TDE and encrypted BAK files (sqlservertde.go).
	ImportCertificate(ctx context.Context, name, cer, pvk, password string) error
	BackupCertificate(ctx context.Context, name, cer, pvk, password string) error
	DropCertificate(ctx context.Context, name string) error
	Certificates(ctx context.Context) ([]string, error)
	DecryptDatabase(ctx context.Context, db string) error
	Logins(ctx context.Context) ([]MSLogin, error)
	ReplaceLogins(ctx context.Context, logins []MSLogin) error
	Setup(ctx context.Context, rootPassword string, flags []Flag) error
	// The transaction log chain's (sqlserverlog.go).
	PrepareLogChain(ctx context.Context, db string) error
	BackupLog(ctx context.Context, db, path string, o BAKLog) error
	ServerTime(ctx context.Context) (time.Time, error)
	// ReplicaIneligible names the databases that keep the instance from
	// having a read replica, and why.
	ReplicaIneligible(ctx context.Context) ([]string, error)
	// RunBatches runs a SQL file's batches (sqlservertransfer.go).
	RunBatches(ctx context.Context, database string, batches []string) error
}

// msManifest is a SQL Server backup's directory's index.
type msManifest struct {
	DatabaseVersion string       `json:"databaseVersion"`
	Databases       []msDumpedDB `json:"databases"`
	Logins          []MSLogin    `json:"logins"`
}

type msDumpedDB struct {
	Name string `json:"name"`
	File string `json:"file"`
}

const msManifestFile = "sqlserver.json"

// msOf is instance name's SQL Server server, its server name and the
// provisioner's ServerFiles, and its record.
func (s *Server) msOf(name string) (msServer, string, ServerFiles, Spec, error) {
	s.emu.RLock()
	defer s.emu.RUnlock()
	if s.writes == nil {
		return nil, "", nil, Spec{}, unimplemented("a SQL Server backup", instanceWhy)
	}
	c := s.writes.byName[name]
	if c == nil {
		// A read pool node's, by its name (#2345): its own server.
		if m, server, spec, ok := s.msPoolNodeLocked(name); ok {
			if files, fok := s.writes.prov.(ServerFiles); fok {
				return m, server, files, spec, nil
			}
		}
		return nil, "", nil, Spec{}, Errorf(http.StatusNotFound, "The Cloud SQL instance %s does not exist.", name)
	}
	m, ok := c.engine.(msServer)
	files, fok := s.writes.prov.(ServerFiles)
	if !ok || !fok {
		return nil, "", nil, Spec{}, unimplemented("a SQL Server backup or BAK file",
			"this server's provisioner cannot move files in and out of a SQL Server server")
	}
	return m, c.spec.ServerName(), files, c.spec, nil
}

// msPoolNodeLocked is SQL Server read pool node name's server, its
// server's name and its spec (#2345). Called with emu held.
func (s *Server) msPoolNodeLocked(name string) (msServer, string, Spec, bool) {
	for pool, c := range s.writes.byName {
		if !c.spec.ReadPool() || !strings.HasPrefix(name, pool+"-node-") {
			continue
		}
		pe, _ := c.engine.(*poolEngine)
		for i := 1; i <= c.spec.NodeCount && pe != nil; i++ {
			if poolNodeName(pool, i) == name {
				m, ok := pe.node(i).(msServer)
				return m, poolNodeServer(c.spec.ServerName(), i), c.spec.nodeSpec(i), ok
			}
		}
	}
	return nil, "", Spec{}, false
}

// dumpTo takes t's backup into dir: its engine's dump, or, on SQL Server,
// BACKUP DATABASE of its user databases (only those of only, when given).
func (s *Server) dumpTo(ctx context.Context, t DumpTarget, dir string, only []string) error {
	if IsSQLServer(t.Version) {
		return s.msDump(ctx, t.Instance, dir, only)
	}
	return s.backups.dumper.Dump(ctx, t, dir)
}

// loadFrom replaces t's databases with those dumped in dir.
func (s *Server) loadFrom(ctx context.Context, t DumpTarget, dir string) error {
	if IsSQLServer(t.Version) {
		return s.msLoad(ctx, t.Instance, dir)
	}
	if IsPhysicalDir(dir) {
		// A PHYSICAL backup (#2418): its copy is loaded as one.
		p, ok := s.backups.dumper.(PhysicalDumper)
		if !ok {
			return unimplemented("restoring a PHYSICAL backup", "this server's backup store takes logical dumps only")
		}
		if sw, ok := p.(PhysicalSwapper); ok && s.swappable(t) {
			// The target's data directory is replaced by the copy (#2445),
			// and the restore ends once the restarted server answers
			// through its tunnel again, as a restart's does.
			err := sw.PhysicalSwap(ctx, t, dir)
			if err == nil {
				err = s.servesAgain(ctx, t.Instance)
			}
			// A high-availability instance's standby, removed by the swap,
			// is made again from the primary, restored or (after a failed
			// swap, which starts it again on its own data) not.
			if serr := s.restoreStandby(ctx, t.Instance); err == nil {
				err = serr
			}
			return err
		}
		return p.PhysicalLoad(ctx, t, dir)
	}
	return s.backups.dumper.Load(ctx, t, dir)
}

// msScratchFile is a new file name in msScratch.
func msScratchFile(what string, i int) string {
	return fmt.Sprintf("%s/%s-%d-%03d.bak", msScratch, what, time.Now().UnixNano(), i)
}

func (s *Server) msDump(ctx context.Context, instance, dir string, only []string) error {
	m, server, files, spec, err := s.msOf(instance)
	if err != nil {
		return err
	}
	dbs, err := m.ListDatabases(ctx)
	if err != nil {
		return fmt.Errorf("list the databases: %w", err)
	}
	if len(only) > 0 {
		have := map[string]bool{}
		for _, d := range dbs {
			have[d.Name] = true
		}
		var picked []Database
		for _, n := range only {
			if !have[n] {
				return Errorf(http.StatusNotFound, "Database %s does not exist on instance %s.", n, instance)
			}
			picked = append(picked, Database{Name: n})
		}
		dbs = picked
	}
	logins, err := m.Logins(ctx)
	if err != nil {
		return fmt.Errorf("read the logins: %w", err)
	}
	man := msManifest{DatabaseVersion: spec.DatabaseVersion, Logins: logins}
	if err := os.MkdirAll(filepath.Join(dir, "databases"), 0o700); err != nil {
		return err
	}
	for i, d := range dbs {
		p := msScratchFile("backup", i)
		if err := files.WriteServerFile(ctx, server, p, strings.NewReader("")); err != nil {
			return fmt.Errorf("make %s: %w", msScratch, err)
		}
		if err := files.RemoveServerFile(ctx, server, p); err != nil {
			return err
		}
		if err := m.BackupDatabase(ctx, d.Name, p, BAKBackup{CopyOnly: true}); err != nil {
			_ = files.RemoveServerFile(ctx, server, p)
			return fmt.Errorf("back up %s: %w", d.Name, err)
		}
		rel := fmt.Sprintf("databases/%03d.bak", i)
		err := copyOut(ctx, files, server, p, filepath.Join(dir, filepath.FromSlash(rel)))
		_ = files.RemoveServerFile(ctx, server, p)
		if err != nil {
			return fmt.Errorf("copy the backup of %s: %w", d.Name, err)
		}
		man.Databases = append(man.Databases, msDumpedDB{Name: d.Name, File: rel})
	}
	raw, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, msManifestFile), raw, 0o600)
}

func copyOut(ctx context.Context, files ServerFiles, server, from, to string) error {
	f, err := os.OpenFile(to, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	err = files.ReadServerFile(ctx, server, from, f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func readMSManifest(dir string) (msManifest, error) {
	var man msManifest
	raw, err := os.ReadFile(filepath.Join(dir, msManifestFile))
	if err != nil {
		return man, fmt.Errorf("the backup holds no SQL Server databases: %w", err)
	}
	if err := json.Unmarshal(raw, &man); err != nil {
		return man, fmt.Errorf("%s: %w", msManifestFile, err)
	}
	for _, d := range man.Databases {
		if msSystemDatabases[d.Name] || strings.Contains(d.File, "..") {
			return man, fmt.Errorf("%s names %q, which is not a user database's backup", msManifestFile, d.Name)
		}
	}
	return man, nil
}

func (s *Server) msLoad(ctx context.Context, instance, dir string) error {
	man, err := readMSManifest(dir)
	if err != nil {
		return err
	}
	m, server, files, spec, err := s.msOf(instance)
	if err != nil {
		return err
	}
	current, err := m.ListDatabases(ctx)
	if err != nil {
		return fmt.Errorf("list the databases: %w", err)
	}
	for _, d := range current {
		if err := m.DeleteDatabase(ctx, d.Name); err != nil {
			return fmt.Errorf("drop %s: %w", d.Name, err)
		}
	}
	for i, d := range man.Databases {
		p := msScratchFile("restore", i)
		f, err := os.Open(filepath.Join(dir, filepath.FromSlash(d.File)))
		if err != nil {
			return fmt.Errorf("the backup of %s: %w", d.Name, err)
		}
		err = files.WriteServerFile(ctx, server, p, f)
		_ = f.Close()
		if err == nil {
			err = m.RestoreDatabase(ctx, d.Name, p, BAKRestore{Kind: "FULL", Replace: true})
		}
		_ = files.RemoveServerFile(ctx, server, p)
		if err != nil {
			return fmt.Errorf("restore %s: %w", d.Name, err)
		}
	}
	if err := m.ReplaceLogins(ctx, man.Logins); err != nil {
		return fmt.Errorf("restore the logins: %w", err)
	}
	// The instance keeps its own sqlserver password and flags, which each
	// start gives it.
	if err := m.Setup(ctx, spec.RootPassword, spec.Flags); err != nil {
		return fmt.Errorf("set up the sqlserver user and flags again: %w", err)
	}
	return nil
}

// sqlServerRestoreRefusal is why a backup of version cannot be restored
// into an instance of target, or nil: "You can only restore from a backup
// to an instance with the same database version as when the backup was
// taken", and "Backup and restore operations can't be used to upgrade an
// instance to a later version" (backup-recovery/restoring, read
// 2026-11-28). The release is compared; an edition change is a patch of
// the instance, and RESTORE reads a backup of any edition of its release.
func sqlServerRestoreRefusal(backup, target string) error {
	if !IsSQLServer(backup) && !IsSQLServer(target) {
		return nil
	}
	if SQLServerYear(backup) != SQLServerYear(target) {
		return Errorf(http.StatusBadRequest, "Invalid request: a %s backup can be restored only into an instance of the same "+
			"database version (SQL Server %s), not %s.", backup, SQLServerYear(backup), target)
	}
	return nil
}

// --- instances.export and instances.import of BAK files.

type bakExportJSON struct {
	Striped          bool   `json:"striped"`
	StripeCount      int64  `json:"stripeCount"`
	BakType          string `json:"bakType"`
	CopyOnly         *bool  `json:"copyOnly"`
	DifferentialBase bool   `json:"differentialBase"`
	ExportLogStart   string `json:"exportLogStartTime"`
	ExportLogEnd     string `json:"exportLogEndTime"`
}

// bakBackupOf is how an export of o runs BACKUP. copyOnly is deprecated
// ("Use differentialBase instead"), and "copyOnly backup can not be served
// as differential base" (the Admin API's BakExportOptions): a full export
// is copy-only unless differentialBase is set, or copyOnly is false.
func bakBackupOf(o *bakExportJSON) (BAKBackup, error) {
	if o == nil {
		return BAKBackup{CopyOnly: true}, nil
	}
	if o.StripeCount < 0 || o.StripeCount > msMaxStripes {
		// "The maximum number of stripes currently supported by Cloud SQL
		// for SQL Server is 64" (import-export-bak). UNVERIFIED (re-read 2026-12-01): the wording.
		return BAKBackup{}, Errorf(http.StatusBadRequest, "Invalid request: bakExportOptions.stripeCount must be between 1 and %d.", msMaxStripes)
	}
	if (o.ExportLogStart != "" || o.ExportLogEnd != "") && o.BakType != "TLOG" {
		return BAKBackup{}, Errorf(http.StatusBadRequest, "Invalid request: exportLogStartTime and exportLogEndTime apply only to "+
			"a transaction log export (bakType TLOG).")
	}
	switch o.BakType {
	case "", "BAK_TYPE_UNSPECIFIED", "FULL":
		if o.DifferentialBase && o.CopyOnly != nil && *o.CopyOnly {
			return BAKBackup{}, Errorf(http.StatusBadRequest, "Invalid request: a copyOnly backup can not be served as differential base.")
		}
		copyOnly := !o.DifferentialBase
		if o.CopyOnly != nil && !*o.CopyOnly {
			copyOnly = false
		}
		return BAKBackup{CopyOnly: copyOnly}, nil
	case "DIFF":
		if o.DifferentialBase || (o.CopyOnly != nil && *o.CopyOnly) {
			return BAKBackup{}, Errorf(http.StatusBadRequest, "Invalid request: copyOnly and differentialBase apply to a FULL export.")
		}
		return BAKBackup{Differential: true}, nil
	case "TLOG":
		// exportTLOG's (sqlservertransfer.go).
		return BAKBackup{}, nil
	}
	return BAKBackup{}, Errorf(http.StatusBadRequest, "Invalid request: bakExportOptions.bakType %q is not FULL, DIFF or TLOG.", o.BakType)
}

// exportBAK is instances.export of fileType BAK: "SQL Server instances:
// You must specify one database to be exported, and the fileType must be
// BAK" (ExportContext.databases).
func (s *Server) exportBAK(base, project string, e Engine, raw []byte, databases []string, bucket, object string,
	o *bakExportJSON) (any, error) {
	if !IsSQLServer(e.DatabaseVersion()) {
		return nil, Errorf(http.StatusBadRequest, "Invalid request: BAK files are SQL Server's; a %s instance exports SQL or CSV.", e.DatabaseVersion())
	}
	if len(databases) != 1 || databases[0] == "" {
		return nil, Errorf(http.StatusBadRequest, "Invalid request: a SQL Server export names exactly one database in exportContext.databases.")
	}
	if o != nil && o.BakType == "TLOG" {
		if _, _, _, _, err := s.msOf(e.Instance()); err != nil {
			return nil, err
		}
		x, err := s.tlogExportOf(e, o)
		if err != nil {
			return nil, err
		}
		// The uri is a folder: "the folder that the transaction logs are
		// exported to" (import-export-bak).
		return s.exportTLOG(base, project, e, raw, databases[0], bucket, object, x)
	}
	bo, err := bakBackupOf(o)
	if err != nil {
		return nil, err
	}
	m, server, files, spec, err := s.msOf(e.Instance())
	if err != nil {
		return nil, err
	}
	if spec.MasterInstanceName != "" && (bo.Differential || !bo.CopyOnly) {
		// Exports of DIFF, and FULL with differentialBase, are refused on a
		// read replica (import-export-bak). UNVERIFIED: the wording.
		// Docs re-read 2026-11-28, still unanswered: https://docs.cloud.google.com/sql/docs/sqlserver/import-export/import-export-bak
		return nil, Errorf(http.StatusBadRequest, "Invalid request: a differential export, or a full export that is a differential "+
			"base, can't be taken from a read replica.")
	}
	if err := s.busy(e.Instance()); err != nil {
		return nil, err
	}
	db := databases[0]
	ctxJSON := transferContextJSON(raw, "exportContext", "sql#exportContext", "BAK")
	if o != nil && (o.Striped || o.StripeCount > 0) {
		n := int(o.StripeCount)
		if n == 0 {
			n = msOptimalStripes(spec.Tier)
		}
		return s.transfer(base, project, e, "EXPORT", "exportContext", ctxJSON, func(ctx context.Context) error {
			return s.exportStriped(ctx, m, server, files, db, bucket, object, n, bo)
		}), nil
	}
	return s.transfer(base, project, e, "EXPORT", "exportContext", ctxJSON, func(ctx context.Context) error {
		// "If the file already exists, the request succeeds, but the
		// operation fails." (instances.export)
		if names, err := s.transfers.obj.List(ctx, bucket, object); err == nil {
			for _, n := range names {
				if n == object {
					return Errorf(http.StatusConflict, "gs://%s/%s already exists.", bucket, object)
				}
			}
		}
		p := msScratchFile("export", 0)
		if err := files.WriteServerFile(ctx, server, p, strings.NewReader("")); err != nil {
			return err
		}
		if err := files.RemoveServerFile(ctx, server, p); err != nil {
			return err
		}
		defer files.RemoveServerFile(context.Background(), server, p)
		if err := m.BackupDatabase(ctx, db, p, bo); err != nil {
			return err
		}
		var buf bytes.Buffer
		var w io.Writer = &buf
		var zw *gzip.Writer
		if strings.HasSuffix(object, ".gz") {
			zw = gzip.NewWriter(&buf)
			w = zw
		}
		if err := files.ReadServerFile(ctx, server, p, w); err != nil {
			return err
		}
		if zw != nil {
			if err := zw.Close(); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return errCancelled
		}
		return s.transfers.obj.Create(ctx, bucket, object, buf.Bytes())
	}), nil
}

type bakImportJSON struct {
	EncryptionOptions json.RawMessage `json:"encryptionOptions"`
	Striped           bool            `json:"striped"`
	NoRecovery        bool            `json:"noRecovery"`
	RecoveryOnly      bool            `json:"recoveryOnly"`
	BakType           string          `json:"bakType"`
	StopAt            string          `json:"stopAt"`
	StopAtMark        string          `json:"stopAtMark"`
}

// bakRestoreOf is how an import of o runs RESTORE.
func bakRestoreOf(o *bakImportJSON) (BAKRestore, error) {
	r := BAKRestore{Kind: "FULL"}
	if o == nil {
		return r, nil
	}
	switch o.BakType {
	case "", "BAK_TYPE_UNSPECIFIED", "FULL":
	case "DIFF", "TLOG":
		r.Kind = o.BakType
	default:
		return r, Errorf(http.StatusBadRequest, "Invalid request: bakImportOptions.bakType %q is not FULL, DIFF or TLOG.", o.BakType)
	}
	// "only one of 'noRecovery' and 'recoveryOnly' can be true"
	if o.NoRecovery && o.RecoveryOnly {
		return r, Errorf(http.StatusBadRequest, "Invalid request: only one of noRecovery and recoveryOnly can be true.")
	}
	if o.StopAt != "" && o.StopAtMark != "" {
		return r, Errorf(http.StatusBadRequest, "Invalid request: give stopAt or stopAtMark, not both.")
	}
	if o.StopAt != "" {
		at, err := time.Parse(time.RFC3339Nano, o.StopAt)
		if err != nil {
			return r, Errorf(http.StatusBadRequest, "Invalid request: bakImportOptions.stopAt %q is not an RFC 3339 timestamp.", o.StopAt)
		}
		r.StopAt = at.UTC().Format("2006-01-02T15:04:05.000")
	}
	if o.StopAtMark != "" && !stopAtMarkRE.MatchString(o.StopAtMark) {
		return r, Errorf(http.StatusBadRequest, "Invalid request: bakImportOptions.stopAtMark %q is not lsn:<number> or a mark's name.", o.StopAtMark)
	}
	r.NoRecovery, r.RecoveryOnly, r.StopAtMark = o.NoRecovery, o.RecoveryOnly, o.StopAtMark
	return r, nil
}

var stopAtMarkRE = regexp.MustCompile(`^(lsn:[0-9]+|[A-Za-z0-9_][A-Za-z0-9_ .-]{0,127})$`)

// importBAK is instances.import of fileType BAK into database: "prepare
// to specify a new database; don't create a database before starting the
// import of your BAK file", and "Cloud SQL only supports importing a full
// backup with a single backup set" (import-export-bak, read 2026-11-28).
// A .bak.gz file is gunzipped ("The only supported BAK extensions are .bak
// and .bak.gz").
func (s *Server) importBAK(base, project string, e Engine, raw []byte, database, uri, bucket, object string, o *bakImportJSON) (any, error) {
	if !IsSQLServer(e.DatabaseVersion()) {
		return nil, Errorf(http.StatusBadRequest, "Invalid request: BAK files are SQL Server's; a %s instance imports SQL or CSV.", e.DatabaseVersion())
	}
	if database == "" {
		return nil, Errorf(http.StatusBadRequest, "Invalid request: importContext.database, the database the BAK file is restored as, is required.")
	}
	if err := checkName("database", database); err != nil {
		return nil, err
	}
	if msSystemDatabases[database] {
		return nil, Errorf(http.StatusBadRequest, "Invalid request: %s is a system database.", database)
	}
	ro, err := bakRestoreOf(o)
	if err != nil {
		return nil, err
	}
	striped := o != nil && o.Striped
	enc, err := bakEncryptionOf(o)
	if err != nil {
		return nil, err
	}
	if enc != nil && ro.RecoveryOnly {
		// A recovery-only import reads no file. UNVERIFIED (re-read 2026-12-01): the wording.
		return nil, Errorf(http.StatusBadRequest, "Invalid request: bakImportOptions.encryptionOptions applies to an import that reads a backup, not recoveryOnly.")
	}
	if enc != nil && !enc.KeepEncrypted && (ro.NoRecovery || ro.Standby != "") {
		// Decrypting needs the database online, and a database left
		// restoring needs its certificate for what is restored next.
		// UNVERIFIED (re-read 2026-12-01): how Google treats this case, which it does not
		// document.
		return nil, Errorf(http.StatusBadRequest, "Invalid request: an encrypted import that leaves the database restoring "+
			"(noRecovery) needs encryptionOptions.keepEncrypted: the backup is decrypted only when the database comes online.")
	}
	if !ro.RecoveryOnly && !striped && !strings.HasSuffix(object, ".bak") && !strings.HasSuffix(object, ".bak.gz") {
		return nil, Errorf(http.StatusBadRequest, "Invalid request: %s: the only supported BAK extensions are .bak and .bak.gz.", uri)
	}
	m, server, files, spec, err := s.msOf(e.Instance())
	if err != nil {
		return nil, err
	}
	if err := s.msWritable(e.Instance()); err != nil {
		return nil, err
	}
	if spec.PITREnabled() && (ro.Kind != "FULL" || ro.NoRecovery) {
		// "Differential and transaction log BAK imports aren't supported on
		// instances with point-in-time recovery enabled": they need
		// noRecovery, which would leave a database outside the log chain
		// (import-export-bak). UNVERIFIED: the wording.
		// Docs re-read 2026-11-28, still unanswered: https://docs.cloud.google.com/sql/docs/sqlserver/import-export/import-export-bak
		return nil, Errorf(http.StatusBadRequest, "Invalid request: differential and transaction log imports, and imports with "+
			"noRecovery, aren't supported on an instance with point-in-time recovery enabled.")
	}
	if err := s.busy(e.Instance()); err != nil {
		return nil, err
	}
	ctxJSON := secretFree(transferContextJSON(raw, "importContext", "sql#importContext", "BAK"))
	return s.transfer(base, project, e, "IMPORT", "importContext", ctxJSON, func(ctx context.Context) error {
		if ro.RecoveryOnly {
			// "will just bring database online without downloading Bak
			// content"
			return m.RestoreDatabase(ctx, database, "", ro)
		}
		if ro.Kind == "FULL" {
			dbs, err := m.ListDatabases(ctx)
			if err != nil {
				return err
			}
			for _, d := range dbs {
				if strings.EqualFold(d.Name, database) {
					// UNVERIFIED: Google asks for a new database and does not
					// say how the import fails over an existing one.
					// Docs re-read 2026-11-28, still unanswered: https://docs.cloud.google.com/sql/docs/sqlserver/import-export/import-export-bak
					return Errorf(http.StatusConflict, "Database %s already exists: a full BAK import creates a new database.", database)
				}
			}
		}
		var p string
		if striped {
			paths, err := s.stripesIn(ctx, files, server, bucket, object, uri)
			defer func() {
				for _, q := range paths {
					_ = files.RemoveServerFile(context.Background(), server, q)
				}
			}()
			if err != nil {
				return err
			}
			p, ro.Stripes = paths[0], paths[1:]
		} else {
			data, err := s.transfers.obj.Read(ctx, bucket, object)
			if err != nil {
				return err
			}
			var rd io.Reader = bytes.NewReader(data)
			if strings.HasSuffix(object, ".gz") {
				zr, err := gzip.NewReader(rd)
				if err != nil {
					return Errorf(http.StatusBadRequest, "%s ends in .gz but is not gzip: %v", uri, err)
				}
				rd = zr
			}
			p = msScratchFile("import", 0)
			if err := files.WriteServerFile(ctx, server, p, rd); err != nil {
				return err
			}
			defer files.RemoveServerFile(context.Background(), server, p)
		}
		// drop is the removal of an encrypted backup's certificate once
		// no database uses it.
		drop := func() {}
		if enc != nil {
			// The backup's certificate, in master before RESTORE reads it.
			if drop, err = s.importBAKCertificate(ctx, m, server, files, enc); err != nil {
				return err
			}
		}
		sets, err := m.BAKHeader(ctx, p, ro.Stripes...)
		if err != nil {
			return err
		}
		if len(sets) != 1 {
			return Errorf(http.StatusBadRequest, "%s holds %d backup sets: Cloud SQL only supports importing a backup with a single backup set.", uri, len(sets))
		}
		if want := bakTypeCode[ro.Kind]; sets[0].Type != want {
			return Errorf(http.StatusBadRequest, "%s is not a %s backup (its backup set's type is %d).", uri, ro.Kind, sets[0].Type)
		}
		if err := m.RestoreDatabase(ctx, database, p, ro); err != nil {
			drop()
			if ctx.Err() != nil {
				return errCancelled
			}
			return err
		}
		if enc == nil || enc.KeepEncrypted {
			return nil
		}
		// "the imported backup will be decrypted, and the TDE certificate
		// won't be saved on the server" (use-tde).
		if err := m.DecryptDatabase(ctx, database); err != nil {
			return err
		}
		drop()
		return nil
	}), nil
}

func transferContextJSON(raw []byte, key, kind, fileType string) map[string]any {
	ctxJSON := map[string]any{}
	var outer map[string]json.RawMessage
	if err := json.Unmarshal(raw, &outer); err == nil {
		_ = json.Unmarshal(outer[key], &ctxJSON)
	}
	ctxJSON["kind"], ctxJSON["fileType"] = kind, fileType
	return ctxJSON
}

// --- The statements, on a real server.

func (m *SQLServer) longExec(ctx context.Context, stmts ...string) error {
	db, err := m.db()
	if err != nil {
		return err
	}
	defer db.Close()
	for _, s := range stmts {
		if _, err := db.ExecContext(ctx, s); err != nil {
			return msError(err)
		}
	}
	return nil
}

// BackupStatement is the BACKUP statement that writes db to path.
// CHECKSUM verifies each page as it is read; COMPRESSION is left out, as
// Express edition has none.
func BackupStatement(db, path string, o BAKBackup) string {
	with := []string{"FORMAT", "INIT", "CHECKSUM"}
	if o.Differential {
		with = append([]string{"DIFFERENTIAL"}, with...)
	} else if o.CopyOnly {
		with = append([]string{"COPY_ONLY"}, with...)
	}
	return "BACKUP DATABASE " + msIdent(db) + " TO " + msDisks(path, o.Stripes) + " WITH " + strings.Join(with, ", ")
}

func (m *SQLServer) BackupDatabase(ctx context.Context, db, path string, o BAKBackup) error {
	return m.longExec(ctx, BackupStatement(db, path, o))
}

// msFile is one file of a backup, as RESTORE FILELISTONLY lists it.
type msFile struct {
	Logical string
	// Type is D (data), L (log), F (full-text catalog) or S (FILESTREAM).
	Type string
}

var msFileChars = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// RestoreStatement is the RESTORE statement that restores db from path
// with o: a full restore MOVEs each of files into msDataDir, named by the
// database and the file's logical name, as a backup taken on another
// server (a Windows one included) names paths this one does not have.
func RestoreStatement(db, path string, o BAKRestore, files []msFile) string {
	if o.RecoveryOnly {
		return "RESTORE DATABASE " + msIdent(db) + " WITH RECOVERY"
	}
	kw := "DATABASE"
	if o.Kind == "TLOG" {
		kw = "LOG"
	}
	var with []string
	if o.Kind == "FULL" {
		base := msFileChars.ReplaceAllString(db, "_")
		data := 0
		for i, f := range files {
			name := base + "_" + msFileChars.ReplaceAllString(f.Logical, "_")
			var to string
			switch f.Type {
			case "L":
				to = fmt.Sprintf("%s/%s_%d.ldf", msDataDir, name, i)
			case "D":
				ext := "ndf"
				if data == 0 {
					ext = "mdf"
				}
				data++
				to = fmt.Sprintf("%s/%s_%d.%s", msDataDir, name, i, ext)
			default:
				// A full-text catalog or FILESTREAM container is a directory.
				to = fmt.Sprintf("%s/%s_%d", msDataDir, name, i)
			}
			with = append(with, "MOVE "+msString(f.Logical)+" TO "+msString(to))
		}
	}
	if o.Replace {
		with = append(with, "REPLACE")
	}
	switch {
	case o.Standby != "":
		with = append(with, "STANDBY = "+msString(o.Standby))
	case o.NoRecovery:
		with = append(with, "NORECOVERY")
	default:
		with = append(with, "RECOVERY")
	}
	if o.StopAt != "" {
		with = append(with, "STOPAT = "+msString(o.StopAt))
	}
	if o.StopAtMark != "" {
		with = append(with, "STOPATMARK = "+msString(o.StopAtMark))
	}
	return "RESTORE " + kw + " " + msIdent(db) + " FROM " + msDisks(path, o.Stripes) + " WITH " + strings.Join(with, ", ")
}

// queryColumns runs q and returns each row's named columns as strings,
// whatever other columns the server's version adds (RESTORE FILELISTONLY
// and HEADERONLY grow a column now and then).
func (m *SQLServer) queryColumns(ctx context.Context, q string, names ...string) ([][]string, error) {
	db, err := m.db()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, msError(err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	at := make([]int, len(names))
	for i, n := range names {
		at[i] = -1
		for j, c := range cols {
			if strings.EqualFold(c, n) {
				at[i] = j
			}
		}
		if at[i] < 0 {
			return nil, fmt.Errorf("%s answers no %s column", q, n)
		}
	}
	var out [][]string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make([]string, len(names))
		for i, j := range at {
			switch v := vals[j].(type) {
			case nil:
			case []byte:
				row[i] = string(v)
			default:
				row[i] = fmt.Sprint(v)
			}
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (m *SQLServer) RestoreDatabase(ctx context.Context, db, path string, o BAKRestore) error {
	var files []msFile
	if o.Kind == "FULL" && !o.RecoveryOnly {
		rows, err := m.queryColumns(ctx, "RESTORE FILELISTONLY FROM "+msDisks(path, o.Stripes), "LogicalName", "Type")
		if err != nil {
			return err
		}
		for _, r := range rows {
			files = append(files, msFile{Logical: r[0], Type: strings.TrimSpace(r[1])})
		}
	}
	stmts := []string{RestoreStatement(db, path, o, files)}
	if o.KillSessions {
		stmts = append([]string{killSessionsStatement(db)}, stmts...)
	}
	return m.longExec(ctx, stmts...)
}

func (m *SQLServer) BAKHeader(ctx context.Context, path string, stripes ...string) ([]BAKSet, error) {
	rows, err := m.queryColumns(ctx, "RESTORE HEADERONLY FROM "+msDisks(path, stripes), "BackupType", "DatabaseName", "FirstLSN", "LastLSN")
	if err != nil {
		return nil, err
	}
	var out []BAKSet
	for _, r := range rows {
		n, _ := strconv.Atoi(r[0])
		out = append(out, BAKSet{Type: n, Database: r[1], FirstLSN: r[2], LastLSN: r[3]})
	}
	return out, nil
}

// msLoginsQuery reads the SQL logins a backup carries: neither sa nor
// SQL Server's own (##...##).
const msLoginsQuery = `SELECT l.name, CONVERT(varchar(1024), l.password_hash, 1), CONVERT(varchar(256), l.sid, 1),
	ISNULL(l.default_database_name, N'master'), l.is_disabled, l.is_policy_checked, l.is_expiration_checked,
	ISNULL(IS_SRVROLEMEMBER(N'` + SQLServerRootRole + `', l.name), 0)
	FROM sys.sql_logins l WHERE l.name <> N'sa' AND l.name NOT LIKE N'##%' ORDER BY l.name`

func (m *SQLServer) Logins(ctx context.Context) ([]MSLogin, error) {
	ctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	db, err := m.db()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, msLoginsQuery)
	if err != nil {
		return nil, msError(err)
	}
	defer rows.Close()
	var out []MSLogin
	for rows.Next() {
		var l MSLogin
		var hash sql.NullString
		var role int
		if err := rows.Scan(&l.Name, &hash, &l.SID, &l.DefaultDatabase, &l.Disabled, &l.CheckPolicy, &l.CheckExpiration, &role); err != nil {
			return nil, err
		}
		l.PasswordHash, l.RootRole = hash.String, role == 1
		out = append(out, l)
	}
	return out, rows.Err()
}

var msHexRE = regexp.MustCompile(`^0x[0-9A-Fa-f]+$`)

// ReplaceLoginsStatements are the statements that make the server's SQL
// logins want's, given those it has: a login of another SID, or one not
// in want, is dropped (its sessions ended first, and a database it owns
// given to sa), the others are created with their hash and SID, or given
// their hash; then each gets its options and CustomerDbRootRole
// membership.
func ReplaceLoginsStatements(have, want []MSLogin) ([]string, error) {
	wanted := map[string]MSLogin{}
	for _, l := range want {
		if !msHexRE.MatchString(l.SID) || (l.PasswordHash != "" && !msHexRE.MatchString(l.PasswordHash)) {
			return nil, fmt.Errorf("login %q: its SID or password hash is not hex", l.Name)
		}
		wanted[l.Name] = l
	}
	var out []string
	kept := map[string]bool{}
	for _, h := range have {
		if w, ok := wanted[h.Name]; ok && strings.EqualFold(w.SID, h.SID) {
			kept[h.Name] = true
			continue
		}
		n := msString(h.Name)
		out = append(out,
			"DECLARE @k nvarchar(max) = N''; SELECT @k = @k + N'KILL ' + CAST(session_id AS nvarchar(12)) + N'; ' "+
				"FROM sys.dm_exec_sessions WHERE login_name = "+n+" AND session_id <> @@SPID; EXEC (@k)",
			"DECLARE @a nvarchar(max) = N''; SELECT @a = @a + N'ALTER AUTHORIZATION ON DATABASE::' + QUOTENAME(name) + N' TO [sa]; ' "+
				"FROM sys.databases WHERE owner_sid = SUSER_SID("+n+"); EXEC (@a)",
			"DROP LOGIN "+msIdent(h.Name))
	}
	for _, l := range want {
		id := msIdent(l.Name)
		pw := "N''"
		hashed := ""
		if l.PasswordHash != "" {
			pw, hashed = l.PasswordHash, " HASHED"
		}
		if kept[l.Name] {
			out = append(out, "ALTER LOGIN "+id+" WITH PASSWORD = "+pw+hashed)
		} else {
			out = append(out, "CREATE LOGIN "+id+" WITH PASSWORD = "+pw+hashed+", SID = "+l.SID+", CHECK_POLICY = OFF")
		}
		pol, exp := "OFF", "OFF"
		if l.CheckPolicy {
			pol = "ON"
		}
		if l.CheckExpiration && l.CheckPolicy {
			exp = "ON"
		}
		out = append(out, "ALTER LOGIN "+id+" WITH CHECK_EXPIRATION = OFF", "ALTER LOGIN "+id+" WITH CHECK_POLICY = "+pol,
			"ALTER LOGIN "+id+" WITH CHECK_EXPIRATION = "+exp)
		if d := l.DefaultDatabase; d != "" {
			out = append(out, "IF DB_ID("+msString(d)+") IS NOT NULL ALTER LOGIN "+id+" WITH DEFAULT_DATABASE = "+msIdent(d))
		}
		if l.Disabled {
			out = append(out, "ALTER LOGIN "+id+" DISABLE")
		} else {
			out = append(out, "ALTER LOGIN "+id+" ENABLE")
		}
		role := msIdent(SQLServerRootRole)
		if l.RootRole {
			out = append(out, "IF IS_SRVROLEMEMBER("+msString(SQLServerRootRole)+", "+msString(l.Name)+") = 0 ALTER SERVER ROLE "+role+" ADD MEMBER "+id)
		} else {
			out = append(out, "IF IS_SRVROLEMEMBER("+msString(SQLServerRootRole)+", "+msString(l.Name)+") = 1 ALTER SERVER ROLE "+role+" DROP MEMBER "+id)
		}
	}
	return out, nil
}

func (m *SQLServer) ReplaceLogins(ctx context.Context, want []MSLogin) error {
	have, err := m.Logins(ctx)
	if err != nil {
		return err
	}
	// The role the logins are members of, before they are added to it.
	role := msIdent(SQLServerRootRole)
	stmts := []string{"IF NOT EXISTS (SELECT 1 FROM sys.server_principals WHERE name = " + msString(SQLServerRootRole) + ") CREATE SERVER ROLE " + role}
	more, err := ReplaceLoginsStatements(have, want)
	if err != nil {
		return err
	}
	return m.longExec(ctx, append(stmts, more...)...)
}

// newSQLServerSpec readies spec, a new SQL Server instance made from
// another (a clone, a restore to a new instance): its user accepts
// Microsoft's licence for it as for instances.insert, or it is refused
// (412), and its sa login gets a password of its own.
func (s *Server) newSQLServerSpec(r *http.Request, spec *Spec) error {
	eula, err := s.eulaFor(r, spec.DatabaseVersion)
	if err != nil {
		return err
	}
	spec.MSSQLEULA, spec.SAPassword = eula, NewSAPassword()
	return nil
}

// cloneDatabaseNames checks cloneContext.databaseNames: "(SQL Server
// only) Clone only the specified databases from the source instance."
func cloneDatabaseNames(names []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, n := range names {
		if err := checkName("database", n); err != nil {
			return nil, err
		}
		if msSystemDatabases[n] {
			return nil, Errorf(http.StatusBadRequest, "Invalid request: %s is a system database; a clone copies user databases.", n)
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out, nil
}
