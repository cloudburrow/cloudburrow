package datamigration

// SQL Server homogeneous migrations (#2257): a SQL Server source's backup
// files, in Cloud Storage, restored into a Cloud SQL for SQL Server
// instance, as Google documents them (docs.cloud.google.com/database-migration/docs/sqlserver/:
// guide, supported-backup-files, export-backup-files, storage-buckets,
// create-source-connection-profile, create-destination-connection-profile,
// create-migration-job, migration-job-statuses, finalize-migration,
// known-limitations, backup-file-encryption and diagnose-issues; the REST
// reference's SqlServerConnectionProfile, SqlServerBackups and
// SqlServerHomogeneousMigrationJobConfig; gcloud 594's
// `connection-profiles create sqlserver` and `migration-jobs create`; all
// read 2026-12-02):
//
//   - the source connection profile names the bucket (backups.gcsBucket,
//     and optionally a gcsPrefix inside it) that holds the backups of
//     every database: each top-level folder is one database, with full/,
//     log/ and optionally diff/ in it;
//   - a full backup is db_name.epoch.bak, a differential one
//     db_name.epoch.ext (ext .bak, .dif or .diff), a transaction log
//     backup db_name.epoch.trn, epoch "a Unix timestamp in seconds"; a
//     striped full or differential backup's stripes sit in a folder named
//     with a Unix timestamp under full/ or diff/;
//   - the destination connection profile names an existing Cloud SQL for
//     SQL Server instance (cloudSqlId); "You can run only one migration
//     job for a single destination Cloud SQL for SQL Server instance";
//   - the job's sqlserverHomogeneousMigrationJobConfig gives the
//     databases (databaseBackups, "up to a maximum of 20 databases per
//     migration job", each with its backups' encryptionOptions when they
//     are encrypted), backupFilePattern ("The pattern must define one of
//     the following capture group sets": yy or yyyy, mm, dd, hh, mi and
//     ss, or epoch or timestamp; gcloud's default
//     `.*(\.|_)(<epoch>\d*)\.(trn|bak|trn\.final)`), useDiffBackup
//     ("Without that flag, the diff folder is ignored") and
//     promoteWhenReady ("Promote databases when ready");
//   - the job restores each database's full backup, its differential one,
//     then its transaction log backups as they arrive; uploading a log
//     backup "whose name ends in .trn.final" stops the continuous load:
//     once it is replicated the job is "Ready to promote"
//     (READY_FOR_PROMOTE), and promote (of the job, or of selected
//     databases with --databases-filter) brings the databases online,
//     the job then Completed;
//   - the errors are Google's: "The following database already exists in
//     destination: {database_name}" and "Missing WAL file at Log Sequence
//     Number (LSN) {log_number_here}".
//
// Here the destination is a Cloud SQL for SQL Server instance of this
// server, which runs only once its user accepted Microsoft's licence
// (#1916), and each restore runs on it through the Cloud SQL Admin API's
// SQL Server statements (sqladmin's RestoreForMigration). What is not
// served (a Cloud SQL for SQL Server source, whose backups Database
// Migration Service exports itself; distributed availability group
// migrations; a source reached at a host) answers UNIMPLEMENTED and is
// listed in docs/gaps.md.

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// SQLServerEngine is DatabaseEngine SQLSERVER, which clouddmspb v1.16.1
// does not name.
const SQLServerEngine = sqlServerEngine

// Phases clouddmspb v1.16.1 does not name.
const (
	phasePreparingTheDump = dmspb.MigrationJob_Phase(5)
	phaseReadyForPromote  = dmspb.MigrationJob_Phase(6)
)

// ssMaxDatabases is "up to a maximum of 20 databases per migration job"
// (sqlserver/known-limitations, backup-based migrations).
const ssMaxDatabases = 20

// SQLServerBackend is what a Backend serves for SQL Server migrations: the
// backups in Cloud Storage, and restores into a Cloud SQL for SQL Server
// destination. A Backend without it refuses them FAILED_PRECONDITION.
type SQLServerBackend interface {
	// ListBackupObjects names the objects of bucket under prefix.
	ListBackupObjects(ctx context.Context, bucket, prefix string) ([]string, error)
	// TargetDatabases are t's user databases.
	TargetDatabases(ctx context.Context, t Target) ([]string, error)
	// RestoreBackup runs one restore on t and answers the backup set it
	// restored.
	RestoreBackup(ctx context.Context, t Target, r BackupRestore) (BackupSet, error)
	// DropDatabase drops a database a restart restores again.
	DropDatabase(ctx context.Context, t Target, database string) error
}

// BackupRestore is one restore of a SQL Server migration.
type BackupRestore struct {
	Database string
	// Bucket and Objects are the backup: one file, or a striped backup's
	// files.
	Bucket  string
	Objects []string
	// Kind is FULL, DIFF or TLOG.
	Kind string
	// NoRecovery leaves the database restoring; RecoveryOnly brings it
	// online (promote).
	NoRecovery, RecoveryOnly bool
	// CertPath, PvkPath and PvkPassword are an encrypted database's
	// certificate, given with its full backup.
	CertPath, PvkPath, PvkPassword string
}

// BackupSet is the backup set a restore read.
type BackupSet struct {
	Kind              string
	FirstLSN, LastLSN string
}

// ssProfile is a connection profile's sqlserver.
type ssProfile struct {
	Host              string          `json:"host,omitempty"`
	Port              int             `json:"port,omitempty"`
	DbmPort           int             `json:"dbmPort,omitempty"`
	Username          string          `json:"username,omitempty"`
	Password          string          `json:"password,omitempty"`
	PasswordSet       bool            `json:"passwordSet,omitempty"`
	CloudSQLID        string          `json:"cloudSqlId,omitempty"`
	CloudSQLProjectID string          `json:"cloudSqlProjectId,omitempty"`
	Backups           *ssBackups      `json:"backups,omitempty"`
	Database          string          `json:"database,omitempty"`
	SSL               json.RawMessage `json:"ssl,omitempty"`
	PSC               json.RawMessage `json:"privateServiceConnectConnectivity,omitempty"`
	Static            json.RawMessage `json:"staticIpConnectivity,omitempty"`
	Private           json.RawMessage `json:"privateConnectivity,omitempty"`
	SSH               json.RawMessage `json:"forwardSshConnectivity,omitempty"`
}

type ssBackups struct {
	GCSBucket string `json:"gcsBucket,omitempty"`
	GCSPrefix string `json:"gcsPrefix,omitempty"`
}

// ssConfig is a job's sqlserverHomogeneousMigrationJobConfig.
type ssConfig struct {
	BackupFilePattern string             `json:"backupFilePattern,omitempty"`
	DatabaseBackups   []ssDatabaseBackup `json:"databaseBackups,omitempty"`
	UseDiffBackup     bool               `json:"useDiffBackup,omitempty"`
	PromoteWhenReady  bool               `json:"promoteWhenReady,omitempty"`
	DagConfig         *struct {
		SourceAg     string `json:"sourceAg,omitempty"`
		LinkedServer string `json:"linkedServer,omitempty"`
	} `json:"dagConfig,omitempty"`
}

type ssDatabaseBackup struct {
	Database          string        `json:"database,omitempty"`
	EncryptionOptions *ssEncryption `json:"encryptionOptions,omitempty"`
}

type ssEncryption struct {
	CertPath    string `json:"certPath,omitempty"`
	PvkPath     string `json:"pvkPath,omitempty"`
	PvkPassword string `json:"pvkPassword,omitempty"`
}

// sqlServerOf is a profile's sqlserver.
func sqlServerOf(p *dmspb.ConnectionProfile) (ssProfile, bool) {
	var v ssProfile
	if p == nil || !has(p, "sqlserver") || !decodeField(p, "sqlserver", &v) {
		return ssProfile{}, false
	}
	return v, true
}

// ssConfigOf is a job's sqlserverHomogeneousMigrationJobConfig.
func ssConfigOf(j *dmspb.MigrationJob) (ssConfig, bool) {
	var c ssConfig
	if j == nil || !has(j, "sqlserver_homogeneous_migration_job_config") || !decodeField(j, "sqlserverHomogeneousMigrationJobConfig", &c) {
		return ssConfig{}, false
	}
	return c, true
}

// ssIsSource is a sqlserver profile a job reads backups from.
func ssIsSource(p *dmspb.ConnectionProfile, v ssProfile) bool {
	return str(p, "role") == "SOURCE" || v.Backups != nil || v.Host != ""
}

// ssDestination is a sqlserver profile of an existing Cloud SQL for SQL
// Server instance.
func ssDestination(p *dmspb.ConnectionProfile) (ssProfile, bool) {
	v, ok := sqlServerOf(p)
	if !ok || ssIsSource(p, v) || v.CloudSQLID == "" {
		return ssProfile{}, false
	}
	return v, true
}

// ssSource is a sqlserver profile of backups in Cloud Storage.
func ssSource(p *dmspb.ConnectionProfile) (ssProfile, bool) {
	v, ok := sqlServerOf(p)
	if !ok || v.Backups == nil {
		return ssProfile{}, false
	}
	return v, true
}

// setOverlayField sets an added field of m to v's JSON.
func setOverlayField(m proto.Message, key string, v any) error {
	b, err := overlay.Marshal(m)
	if err != nil {
		return err
	}
	var j map[string]any
	if err := json.Unmarshal(b, &j); err != nil {
		return err
	}
	if v == nil {
		delete(j, key)
	} else {
		j[key] = v
	}
	if b, err = json.Marshal(j); err != nil {
		return err
	}
	proto.Reset(m)
	return overlay.Unmarshal(b, m)
}

// SetSQLServerProfile sets a profile's sqlserver from its JSON (the
// console's).
func SetSQLServerProfile(p *dmspb.ConnectionProfile, v map[string]any) error {
	return setOverlayField(p, "sqlserver", v)
}

// SetSQLServerConfig sets a job's sqlserverHomogeneousMigrationJobConfig
// from its JSON (the console's).
func SetSQLServerConfig(j *dmspb.MigrationJob, v map[string]any) error {
	return setOverlayField(j, "sqlserverHomogeneousMigrationJobConfig", v)
}

// SQLServerProfile is a profile's sqlserver as the console shows it: its
// bucket and prefix (a source) or its Cloud SQL instance (a destination).
func SQLServerProfile(p *dmspb.ConnectionProfile) (bucket, prefix, instance string, ok bool) {
	v, ok := sqlServerOf(p)
	if !ok {
		return "", "", "", false
	}
	if v.Backups != nil {
		bucket, prefix = v.Backups.GCSBucket, v.Backups.GCSPrefix
	}
	return bucket, prefix, v.CloudSQLID, true
}

// SQLServerJob is a job's SQL Server configuration as the console shows
// it.
type SQLServerJob struct {
	Databases        []string
	Encrypted        []string
	Pattern          string
	UseDiffBackup    bool
	PromoteWhenReady bool
}

// SQLServerJobOf is a job's SQL Server configuration.
func SQLServerJobOf(j *dmspb.MigrationJob) (SQLServerJob, bool) {
	c, ok := ssConfigOf(j)
	if !ok {
		return SQLServerJob{}, false
	}
	out := SQLServerJob{Pattern: c.BackupFilePattern, UseDiffBackup: c.UseDiffBackup, PromoteWhenReady: c.PromoteWhenReady}
	for _, d := range c.DatabaseBackups {
		out.Databases = append(out.Databases, d.Database)
		if d.EncryptionOptions != nil {
			out.Encrypted = append(out.Encrypted, d.Database)
		}
	}
	return out, true
}

// redactSQLServer clears a sqlserver profile's input-only password and
// SSL secrets in out.
func redactSQLServer(out *dmspb.ConnectionProfile) {
	v, ok := sqlServerOf(out)
	if !ok {
		return
	}
	v.PasswordSet, v.Password = v.Password != "" || v.PasswordSet, ""
	if len(v.SSL) > 0 {
		var ssl map[string]any
		if json.Unmarshal(v.SSL, &ssl) == nil {
			delete(ssl, "clientKey")
			delete(ssl, "clientCertificate")
			delete(ssl, "caCertificate")
			v.SSL, _ = json.Marshal(ssl)
		}
	}
	_ = setOverlayField(out, "sqlserver", v)
}

// checkSQLServerProfile validates a sqlserver profile; the caller holds
// mu.
func (s *Server) checkSQLServerProfile(p *dmspb.ConnectionProfile, v ssProfile) error {
	switch {
	case v.Backups != nil && v.Host != "":
		// gcloud: --gcs-bucket and --host are alternatives.
		return apierror.InvalidArgument("connection_profile.sqlserver: backups and host cannot both be set")
	case v.Backups != nil:
		if v.Backups.GCSBucket == "" {
			return apierror.InvalidArgument("connection_profile.sqlserver.backups.gcs_bucket is required")
		}
		if str(p, "role") == "DESTINATION" {
			return apierror.InvalidArgument("connection_profile.sqlserver.backups is a source's: the role must be SOURCE")
		}
		if v.CloudSQLID != "" {
			// A Cloud SQL for SQL Server source, whose backups Database
			// Migration Service exports itself (sqlserver/csql-sql-server-src-guide).
			return unimplemented("a Cloud SQL for SQL Server source",
				"Database Migration Service exports a Cloud SQL for SQL Server source's backups itself, which is not run here: export them to the bucket and create a source profile of the bucket (docs/gaps.md)")
		}
		if len(v.PSC) > 0 || len(v.Private) > 0 || len(v.SSH) > 0 {
			return apierror.InvalidArgument("connection_profile.sqlserver: a source of backups in Cloud Storage takes no connectivity")
		}
		return nil
	case v.Host != "" || str(p, "role") == "SOURCE":
		// A heterogeneous migration's source (#2257 round 7, hetero.go).
		return s.checkSQLServerSource(p, v)
	case v.CloudSQLID == "":
		return apierror.InvalidArgument("connection_profile.sqlserver: give backups.gcs_bucket for a source or cloud_sql_id for a destination")
	}
	if len(v.PSC) > 0 || len(v.Private) > 0 || len(v.SSH) > 0 {
		return unimplemented("a SQL Server destination's connectivity",
			"Database Migration Service restores the backups into a Cloud SQL for SQL Server destination itself; a destination's connectivity is a distributed availability group migration's (docs/gaps.md)")
	}
	if !s.opts.CloudSQL {
		return failedPrecondition("a Cloud SQL for SQL Server destination needs Cloud SQL: start the instance with --services including cloudsql")
	}
	if v.CloudSQLProjectID != "" {
		if m := profileRE.FindStringSubmatch(p.GetName()); m != nil && m[1] != v.CloudSQLProjectID {
			return apierror.InvalidArgument("connection_profile.sqlserver.cloud_sql_project_id: a destination is in the profile's project")
		}
	}
	return nil
}

// createSQLServerProfile creates a sqlserver profile; the caller holds mu.
func (s *Server) createSQLServerProfile(parent, name, requestID string, p *dmspb.ConnectionProfile, v ssProfile) (*longrunningpb.Operation, error) {
	probe := clone(p)
	probe.Name = name
	if err := s.checkSQLServerProfile(probe, v); err != nil {
		return nil, err
	}
	now := ts(s.now())
	p.Name, p.CreateTime, p.UpdateTime, p.Error, p.State = name, now, now, nil, dmspb.ConnectionProfile_READY
	if _, hetero := hsSource(p); hetero {
		if v.CloudSQLID != "" {
			// The source's Cloud SQL for SQL Server instance, checked to
			// be there and to run SQL Server.
			if s.opts.Backend == nil || !s.opts.CloudSQL {
				return nil, failedPrecondition("a Cloud SQL for SQL Server source needs Cloud SQL: start the instance with --services including cloudsql")
			}
			m := profileRE.FindStringSubmatch(name)
			project := v.CloudSQLProjectID
			if project == "" {
				project = m[1]
			}
			ver, err := s.opts.Backend.Existing(context.Background(), Target{CloudSQL: true, Existing: true, Project: project, Location: m[2], ID: v.CloudSQLID})
			if err != nil {
				return nil, err
			}
			if !strings.HasPrefix(ver, "SQLSERVER_") {
				return nil, apierror.InvalidArgument("the Cloud SQL instance %s runs %s, not SQL Server", v.CloudSQLID, ver)
			}
		}
		if p.Provider == dmspb.DatabaseProvider_DATABASE_PROVIDER_UNSPECIFIED && v.CloudSQLID != "" {
			p.Provider = dmspb.DatabaseProvider_CLOUDSQL
		}
	} else if v.Backups == nil {
		t, _ := s.targetOf(p)
		if s.opts.Backend == nil {
			return nil, failedPrecondition("this server runs no destinations")
		}
		ver, err := s.opts.Backend.Existing(context.Background(), t)
		if err != nil {
			e := apierror.From(err)
			if !strings.Contains(e.Message, t.ID) {
				return nil, &apierror.Error{Code: e.Code, Message: "the Cloud SQL instance " + t.ID + ": " + e.Message, Cause: err}
			}
			return nil, err
		}
		if !strings.HasPrefix(ver, "SQLSERVER_") {
			return nil, apierror.InvalidArgument("the destination %s runs %s, not SQL Server", t.ID, ver)
		}
		s.versions[name] = ver
		if p.Provider == dmspb.DatabaseProvider_DATABASE_PROVIDER_UNSPECIFIED {
			p.Provider = dmspb.DatabaseProvider_CLOUDSQL
		}
	} else if v.Backups.GCSPrefix != "" && !strings.HasSuffix(v.Backups.GCSPrefix, "/") {
		// UNVERIFIED (docs re-read 2026-12-02: sqlserver/create-source-connection-profile):
		// the prefix is a folder; Google's guide says it "should end with" a
		// separator, and a prefix without one is taken as that folder here.
		v.Backups.GCSPrefix += "/"
		if err := setOverlayField(p, "sqlserver", v); err != nil {
			return nil, apierror.Wrap(err)
		}
	}
	s.profiles[name] = p
	return s.done(parent, "create", name, requestID, redact(p))
}

// ssPatternRE finds a backupFilePattern's capture groups: Google writes
// them (<name>...) or (?<name>...).
var ssPatternRE = regexp.MustCompile(`\(\??<([A-Za-z_][A-Za-z0-9_]*)>`)

// ssPatternWhy is Google's description of the capture groups.
const ssPatternWhy = "The pattern must define one of the following capture group sets: #1 yy/yyyy, mm, dd, hh, mi and ss; #2 timestamp (or epoch), a Unix timestamp"

// compilePattern compiles a backupFilePattern: its named groups become
// Go's, and it matches a whole file name.
func compilePattern(p string) (*regexp.Regexp, error) {
	if strings.TrimSpace(p) == "" {
		return nil, apierror.InvalidArgument("migration_job.sqlserver_homogeneous_migration_job_config.backup_file_pattern is required")
	}
	src := ssPatternRE.ReplaceAllString(p, "(?P<$1>")
	re, err := regexp.Compile("^(?:" + src + ")$")
	if err != nil {
		return nil, apierror.InvalidArgument("migration_job.sqlserver_homogeneous_migration_job_config.backup_file_pattern %q is not a valid pattern: %v", p, err)
	}
	names := map[string]bool{}
	for _, n := range re.SubexpNames() {
		names[n] = true
	}
	set1 := (names["yy"] || names["yyyy"]) && names["mm"] && names["dd"] && names["hh"] && names["mi"] && names["ss"]
	set2 := names["timestamp"] || names["epoch"]
	if !set1 && !set2 {
		return nil, apierror.InvalidArgument("migration_job.sqlserver_homogeneous_migration_job_config.backup_file_pattern %q: %s", p, ssPatternWhy)
	}
	return re, nil
}

// fileTime is a backup file's time by the pattern; ok is false for a file
// the pattern does not name.
func fileTime(re *regexp.Regexp, name string) (time.Time, bool) {
	m := re.FindStringSubmatch(name)
	if m == nil {
		return time.Time{}, false
	}
	g := map[string]string{}
	for i, n := range re.SubexpNames() {
		if n != "" && i < len(m) {
			g[n] = m[i]
		}
	}
	for _, k := range []string{"timestamp", "epoch"} {
		if v, ok := g[k]; ok {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return time.Time{}, false
			}
			return time.Unix(n, 0).UTC(), true
		}
	}
	num := func(k string) (int, bool) {
		n, err := strconv.Atoi(g[k])
		return n, err == nil
	}
	year, ok := num("yyyy")
	if !ok {
		if year, ok = num("yy"); !ok {
			return time.Time{}, false
		}
		year += 2000
	}
	var parts [5]int
	for i, k := range []string{"mm", "dd", "hh", "mi", "ss"} {
		v, ok := num(k)
		if !ok {
			return time.Time{}, false
		}
		parts[i] = v
	}
	return time.Date(year, time.Month(parts[0]), parts[1], parts[2], parts[3], parts[4], 0, time.UTC), true
}

// ssDocumentedName is a backup file named as Google's guide names them,
// db_name.epoch.ext: a differential backup whose extension (.dif, .diff)
// a pattern such as gcloud's default does not name is read by it.
var ssDocumentedName = regexp.MustCompile(`^.+\.([0-9]+)\.(bak|dif|diff|trn|trn\.final)$`)

// checkSQLServerJob validates a SQL Server migration job; the caller
// holds mu.
func (s *Server) checkSQLServerJob(j *dmspb.MigrationJob, src, dst *dmspb.ConnectionProfile) error {
	if _, ok := ssSource(src); !ok {
		if v, ok := sqlServerOf(src); ok && v.Backups == nil {
			return apierror.InvalidArgument("migration_job.source %s is not a SQL Server source of backups in Cloud Storage", j.GetSource())
		}
		return apierror.InvalidArgument("migration_job.sqlserver_homogeneous_migration_job_config is for a SQL Server source: %s is not one", j.GetSource())
	}
	if _, ok := ssDestination(dst); !ok {
		return apierror.InvalidArgument("migration_job.destination %s is not a Cloud SQL for SQL Server connection profile", j.GetDestination())
	}
	c, ok := ssConfigOf(j)
	if !ok {
		return apierror.InvalidArgument("migration_job.sqlserver_homogeneous_migration_job_config is required for a SQL Server migration")
	}
	if c.DagConfig != nil {
		return unimplemented("migration_job.sqlserver_homogeneous_migration_job_config.dag_config",
			"a distributed availability group migration replicates from a running SQL Server source, which is not run here (docs/gaps.md)")
	}
	if j.GetType() != dmspb.MigrationJob_CONTINUOUS {
		// UNVERIFIED (docs re-read 2026-12-02: sqlserver/create-migration-job):
		// Google's console sets the type itself ("populated automatically and
		// can't be changed") and every guide's job is CONTINUOUS.
		return apierror.InvalidArgument("migration_job.type: a SQL Server migration from backup files is CONTINUOUS")
	}
	if _, err := compilePattern(c.BackupFilePattern); err != nil {
		return err
	}
	if len(c.DatabaseBackups) == 0 {
		return apierror.InvalidArgument("migration_job.sqlserver_homogeneous_migration_job_config.database_backups is required")
	}
	if len(c.DatabaseBackups) > ssMaxDatabases {
		return apierror.InvalidArgument("migration_job.sqlserver_homogeneous_migration_job_config.database_backups has %d databases: "+
			"a backup-based migration job migrates up to a maximum of %d databases", len(c.DatabaseBackups), ssMaxDatabases)
	}
	seen := map[string]bool{}
	for i, d := range c.DatabaseBackups {
		f := fmt.Sprintf("migration_job.sqlserver_homogeneous_migration_job_config.database_backups[%d]", i)
		if d.Database == "" {
			return apierror.InvalidArgument("%s.database is required", f)
		}
		if strings.ContainsAny(d.Database, "/") {
			return apierror.InvalidArgument("%s.database %q is not a database name", f, d.Database)
		}
		if strings.EqualFold(d.Database, "master") || strings.EqualFold(d.Database, "model") || strings.EqualFold(d.Database, "msdb") || strings.EqualFold(d.Database, "tempdb") {
			// "The master database ... isn't migrated."
			return apierror.InvalidArgument("%s.database %s is a system database, which is not migrated", f, d.Database)
		}
		if seen[strings.ToLower(d.Database)] {
			return apierror.InvalidArgument("%s.database %s is given twice", f, d.Database)
		}
		seen[strings.ToLower(d.Database)] = true
		if e := d.EncryptionOptions; e != nil {
			for _, x := range []struct{ field, v string }{{"cert_path", e.CertPath}, {"pvk_path", e.PvkPath}, {"pvk_password", e.PvkPassword}} {
				if x.v == "" {
					return apierror.InvalidArgument("%s.encryption_options.%s is required", f, x.field)
				}
			}
			for _, x := range []struct{ field, v string }{{"cert_path", e.CertPath}, {"pvk_path", e.PvkPath}} {
				if b, o := splitGS(x.v); b == "" || o == "" {
					return apierror.InvalidArgument("%s.encryption_options.%s %q must be gs://bucketName/fileName", f, x.field, x.v)
				}
			}
		}
	}
	switch {
	case j.GetDumpPath() != "" || len(j.GetDumpFlags().GetDumpFlags()) > 0 || str(j, "dump_type") != "":
		return apierror.InvalidArgument("migration_job: dump_path, dump_flags and dump_type are a MySQL migration's")
	case has(j, "objects_config"):
		return apierror.InvalidArgument("migration_job.objects_config: a SQL Server migration's databases are its database_backups")
	case j.GetCmekKeyName() != "":
		return apierror.InvalidArgument("migration_job.cmek_key_name is not supported for homogeneous migrations")
	case j.GetConversionWorkspace().GetName() != "" || j.GetFilter() != "":
		return apierror.InvalidArgument("migration_job.conversion_workspace and filter are a heterogeneous migration's")
	case has(j, "postgres_homogeneous_config") || has(j, "mysql_homogeneous_config"):
		return apierror.InvalidArgument("migration_job: postgres_homogeneous_config and mysql_homogeneous_config are not a SQL Server migration's")
	}
	// "You can run only one migration job for a single destination Cloud
	// SQL for SQL Server instance."
	dv, _ := ssDestination(dst)
	for _, o := range s.jobs {
		if o.GetName() == j.GetName() || o.GetDestination() == j.GetDestination() {
			continue
		}
		if od, ok := ssDestination(s.profiles[o.GetDestination()]); ok && od.CloudSQLID == dv.CloudSQLID {
			return failedPrecondition("the Cloud SQL for SQL Server instance %s is already the destination of the migration job %s: "+
				"you can run only one migration job for a single destination instance", dv.CloudSQLID, o.GetName())
		}
	}
	return nil
}

// splitGS splits gs://bucket/object.
func splitGS(u string) (bucket, object string) {
	rest, ok := strings.CutPrefix(u, "gs://")
	if !ok {
		return "", ""
	}
	bucket, object, _ = strings.Cut(rest, "/")
	return bucket, object
}

// isSQLServerJob is a SQL Server migration job.
func (s *Server) isSQLServerJob(j *dmspb.MigrationJob) bool {
	if j == nil {
		return false
	}
	if _, ok := ssConfigOf(j); ok {
		return true
	}
	_, ok := ssSource(s.profiles[j.GetSource()])
	return ok
}

// SQLServerObject is a database's progress in a SQL Server migration,
// kept with its JobObject.
type SQLServerObject struct {
	// Phase is the object's: FULL_DUMP, DIFF_BACKUP, CDC,
	// READY_FOR_PROMOTE, PROMOTE_IN_PROGRESS or PROMOTED.
	Phase string `json:"phase,omitempty"`
	// Full, Diff and Log are the last full, differential and log backups
	// restored (object names), FullAt and LogAt their times.
	Full   string    `json:"full,omitempty"`
	FullAt time.Time `json:"fullAt,omitempty"`
	Diff   string    `json:"diff,omitempty"`
	DiffAt time.Time `json:"diffAt,omitempty"`
	Log    string    `json:"log,omitempty"`
	LogAt  time.Time `json:"logAt,omitempty"`
	// Applied are the log backups restored.
	Applied []string `json:"applied,omitempty"`
	// LSN is the last restored backup's last log sequence number.
	LSN string `json:"lsn,omitempty"`
	// Final is set once a .trn.final log backup is restored.
	Final bool `json:"final,omitempty"`
	// Error is the database's failure: its migration stops.
	Error string `json:"error,omitempty"`
	Code  int32  `json:"code,omitempty"`
}

// ssObjectsLocked are a SQL Server job's database objects, made for its
// databaseBackups; the caller holds mu.
func (s *Server) ssObjectsLocked(j *dmspb.MigrationJob) []*JobObject {
	c, _ := ssConfigOf(j)
	have := map[string]*JobObject{}
	for _, o := range s.objects[j.GetName()] {
		have[o.Database] = o
	}
	var out []*JobObject
	now := s.now()
	for _, d := range c.DatabaseBackups {
		o := have[d.Database]
		if o == nil {
			o = &JobObject{ID: objectID(j.GetName(), d.Database), Database: d.Database, CreateTime: now, UpdateTime: now}
		}
		if o.SQLServer == nil {
			o.SQLServer = &SQLServerObject{}
		}
		out = append(out, o)
	}
	s.objects[j.GetName()] = out
	return out
}

// ssBackend is the Backend's SQL Server half.
func (s *Server) ssBackend() (SQLServerBackend, error) {
	b, ok := s.opts.Backend.(SQLServerBackend)
	if !ok || b == nil {
		return nil, failedPrecondition("this server does not run SQL Server migrations")
	}
	return b, nil
}

// ssFiles are one database's backup files, by folder.
type ssFiles struct {
	// full and diff are the backups: each a set of objects (a striped
	// backup's files, or one file) with its time.
	full, diff []ssBackupFile
	logs       []ssBackupFile
}

type ssBackupFile struct {
	objects []string
	at      time.Time
	final   bool
}

// ssList reads a database's folder.
func ssList(ctx context.Context, b SQLServerBackend, bucket, base string, re *regexp.Regexp) (ssFiles, error) {
	names, err := b.ListBackupObjects(ctx, bucket, base)
	if err != nil {
		return ssFiles{}, err
	}
	var out ssFiles
	striped := map[string]*ssBackupFile{}
	for _, n := range names {
		rel := strings.TrimPrefix(n, base)
		if rel == n || strings.HasSuffix(rel, "/") {
			continue
		}
		parts := strings.Split(rel, "/")
		kind := parts[0]
		switch {
		case len(parts) == 2 && (kind == "full" || kind == "diff" || kind == "log"):
			at, ok := fileTime(re, parts[1])
			if !ok {
				m := ssDocumentedName.FindStringSubmatch(parts[1])
				if m == nil {
					continue
				}
				sec, _ := strconv.ParseInt(m[1], 10, 64)
				at = time.Unix(sec, 0).UTC()
			}
			f := ssBackupFile{objects: []string{n}, at: at, final: strings.HasSuffix(parts[1], ".final")}
			switch kind {
			case "full":
				out.full = append(out.full, f)
			case "diff":
				out.diff = append(out.diff, f)
			default:
				out.logs = append(out.logs, f)
			}
		case len(parts) == 3 && (kind == "full" || kind == "diff"):
			// A striped backup: its stripes in a folder named with a Unix
			// timestamp.
			sec, err := strconv.ParseInt(parts[1], 10, 64)
			if err != nil {
				continue
			}
			key := kind + "/" + parts[1]
			f := striped[key]
			if f == nil {
				f = &ssBackupFile{at: time.Unix(sec, 0).UTC()}
				striped[key] = f
			}
			f.objects = append(f.objects, n)
		}
	}
	for k, f := range striped {
		sort.Strings(f.objects)
		if strings.HasPrefix(k, "full/") {
			out.full = append(out.full, *f)
		} else {
			out.diff = append(out.diff, *f)
		}
	}
	byTime := func(fs []ssBackupFile) {
		sort.Slice(fs, func(i, j int) bool {
			if !fs[i].at.Equal(fs[j].at) {
				return fs[i].at.Before(fs[j].at)
			}
			return fs[i].objects[0] < fs[j].objects[0]
		})
	}
	byTime(out.full)
	byTime(out.diff)
	byTime(out.logs)
	return out, nil
}

// ssBase is a database's folder in the source's bucket.
func ssBase(src ssProfile, db string) string {
	return src.Backups.GCSPrefix + db + "/"
}

// ssVerify checks a SQL Server job: each database's folder has a full
// backup, the destination has no database of its name, and an encrypted
// database's certificate and key are there.
func (s *Server) ssVerify(ctx context.Context, jc jobContext) []*dmspb.MigrationJobVerificationError {
	b, err := s.ssBackend()
	if err != nil {
		return []*dmspb.MigrationJobVerificationError{verificationError(dmspb.MigrationJobVerificationError_ERROR_CODE_UNSPECIFIED, err.Error(), "")}
	}
	src, _ := ssSource(jc.srcProfile)
	c, _ := ssConfigOf(jc.job)
	re, err := compilePattern(c.BackupFilePattern)
	if err != nil {
		return []*dmspb.MigrationJobVerificationError{verificationError(dmspb.MigrationJobVerificationError_INVALID_CONNECTION_PROFILE_CONFIG, err.Error(), "")}
	}
	var errs []*dmspb.MigrationJobVerificationError
	existing, err := b.TargetDatabases(ctx, jc.target)
	if err != nil {
		errs = append(errs, verificationError(dmspb.MigrationJobVerificationError_CONNECTION_FAILURE,
			fmt.Sprintf("The destination Cloud SQL for SQL Server instance %s cannot be reached: %v", jc.target.ID, err), ""))
	}
	have := map[string]bool{}
	for _, d := range existing {
		have[strings.ToLower(d)] = true
	}
	// A database the job already restored (a restart of others) is its
	// own, not a conflict.
	s.mu.Lock()
	for _, o := range s.objects[jc.name] {
		if o.SQLServer != nil && (o.SQLServer.Full != "" || o.SQLServer.Phase == "PROMOTED") {
			delete(have, strings.ToLower(o.Database))
		}
	}
	s.mu.Unlock()
	for _, d := range c.DatabaseBackups {
		if have[strings.ToLower(d.Database)] {
			// Google's (sqlserver/diagnose-issues).
			errs = append(errs, verificationError(dmspb.MigrationJobVerificationError_EXISTING_CONFLICTING_DATABASES,
				"The following database already exists in destination: "+d.Database,
				"Rename the database's folder in the Cloud Storage bucket and create the migration job again, or drop the database from the destination."))
		}
		files, err := ssList(ctx, b, src.Backups.GCSBucket, ssBase(src, d.Database), re)
		if err != nil {
			errs = append(errs, verificationError(dmspb.MigrationJobVerificationError_CONNECTION_FAILURE,
				fmt.Sprintf("The backups of %s in gs://%s/%s cannot be read: %v", d.Database, src.Backups.GCSBucket, ssBase(src, d.Database), err), ""))
			continue
		}
		if len(files.full) == 0 {
			// UNVERIFIED (docs re-read 2026-12-02: sqlserver/supported-backup-files):
			// the code and wording; "A full backup is required".
			errs = append(errs, verificationError(dmspb.MigrationJobVerificationError_ERROR_CODE_UNSPECIFIED,
				fmt.Sprintf("No full backup of %s was found in gs://%s/%sfull/", d.Database, src.Backups.GCSBucket, ssBase(src, d.Database)),
				"A full backup is required: name it db_name.epoch.bak, or put a striped backup's files in a folder named with a Unix timestamp."))
		}
		if e := d.EncryptionOptions; e != nil {
			for _, u := range []string{e.CertPath, e.PvkPath} {
				bk, obj := splitGS(u)
				names, err := b.ListBackupObjects(ctx, bk, obj)
				found := false
				for _, n := range names {
					found = found || n == obj
				}
				if err != nil || !found {
					errs = append(errs, verificationError(dmspb.MigrationJobVerificationError_ERROR_CODE_UNSPECIFIED,
						fmt.Sprintf("The encryption file %s of %s was not found", u, d.Database), ""))
				}
			}
		}
	}
	return errs
}

// ssBegin verifies a SQL Server job (unless skip) and starts its runner.
func (s *Server) ssBegin(ctx context.Context, jc jobContext, skip bool) (dmspb.MigrationJob_State, dmspb.MigrationJob_Phase, error) {
	if !skip {
		if errs := s.ssVerify(ctx, jc); len(errs) > 0 {
			return dmspb.MigrationJob_STATE_UNSPECIFIED, 0, verificationFailed(errs)
		}
	}
	s.mu.Lock()
	s.started[jc.name] = s.now()
	if j := s.jobs[jc.name]; j != nil {
		j.Error, j.EndTime = nil, nil
		for _, o := range s.ssObjectsLocked(j) {
			if o.SQLServer.Phase == "" {
				o.SQLServer.Phase = "FULL_DUMP"
			}
		}
	}
	s.mu.Unlock()
	s.ssRun(jc)
	return dmspb.MigrationJob_RUNNING, dmspb.MigrationJob_FULL_DUMP, nil
}

// ssRun restores the job's backups beside the request, polling the bucket
// for new ones, until it is stopped or every database is promoted.
func (s *Server) ssRun(jc jobContext) {
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	if c := s.cancel[jc.name]; c != nil {
		c()
	}
	s.cancel[jc.name] = cancel
	s.mu.Unlock()
	s.background(func() {
		defer cancel()
		for {
			done := s.ssStep(ctx, jc)
			if done || ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(s.poll()):
			}
		}
	})
}

// ssStarting reports whether state is one a start, restart or resume
// holds the job in while it starts the runner: transition sets RUNNING
// only once its step (ssBegin, which starts the runner) returns, so the
// runner's first steps may see it and must wait, not stop.
func ssStarting(state dmspb.MigrationJob_State) bool {
	switch state {
	case dmspb.MigrationJob_STARTING, dmspb.MigrationJob_RESTARTING, dmspb.MigrationJob_RESUMING:
		return true
	}
	return false
}

// ssStep restores what is new for each database and updates the job's
// phase; it reports whether the runner is done.
func (s *Server) ssStep(ctx context.Context, jc jobContext) bool {
	b, err := s.ssBackend()
	if err != nil {
		return true
	}
	src, _ := ssSource(jc.srcProfile)
	c, _ := ssConfigOf(jc.job)
	re, err := compilePattern(c.BackupFilePattern)
	if err != nil {
		return true
	}
	enc := map[string]*ssEncryption{}
	for _, d := range c.DatabaseBackups {
		enc[d.Database] = d.EncryptionOptions
	}
	s.mu.Lock()
	j := s.jobs[jc.name]
	if j == nil || j.State != dmspb.MigrationJob_RUNNING || j.Phase == dmspb.MigrationJob_PROMOTE_IN_PROGRESS {
		done := j == nil || (j.State != dmspb.MigrationJob_RUNNING && !ssStarting(j.State))
		s.mu.Unlock()
		return done
	}
	var work []JobObject
	for _, o := range s.ssObjectsLocked(j) {
		w := *o
		if o.SQLServer != nil {
			// A copy: the object's state is written under the lock.
			st := *o.SQLServer
			st.Applied = append([]string(nil), o.SQLServer.Applied...)
			w.SQLServer = &st
		}
		work = append(work, w)
	}
	s.mu.Unlock()
	for _, o := range work {
		if ctx.Err() != nil {
			return true
		}
		st := *o.SQLServer
		if st.Error != "" || st.Phase == "PROMOTED" || st.Phase == "PROMOTE_IN_PROGRESS" || st.Final {
			continue
		}
		next, err := s.ssAdvance(ctx, b, jc.target, src, re, c.UseDiffBackup, o.Database, enc[o.Database], st)
		s.mu.Lock()
		for _, cur := range s.objects[jc.name] {
			if cur.Database != o.Database || cur.SQLServer == nil {
				continue
			}
			*cur.SQLServer = next
			cur.UpdateTime = s.now()
			if err != nil && ctx.Err() == nil {
				cur.SQLServer.Error, cur.SQLServer.Code = ssErrorText(err, next), int32(apierror.From(err).Code)
			}
		}
		_ = s.save()
		s.mu.Unlock()
	}
	return s.ssSettle(ctx, jc, c.PromoteWhenReady)
}

// ssErrorText is a database's failure as the job shows it: a log backup
// out of the chain is Google's "Missing WAL file" error.
func ssErrorText(err error, st SQLServerObject) string {
	msg := err.Error()
	if strings.Contains(msg, "too recent to apply") {
		lsn := st.LSN
		if lsn == "" {
			lsn = "unknown"
		}
		return "Missing WAL file at Log Sequence Number (LSN) " + lsn
	}
	return msg
}

// ssAdvance restores a database's next backups: its newest full backup,
// then (with useDiffBackup) its newest differential one after it, then
// its log backups after them, in order.
func (s *Server) ssAdvance(ctx context.Context, b SQLServerBackend, t Target, src ssProfile, re *regexp.Regexp, useDiff bool, db string,
	enc *ssEncryption, st SQLServerObject) (SQLServerObject, error) {
	files, err := ssList(ctx, b, src.Backups.GCSBucket, ssBase(src, db), re)
	if err != nil {
		return st, err
	}
	restore := func(f ssBackupFile, kind string, withKey bool) (BackupSet, error) {
		r := BackupRestore{Database: db, Bucket: src.Backups.GCSBucket, Objects: f.objects, Kind: kind, NoRecovery: true}
		if withKey && enc != nil {
			r.CertPath, r.PvkPath, r.PvkPassword = enc.CertPath, enc.PvkPath, enc.PvkPassword
		}
		return b.RestoreBackup(ctx, t, r)
	}
	if st.Full == "" {
		if len(files.full) == 0 {
			return st, nil
		}
		f := files.full[len(files.full)-1]
		set, err := restore(f, "FULL", true)
		if err != nil {
			return st, err
		}
		st.Full, st.FullAt, st.LSN, st.Phase = f.objects[0], f.at, set.LastLSN, "CDC"
		if useDiff {
			st.Phase = "DIFF_BACKUP"
		}
	}
	if useDiff && st.Diff == "" {
		var f *ssBackupFile
		for i := range files.diff {
			if files.diff[i].at.After(st.FullAt) {
				f = &files.diff[i]
			}
		}
		if f != nil {
			set, err := restore(*f, "DIFF", false)
			if err != nil {
				return st, err
			}
			st.Diff, st.DiffAt, st.LSN = f.objects[0], f.at, set.LastLSN
		}
		st.Phase = "CDC"
	}
	since := st.FullAt
	if st.DiffAt.After(since) {
		since = st.DiffAt
	}
	applied := map[string]bool{}
	for _, a := range st.Applied {
		applied[a] = true
	}
	for _, f := range files.logs {
		name := f.objects[0]
		if applied[name] || f.at.Before(since) {
			continue
		}
		set, err := restore(f, "TLOG", false)
		if err != nil {
			if strings.Contains(err.Error(), "too early to apply") {
				// A log backup the full or differential backup already
				// holds: nothing of it is restored.
				st.Applied = append(st.Applied, name)
				continue
			}
			return st, err
		}
		st.Applied = append(st.Applied, name)
		st.Log, st.LogAt, st.LSN = name, f.at, set.LastLSN
		if f.final {
			// "Ready to promote" once the final log backup is replicated.
			st.Final, st.Phase = true, "READY_FOR_PROMOTE"
			break
		}
	}
	return st, nil
}

// ssSettle sets a SQL Server job's phase from its databases', promotes
// the ready ones when it promotes when ready, and completes the job once
// every database is promoted; it reports whether the runner is done.
func (s *Server) ssSettle(ctx context.Context, jc jobContext, promoteWhenReady bool) bool {
	if promoteWhenReady {
		s.mu.Lock()
		var ready []string
		for _, o := range s.objects[jc.name] {
			if o.SQLServer != nil && o.SQLServer.Phase == "READY_FOR_PROMOTE" && o.SQLServer.Error == "" {
				ready = append(ready, o.Database)
			}
		}
		s.mu.Unlock()
		if len(ready) > 0 {
			_ = s.ssPromoteDatabases(ctx, jc, ready)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[jc.name]
	if j == nil || j.State != dmspb.MigrationJob_RUNNING || j.Phase == dmspb.MigrationJob_PROMOTE_IN_PROGRESS {
		return j == nil || (j.State != dmspb.MigrationJob_RUNNING && !ssStarting(j.State))
	}
	phase, promoted, total := s.ssPhaseLocked(jc.name)
	if total > 0 && promoted == total {
		j.State, j.Phase, j.EndTime, j.UpdateTime = dmspb.MigrationJob_COMPLETED, dmspb.MigrationJob_PHASE_UNSPECIFIED, ts(s.now()), ts(s.now())
		delete(s.cancel, jc.name)
		_ = s.save()
		return true
	}
	if j.Phase != phase {
		j.Phase, j.UpdateTime = phase, ts(s.now())
	}
	j.Error = nil
	for _, o := range s.objects[jc.name] {
		if o.SQLServer != nil && o.SQLServer.Error != "" {
			// "Running with errors": the job runs on, the database's
			// object FAILED (UNVERIFIED (docs re-read 2026-12-02:
			// sqlserver/migration-job-statuses): the job's error field).
			j.Error = statusOf(&apierror.Error{Code: codes.Code(o.SQLServer.Code),
				Message: fmt.Sprintf("the database %s failed: %s", o.Database, o.SQLServer.Error)})
			break
		}
	}
	_ = s.save()
	return false
}

// ssPhaseLocked is a SQL Server job's phase from its databases': the
// full dump until every database's full (and differential) backup is
// restored, then CDC, then READY_FOR_PROMOTE once every database not
// promoted is ready.
func (s *Server) ssPhaseLocked(job string) (dmspb.MigrationJob_Phase, int, int) {
	phase := phaseReadyForPromote
	promoted, total, pending := 0, 0, 0
	for _, o := range s.objects[job] {
		if o.SQLServer == nil {
			continue
		}
		total++
		switch o.SQLServer.Phase {
		case "PROMOTED":
			promoted++
			continue
		case "", "FULL_DUMP", "DIFF_BACKUP":
			phase = dmspb.MigrationJob_FULL_DUMP
		case "CDC":
			if phase != dmspb.MigrationJob_FULL_DUMP {
				phase = dmspb.MigrationJob_CDC
			}
		}
		pending++
	}
	if pending == 0 {
		phase = phaseReadyForPromote
	}
	return phase, promoted, total
}

// ssPromoteDatabases brings dbs online (RESTORE WITH RECOVERY), each then
// PROMOTED.
func (s *Server) ssPromoteDatabases(ctx context.Context, jc jobContext, dbs []string) error {
	b, err := s.ssBackend()
	if err != nil {
		return err
	}
	set := func(db, phase, msg string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, o := range s.objects[jc.name] {
			if o.Database == db && o.SQLServer != nil {
				o.SQLServer.Phase, o.UpdateTime = phase, s.now()
				if msg != "" {
					o.SQLServer.Error = msg
				}
				if phase == "PROMOTED" {
					o.Promoted = true
				}
			}
		}
		_ = s.save()
	}
	for _, db := range dbs {
		set(db, "PROMOTE_IN_PROGRESS", "")
		if _, err := b.RestoreBackup(ctx, jc.target, BackupRestore{Database: db, RecoveryOnly: true}); err != nil {
			set(db, "READY_FOR_PROMOTE", err.Error())
			return fmt.Errorf("promote %s: %w", db, err)
		}
		set(db, "PROMOTED", "")
	}
	return nil
}

// ssReadyLocked are a SQL Server job's databases that are ready to be
// promoted, and those that are not (nor promoted).
func (s *Server) ssReadyLocked(job string) (ready, notReady []string) {
	for _, o := range s.objects[job] {
		if o.SQLServer == nil || o.SQLServer.Phase == "PROMOTED" {
			continue
		}
		if o.SQLServer.Phase == "READY_FOR_PROMOTE" && o.SQLServer.Error == "" {
			ready = append(ready, o.Database)
		} else {
			notReady = append(notReady, o.Database)
		}
	}
	return ready, notReady
}

// ssPromote is promote of a SQL Server job: of every database, once the
// job is READY_FOR_PROMOTE, or of filter's, each ready.
func (s *Server) ssPromote(name string, filter []string, partial bool) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	if _, err := s.jobLocked(name); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	var err error
	ready, notReady := s.ssReadyLocked(name)
	isReady := map[string]bool{}
	for _, d := range ready {
		isReady[d] = true
	}
	known := map[string]bool{}
	for _, o := range s.objects[name] {
		known[o.Database] = o.SQLServer != nil && o.SQLServer.Phase != "PROMOTED"
	}
	var dbs []string
	switch {
	case partial:
		for _, d := range filter {
			switch {
			case !known[d]:
				err = apierror.InvalidArgument("objects_filter: %s is not a database migration job %s migrates and has not promoted", d, name)
			case !isReady[d]:
				err = failedPrecondition("the database %s of migration job %s is not ready to promote: it is promoted once its final transaction log backup (.trn.final) is restored", d, name)
			}
			if err != nil {
				break
			}
		}
		dbs = filter
	case len(notReady) > 0:
		// UNVERIFIED (docs re-read 2026-12-02: sqlserver/finalize-migration,
		// migration-job-statuses): the refusal's wording; Google's job is
		// promoted once it is "Ready to promote".
		err = failedPrecondition("migration job %s is not ready to promote: %s %s not restored its final transaction log backup (.trn.final) yet",
			name, strings.Join(notReady, ", "), map[bool]string{true: "has", false: "have"}[len(notReady) == 1])
	default:
		dbs = ready
	}
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	allowed := []dmspb.MigrationJob_State{dmspb.MigrationJob_RUNNING}
	return s.transition(name, "promote", allowed, dmspb.MigrationJob_RUNNING, dmspb.MigrationJob_PROMOTE_IN_PROGRESS,
		func(ctx context.Context, jc jobContext) (dmspb.MigrationJob_State, dmspb.MigrationJob_Phase, error) {
			if err := s.ssPromoteDatabases(ctx, jc, dbs); err != nil {
				return dmspb.MigrationJob_RUNNING, phaseReadyForPromote, err
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			phase, promoted, total := s.ssPhaseLocked(jc.name)
			if promoted == total {
				if cur := s.jobs[jc.name]; cur != nil {
					cur.EndTime = ts(s.now())
				}
				if c := s.cancel[jc.name]; c != nil {
					c()
					delete(s.cancel, jc.name)
				}
				return dmspb.MigrationJob_COMPLETED, dmspb.MigrationJob_PHASE_UNSPECIFIED, nil
			}
			return dmspb.MigrationJob_RUNNING, phase, nil
		})
}

// ssRestart restarts a SQL Server job: its databases (all of them, the
// failed ones with restartFailedObjects, or filter's) are dropped from the
// destination and restored from their backups again.
func (s *Server) ssRestart(name string, filter []string, partial, failedOnly, skip bool) (*longrunningpb.Operation, error) {
	allowed := []dmspb.MigrationJob_State{dmspb.MigrationJob_STOPPED, dmspb.MigrationJob_FAILED, dmspb.MigrationJob_RUNNING}
	return s.transition(name, "restart", allowed, dmspb.MigrationJob_RESTARTING, 0,
		func(ctx context.Context, jc jobContext) (dmspb.MigrationJob_State, dmspb.MigrationJob_Phase, error) {
			b, err := s.ssBackend()
			if err != nil {
				return dmspb.MigrationJob_FAILED, 0, err
			}
			s.stopRunner(jc.name)
			s.mu.Lock()
			pick := map[string]bool{}
			for _, d := range filter {
				pick[d] = true
			}
			var dbs []string
			for _, o := range s.ssObjectsLocked(s.jobs[jc.name]) {
				switch {
				case o.SQLServer.Phase == "PROMOTED":
					if pick[o.Database] {
						s.mu.Unlock()
						return dmspb.MigrationJob_STATE_UNSPECIFIED, 0, failedPrecondition("the database %s of migration job %s is promoted: it is not restarted", o.Database, jc.name)
					}
				case partial && !pick[o.Database]:
				case failedOnly && o.SQLServer.Error == "":
				default:
					dbs = append(dbs, o.Database)
				}
			}
			s.mu.Unlock()
			for _, db := range dbs {
				if err := b.DropDatabase(ctx, jc.target, db); err != nil && apierror.From(err).Code != codes.NotFound {
					return dmspb.MigrationJob_FAILED, 0, fmt.Errorf("drop %s from the destination: %w", db, err)
				}
			}
			s.mu.Lock()
			for _, o := range s.objects[jc.name] {
				for _, d := range dbs {
					if o.Database == d && o.SQLServer != nil {
						*o.SQLServer = SQLServerObject{Phase: "FULL_DUMP"}
						o.UpdateTime = s.now()
					}
				}
			}
			s.mu.Unlock()
			// Their destination databases dropped, they pass verification.
			return s.ssBegin(ctx, jc, skip || len(dbs) == 0)
		})
}

// ssDatabaseState is a SQL Server job's database object's state and phase.
func ssDatabaseState(j *dmspb.MigrationJob, o *JobObject) (state, phase string, errMsg string, code int32) {
	st := o.SQLServer
	switch {
	case st.Phase == "PROMOTED":
		return "COMPLETED", "PROMOTED", "", 0
	case st.Error != "":
		return "FAILED", st.Phase, st.Error, st.Code
	case j.State == dmspb.MigrationJob_NOT_STARTED || j.State == dmspb.MigrationJob_DRAFT || st.Phase == "":
		return "NOT_STARTED", "", "", 0
	case j.State == dmspb.MigrationJob_STOPPING || j.State == dmspb.MigrationJob_STOPPED || j.State == dmspb.MigrationJob_RESTARTING:
		return j.State.String(), st.Phase, "", 0
	case j.State == dmspb.MigrationJob_FAILED:
		return "FAILED", st.Phase, "", 0
	case j.State == dmspb.MigrationJob_DELETING:
		return "REMOVING", st.Phase, "", 0
	}
	return "RUNNING", st.Phase, "", 0
}

// SQLServerDatabaseRow is a SQL Server job's database as the console's
// Databases tab lists it.
type SQLServerDatabaseRow struct {
	Database, State, Phase, Error, LastBackup string
}

// SQLServerDatabases are a SQL Server job's databases with their progress.
func (s *Server) SQLServerDatabases(job string) []SQLServerDatabaseRow {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[job]
	if j == nil || !s.isSQLServerJob(j) {
		return nil
	}
	var out []SQLServerDatabaseRow
	for _, o := range s.ssObjectsLocked(j) {
		state, phase, msg, _ := ssDatabaseState(j, o)
		last := o.SQLServer.Log
		if last == "" {
			last = o.SQLServer.Diff
		}
		if last == "" {
			last = o.SQLServer.Full
		}
		if last != "" {
			last = path.Base(last)
		}
		out = append(out, SQLServerDatabaseRow{Database: o.Database, State: state, Phase: phase, Error: msg, LastBackup: last})
	}
	return out
}

// IsSQLServerJob reports whether a job is a SQL Server migration.
func (s *Server) IsSQLServerJob(job string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isSQLServerJob(s.jobs[job])
}

// updateSQLServer applies an update mask path of a sqlserver profile,
// reporting whether path is one: the backups' bucket and prefix, and the
// username and password.
func updateSQLServer(next, in *dmspb.ConnectionProfile, field string) (bool, error) {
	if !strings.HasPrefix(field, "sqlserver") {
		return false, nil
	}
	cur, ok := sqlServerOf(next)
	if !ok {
		return true, apierror.InvalidArgument("update_mask path %q: connection profile %s is not a SQL Server profile", field, next.GetName())
	}
	v, _ := sqlServerOf(in)
	switch field {
	case "sqlserver.backups.gcs_bucket", "sqlserver.backups.gcsBucket":
		if cur.Backups == nil || v.Backups == nil || v.Backups.GCSBucket == "" {
			return true, apierror.InvalidArgument("connection_profile.sqlserver.backups.gcs_bucket is required")
		}
		cur.Backups.GCSBucket = v.Backups.GCSBucket
	case "sqlserver.backups.gcs_prefix", "sqlserver.backups.gcsPrefix":
		if cur.Backups == nil {
			return true, apierror.InvalidArgument("connection profile %s has no backups", next.GetName())
		}
		cur.Backups.GCSPrefix = ""
		if v.Backups != nil {
			cur.Backups.GCSPrefix = v.Backups.GCSPrefix
		}
		if cur.Backups.GCSPrefix != "" && !strings.HasSuffix(cur.Backups.GCSPrefix, "/") {
			cur.Backups.GCSPrefix += "/"
		}
	case "sqlserver.username":
		cur.Username = v.Username
	case "sqlserver.password":
		cur.Password, cur.PasswordSet = v.Password, false
	default:
		return true, apierror.InvalidArgument("update_mask path %q cannot be updated: a SQL Server profile updates its backups' bucket and prefix, username and password", field)
	}
	return true, setOverlayField(next, "sqlserver", cur)
}

// PhaseName is a job phase's name, with the phases the gRPC types lack
// (PREPARING_THE_DUMP and READY_FOR_PROMOTE, in Google's REST API).
func PhaseName(p dmspb.MigrationJob_Phase) string {
	switch p {
	case phasePreparingTheDump:
		return "PREPARING_THE_DUMP"
	case phaseReadyForPromote:
		return "READY_FOR_PROMOTE"
	}
	return p.String()
}

// SetRole sets a profile's role (SOURCE or DESTINATION).
func SetRole(p *dmspb.ConnectionProfile, role string) { setStr(p, "role", role) }
