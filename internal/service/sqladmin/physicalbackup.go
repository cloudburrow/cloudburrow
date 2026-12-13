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
//   - MySQL 5.6 and 5.7 have no clone plugin: their copy is taken by
//     Percona XtraBackup 2.4, which backs up both, and prepared (#2667);
//   - a SQL Server instance's physical backup is SQL Server's own
//     page-level one, BACKUP DATABASE of each user database with its
//     logins, the same files its SNAPSHOT backup holds, kept as a PHYSICAL
//     run and restored only into the same databaseVersion (#2667);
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
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"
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
		// SQL Server's BACKUP DATABASE is its physical backup (#2667).
		return nil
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
//
// On SQL Server the copy is the instance's BACKUP DATABASE files (msDump),
// SQL Server's own physical backup of each database's pages and log, which
// its restore (loadFrom, msLoad) reads back (#2667).
func (s *Server) physicalDump(ctx context.Context, t DumpTarget, dir string) error {
	if IsSQLServer(t.Version) {
		if err := s.msDump(ctx, t.Instance, dir, nil); err != nil {
			return err
		}
	} else {
		p, ok := s.backups.dumper.(PhysicalDumper)
		if !ok {
			return unimplemented("a PHYSICAL backup", "this server's backup store takes logical dumps only")
		}
		if err := p.PhysicalDump(ctx, t, dir); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(dir, physicalMarker), []byte(t.Version+"\n"), 0o600)
}

// PhysicalSwapper is a PhysicalDumper that restores a physical copy as
// Cloud SQL restores a backup into an instance (#2445): the target's
// server stops, its data directory is replaced by the copy, and it starts
// again on it, with its own configuration and its own server identity.
// Everything the copy holds (its databases, its users and their passwords)
// is then the instance's, as "Restoring from a backup ... overwrites all
// of the current data on the instance" (backup-recovery/restore).
type PhysicalSwapper interface {
	PhysicalSwap(ctx context.Context, t DumpTarget, dir string) error
}

// swappable is whether t's server takes a physical copy by a swap of its
// data directory: a created primary instance's server, with or without a
// high-availability standby. The standby replicates its primary's data
// directory, so a swap removes it and makes it again from the restored
// primary (PhysicalSwap, then restoreStandby). A restore into an instance
// with read replicas, or into a replica, is refused before this
// (restoreReplicaRefusal), as Cloud SQL refuses it. The servers `up` runs
// and a read pool's nodes load the copy's databases instead (PhysicalLoad).
func (s *Server) swappable(t DumpTarget) bool {
	if !t.Created {
		return false
	}
	spec, ok := s.specOfInstance(t.Instance)
	if !ok || spec.MasterInstanceName != "" || spec.PoolServer != "" || IsSQLServer(spec.DatabaseVersion) {
		return false
	}
	s.emu.RLock()
	defer s.emu.RUnlock()
	return len(s.replicaNamesLocked(spec.Project, t.Instance)) == 0
}

// restoreStandby makes a high-availability instance's standby again after
// a swap removed it (#2445): the provisioner's Start applies the standby
// afresh, which copies the restored primary and turns synchronous
// replication on again, as when the instance was created. A no-op for an
// instance without a standby.
func (s *Server) restoreStandby(ctx context.Context, instance string) error {
	spec, ok := s.specOfInstance(instance)
	if !ok || !spec.Regional() || s.writes == nil {
		return nil
	}
	if err := s.writes.prov.Start(ctx, spec); err != nil {
		return fmt.Errorf("make the standby of %s again from the restored primary: %w", instance, err)
	}
	return nil
}

// servesAgain waits until instance's server answers through its tunnel,
// which the swap's restart moved to a new pod.
func (s *Server) servesAgain(ctx context.Context, instance string) error {
	e := s.engine(instance)
	if e == nil {
		return nil
	}
	for {
		_, err := e.InstalledVersion(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the server of instance %s does not answer through its tunnel after the restore: %w", instance, err)
		case <-time.After(time.Second):
		}
	}
}

// PITRResetter is a PITRDumper that can drop a server's transaction log
// and recovery bases, which a restore into the instance deletes.
type PITRResetter interface {
	ResetPITR(ctx context.Context, t DumpTarget) error
}

// resetPITR starts instance's recovery window again after a backup was
// restored into it: "When you restore an existing instance using a backup,
// these archive logs are deleted and won't be available to perform a PITR.
// Only new logs generated after the restore is complete can be used for
// PITR" (docs.cloud.google.com/sql/docs/postgres/backup-recovery/restore,
// re-read 2026-12-12). Its bases and log, on its volume and in the backup
// store, are dropped, and a new base is taken. A no-op for an instance
// that keeps no log, and for SQL Server, whose restore does its own.
func (s *Server) resetPITR(ctx context.Context, t DumpTarget) error {
	spec, ok := s.pitrSpec(t.Instance)
	if !ok || IsSQLServer(spec.DatabaseVersion) {
		return nil
	}
	r, ok := s.pitr().(PITRResetter)
	if !ok {
		return nil
	}
	if err := r.ResetPITR(ctx, s.pitrTarget(t.Instance, spec)); err != nil {
		return fmt.Errorf("drop the transaction log the restore replaced: %w", err)
	}
	if err := os.RemoveAll(s.logStoreDir(t.Instance)); err != nil {
		return err
	}
	return s.takePITRBase(t.Instance)
}
