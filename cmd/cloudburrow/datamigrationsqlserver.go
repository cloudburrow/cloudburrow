package main

import (
	"context"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/service/datamigration"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// SQL Server migrations (#2257): Database Migration Service restores a
// source's backup files from Cloud Storage into a Cloud SQL for SQL Server
// instance through Cloud SQL's own SQL Server statements, in process
// (sqladmin.RestoreForMigration). The instance runs only once its user
// accepted Microsoft's licence (#1916).

var _ datamigration.SQLServerBackend = (*dmsBackend)(nil)

func (b *dmsBackend) sqlServer() (*sqladmin.Server, error) {
	if b.sql == nil {
		return nil, apierror.FailedPrecondition("Cloud SQL is not served by this instance")
	}
	return b.sql, nil
}

func (b *dmsBackend) ListBackupObjects(ctx context.Context, bucket, prefix string) ([]string, error) {
	s, err := b.sqlServer()
	if err != nil {
		return nil, err
	}
	return s.ListMigrationObjects(ctx, bucket, prefix)
}

func (b *dmsBackend) TargetDatabases(ctx context.Context, t datamigration.Target) ([]string, error) {
	s, err := b.sqlServer()
	if err != nil {
		return nil, err
	}
	return s.MigrationDatabases(ctx, t.ID)
}

func (b *dmsBackend) RestoreBackup(ctx context.Context, t datamigration.Target, r datamigration.BackupRestore) (datamigration.BackupSet, error) {
	s, err := b.sqlServer()
	if err != nil {
		return datamigration.BackupSet{}, err
	}
	set, err := s.RestoreForMigration(ctx, t.ID, sqladmin.MigrationRestore{Database: r.Database, Bucket: r.Bucket, Objects: r.Objects,
		Kind: r.Kind, NoRecovery: r.NoRecovery, RecoveryOnly: r.RecoveryOnly, CertPath: r.CertPath, PvkPath: r.PvkPath, PvkPassword: r.PvkPassword})
	return datamigration.BackupSet{Kind: set.Kind, FirstLSN: set.FirstLSN, LastLSN: set.LastLSN}, err
}

func (b *dmsBackend) DropDatabase(ctx context.Context, t datamigration.Target, database string) error {
	s, err := b.sqlServer()
	if err != nil {
		return err
	}
	return s.DropMigrationDatabase(ctx, t.ID, database)
}
