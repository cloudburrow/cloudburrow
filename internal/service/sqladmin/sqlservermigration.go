package sqladmin

// Database Migration Service's homogeneous SQL Server migrations (#2257)
// restore a source's backup files from Cloud Storage into a Cloud SQL for
// SQL Server instance: its full backup, then a differential one and its
// transaction log backups, each left restoring (WITH NORECOVERY) until
// the database is promoted (RESTORE ... WITH RECOVERY), as Google's guides
// describe it (https://docs.cloud.google.com/database-migration/docs/sqlserver/guide,
// supported-backup-files and finalize-migration, read 2026-12-02). They
// run the statements an instances.import of fileType BAK runs
// (sqlserverbackup.go), in process, with what that import refuses and a
// migration needs: a transaction log backup is a .trn file, a
// differential one .bak, .dif or .diff ("db_name.epoch.ext, where ext is
// .bak, .dif or .diff"), and an encrypted backup's certificate is kept
// for the backups restored after it.

import (
	"context"
	"net/http"
	"sort"
	"strings"
)

// MigrationRestore is one RESTORE of a Database Migration Service
// migration into a SQL Server instance.
type MigrationRestore struct {
	// Database is the database restored.
	Database string
	// Bucket and Objects are the backup in Cloud Storage: one file, or a
	// striped backup's files.
	Bucket  string
	Objects []string
	// Kind is FULL, DIFF or TLOG.
	Kind string
	// NoRecovery leaves the database restoring; RecoveryOnly brings it
	// online, reading no backup.
	NoRecovery, RecoveryOnly bool
	// CertPath, PvkPath and PvkPassword are an encrypted backup's
	// certificate and private key (gs:// paths), imported into master
	// before the restore: a migration gives them with a database's full
	// backup, and the certificate stays for its later backups.
	CertPath, PvkPath, PvkPassword string
}

// MigrationBackupSet is a backup file's set, as RESTORE HEADERONLY reads
// it: its type (FULL, DIFF or TLOG), database and log sequence numbers.
type MigrationBackupSet struct {
	Kind, Database    string
	FirstLSN, LastLSN string
}

// ListMigrationObjects names the objects of bucket under prefix, through
// the instance's Cloud Storage.
func (s *Server) ListMigrationObjects(ctx context.Context, bucket, prefix string) ([]string, error) {
	if s.transfers == nil {
		return nil, unimplemented("a SQL Server migration", "this instance serves no Cloud Storage")
	}
	names, err := s.transfers.obj.List(ctx, bucket, prefix)
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	return names, nil
}

// MigrationDatabases are a SQL Server instance's user databases.
func (s *Server) MigrationDatabases(ctx context.Context, instance string) ([]string, error) {
	m, _, _, _, err := s.msOf(instance)
	if err != nil {
		return nil, err
	}
	dbs, err := m.ListDatabases(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, d := range dbs {
		if !msSystemDatabases[d.Name] {
			out = append(out, d.Name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// DropMigrationDatabase drops a database a migration restored (a restart).
func (s *Server) DropMigrationDatabase(ctx context.Context, instance, database string) error {
	m, _, _, _, err := s.msOf(instance)
	if err != nil {
		return err
	}
	if msSystemDatabases[database] {
		return Errorf(http.StatusBadRequest, "Invalid request: %s is a system database.", database)
	}
	return m.DeleteDatabase(ctx, database)
}

// RestoreForMigration runs one restore of a migration on instance, and
// answers the backup set it restored (none for RecoveryOnly).
func (s *Server) RestoreForMigration(ctx context.Context, instance string, r MigrationRestore) (MigrationBackupSet, error) {
	if s.transfers == nil && !r.RecoveryOnly {
		return MigrationBackupSet{}, unimplemented("a SQL Server migration", "this instance serves no Cloud Storage")
	}
	if msSystemDatabases[r.Database] {
		return MigrationBackupSet{}, Errorf(http.StatusBadRequest, "Invalid request: %s is a system database.", r.Database)
	}
	if err := checkName("database", r.Database); err != nil {
		return MigrationBackupSet{}, err
	}
	m, server, files, spec, err := s.msOf(instance)
	if err != nil {
		return MigrationBackupSet{}, err
	}
	if err := s.msWritable(instance); err != nil {
		return MigrationBackupSet{}, err
	}
	if spec.PITREnabled() {
		// "You can't enable point-in-time recovery on the destination
		// instance during the migration" (sqlserver/known-limitations).
		return MigrationBackupSet{}, Errorf(http.StatusBadRequest,
			"Invalid request: the Cloud SQL instance %s has point-in-time recovery enabled, which can't be on during a migration.", instance)
	}
	if err := s.busy(instance); err != nil {
		return MigrationBackupSet{}, err
	}
	ro := BAKRestore{Kind: r.Kind, NoRecovery: r.NoRecovery, RecoveryOnly: r.RecoveryOnly}
	if ro.Kind == "" {
		ro.Kind = "FULL"
	}
	if _, ok := bakTypeCode[ro.Kind]; !ok {
		return MigrationBackupSet{}, Errorf(http.StatusBadRequest, "Invalid request: %q is not FULL, DIFF or TLOG.", ro.Kind)
	}
	if r.RecoveryOnly {
		return MigrationBackupSet{}, m.RestoreDatabase(ctx, r.Database, "", ro)
	}
	if len(r.Objects) == 0 {
		return MigrationBackupSet{}, Errorf(http.StatusBadRequest, "Invalid request: no backup file to restore.")
	}
	if ro.Kind == "FULL" {
		dbs, err := m.ListDatabases(ctx)
		if err != nil {
			return MigrationBackupSet{}, err
		}
		for _, d := range dbs {
			if strings.EqualFold(d.Name, r.Database) {
				// Database Migration Service's own error (sqlserver/diagnose-issues).
				return MigrationBackupSet{}, Errorf(http.StatusConflict, "The following database already exists in destination: %s", r.Database)
			}
		}
	}
	var paths []string
	defer func() {
		for _, p := range paths {
			_ = files.RemoveServerFile(context.Background(), server, p)
		}
	}()
	for i, o := range r.Objects {
		data, err := s.transfers.obj.Read(ctx, r.Bucket, o)
		if err != nil {
			return MigrationBackupSet{}, err
		}
		p := msScratchFile("migrate", i)
		if err := files.WriteServerFile(ctx, server, p, strings.NewReader(string(data))); err != nil {
			return MigrationBackupSet{}, err
		}
		paths = append(paths, p)
	}
	ro.Stripes = paths[1:]
	if r.CertPath != "" {
		// The backup's certificate, in master before RESTORE reads it, and
		// kept there for the backups restored after it ("All backup files
		// must be encrypted with the same key").
		enc := &bakEncryption{CertPath: r.CertPath, PvkPath: r.PvkPath, PvkPassword: r.PvkPassword, KeepEncrypted: true}
		if _, err := s.importBAKCertificate(ctx, m, server, files, enc); err != nil {
			return MigrationBackupSet{}, err
		}
	}
	sets, err := m.BAKHeader(ctx, paths[0], ro.Stripes...)
	if err != nil {
		return MigrationBackupSet{}, err
	}
	if len(sets) != 1 {
		return MigrationBackupSet{}, Errorf(http.StatusBadRequest, "gs://%s/%s holds %d backup sets: only a backup with a single backup set is restored.", r.Bucket, r.Objects[0], len(sets))
	}
	set := MigrationBackupSet{Database: sets[0].Database, FirstLSN: sets[0].FirstLSN, LastLSN: sets[0].LastLSN}
	for k, code := range bakTypeCode {
		if sets[0].Type == code {
			set.Kind = k
		}
	}
	if set.Kind != ro.Kind {
		return set, Errorf(http.StatusBadRequest, "gs://%s/%s is not a %s backup (its backup set's type is %d).", r.Bucket, r.Objects[0], ro.Kind, sets[0].Type)
	}
	if err := m.RestoreDatabase(ctx, r.Database, paths[0], ro); err != nil {
		return set, err
	}
	return set, nil
}
