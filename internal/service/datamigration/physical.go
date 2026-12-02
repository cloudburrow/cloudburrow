package datamigration

// Physical dumps (#2257): a MySQL job's dumpType PHYSICAL, as Google's
// "Migrate your databases by using a Percona XtraBackup physical file"
// documents it (docs.cloud.google.com/database-migration/docs/mysql/migrate-with-physical-xtrabackup,
// read 2026-12-01): the source is backed up with Percona XtraBackup, the
// backup's files are uploaded to a Cloud Storage folder of their own, and
// the job's dumpPath names that folder (gcloud --dump-type=PHYSICAL
// --dump-path=gs://BUCKET/FOLDER; the console's Full dump method "Physical
// based" and Provide your folder). The destination's Cloud SQL replica is
// given the backup by Cloud SQL's startExternalSync with migrationType
// PHYSICAL (#1570), which prepares and restores it and then replicates
// from the source by GTID from the backup's position.

import (
	"context"
	"fmt"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// physical reports whether a job's dumpType is PHYSICAL.
func physical(j *dmspb.MigrationJob) bool { return str(j, "dump_type") == "PHYSICAL" }

// DumpType is a job's dumpType, "" when unset, for the console.
func DumpType(j *dmspb.MigrationJob) string { return str(j, "dump_type") }

// SetDumpType sets a job's dumpType (LOGICAL or PHYSICAL), for the
// console's Full dump method.
func SetDumpType(j *dmspb.MigrationJob, v string) { setStr(j, "dump_type", v) }

// checkDumpType validates a job's dumpType: "The type of the data dump.
// Supported for MySQL to CloudSQL for MySQL migrations only", LOGICAL when
// unset; PHYSICAL is "Physical file-based dump" (the migrationJobs
// reference, read 2026-12-01). A physical dump is read from the folder
// dumpPath names ("select the dedicated folder that contains the full
// backup file, and not the storage bucket itself"), and is a full backup:
// "You can only migrate from a full backup", so it migrates every
// database.
func checkDumpType(j *dmspb.MigrationJob, src, dst *dmspb.ConnectionProfile) error {
	switch dt := str(j, "dump_type"); dt {
	case "", "DUMP_TYPE_UNSPECIFIED", "LOGICAL":
		return nil
	case "PHYSICAL":
	default:
		return apierror.InvalidArgument("migration_job.dump_type %q must be LOGICAL or PHYSICAL", dt)
	}
	if src.GetMysql() == nil || dst.GetAlloydb() != nil || dst.GetPostgresql() != nil ||
		dst.GetCloudsql() != nil && !mysqlVersion(cloudSQLVersion(dst.GetCloudsql().GetSettings())) {
		return apierror.InvalidArgument("migration_job.dump_type PHYSICAL is supported for MySQL to Cloud SQL for MySQL migrations only")
	}
	if j.GetDumpPath() == "" {
		return apierror.InvalidArgument("migration_job.dump_path is required for dump_type PHYSICAL: the Cloud Storage folder (gs://BUCKET/FOLDER) that holds the Percona XtraBackup backup's files")
	}
	if len(j.GetDumpFlags().GetDumpFlags()) > 0 {
		return apierror.InvalidArgument("migration_job.dump_flags are mysqldump's, for dump_type LOGICAL")
	}
	if c, ok := objectsOf(j); ok && c.Type == "SPECIFIED_OBJECTS" || ok && len(c.Excluded) > 0 {
		return apierror.InvalidArgument("migration_job.objects_config: a physical dump is a full backup of the source, which migrates every database; select databases with dump_type LOGICAL")
	}
	return nil
}

// mysqlVersion reports whether a Cloud SQL database version is MySQL's.
func mysqlVersion(v string) bool { return len(v) > 6 && v[:6] == "MYSQL_" }

// PhysicalIssue is one finding of Cloud SQL's verification of a physical
// sync (a sql#externalSyncSettingError's type and detail).
type PhysicalIssue struct {
	Type, Detail string
}

// physicalCodes are the Database Migration Service verification codes of
// Cloud SQL's externalSyncSettingError types.
// UNVERIFIED (docs re-read 2026-12-01: https://docs.cloud.google.com/database-migration/docs/mysql/migrate-with-physical-xtrabackup):
// Google does not document this mapping; the backup folder's findings (INVALID_FILE_INFO,
// INSUFFICIENT_GCS_PERMISSIONS), which no MigrationJobVerificationError
// code names, are ERROR_CODE_UNSPECIFIED.
var physicalCodes = map[string]dmspb.MigrationJobVerificationError_ErrorCode{
	"CONNECTION_FAILURE":                  errConnection,
	"INCOMPATIBLE_DATABASE_VERSION":       errVersion,
	"INCOMPATIBLE_DATABASE_MINOR_VERSION": errVersion,
	"UNSUPPORTED_MIGRATION_TYPE":          dmspb.MigrationJobVerificationError_UNSUPPORTED_MIGRATION_TYPE,
	"UNSUPPORTED_GTID_MODE":               errGTID,
	"UNSUPPORTED_STORAGE_ENGINE":          errTableDef,
	"BINLOG_NOT_ENABLED":                  errRDBMS,
	"UNSUPPORTED_BINLOG_FORMAT":           errRDBMS,
	"UNSUPPORTED_DATABASE_SETTINGS":       errRDBMS,
	"INSUFFICIENT_PRIVILEGE":              errRDBMS,
	"REPLICA_ALREADY_SETUP":               dmspb.MigrationJobVerificationError_SOURCE_ALREADY_SETUP,
}

// verifyPhysical is a physical job's checks beyond verifyMySQL's own:
// Cloud SQL's verification of a PHYSICAL sync from the job's folder, run
// on its destination replica (the backup's files, its MySQL version, and
// the source's settings a physical copy keeps). An existing destination
// not demoted yet has no replica to run them on; its start, after the
// demotion, verifies again.
func (s *Server) verifyPhysical(ctx context.Context, jc jobContext) []*dmspb.MigrationJobVerificationError {
	if jc.target.Existing && !jc.demoted {
		return nil
	}
	issues, err := s.opts.Backend.VerifyPhysical(ctx, jc.target, jc.src, jc.job.GetDumpPath())
	if err != nil {
		return []*dmspb.MigrationJobVerificationError{verificationError(dmspb.MigrationJobVerificationError_ERROR_CODE_UNSPECIFIED,
			"The physical backup could not be verified: "+err.Error(), "Check the job's dump path and its destination.")}
	}
	var out []*dmspb.MigrationJobVerificationError
	for _, i := range issues {
		switch i.Type {
		case "UNSUPPORTED_GTID_MODE", "UNSUPPORTED_STORAGE_ENGINE", "CONNECTION_FAILURE":
			// verifyMySQL reports these itself.
			continue
		}
		code, ok := physicalCodes[i.Type]
		if !ok {
			code = dmspb.MigrationJobVerificationError_ERROR_CODE_UNSPECIFIED
		}
		out = append(out, verificationError(code, fmt.Sprintf("Physical backup %s: %s", jc.job.GetDumpPath(), i.Detail), i.Type))
	}
	return out
}
