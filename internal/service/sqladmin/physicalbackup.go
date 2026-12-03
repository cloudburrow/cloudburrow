package sqladmin

// Physical backups (#2418): backupRuns.insert with backupKind PHYSICAL.
// Google documents only the enum (SqlBackupKind: "SNAPSHOT: Snapshot-based
// backups", "PHYSICAL: Physical backups"; BackupRun.backupKind "Specifies
// the kind of backup, PHYSICAL or DEFAULT_SNAPSHOT"; Backup.backupKind is
// output only), and no gcloud flag sets it (re-read 2026-12-03:
// docs.cloud.google.com/sql/docs/mysql/admin-api/rest/v1/SqlBackupKind and
// backup-recovery/backups). CloudBurrow's choices, each UNVERIFIED
// 2026-12-03 against Google:
//
//   - the default kind, unset or SQL_BACKUP_KIND_UNSPECIFIED, is SNAPSHOT,
//     which is what every backup run and backup already answers;
//   - a PHYSICAL backup is a physical copy of the server's data directory,
//     taken by the engine's own tool: pg_basebackup (tar format, with the
//     WAL it needs) for PostgreSQL, MySQL's clone plugin (CLONE LOCAL DATA
//     DIRECTORY, MySQL 8.0.17 and later) for MySQL;
//   - MySQL 5.6 and 5.7 have no clone plugin, and SQL Server's backups are
//     BACKUP DATABASE's files already: PHYSICAL is 501 there;
//   - a physical backup restores only into an instance of the same
//     databaseVersion, as Cloud SQL's restore documents for every backup
//     ("You can only restore from a backup to an instance with the same
//     database version as when the backup was taken"): the copy is started
//     as a scratch server inside the target's container, with the target's
//     own engine binaries, and its databases (and, on MySQL, its accounts)
//     replace the target's;
//   - point-in-time recovery is unchanged: each backup, of either kind,
//     also takes the instance's recovery base (pitr.go).

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
)

// Backup kinds, as SqlBackupKind names them.
const (
	BackupKindSnapshot = "SNAPSHOT"
	BackupKindPhysical = "PHYSICAL"
)

// PhysicalDumper is a Dumper that also takes and restores physical copies
// of a server's data directory.
type PhysicalDumper interface {
	// PhysicalUnsupported is why t's server cannot be backed up
	// physically, or "" when it can.
	PhysicalUnsupported(t DumpTarget) string
	// PhysicalDump writes a physical copy of t's data directory into dir,
	// which exists and is empty.
	PhysicalDump(ctx context.Context, t DumpTarget, dir string) error
	// PhysicalLoad replaces t's databases with those of the copy in dir.
	PhysicalLoad(ctx context.Context, t DumpTarget, dir string) error
}

// physicalMarker, in a backup's directory, says it holds a physical copy:
// every restore path (restoreBackup, restore to a new instance, Backup
// and DR) loads it as one.
const physicalMarker = "PHYSICAL"

// IsPhysicalDir says whether a backup's directory holds a physical copy.
func IsPhysicalDir(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, physicalMarker))
	return err == nil
}

// backupKindOf is a run's backupKind, SNAPSHOT for one taken before #2418.
func backupKindOf(r *BackupRun) string {
	if r.BackupKind == "" {
		return BackupKindSnapshot
	}
	return r.BackupKind
}

// normalBackupKind maps the request's backupKind to the run's.
func normalBackupKind(kind string) string {
	if kind == "" || kind == "SQL_BACKUP_KIND_UNSPECIFIED" {
		return BackupKindSnapshot
	}
	return kind
}

// backupKindField is backupRun.backupKind's rule: an enum value.
var backupKindField = fieldRule{how: fieldRefused, refuse: func(f string, v any) error {
	if notSet(v) {
		return nil
	}
	switch s, _ := v.(string); s {
	case "SQL_BACKUP_KIND_UNSPECIFIED", BackupKindSnapshot, BackupKindPhysical:
		return nil
	}
	return Errorf(http.StatusBadRequest, "Invalid value at 'body.%s' (type.googleapis.com/google.cloud.sql.v1.SqlBackupKind), %v", f, v)
}}

// physicalRefusal is why e cannot take a PHYSICAL backup, or nil.
func (s *Server) physicalRefusal(e Engine) error {
	if IsSQLServer(e.DatabaseVersion()) {
		return unimplemented("backupRuns.insert with backupKind PHYSICAL",
			"a SQL Server backup here is BACKUP DATABASE's files of each database; a physical copy of the instance is not built (#2418)")
	}
	p, ok := s.backups.dumper.(PhysicalDumper)
	if !ok {
		return unimplemented("backupRuns.insert with backupKind PHYSICAL", "this server's backup store takes logical dumps only")
	}
	if why := p.PhysicalUnsupported(s.target(e)); why != "" {
		return unimplemented("backupRuns.insert with backupKind PHYSICAL on "+e.DatabaseVersion(), why)
	}
	return nil
}

// physicalVersionRefusal refuses a physical backup's restore into an
// instance of another databaseVersion.
func physicalVersionRefusal(r BackupRun, target string) error {
	if backupKindOf(&r) == BackupKindPhysical && r.DatabaseVersion != target {
		return Errorf(http.StatusBadRequest, "Invalid request: backup run %s is a PHYSICAL backup of a %s instance; it can only be "+
			"restored into an instance with the same database version, not %s.", r.ID, r.DatabaseVersion, target)
	}
	return nil
}

// physicalDump takes t's physical copy into dir, and marks it one.
func (s *Server) physicalDump(ctx context.Context, t DumpTarget, dir string) error {
	p, ok := s.backups.dumper.(PhysicalDumper)
	if !ok {
		return unimplemented("a PHYSICAL backup", "this server's backup store takes logical dumps only")
	}
	if err := p.PhysicalDump(ctx, t, dir); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, physicalMarker), []byte(t.Version+"\n"), 0o600)
}
