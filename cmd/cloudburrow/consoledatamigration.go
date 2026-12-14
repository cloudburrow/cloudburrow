package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/datamigration"
)

// The console's Database Migration Service pages (#2252), as Google's
// menu has them (console.cloud.google.com/dbmigrate, read 2026-11-25):
// Migration jobs (a project's jobs in every region; Create migration job
// with its type, source and destination profiles and connectivity, Create
// and Create & start; a job's page with its status, phase and details, and
// Verify, Start, Stop, Resume, Promote, Restart, Edit and Delete),
// Conversion workspaces (list and Create, #2257), Connection
// profiles (sources and destinations; Create profile for a MySQL or
// PostgreSQL source, a Cloud SQL or an AlloyDB destination; Edit and
// Delete) and Private connectivity configurations (Create and Delete).
// AlloyDB's Clusters and Cloud SQL's Instances pages have Google's Migrate
// button, which opens Migration jobs.

const dmsNotStarted = "Database Migration Service has not started"

func dmsAPI(svc *dataMigrationService) (*datamigration.Server, error) {
	s := svc.API()
	if s == nil {
		return nil, errors.New(dmsNotStarted)
	}
	return s, nil
}

// dmsHref is the Migration jobs page, which the Migrate buttons open.
const dmsHref = "/dbmigrate/migrations"

// dmsMigrateAction is AlloyDB's and Cloud SQL's Migrate button.
func dmsMigrateAction() console.Action {
	return console.Action{ID: "migrate", Label: "Migrate", Href: dmsHref, Button: true}
}

// dmsWait waits a short while for an operation the console started, so a
// quick one's error is shown on the form; a long one goes on.
func dmsWait(s *datamigration.Server) func(op *longrunningpb.Operation, err error) error {
	return func(op *longrunningpb.Operation, err error) error { return dmsWaitOp(s, op, err) }
}

func dmsWaitOp(s *datamigration.Server, op *longrunningpb.Operation, err error) error {
	if err != nil {
		return err
	}
	deadline := time.Now().Add(3 * time.Second)
	for !op.GetDone() && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		next, gerr := s.Operation(op.GetName())
		if gerr != nil {
			return nil
		}
		op = next
	}
	if e := op.GetError(); e != nil {
		return errors.New(e.GetMessage())
	}
	return nil
}

var dmsStates = map[string]string{"NOT_STARTED": "Not started", "DRAFT": "Draft", "STARTING": "Starting", "RUNNING": "Running",
	"STOPPING": "Stopping", "STOPPED": "Stopped", "RESUMING": "Resuming", "RESTARTING": "Restarting", "FAILED": "Failed",
	"COMPLETED": "Completed", "DELETING": "Deleting", "MAINTENANCE": "Maintenance", "UPDATING": "Updating", "DELETED": "Deleted"}

var dmsPhases = map[string]string{"FULL_DUMP": "Full dump", "CDC": "CDC", "PROMOTE_IN_PROGRESS": "Promote in progress",
	"WAITING_FOR_SOURCE_WRITES_TO_STOP": "Waiting for source writes to stop", "PREPARING_THE_DUMP": "Preparing the dump", "READY_FOR_PROMOTE": "Ready to promote"}

func dmsStatus(j *dmspb.MigrationJob) string {
	st := dmsStates[j.GetState().String()]
	if st == "" {
		st = j.GetState().String()
	}
	if ph := dmsPhases[datamigration.PhaseName(j.GetPhase())]; ph != "" && (j.GetState() == dmspb.MigrationJob_RUNNING || j.GetState() == dmspb.MigrationJob_STOPPED) {
		st += " (" + ph + ")"
	}
	return st
}

func dmsType(t dmspb.MigrationJob_Type) string {
	switch t {
	case dmspb.MigrationJob_ONE_TIME:
		return "One-time"
	case dmspb.MigrationJob_CONTINUOUS:
		return "Continuous"
	}
	return "-"
}

func dmsDuration(j *dmspb.MigrationJob) string {
	if j.GetDuration() == nil {
		return "-"
	}
	return j.GetDuration().AsDuration().Truncate(time.Second).String()
}

// dmsEngine is a profile's database engine as the console names it.
func dmsEngine(p *dmspb.ConnectionProfile) string {
	if bucket, _, instance, ok := datamigration.SQLServerProfile(p); ok {
		if bucket == "" && instance != "" {
			return "Cloud SQL for SQL Server"
		}
		if host, _, _, _, ok := datamigration.HeteroSource(p); ok && host != "" {
			return "SQL Server (to PostgreSQL)"
		}
		return "SQL Server"
	}
	if _, ok := datamigration.ExistingDestination(p); ok {
		switch {
		case p.GetMysql() != nil:
			return "Cloud SQL for MySQL"
		case p.GetAlloydb() != nil, datamigration.AlloyDBClusterID(p) != "":
			return "AlloyDB for PostgreSQL"
		}
		return "Cloud SQL for PostgreSQL"
	}
	switch {
	case p.GetMysql() != nil:
		return "MySQL"
	case p.GetPostgresql() != nil:
		return "PostgreSQL"
	case p.GetCloudsql() != nil:
		v := p.GetCloudsql().GetSettings().GetDatabaseVersion().String()
		if n := datamigration.CloudSQLVersionName(p.GetCloudsql().GetSettings()); n != "" {
			v = n
		}
		if strings.HasPrefix(v, "MYSQL") {
			return "Cloud SQL for MySQL"
		}
		return "Cloud SQL for PostgreSQL"
	case p.GetAlloydb() != nil:
		return "AlloyDB for PostgreSQL"
	case p.GetOracle() != nil:
		return "Oracle"
	}
	return "-"
}

func dmsIsSource(p *dmspb.ConnectionProfile) bool {
	_, existing := datamigration.ExistingDestination(p)
	return (p.GetMysql() != nil || p.GetPostgresql() != nil) && !existing
}

// dmsSQLServerSource is a SQL Server source profile: backups in Cloud
// Storage (#2257).
func dmsSQLServerSource(p *dmspb.ConnectionProfile) bool {
	bucket, _, _, ok := datamigration.SQLServerProfile(p)
	if _, _, _, _, hetero := datamigration.HeteroSource(p); hetero {
		return true
	}
	return ok && bucket != ""
}

func dmsHostPort(p *dmspb.ConnectionProfile) string {
	if host, port, db, instance, ok := datamigration.HeteroSource(p); ok {
		if host != "" {
			return fmt.Sprintf("%s:%d/%s", host, port, db)
		}
		return instance + "/" + db
	}
	if bucket, prefix, instance, ok := datamigration.SQLServerProfile(p); ok {
		if bucket != "" {
			return "gs://" + bucket + "/" + prefix
		}
		return instance
	}
	if id, ok := datamigration.ExistingDestination(p); ok {
		return id
	}
	switch {
	case p.GetMysql() != nil:
		return p.GetMysql().GetHost() + ":" + strconv.Itoa(int(p.GetMysql().GetPort()))
	case p.GetPostgresql() != nil:
		return p.GetPostgresql().GetHost() + ":" + strconv.Itoa(int(p.GetPostgresql().GetPort()))
	case p.GetCloudsql() != nil:
		return kmsOrDash(p.GetCloudsql().GetPublicIp())
	}
	return "-"
}

// dmsProfiles are a project's connection profiles in every region.
func dmsProfiles(ctx context.Context, s *datamigration.Server, project string) []*dmspb.ConnectionProfile {
	var out []*dmspb.ConnectionProfile
	for _, loc := range datamigration.Locations() {
		resp, err := s.ListConnectionProfiles(ctx, &dmspb.ListConnectionProfilesRequest{Parent: "projects/" + project + "/locations/" + loc, PageSize: 1000})
		if err == nil {
			out = append(out, resp.GetConnectionProfiles()...)
		}
	}
	return out
}

// ---- Migration jobs ----

type dmsJobsProvider struct{ svc *dataMigrationService }

func (dmsJobsProvider) ID() string    { return "datamigration" }
func (dmsJobsProvider) Title() string { return "Migration jobs" }

func (p dmsJobsProvider) List(ctx context.Context, project string) (console.Listing, error) {
	s, err := dmsAPI(p.svc)
	if err != nil {
		return console.Listing{}, err
	}
	l := console.Listing{Columns: []string{"Migration job name", "Status", "Type", "Source", "Destination", "Region", "Duration", "Created"},
		NameColumn: "Migration job ID", Noun: "migration jobs"}
	if project == "" {
		l.Prompt = "Database Migration Service lists a project's migration jobs. Choose one in the toolbar."
		return l, nil
	}
	for _, loc := range datamigration.Locations() {
		resp, err := s.ListMigrationJobs(ctx, &dmspb.ListMigrationJobsRequest{Parent: "projects/" + project + "/locations/" + loc, PageSize: 1000})
		if err != nil {
			return console.Listing{}, err
		}
		for _, j := range resp.GetMigrationJobs() {
			l.Items = append(l.Items, console.Resource{Name: j.GetName(), Status: j.GetState().String(), Fields: map[string]string{
				"Migration job name": kmsOrDash(j.GetDisplayName()), "Status": dmsStatus(j), "Type": dmsType(j.GetType()),
				"Source": lastSegment(j.GetSource()), "Destination": lastSegment(j.GetDestination()), "Region": kmsLocation(j.GetName()),
				"Duration": dmsDuration(j), "Created": kmsTime(j.GetCreateTime())}})
		}
	}
	l.Total, l.RowsOpenable = len(l.Items), true
	return l, nil
}

func (dmsJobsProvider) CreateTitle() string { return "Create a migration job" }

func (p dmsJobsProvider) CreateForm() (string, []console.Field) {
	return "Create migration job", p.jobFields(nil, nil)
}

// CreateFormFor offers the project's source and destination profiles.
func (p dmsJobsProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	s, err := dmsAPI(p.svc)
	if err != nil || project == "" {
		return p.jobFields(nil, nil)
	}
	var srcs, dsts, wss []string
	for _, pr := range dmsProfiles(ctx, s, project) {
		if pr.GetState() != dmspb.ConnectionProfile_READY {
			continue
		}
		if dmsIsSource(pr) || dmsSQLServerSource(pr) {
			srcs = append(srcs, pr.GetName())
		} else {
			dsts = append(dsts, pr.GetName())
		}
	}
	for _, loc := range datamigration.Locations() {
		resp, err := s.ListConversionWorkspaces(ctx, &dmspb.ListConversionWorkspacesRequest{Parent: "projects/" + project + "/locations/" + loc, PageSize: 1000})
		if err != nil {
			continue
		}
		for _, w := range resp.GetConversionWorkspaces() {
			if w.GetSource().GetEngine() == dmspb.DatabaseEngine(3) && w.GetLatestCommitId() != "" {
				wss = append(wss, w.GetName())
			}
		}
	}
	return p.jobFields(srcs, dsts, wss...)
}

func (p dmsJobsProvider) jobFields(srcs, dsts []string, wss ...string) []console.Field {
	const start, source, dest, conn, test = "Get started", "Define your source", "Create your destination", "Define connectivity method", "Test and create migration job"
	label := func(names []string) map[string]string {
		m := map[string]string{}
		for _, n := range names {
			m[n] = lastSegment(n) + " (" + kmsLocation(n) + ")"
		}
		return m
	}
	return []console.Field{
		{Name: "displayName", Label: "Migration job name", Type: "text", Section: start},
		{Name: "jobId", Label: "Migration job ID", Type: "text", Required: true, Section: start, Pattern: `^[a-z]([a-z0-9\-]{0,61}[a-z0-9])?$`,
			Help: "Lower-case letters, numbers and hyphens, starting with a letter; at most 63 characters."},
		{Name: "region", Label: "Region", Type: "select", Required: true, Section: start, Options: datamigration.Locations(), Default: "us-central1",
			Help: "The region of the job and of its connection profiles."},
		// "Source database engine" (#2257): a SQL Server job's "Migration
		// job type" is "populated automatically and can't be changed"
		// (sqlserver/create-migration-job, read 2026-12-02).
		{Name: "sourceEngine", Label: "Source database engine", Type: "select", Section: start, Options: []string{"POSTGRESQL", "MYSQL", "SQLSERVER"},
			Default: "POSTGRESQL", OptionLabels: map[string]string{"POSTGRESQL": "PostgreSQL", "MYSQL": "MySQL", "SQLSERVER": "SQL Server"}},
		// A SQL Server source's "Destination database engine": Cloud SQL
		// for SQL Server (its backups restored) or PostgreSQL (a
		// heterogeneous migration through a conversion workspace, #2257
		// round 7; sqlserver-to-csql-pgsql/create-migration-job, read
		// 2026-12-02).
		{Name: "destinationEngine", Label: "Destination database engine", Type: "select", Section: start, ShowWhen: "sourceEngine=SQLSERVER",
			Options: []string{"SQLSERVER", "POSTGRESQL"}, Default: "SQLSERVER",
			OptionLabels: map[string]string{"SQLSERVER": "Cloud SQL for SQL Server", "POSTGRESQL": "Cloud SQL for PostgreSQL or AlloyDB for PostgreSQL"}},
		{Name: "hsType", Label: "Migration job type", Type: "radio", Section: start, ShowWhen: "sourceEngine=SQLSERVER&destinationEngine=POSTGRESQL",
			Options: []string{"CONTINUOUS", "ONE_TIME"}, Default: "CONTINUOUS", OptionLabels: map[string]string{"CONTINUOUS": "Continuous", "ONE_TIME": "One-time"},
			Help: "A continuous job copies the selected tables, then replicates their changes from the source's change data capture tables until you promote it."},
		{Name: "type", Label: "Migration job type", Type: "radio", Section: start, ShowWhen: "sourceEngine=POSTGRESQL|MYSQL", Options: []string{"CONTINUOUS", "ONE_TIME"}, Default: "CONTINUOUS",
			OptionLabels: map[string]string{"CONTINUOUS": "Continuous", "ONE_TIME": "One-time"},
			Help:         "A continuous job copies the source's databases and goes on replicating them until you promote it; a one-time job copies them once."},
		{Name: "source", Label: "Source connection profile", Type: "select", Required: true, Section: source, Options: srcs, OptionLabels: label(srcs),
			Help: "A MySQL or PostgreSQL source the destination's server can reach. Create one on Connection profiles."},
		{Name: "native", Label: "Use PostgreSQL native logical replication", Type: "checkbox", Section: source,
			Help: "For a PostgreSQL source: no pglogical extension is needed on it (a quick-start migration)."},
		{Name: "destination", Label: "Destination connection profile", Type: "select", Required: true, Section: dest, Options: dsts, OptionLabels: label(dsts),
			Help: "A Cloud SQL destination created for this source, or an AlloyDB destination. Create one on Connection profiles."},
		{Name: "databases", Label: "Databases to migrate", Type: "text", Section: source,
			Help: "Comma-separated database names; empty migrates all databases (Specific databases, #2257)."},
		// Customize full dump configuration's Full dump method (#2257):
		// "Set Full dump method to Physical based. Under Provide your
		// folder, click Browse and select the backup folder",
		// https://docs.cloud.google.com/database-migration/docs/mysql/migrate-with-physical-xtrabackup,
		// read 2026-12-01.
		{Name: "dumpType", Label: "Full dump method", Type: "radio", Section: source, Options: []string{"LOGICAL", "PHYSICAL"}, Default: "LOGICAL",
			OptionLabels: map[string]string{"LOGICAL": "Logical based", "PHYSICAL": "Physical based"},
			Help:         "For a MySQL source into Cloud SQL for MySQL: Physical based restores a full Percona XtraBackup backup of the source from a Cloud Storage folder, then replicates from the source."},
		{Name: "dumpFolder", Label: "Provide your folder", Type: "text", Section: source, ShowWhen: "dumpType=PHYSICAL", Browse: "storage", Pattern: `^gs://[^\/]+/.+`,
			Help: "The dedicated folder that holds the backup's files (gs://BUCKET/FOLDER), not the bucket itself."},
		{Name: "dumpFlags", Label: "Dump flags", Type: "text", Section: source, ShowWhen: "dumpType=LOGICAL",
			Help: "For a MySQL source: mysqldump flags as name=value, comma-separated (max-allowed-packet=64M,add-locks=)."},
		{Name: "dumpPath", Label: "Manual dump file", Type: "text", Section: source, ShowWhen: "dumpType=LOGICAL",
			Help: "For a MySQL source with GTIDs: gs://BUCKET/OBJECT, a dump loaded instead of Database Migration Service's own; excludes dump flags."},
		// A SQL Server job's databases are the bucket's folders, with "Use
		// differential backups" and each encrypted database's "Edit details"
		// (sqlserver/create-migration-job and backup-file-encryption, read
		// 2026-12-02).
		{Name: "ssDatabases", Label: "Databases to migrate", Type: "text", Section: source, ShowWhen: "sourceEngine=SQLSERVER&destinationEngine=SQLSERVER",
			Help: "Comma-separated: the folders in the source's Cloud Storage bucket, one per database (at most 20)."},
		{Name: "ssDiff", Label: "Use differential backups", Type: "checkbox", Section: source, ShowWhen: "sourceEngine=SQLSERVER&destinationEngine=SQLSERVER",
			Help: "Restore each database's newest differential backup (its diff folder) after its full backup."},
		{Name: "ssPromoteWhenReady", Label: "Promote databases when ready", Type: "checkbox", Section: source, ShowWhen: "sourceEngine=SQLSERVER&destinationEngine=SQLSERVER",
			Help: "Each database is promoted once its final transaction log backup (.trn.final) is restored."},
		{Name: "ssEncrypted", Label: "Encrypted databases", Type: "textarea", Section: source, ShowWhen: "sourceEngine=SQLSERVER&destinationEngine=SQLSERVER",
			Help: `For encrypted backups, as JSON: [{"database": "db1", "encryptionOptions": {"certPath": "gs://BUCKET/db1.cer", "pvkPath": "gs://BUCKET/db1.pvk", "pvkPassword": "..."}}]`},
		// The heterogeneous job's "Configure migration job": its
		// conversion workspace, "Select objects to migrate" and "Customize
		// full dump and CDC" (sqlserver-to-csql-pgsql/create-migration-job,
		// read 2026-12-02).
		{Name: "conversionWorkspace", Label: "Conversion workspace", Type: "select", Section: source, ShowWhen: "sourceEngine=SQLSERVER&destinationEngine=POSTGRESQL",
			Options: wss, OptionLabels: label(wss), Help: "A committed SQL Server conversion workspace, applied to the destination. The job migrates its latest commit."},
		{Name: "hsFilter", Label: "Objects to migrate (filter)", Type: "text", Section: source, ShowWhen: "sourceEngine=SQLSERVER&destinationEngine=POSTGRESQL",
			Help: `Empty migrates every table with a primary key; or an AIP-160 filter on the workspace's entities, such as parentEntity="dbo".`},
		{Name: "hsSkipFullDump", Label: "Customer-managed full dump (skip the full dump)", Type: "checkbox", Section: source, ShowWhen: "sourceEngine=SQLSERVER&destinationEngine=POSTGRESQL",
			Help: "You load the data yourself; the job replicates changes from the CDC start position."},
		{Name: "hsCdcStart", Label: "CDC start position (LSN)", Type: "text", Section: source, ShowWhen: "hsSkipFullDump", Help: "0x followed by 20 hex digits."},
		{Name: "hsFullDumpConns", Label: "Max concurrent full dump connections", Type: "number", Section: source, ShowWhen: "sourceEngine=SQLSERVER&destinationEngine=POSTGRESQL",
			Default: "50", Help: "1 to 50."},
		{Name: "hsCdcConns", Label: "Max concurrent CDC connections", Type: "number", Section: source, ShowWhen: "sourceEngine=SQLSERVER&destinationEngine=POSTGRESQL",
			Default: "5", Help: "1 to 50."},
		{Name: "hsDestConns", Label: "Max concurrent destination connections", Type: "number", Section: dest, ShowWhen: "sourceEngine=SQLSERVER&destinationEngine=POSTGRESQL",
			Default: "128", Help: "2 to 256."},
		{Name: "hsTimeout", Label: "Transaction timeout (seconds)", Type: "number", Section: dest, ShowWhen: "sourceEngine=SQLSERVER&destinationEngine=POSTGRESQL",
			Default: "30", Help: "30 to 300."},
		{Name: "connectivity", Label: "Connectivity method", Type: "radio", Section: conn, ShowWhen: "sourceEngine=POSTGRESQL|MYSQL", Options: []string{"static", "peering", "reverse"}, Default: "static",
			OptionLabels: map[string]string{"static": "IP allowlist", "peering": "VPC peering", "reverse": "Reverse-SSH tunnel via cloud-hosted VM"},
			Help:         "With an IP allowlist, allow the destination's outgoing address (Fetch static IPs) on the source; with a reverse-SSH tunnel, the destination connects to the bastion's port, which the source's side forwards to the source."},
		{Name: "vpc", Label: "VPC network", Type: "text", Section: conn, ShowWhen: "connectivity=peering", Help: "projects/PROJECT/global/networks/NETWORK"},
		{Name: "vm", Label: "VM instance name", Type: "text", Section: conn, ShowWhen: "connectivity=reverse"},
		{Name: "vmIp", Label: "VM IP address", Type: "text", Section: conn, ShowWhen: "connectivity=reverse", Help: "The bastion's address the destination reaches."},
		{Name: "vmPort", Label: "VM port", Type: "number", Section: conn, ShowWhen: "connectivity=reverse", Help: "The bastion's forwarding port."},
		{Name: "vmVpc", Label: "VPC", Type: "text", Section: conn, ShowWhen: "connectivity=reverse", Help: "projects/PROJECT/global/networks/NETWORK"},
		{Name: "startNow", Label: "Start the job once it is created (Create & start job)", Type: "checkbox", Section: test},
	}
}

func (p dmsJobsProvider) Create(ctx context.Context, project string, v map[string]string) (string, error) {
	s, err := dmsAPI(p.svc)
	if err != nil {
		return "", err
	}
	if project == "" {
		return "", fmt.Errorf("choose a project before creating a migration job")
	}
	parent := "projects/" + project + "/locations/" + strings.TrimSpace(v["region"])
	id := strings.TrimSpace(v["jobId"])
	typ := dmspb.MigrationJob_CONTINUOUS
	if v["type"] == "ONE_TIME" {
		typ = dmspb.MigrationJob_ONE_TIME
	}
	j := &dmspb.MigrationJob{DisplayName: v["displayName"], Type: typ, Source: v["source"], Destination: v["destination"]}
	if v["sourceEngine"] == "SQLSERVER" && v["destinationEngine"] == "POSTGRESQL" {
		if err := dmsHeteroJob(j, v); err != nil {
			return "", err
		}
		if err := dmsWait(s)(s.CreateMigrationJob(ctx, &dmspb.CreateMigrationJobRequest{Parent: parent, MigrationJobId: id, MigrationJob: j})); err != nil {
			return "", err
		}
		name := parent + "/migrationJobs/" + id
		if dmsChecked(v["startNow"]) {
			if _, err := s.StartMigrationJob(ctx, &dmspb.StartMigrationJobRequest{Name: name}); err != nil {
				return name, err
			}
		}
		return name, nil
	}
	if v["sourceEngine"] == "SQLSERVER" {
		if err := dmsSQLServerJob(j, v); err != nil {
			return "", err
		}
		if err := dmsWait(s)(s.CreateMigrationJob(ctx, &dmspb.CreateMigrationJobRequest{Parent: parent, MigrationJobId: id, MigrationJob: j})); err != nil {
			return "", err
		}
		name := parent + "/migrationJobs/" + id
		if dmsChecked(v["startNow"]) {
			if _, err := s.StartMigrationJob(ctx, &dmspb.StartMigrationJobRequest{Name: name}); err != nil {
				return name, err
			}
		}
		return name, nil
	}
	switch v["connectivity"] {
	case "peering":
		j.Connectivity = &dmspb.MigrationJob_VpcPeeringConnectivity{VpcPeeringConnectivity: &dmspb.VpcPeeringConnectivity{Vpc: strings.TrimSpace(v["vpc"])}}
	case "reverse":
		port, _ := strconv.Atoi(strings.TrimSpace(v["vmPort"]))
		j.Connectivity = &dmspb.MigrationJob_ReverseSshConnectivity{ReverseSshConnectivity: &dmspb.ReverseSshConnectivity{
			Vm: strings.TrimSpace(v["vm"]), VmIp: strings.TrimSpace(v["vmIp"]), VmPort: int32(port), Vpc: strings.TrimSpace(v["vmVpc"])}}
	default:
		j.Connectivity = &dmspb.MigrationJob_StaticIpConnectivity{StaticIpConnectivity: &dmspb.StaticIpConnectivity{}}
	}
	if v["native"] == "true" || v["native"] == "on" {
		if err := datamigration.SetNativeLogical(j, true); err != nil {
			return "", err
		}
	}
	j.DumpPath = strings.TrimSpace(v["dumpPath"])
	dumpFlags := v["dumpFlags"]
	if v["dumpType"] == "PHYSICAL" {
		datamigration.SetDumpType(j, "PHYSICAL")
		j.DumpPath, dumpFlags = strings.TrimSpace(v["dumpFolder"]), ""
	}
	for _, kv := range splitList(dumpFlags) {
		name, value, _ := strings.Cut(kv, "=")
		if j.DumpFlags == nil {
			j.DumpFlags = &dmspb.MigrationJob_DumpFlags{}
		}
		j.DumpFlags.DumpFlags = append(j.DumpFlags.DumpFlags, &dmspb.MigrationJob_DumpFlag{Name: strings.TrimSpace(name), Value: strings.TrimSpace(value)})
	}
	if err := datamigration.SetObjectsConfig(j, splitList(v["databases"])); err != nil {
		return "", err
	}
	if err := dmsWait(s)(s.CreateMigrationJob(ctx, &dmspb.CreateMigrationJobRequest{Parent: parent, MigrationJobId: id, MigrationJob: j})); err != nil {
		return "", err
	}
	name := parent + "/migrationJobs/" + id
	if v["startNow"] == "true" || v["startNow"] == "on" {
		if _, err := s.StartMigrationJob(ctx, &dmspb.StartMigrationJobRequest{Name: name}); err != nil {
			return name, err
		}
	}
	return name, nil
}

func (p dmsJobsProvider) job(ctx context.Context, project, name string) (*datamigration.Server, *dmspb.MigrationJob, error) {
	s, err := dmsAPI(p.svc)
	if err != nil {
		return nil, nil, err
	}
	if err := kmsOwned(project, name); err != nil {
		return nil, nil, err
	}
	j, err := s.GetMigrationJob(ctx, &dmspb.GetMigrationJobRequest{Name: name})
	return s, j, err
}

func (p dmsJobsProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	s, j, err := p.job(ctx, project, path[0])
	if err != nil {
		return console.Detail{Unavailable: "cannot read the migration job: " + consoleErr(err)}, nil
	}
	errText := "-"
	if e := j.GetError(); e != nil {
		errText = e.GetMessage()
	}
	conn := "IP allowlist"
	if v := j.GetVpcPeeringConnectivity(); v != nil {
		conn = "VPC peering: " + v.GetVpc()
	}
	if r := j.GetReverseSshConnectivity(); r != nil {
		conn = fmt.Sprintf("Reverse-SSH tunnel: %s:%d (VM %s)", r.GetVmIp(), r.GetVmPort(), kmsOrDash(r.GetVm()))
	}
	dbs := "All databases"
	if d := datamigration.SelectedDatabases(j); len(d) > 0 {
		dbs = strings.Join(d, ", ")
	}
	if ss, ok := datamigration.SQLServerJobOf(j); ok {
		return dmsSQLServerDetail(ctx, s, j, ss), nil
	}
	if hj, ok := s.HeteroJobOf(j.GetName()); ok {
		return dmsHeteroDetail(j, hj), nil
	}
	var flags []string
	for _, f := range j.GetDumpFlags().GetDumpFlags() {
		flags = append(flags, f.GetName()+"="+f.GetValue())
	}
	dumpMethod, dumpFileLabel := "Logical based", "Manual dump file"
	if datamigration.DumpType(j) == "PHYSICAL" {
		dumpMethod, dumpFileLabel = "Physical based", "Backup folder"
	}
	demoted := "-"
	if dst, err := s.GetConnectionProfile(ctx, &dmspb.GetConnectionProfileRequest{Name: j.GetDestination()}); err == nil {
		if _, ok := datamigration.ExistingDestination(dst); ok {
			demoted = "No"
			if s.Demoted(j.GetName()) {
				demoted = "Yes"
			}
		}
	}
	// Google's Databases tab (#2257): "select them using the checkboxes
	// next to the database names and on the Databases tab, click Promote"
	// (or Restart), https://docs.cloud.google.com/database-migration/docs/postgres/promote-migration
	// and .../postgres/migration-job-actions, read 2026-11-30.
	objects := console.Listing{Columns: []string{"Status", "Phase", "Object"}, NameColumn: "Database",
		Noun: "source databases (Fetch source objects reads them)", SelectActions: dmsDatabaseSelectActions()}
	for _, o := range s.Objects(j.GetName()) {
		objects.Items = append(objects.Items, console.Resource{Name: o.Database, Selectable: o.State != "NOT_SELECTED" && o.State != "COMPLETED",
			Fields: map[string]string{"Database": o.Database, "Object": lastSegment(o.Name), "Status": o.State, "Phase": kmsOrDash(o.Phase)}})
	}
	objects.Total = len(objects.Items)
	fetchNote := dmsFetchNote(s, j.GetName())
	if strings.HasPrefix(fetchNote, dmsFetchRunning) {
		// Followed to its end: the tab reloads itself until the
		// operation is done, then shows its databases or its error.
		objects.RefreshSeconds = 5
	}
	native := "No"
	if datamigration.NativeLogical(j) {
		native = "Yes"
	}
	ips := "-"
	if r, err := s.FetchStaticIps(ctx, &dmspb.FetchStaticIpsRequest{Name: parentOfName(j.GetName(), 2)}); err == nil && len(r.GetStaticIps()) > 0 {
		ips = strings.Join(r.GetStaticIps(), ", ")
	}
	return console.Detail{
		Summary: []console.Property{{Label: "Status", Value: dmsStatus(j)}, {Label: "Type", Value: dmsType(j.GetType())}, {Label: "Region", Value: kmsLocation(j.GetName())}},
		Sections: []console.Section{{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{
			{Heading: "Migration job", Properties: []console.Property{
				{Label: "Migration job ID", Value: lastSegment(j.GetName())}, {Label: "Migration job name", Value: kmsOrDash(j.GetDisplayName())},
				{Label: "Status", Value: dmsStatus(j)}, {Label: "Type", Value: dmsType(j.GetType())}, {Label: "Error", Value: errText},
				{Label: "Duration", Value: dmsDuration(j)}, {Label: "Created", Value: kmsTime(j.GetCreateTime())}, {Label: "Last updated", Value: kmsTime(j.GetUpdateTime())},
				{Label: "Ended", Value: kmsTime(j.GetEndTime())}}},
			{Heading: "Source", Properties: []console.Property{{Label: "Connection profile", Value: j.GetSource()},
				{Label: "Database engine", Value: j.GetSourceDatabase().GetEngine().String()}, {Label: "Native logical replication", Value: native},
				{Label: "Databases to migrate", Value: dbs}, {Label: "Dump flags", Value: kmsOrDash(strings.Join(flags, ", "))},
				{Label: "Full dump method", Value: dumpMethod}, {Label: dumpFileLabel, Value: kmsOrDash(j.GetDumpPath())}}},
			{Heading: "Destination", Properties: []console.Property{{Label: "Connection profile", Value: j.GetDestination()},
				{Label: "Database engine", Value: j.GetDestinationDatabase().GetProvider().String() + " " + j.GetDestinationDatabase().GetEngine().String()},
				{Label: "Existing destination demoted", Value: demoted}}},
			{Heading: "Connectivity", Properties: []console.Property{{Label: "Method", Value: conn}, {Label: "Outgoing IP addresses", Value: ips}}},
		}}, {ID: "objects", Label: "Databases", Listing: objects, Note: fetchNote}},
	}, nil
}

// dmsFetchRunning begins the Databases tab's note while the job's last
// Fetch source objects runs.
const dmsFetchRunning = "Fetching source objects"

// dmsFetchNote is what the Databases tab says of the job's last Fetch
// source objects (#2926): running, or failed with its operation's error,
// which a fetch longer than the action's first seconds (dmsWaitOp) would
// otherwise leave only on the operation, so the tab stayed empty and said
// nothing. Google's console follows the long-running operations it starts
// and shows a failed one's message; "" when the last fetch succeeded or
// none was made.
func dmsFetchNote(s *datamigration.Server, job string) string {
	op, ok := s.LatestOperation(job, "fetchSourceObjects")
	if !ok {
		return ""
	}
	if !op.GetDone() {
		return dmsFetchRunning + "…"
	}
	if e := op.GetError(); e != nil {
		return "Fetch source objects failed: " + e.GetMessage()
	}
	return ""
}

// dmsChecked is a console checkbox's value checked.
func dmsChecked(v string) bool { return v == "true" || v == "on" }

// dmsEncryption is a destination's key as the profile page shows it.
func dmsEncryption(key string) string {
	if key == "" {
		return "Google-managed encryption key"
	}
	return "Customer-managed encryption key: " + key
}

// dmsDatabasesField carries the Databases tab's checked databases.
const dmsDatabasesField = "databases"

// dmsDatabaseSelectActions are the Databases tab's Promote and Restart of
// the checked databases (#2257): "The dialog with a number of databases
// that you want to promote appears ... ensure that no errors are
// displayed, and then click Promote" (postgres/promote-migration, read
// 2026-11-30).
func dmsDatabaseSelectActions() []console.Action {
	sel := []console.Field{{Name: dmsDatabasesField, Type: "hidden"}}
	return []console.Action{
		{ID: "promotedbs", Label: "Promote", Destructive: true, SelectionField: dmsDatabasesField, Fields: sel, Submit: "Promote",
			ConfirmStyle: console.DeleteConfirmClick, ConfirmTitle: "Promote the selected databases?",
			Confirm: "Replication of the checked databases stops and they become standalone; the job's other databases go on replicating."},
		{ID: "restartdbs", Label: "Restart", SelectionField: dmsDatabasesField, Fields: sel, Submit: "Restart",
			ConfirmStyle: console.DeleteConfirmClick, ConfirmTitle: "Restart the selected databases?",
			Confirm: "The checked databases are emptied in the destination and copied again from the source; the others go on replicating."},
	}
}

// parentOfName drops the last n segments of a resource name.
func parentOfName(name string, n int) string {
	parts := strings.Split(name, "/")
	if len(parts) <= n {
		return name
	}
	return strings.Join(parts[:len(parts)-n], "/")
}

func (p dmsJobsProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if len(path) != 1 {
		return nil
	}
	_, j, err := p.job(ctx, project, path[0])
	if err != nil {
		return nil
	}
	st, ph := j.GetState(), j.GetPhase()
	notStarted := st == dmspb.MigrationJob_NOT_STARTED || st == dmspb.MigrationJob_DRAFT
	cdc := ph == dmspb.MigrationJob_CDC
	unavail := func(ok bool, why string) string {
		if ok {
			return ""
		}
		return why
	}
	s, _ := dmsAPI(p.svc)
	existing, demoted := "", false
	if s != nil {
		if dst, err := s.GetConnectionProfile(ctx, &dmspb.GetConnectionProfileRequest{Name: j.GetDestination()}); err == nil {
			existing, _ = datamigration.ExistingDestination(dst)
		}
		demoted = s.Demoted(j.GetName())
	}
	var out []console.Action
	hetero := false
	if s != nil {
		_, hetero = s.HeteroJobOf(j.GetName())
	}
	if existing != "" && !hetero {
		// Google's console: "Select and continue", then "the destination
		// instance will be demoted ... enter the destination instance ID
		// and click Confirm and continue" (mysql/create-migration-job-existing-instance,
		// read 2026-11-25).
		out = append(out, console.Action{ID: "demote", Label: "Demote destination", Destructive: true,
			Unavailable:  unavail(notStarted && !demoted, "Only a job not started yet, whose destination is not demoted, demotes it."),
			ConfirmTitle: "Demote the destination instance?",
			Confirm:      "The destination " + existing + " becomes a read replica of the source: its data, backups, point-in-time recovery and replicas are suspended or replaced by the migration.",
			ConfirmWord:  existing})
	}
	if j.GetSourceDatabase().GetEngine() == dmspb.DatabaseEngine_POSTGRESQL {
		out = append(out, console.Action{ID: "fetchObjects", Label: "Fetch source objects"})
		out = append(out, dmsDatabaseSelectActions()...)
	}
	if s != nil && s.IsSQLServerJob(j.GetName()) {
		return dmsSQLServerActions(j)
	}
	return append(out, []console.Action{
		{ID: "verify", Label: "Test job"},
		{ID: "start", Label: "Start", Unavailable: unavail(notStarted, "Only a job not started yet is started.")},
		{ID: "stop", Label: "Stop", Unavailable: unavail(st == dmspb.MigrationJob_RUNNING, "Only a running job is stopped."),
			// UNVERIFIED: Google's docs describe no Stop or Restart dialog, so
			// the job's ID is typed back, the strictest confirmation (docs
			// re-read 2026-11-25: https://docs.cloud.google.com/database-migration/docs/postgres/migration-job-statuses).
			Confirm: "Stopped in its CDC phase, the job is resumed later; stopped in its full dump, it is restarted.", ConfirmWord: lastSegment(j.GetName())},
		{ID: "resume", Label: "Resume", Unavailable: unavail(st == dmspb.MigrationJob_STOPPED && cdc, "Only a job stopped in its CDC phase is resumed.")},
		{ID: "promote", Label: "Promote", Destructive: true, Unavailable: unavail(cdc && j.GetType() == dmspb.MigrationJob_CONTINUOUS &&
			(st == dmspb.MigrationJob_RUNNING || st == dmspb.MigrationJob_STOPPED || st == dmspb.MigrationJob_FAILED), "A continuous job is promoted in its CDC phase."),
			// "In the dialog, confirm that no errors are shown, then click
			// Promote": nothing typed (docs re-read 2026-11-25:
			// https://docs.cloud.google.com/database-migration/docs/postgres/promote-migration).
			Confirm:      "Replication stops and the destination becomes a standalone database. Stop writes to the source first.",
			ConfirmStyle: console.DeleteConfirmClick, ConfirmTitle: "Promote migration job?"},
		{ID: "restart", Label: "Restart", Unavailable: unavail(st == dmspb.MigrationJob_STOPPED || st == dmspb.MigrationJob_FAILED || st == dmspb.MigrationJob_RUNNING,
			"A stopped, failed or running job is restarted."), Confirm: "The destination is emptied and the migration starts again from scratch.",
			ConfirmWord: lastSegment(j.GetName())},
		// The reverse-SSH step's View script (#2257): "Provide a name for
		// the VM instance", "Select a machine type for the VM", "Specify a
		// subnet for the VM", or for an existing VM "Provide a free port
		// that the SSH tunnel can use", then "Click View script"
		// (mysql/configure-connectivity-reverse-ssh-tunnel, read 2026-12-01).
		{ID: dmsActSSHScript, Label: "View script", Title: "Reverse-SSH tunnel script", Submit: "View script", Fields: []console.Field{
			{Name: "vmMode", Label: "Compute Engine VM instance", Type: "radio", Options: []string{"create", "existing"}, Default: "create",
				OptionLabels: map[string]string{"create": "Create a Compute Engine VM instance", "existing": "Use an existing Compute Engine VM instance"}},
			{Name: "vm", Label: "VM instance name", Type: "text", Required: true, Pattern: `^[a-z]([a-z0-9\-]{0,61}[a-z0-9])?$`},
			{Name: "vmMachineType", Label: "Machine type", Type: "text", ShowWhen: "vmMode=create", Default: "e2-micro"},
			{Name: "vmZone", Label: "Zone", Type: "text", Help: "Empty creates the VM in the region's -b zone; an existing VM's zone is required."},
			{Name: "subnet", Label: "Subnet", Type: "text", ShowWhen: "vmMode=create", Default: "default"},
			{Name: "vmPort", Label: "VM port", Type: "number", Required: true, Help: "A free port on the VM that the SSH tunnel can use."}}},
		{ID: "edit", Label: "Edit", Fields: []console.Field{{Name: "displayName", Label: "Migration job name", Type: "text", Default: j.GetDisplayName()}}},
		{ID: "delete", Label: "Delete", Destructive: true, Leaves: true, Fields: []console.Field{
			{Name: "force", Label: "Also delete the destination Cloud SQL instance", Type: "checkbox"}},
			Confirm: "A Cloud SQL destination's connection profile is deleted with the job.", ConfirmWord: lastSegment(j.GetName())},
	}...)
}

func (p dmsJobsProvider) ActAt(ctx context.Context, project string, path []string, action string, v map[string]string) error {
	if len(path) != 1 {
		return fmt.Errorf("no migration job")
	}
	s, j, err := p.job(ctx, project, path[0])
	if err != nil {
		return err
	}
	n := j.GetName()
	switch action {
	case "demote":
		return dmsWait(s)(s.DemoteDestination(n))
	case "fetchObjects":
		return dmsWait(s)(s.FetchSourceObjects(n))
	case "verify":
		return dmsWait(s)(s.VerifyMigrationJob(ctx, &dmspb.VerifyMigrationJobRequest{Name: n}))
	case "start":
		return dmsWait(s)(s.StartMigrationJob(ctx, &dmspb.StartMigrationJobRequest{Name: n}))
	case "stop":
		return dmsWait(s)(s.StopMigrationJob(ctx, &dmspb.StopMigrationJobRequest{Name: n}))
	case "resume":
		return dmsWait(s)(s.ResumeMigrationJob(ctx, &dmspb.ResumeMigrationJobRequest{Name: n}))
	case "promote":
		return dmsWait(s)(s.PromoteMigrationJob(ctx, &dmspb.PromoteMigrationJobRequest{Name: n}))
	case "restart":
		return dmsWait(s)(s.RestartMigrationJob(ctx, &dmspb.RestartMigrationJobRequest{Name: n}))
	case "promotedbs", "restartdbs":
		// One checked database per line (a name may hold spaces).
		var dbs []string
		for _, l := range strings.Split(v[dmsDatabasesField], "\n") {
			if l = strings.TrimSpace(l); l != "" {
				dbs = append(dbs, l)
			}
		}
		if len(dbs) == 0 {
			return fmt.Errorf("check the databases to %s", strings.TrimSuffix(action, "dbs"))
		}
		if action == "promotedbs" {
			req := &dmspb.PromoteMigrationJobRequest{Name: n}
			if err := datamigration.SetObjectsFilter(req, dbs); err != nil {
				return err
			}
			return dmsWait(s)(s.PromoteMigrationJob(ctx, req))
		}
		req := &dmspb.RestartMigrationJobRequest{Name: n}
		if err := datamigration.SetObjectsFilter(req, dbs); err != nil {
			return err
		}
		return dmsWait(s)(s.RestartMigrationJob(ctx, req))
	case "edit":
		return dmsWait(s)(s.UpdateMigrationJob(ctx, &dmspb.UpdateMigrationJobRequest{MigrationJob: &dmspb.MigrationJob{Name: n, DisplayName: v["displayName"]},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}}))
	case "delete":
		force := v["force"] == "true" || v["force"] == "on"
		return dmsWait(s)(s.DeleteMigrationJob(ctx, &dmspb.DeleteMigrationJobRequest{Name: n, Force: force}))
	}
	return fmt.Errorf("unknown action %q", action)
}

// ---- Connection profiles ----

type dmsProfilesProvider struct {
	svc *dataMigrationService
	// compute is Compute Engine's API when it and AlloyDB are served
	// (#2466): the AlloyDB destination's Network lists the project's VPC
	// networks, with AlloyDB's Set up connection on one without private
	// services access, as Create cluster has.
	compute func() *compute.Server
}

func (dmsProfilesProvider) ID() string    { return "datamigration-profiles" }
func (dmsProfilesProvider) Title() string { return "Connection profiles" }

func (p dmsProfilesProvider) List(ctx context.Context, project string) (console.Listing, error) {
	s, err := dmsAPI(p.svc)
	if err != nil {
		return console.Listing{}, err
	}
	l := console.Listing{Columns: []string{"Connection profile name", "Role", "Database engine", "Hostname:Port", "Region", "Status", "Created"},
		NameColumn: "Connection profile ID", Noun: "connection profiles"}
	if project == "" {
		l.Prompt = "Database Migration Service lists a project's connection profiles. Choose one in the toolbar."
		return l, nil
	}
	ps := dmsProfiles(ctx, s, project)
	sort.Slice(ps, func(i, k int) bool { return ps[i].GetName() < ps[k].GetName() })
	for _, pr := range ps {
		role := "Destination"
		if dmsIsSource(pr) || dmsSQLServerSource(pr) {
			role = "Source"
		}
		l.Items = append(l.Items, console.Resource{Name: pr.GetName(), Status: pr.GetState().String(), Fields: map[string]string{
			"Connection profile name": kmsOrDash(pr.GetDisplayName()), "Role": role, "Database engine": dmsEngine(pr), "Hostname:Port": dmsHostPort(pr),
			"Region": kmsLocation(pr.GetName()), "Status": pr.GetState().String(), "Created": kmsTime(pr.GetCreateTime())}})
	}
	l.Total, l.RowsOpenable = len(l.Items), true
	return l, nil
}

func (dmsProfilesProvider) CreateTitle() string { return "Create a connection profile" }

func (p dmsProfilesProvider) CreateForm() (string, []console.Field) {
	return "Create profile", p.profileFields(nil)
}

func (p dmsProfilesProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	s, err := dmsAPI(p.svc)
	if err != nil || project == "" {
		return p.profileFields(nil)
	}
	var srcs []string
	for _, pr := range dmsProfiles(ctx, s, project) {
		if dmsIsSource(pr) {
			srcs = append(srcs, pr.GetName())
		}
	}
	return p.withNetworks(project, p.profileFields(srcs))
}

// withNetworks is fields with the AlloyDB destination's Network one of
// project's VPC networks, with Set up connection (#2466), when Compute
// Engine is served.
func (p dmsProfilesProvider) withNetworks(project string, fields []console.Field) []console.Field {
	var api *compute.Server
	if p.compute != nil {
		api = p.compute()
	}
	nets, ranges := psaNetworks(api, project)
	if len(nets) == 0 {
		return fields
	}
	out := make([]console.Field, 0, len(fields)+3)
	for _, f := range fields {
		if f.Name != "network" {
			out = append(out, f)
			continue
		}
		// The AlloyDB destination's Network and Set up connection (#2466).
		for _, nf := range alloyDBNetworkFields(f.Section, nets, ranges, false) {
			nf.ShowWhen = f.ShowWhen
			out = append(out, nf)
		}
	}
	return out
}

func (p dmsProfilesProvider) profileFields(srcs []string) []console.Field {
	const what, conn, cs, adb = "Profile", "Define connection configurations", "Cloud SQL destination", "AlloyDB destination"
	srcLabels := map[string]string{}
	for _, n := range srcs {
		srcLabels[n] = lastSegment(n) + " (" + kmsLocation(n) + ")"
	}
	return []console.Field{
		{Name: "kind", Label: "Database engine", Type: "select", Required: true, Section: what, Default: "postgresql",
			Options: []string{"postgresql", "mysql", "sqlserver", "sqlserver-host", "cloudsql-sqlserver-source", "cloudsql", "alloydb", "cloudsql-existing", "alloydb-existing", "cloudsql-sqlserver"},
			OptionLabels: map[string]string{"postgresql": "PostgreSQL (source)", "mysql": "MySQL (source)", "sqlserver": "SQL Server backups in Cloud Storage (source)",
				"sqlserver-host": "SQL Server (source, to PostgreSQL)", "cloudsql-sqlserver-source": "Cloud SQL for SQL Server (source, to PostgreSQL)",
				"cloudsql": "Cloud SQL (destination)", "alloydb": "AlloyDB for PostgreSQL (destination)",
				"cloudsql-existing": "Existing Cloud SQL instance (destination)", "alloydb-existing": "Existing AlloyDB cluster (destination)",
				"cloudsql-sqlserver": "Cloud SQL for SQL Server (destination)"}},
		// A SQL Server source is its backups' bucket; a SQL Server
		// destination an existing Cloud SQL for SQL Server instance (#2257,
		// sqlserver/create-source-connection-profile and
		// create-destination-connection-profile, read 2026-12-02).
		{Name: "gcsBucket", Label: "Cloud Storage bucket", Type: "text", Section: what, ShowWhen: "kind=sqlserver", Browse: "storage",
			Help: "The bucket that stores the backups of every database: one folder per database, with full, log and optionally diff in it."},
		{Name: "gcsPrefix", Label: "Folder prefix", Type: "text", Section: what, ShowWhen: "kind=sqlserver",
			Help: "Optional: the path inside the bucket that holds the databases' folders."},
		{Name: "ssInstance", Label: "Cloud SQL for SQL Server instance", Type: "text", Section: what, ShowWhen: "kind=cloudsql-sqlserver|cloudsql-sqlserver-source",
			Help: "An existing instance in the profile's region (its user accepted Microsoft's licence)."},
		// A heterogeneous migration's SQL Server source (#2257 round 7):
		// "Hostname or IP address", "Port", "Username", "Password" and the
		// database to migrate (sqlserver-to-csql-pgsql/create-source-connection-profile,
		// read 2026-12-02).
		{Name: "msHost", Label: "Hostname or IP address", Type: "text", Section: what, ShowWhen: "kind=sqlserver-host",
			Help: "As CloudBurrow reaches your SQL Server: CloudBurrow runs none of its own."},
		{Name: "msPort", Label: "Port", Type: "number", Section: what, ShowWhen: "kind=sqlserver-host", Default: "1433"},
		{Name: "ssUsername", Label: "Username", Type: "text", Section: what, ShowWhen: "kind=cloudsql-sqlserver|cloudsql-sqlserver-source|sqlserver-host", Default: "sqlserver"},
		{Name: "ssPassword", Label: "Password", Type: "password", Section: what, ShowWhen: "kind=cloudsql-sqlserver|cloudsql-sqlserver-source|sqlserver-host"},
		{Name: "msDatabase", Label: "Database", Type: "text", Section: what, ShowWhen: "kind=sqlserver-host|cloudsql-sqlserver-source",
			Help: "The source database to migrate: a job migrates one database."},
		{Name: "displayName", Label: "Connection profile name", Type: "text", Section: what},
		{Name: "profileId", Label: "Connection profile ID", Type: "text", Required: true, Section: what, Pattern: `^[a-z]([a-z0-9\-]{0,61}[a-z0-9])?$`,
			Help: "A Cloud SQL destination's instance takes this ID."},
		{Name: "region", Label: "Region", Type: "select", Required: true, Section: what, Options: datamigration.Locations(), Default: "us-central1"},
		{Name: "host", Label: "Hostname or IP address", Type: "text", Section: conn, ShowWhen: "kind=postgresql|mysql",
			Help: "As the destination's server reaches it: a host on the instance's network."},
		{Name: "port", Label: "Port", Type: "number", Section: conn, ShowWhen: "kind=postgresql|mysql", Help: "5432 for PostgreSQL, 3306 for MySQL."},
		{Name: "username", Label: "Username", Type: "text", Section: conn, ShowWhen: "kind=postgresql|mysql"},
		{Name: "password", Label: "Password", Type: "password", Section: conn, ShowWhen: "kind=postgresql|mysql"},
		{Name: "ssl", Label: "Encryption type", Type: "select", Section: conn, ShowWhen: "kind=postgresql|mysql|sqlserver-host", Options: []string{"NONE", "REQUIRED", "SERVER_ONLY", "SERVER_CLIENT"}, Default: "NONE",
			OptionLabels: map[string]string{"NONE": "None", "REQUIRED": "Basic (encrypted, the certificate not verified)",
				"SERVER_ONLY": "TLS (the source's certificate verified)", "SERVER_CLIENT": "mTLS (the source's certificate verified, a client certificate presented)"}},
		{Name: "caCertificate", Label: "Source CA certificate", Type: "textarea", Section: conn, ShowWhen: "ssl=SERVER_ONLY|SERVER_CLIENT",
			Help: "PEM: the CA that signed the source's certificate."},
		{Name: "clientCertificate", Label: "Client certificate", Type: "textarea", Section: conn, ShowWhen: "ssl=SERVER_CLIENT", Help: "PEM."},
		{Name: "clientKey", Label: "Client private key", Type: "textarea", Section: conn, ShowWhen: "ssl=SERVER_CLIENT", Help: "PEM, unencrypted."},
		{Name: "sshTunnel", Label: "Connect through a forward-SSH tunnel", Type: "checkbox", Section: conn, ShowWhen: "kind=postgresql|mysql|sqlserver-host",
			Help: "The destination reaches the source through an SSH host that can reach it."},
		{Name: "sshHost", Label: "SSH hostname", Type: "text", Section: conn, ShowWhen: "sshTunnel"},
		{Name: "sshPort", Label: "SSH port", Type: "number", Section: conn, ShowWhen: "sshTunnel", Default: "22"},
		{Name: "sshUser", Label: "SSH username", Type: "text", Section: conn, ShowWhen: "sshTunnel"},
		{Name: "sshPassword", Label: "SSH password", Type: "password", Section: conn, ShowWhen: "sshTunnel", Help: "Or a private key below."},
		{Name: "sshKey", Label: "SSH private key", Type: "textarea", Section: conn, ShowWhen: "sshTunnel", Help: "PEM, unencrypted."},
		{Name: "existingId", Label: "Instance or cluster ID", Type: "text", Section: what, ShowWhen: "kind=cloudsql-existing|alloydb-existing",
			Help: "The existing destination, in the profile's region. It must be standalone and hold no user data; a migration job demotes it."},
		{Name: "existingEngine", Label: "Destination engine", Type: "select", Section: what, ShowWhen: "kind=cloudsql-existing", Options: []string{"mysql", "postgresql"},
			Default: "mysql", OptionLabels: map[string]string{"mysql": "MySQL", "postgresql": "PostgreSQL"}},
		// A destination's connectivity (#2257): Google's "Connectivity
		// method" Public IP or Private IP, the latter with "Service
		// attachment name" (oracle-to-postgresql/create-destination-connection-profile,
		// read 2026-12-01).
		{Name: "dstConnectivity", Label: "Connectivity method", Type: "radio", Section: conn, ShowWhen: "kind=cloudsql-existing", Options: []string{"public", "psc"},
			Default: "public", OptionLabels: map[string]string{"public": "Public IP", "psc": "Private IP"},
			Help: "Private IP reaches a Cloud SQL instance created with Private Service Connect enabled through its service attachment."},
		{Name: "dstHost", Label: "Hostname and IP", Type: "text", Section: conn, ShowWhen: "dstConnectivity=psc",
			Help: "The DNS name configured for your instance (its dnsName)."},
		{Name: "serviceAttachment", Label: "Service attachment name", Type: "text", Section: conn, ShowWhen: "dstConnectivity=psc",
			Help: "The instance's pscServiceAttachmentLink: projects/PROJECT/regions/REGION/serviceAttachments/NAME."},
		// "Use IAM database authentication to connect to the database. The
		// username will be overridden by the DMS service agent principal.
		// This flag is only supported for PostgreSQL Destinations." (gcloud
		// connection-profiles create postgresql, read 2026-12-01).
		{Name: "iamAuth", Label: "Use IAM database authentication", Type: "checkbox", Section: conn, ShowWhen: "kind=cloudsql-existing|alloydb-existing",
			Help: "For a PostgreSQL destination: Database Migration Service's service agent signs in as its IAM database user, in place of a username and password."},
		{Name: "sourceId", Label: "Source connection profile", Type: "select", Section: cs, ShowWhen: "kind=cloudsql", Options: srcs, OptionLabels: srcLabels,
			Help: "The destination instance is created as a replica of this source."},
		{Name: "version", Label: "Database version", Type: "text", Section: cs, ShowWhen: "kind=cloudsql|alloydb", Help: "POSTGRES_16, MYSQL_8_4, ..."},
		{Name: "tier", Label: "Machine type", Type: "text", Section: cs, ShowWhen: "kind=cloudsql", Default: "db-custom-1-3840"},
		{Name: "rootPassword", Label: "Password for the root or postgres user", Type: "password", Section: cs, ShowWhen: "kind=cloudsql"},
		// "If you are configuring your instance for high availability,
		// select Multiple zones (Highly available) ... The zones default to
		// Any for the primary zone and Any (different from primary) for the
		// secondary zone" (mysql/create-migration-job, read 2026-12-01).
		{Name: "availability", Label: "Zonal availability", Type: "radio", Section: cs, ShowWhen: "kind=cloudsql", Options: []string{"ZONAL", "REGIONAL"},
			Default: "ZONAL", OptionLabels: map[string]string{"ZONAL": "Single zone", "REGIONAL": "Multiple zones (Highly available)"}},
		{Name: "zone", Label: "Primary zone", Type: "text", Section: cs, ShowWhen: "kind=cloudsql", Help: "Empty is Any."},
		{Name: "secondaryZone", Label: "Secondary zone", Type: "text", Section: cs, ShowWhen: "availability=REGIONAL",
			Help: "Empty is Any (different from primary)."},
		{Name: "clusterId", Label: "Cluster ID", Type: "text", Section: adb, ShowWhen: "kind=alloydb", Help: "Defaults to the connection profile ID."},
		{Name: "adbPassword", Label: "Password for the postgres user", Type: "password", Section: adb, ShowWhen: "kind=alloydb"},
		{Name: "network", Label: "Network", Type: "text", Section: adb, ShowWhen: "kind=alloydb", Default: "default"},
		{Name: "primaryId", Label: "Primary instance ID", Type: "text", Section: adb, ShowWhen: "kind=alloydb"},
		{Name: "cpu", Label: "CPU count", Type: "number", Section: adb, ShowWhen: "kind=alloydb", Default: "2"},
		// "By default, your data is encrypted with a key that's managed by
		// Google Cloud ... Select the Use a customer-managed encryption key
		// (CMEK) checkbox" (mysql/create-migration-job, read 2026-11-30;
		// #2257).
		{Name: "useCmek", Label: "Use a customer-managed encryption key (CMEK)", Type: "checkbox", Section: "Encryption", ShowWhen: "kind=cloudsql|alloydb"},
		{Name: "cmekKey", Label: "Customer-managed encryption key", Type: "text", Section: "Encryption", ShowWhen: "useCmek",
			Help: "projects/PROJECT/locations/REGION/keyRings/KEY_RING/cryptoKeys/KEY, a Cloud KMS key in the destination's region."},
	}
}

func (p dmsProfilesProvider) Create(ctx context.Context, project string, v map[string]string) (string, error) {
	s, err := dmsAPI(p.svc)
	if err != nil {
		return "", err
	}
	if project == "" {
		return "", fmt.Errorf("choose a project before creating a connection profile")
	}
	parent := "projects/" + project + "/locations/" + strings.TrimSpace(v["region"])
	id := strings.TrimSpace(v["profileId"])
	pr := &dmspb.ConnectionProfile{DisplayName: v["displayName"]}
	port, _ := strconv.Atoi(strings.TrimSpace(v["port"]))
	ssl := (*dmspb.SslConfig)(nil)
	switch v["ssl"] {
	case "REQUIRED":
		ssl = &dmspb.SslConfig{Type: dmspb.SslConfig_SslType(datamigration.SSLRequired)}
	case "SERVER_ONLY":
		ssl = &dmspb.SslConfig{Type: dmspb.SslConfig_SERVER_ONLY, CaCertificate: v["caCertificate"]}
	case "SERVER_CLIENT":
		ssl = &dmspb.SslConfig{Type: dmspb.SslConfig_SERVER_CLIENT, CaCertificate: v["caCertificate"],
			ClientCertificate: v["clientCertificate"], ClientKey: v["clientKey"]}
	}
	tunnel := func(m interface{ ProtoReflect() protoreflect.Message }) error {
		if v["sshTunnel"] != "true" && v["sshTunnel"] != "on" {
			return nil
		}
		sp, _ := strconv.Atoi(strings.TrimSpace(v["sshPort"]))
		if sp == 0 {
			sp = 22
		}
		return datamigration.SetForwardSSH(m, strings.TrimSpace(v["sshHost"]), sp, strings.TrimSpace(v["sshUser"]), v["sshPassword"], v["sshKey"])
	}
	switch v["kind"] {
	case "sqlserver-host", "cloudsql-sqlserver-source":
		ss := map[string]any{"username": strings.TrimSpace(v["ssUsername"]), "password": v["ssPassword"], "database": strings.TrimSpace(v["msDatabase"])}
		if v["kind"] == "cloudsql-sqlserver-source" {
			ss["cloudSqlId"] = strings.TrimSpace(v["ssInstance"])
		} else {
			mp, _ := strconv.Atoi(strings.TrimSpace(v["msPort"]))
			if mp == 0 {
				mp = 1433
			}
			ss["host"], ss["port"] = strings.TrimSpace(v["msHost"]), mp
			if t := v["ssl"]; t != "" {
				sj := map[string]any{"type": t}
				if c := v["caCertificate"]; t == "SERVER_ONLY" && c != "" {
					sj["caCertificate"] = c
				}
				ss["ssl"] = sj
			}
			if dmsChecked(v["sshTunnel"]) {
				sp, _ := strconv.Atoi(strings.TrimSpace(v["sshPort"]))
				if sp == 0 {
					sp = 22
				}
				f := map[string]any{"hostname": strings.TrimSpace(v["sshHost"]), "port": sp, "username": strings.TrimSpace(v["sshUser"])}
				if k := v["sshKey"]; strings.TrimSpace(k) != "" {
					f["privateKey"] = k
				} else {
					f["password"] = v["sshPassword"]
				}
				ss["forwardSshConnectivity"] = f
			} else {
				ss["staticIpConnectivity"] = map[string]any{}
			}
		}
		if err := datamigration.SetSQLServerProfile(pr, ss); err != nil {
			return "", err
		}
		datamigration.SetRole(pr, "SOURCE")
	case "sqlserver", "cloudsql-sqlserver":
		ss := map[string]any{}
		role := "DESTINATION"
		if v["kind"] == "sqlserver" {
			role = "SOURCE"
			b := strings.TrimPrefix(strings.TrimSpace(v["gcsBucket"]), "gs://")
			b, pfx, _ := strings.Cut(b, "/")
			if p := strings.TrimSpace(v["gcsPrefix"]); p != "" {
				pfx = p
			}
			backups := map[string]any{"gcsBucket": b}
			if pfx != "" {
				backups["gcsPrefix"] = pfx
			}
			ss["backups"] = backups
		} else {
			ss["cloudSqlId"] = strings.TrimSpace(v["ssInstance"])
			if u := strings.TrimSpace(v["ssUsername"]); u != "" {
				ss["username"], ss["password"] = u, v["ssPassword"]
			}
		}
		if err := datamigration.SetSQLServerProfile(pr, ss); err != nil {
			return "", err
		}
		datamigration.SetRole(pr, role)
	case "mysql":
		if port == 0 {
			port = 3306
		}
		m := &dmspb.MySqlConnectionProfile{Host: strings.TrimSpace(v["host"]), Port: int32(port),
			Username: v["username"], Password: v["password"], Ssl: ssl}
		if err := tunnel(m); err != nil {
			return "", err
		}
		pr.ConnectionProfile = &dmspb.ConnectionProfile_Mysql{Mysql: m}
	case "postgresql":
		if port == 0 {
			port = 5432
		}
		m := &dmspb.PostgreSqlConnectionProfile{Host: strings.TrimSpace(v["host"]), Port: int32(port),
			Username: v["username"], Password: v["password"], Ssl: ssl}
		if err := tunnel(m); err != nil {
			return "", err
		}
		pr.ConnectionProfile = &dmspb.ConnectionProfile_Postgresql{Postgresql: m}
	case "cloudsql-existing":
		id := strings.TrimSpace(v["existingId"])
		psc := v["dstConnectivity"] == "psc"
		if v["existingEngine"] == "postgresql" {
			m := &dmspb.PostgreSqlConnectionProfile{CloudSqlId: id}
			if psc {
				m.Host, m.Port = strings.TrimSpace(v["dstHost"]), 5432
				m.Connectivity = &dmspb.PostgreSqlConnectionProfile_PrivateServiceConnectConnectivity{
					PrivateServiceConnectConnectivity: &dmspb.PrivateServiceConnectConnectivity{ServiceAttachment: strings.TrimSpace(v["serviceAttachment"])}}
			}
			if dmsChecked(v["iamAuth"]) {
				datamigration.SetIAMAuthentication(m)
			}
			pr.ConnectionProfile = &dmspb.ConnectionProfile_Postgresql{Postgresql: m}
		} else {
			if dmsChecked(v["iamAuth"]) {
				return "", fmt.Errorf("IAM database authentication is only supported for PostgreSQL destinations")
			}
			m := &dmspb.MySqlConnectionProfile{CloudSqlId: id}
			if psc {
				m.Host, m.Port = strings.TrimSpace(v["dstHost"]), 3306
				if err := datamigration.SetPSC(m, strings.TrimSpace(v["serviceAttachment"])); err != nil {
					return "", err
				}
			}
			pr.ConnectionProfile = &dmspb.ConnectionProfile_Mysql{Mysql: m}
		}
		datamigration.SetExistingRole(pr)
	case "alloydb-existing":
		if dmsChecked(v["iamAuth"]) {
			// An AlloyDB destination signs in with IAM through a postgresql
			// profile naming the cluster (alloydbClusterId).
			m := &dmspb.PostgreSqlConnectionProfile{}
			datamigration.SetAlloyDBClusterID(m, strings.TrimSpace(v["existingId"]))
			datamigration.SetIAMAuthentication(m)
			pr.ConnectionProfile = &dmspb.ConnectionProfile_Postgresql{Postgresql: m}
			datamigration.SetExistingRole(pr)
			break
		}
		pr.ConnectionProfile = &dmspb.ConnectionProfile_Alloydb{Alloydb: &dmspb.AlloyDbConnectionProfile{ClusterId: strings.TrimSpace(v["existingId"])}}
	case "cloudsql":
		st := &dmspb.CloudSqlSettings{SourceId: v["sourceId"], Tier: strings.TrimSpace(v["tier"]), RootPassword: v["rootPassword"],
			Zone: strings.TrimSpace(v["zone"])}
		if v["availability"] == "REGIONAL" {
			st.AvailabilityType, st.SecondaryZone = dmspb.CloudSqlSettings_REGIONAL, strings.TrimSpace(v["secondaryZone"])
		}
		datamigration.SetCloudSQLVersionName(st, strings.TrimSpace(v["version"]))
		if dmsChecked(v["useCmek"]) {
			st.CmekKeyName = strings.TrimSpace(v["cmekKey"])
		}
		pr.ConnectionProfile = &dmspb.ConnectionProfile_Cloudsql{Cloudsql: &dmspb.CloudSqlConnectionProfile{Settings: st}}
	case "alloydb":
		cluster := strings.TrimSpace(v["clusterId"])
		if cluster == "" {
			cluster = id
		}
		cpu, _ := strconv.Atoi(strings.TrimSpace(v["cpu"]))
		network := strings.TrimSpace(v["network"])
		if network != "" && !strings.HasPrefix(network, "projects/") {
			network = "projects/" + project + "/global/networks/" + network
		}
		st := &dmspb.AlloyDbSettings{InitialUser: &dmspb.AlloyDbSettings_UserPassword{User: "postgres", Password: v["adbPassword"]}, VpcNetwork: network,
			PrimaryInstanceSettings: &dmspb.AlloyDbSettings_PrimaryInstanceSettings{Id: strings.TrimSpace(v["primaryId"]),
				MachineConfig: &dmspb.AlloyDbSettings_PrimaryInstanceSettings_MachineConfig{CpuCount: int32(cpu)}}}
		datamigration.SetAlloyDBVersion(st, strings.TrimSpace(v["version"]))
		if dmsChecked(v["useCmek"]) {
			st.EncryptionConfig = &dmspb.AlloyDbSettings_EncryptionConfig{KmsKeyName: strings.TrimSpace(v["cmekKey"])}
		}
		pr.ConnectionProfile = &dmspb.ConnectionProfile_Alloydb{Alloydb: &dmspb.AlloyDbConnectionProfile{ClusterId: cluster, Settings: st}}
	default:
		return "", fmt.Errorf("choose a database engine")
	}
	if err := dmsWait(s)(s.CreateConnectionProfile(ctx, &dmspb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: id, ConnectionProfile: pr})); err != nil {
		return "", err
	}
	return parent + "/connectionProfiles/" + id, nil
}

func (p dmsProfilesProvider) profile(ctx context.Context, project, name string) (*datamigration.Server, *dmspb.ConnectionProfile, error) {
	s, err := dmsAPI(p.svc)
	if err != nil {
		return nil, nil, err
	}
	if err := kmsOwned(project, name); err != nil {
		return nil, nil, err
	}
	pr, err := s.GetConnectionProfile(ctx, &dmspb.GetConnectionProfileRequest{Name: name})
	return s, pr, err
}

func (p dmsProfilesProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	_, pr, err := p.profile(ctx, project, path[0])
	if err != nil {
		return console.Detail{Unavailable: "cannot read the connection profile: " + consoleErr(err)}, nil
	}
	props := []console.Property{{Label: "Connection profile ID", Value: lastSegment(pr.GetName())}, {Label: "Connection profile name", Value: kmsOrDash(pr.GetDisplayName())},
		{Label: "Database engine", Value: dmsEngine(pr)}, {Label: "Status", Value: pr.GetState().String()}, {Label: "Region", Value: kmsLocation(pr.GetName())},
		{Label: "Created", Value: kmsTime(pr.GetCreateTime())}}
	if e := pr.GetError(); e != nil {
		props = append(props, console.Property{Label: "Error", Value: e.GetMessage()})
	}
	var conn []console.Property
	sslOf := func(c *dmspb.SslConfig) string {
		switch c.GetType() {
		case dmspb.SslConfig_SERVER_ONLY:
			return "TLS (the source's certificate verified)"
		case dmspb.SslConfig_SERVER_CLIENT:
			return "mTLS"
		case dmspb.SslConfig_SslType(datamigration.SSLRequired):
			return "Basic"
		}
		return "None"
	}
	sshOf := func(m interface{ ProtoReflect() protoreflect.Message }) []console.Property {
		hp, user := datamigration.ForwardSSH(m)
		if hp == "" {
			return nil
		}
		return []console.Property{{Label: "Forward-SSH tunnel", Value: user + "@" + hp}}
	}
	switch {
	case func() bool { _, _, _, ok := datamigration.SQLServerProfile(pr); return ok }():
		bucket, prefix, instance, _ := datamigration.SQLServerProfile(pr)
		if host, port, db, inst, ok := datamigration.HeteroSource(pr); ok {
			conn = []console.Property{{Label: "Database", Value: db}}
			if host != "" {
				hp, user := datamigration.ForwardSSH(pr)
				conn = append([]console.Property{{Label: "Hostname or IP address", Value: host}, {Label: "Port", Value: strconv.Itoa(port)}}, conn...)
				if hp != "" {
					conn = append(conn, console.Property{Label: "Forward-SSH tunnel", Value: user + "@" + hp})
				}
			} else {
				conn = append([]console.Property{{Label: "Cloud SQL for SQL Server instance", Value: inst}}, conn...)
			}
		} else if bucket != "" {
			conn = []console.Property{{Label: "Cloud Storage bucket", Value: bucket}, {Label: "Folder prefix", Value: kmsOrDash(prefix)}}
		} else {
			conn = []console.Property{{Label: "Cloud SQL for SQL Server instance", Value: instance}}
		}
	case func() bool { _, ok := datamigration.ExistingDestination(pr); return ok }():
		id, _ := datamigration.ExistingDestination(pr)
		conn = []console.Property{{Label: "Existing destination", Value: id}, {Label: "Database engine", Value: dmsEngine(pr)}}
		// #2257: Private IP through a service attachment, and IAM database
		// authentication as the service agent.
		if a := datamigration.PSCAttachment(pr); a != "" {
			host := pr.GetMysql().GetHost()
			if pr.GetPostgresql() != nil {
				host = pr.GetPostgresql().GetHost()
			}
			conn = append(conn, console.Property{Label: "Connectivity method", Value: "Private IP"},
				console.Property{Label: "Hostname and IP", Value: kmsOrDash(host)}, console.Property{Label: "Service attachment name", Value: a})
		}
		if datamigration.IAMAuthentication(pr) {
			conn = append(conn, console.Property{Label: "Authentication", Value: "IAM database authentication"},
				console.Property{Label: "Username", Value: pr.GetPostgresql().GetUsername()})
		}
	case pr.GetMysql() != nil:
		m := pr.GetMysql()
		conn = append([]console.Property{{Label: "Hostname or IP address", Value: m.GetHost()}, {Label: "Port", Value: strconv.Itoa(int(m.GetPort()))}, {Label: "Username", Value: m.GetUsername()},
			{Label: "Encryption type", Value: sslOf(m.GetSsl())}}, sshOf(m)...)
	case pr.GetPostgresql() != nil:
		m := pr.GetPostgresql()
		conn = append([]console.Property{{Label: "Hostname or IP address", Value: m.GetHost()}, {Label: "Port", Value: strconv.Itoa(int(m.GetPort()))}, {Label: "Username", Value: m.GetUsername()},
			{Label: "Encryption type", Value: sslOf(m.GetSsl())}}, sshOf(m)...)
	case pr.GetCloudsql() != nil:
		c := pr.GetCloudsql()
		conn = []console.Property{{Label: "Cloud SQL instance", Value: lastSegment(pr.GetName())}, {Label: "Source connection profile", Value: c.GetSettings().GetSourceId()},
			{Label: "Machine type", Value: c.GetSettings().GetTier()}, {Label: "Zonal availability", Value: dmsAvailability(c.GetSettings())},
			{Label: "Public IP address", Value: kmsOrDash(c.GetPublicIp())},
			{Label: "Private IP address", Value: kmsOrDash(c.GetPrivateIp())}, {Label: "Encryption", Value: dmsEncryption(c.GetSettings().GetCmekKeyName())}}
	case pr.GetAlloydb() != nil:
		a := pr.GetAlloydb()
		conn = []console.Property{{Label: "Cluster ID", Value: a.GetClusterId()}, {Label: "Primary instance ID", Value: a.GetSettings().GetPrimaryInstanceSettings().GetId()},
			{Label: "Network", Value: kmsOrDash(a.GetSettings().GetVpcNetwork())}, {Label: "Encryption", Value: dmsEncryption(a.GetSettings().GetEncryptionConfig().GetKmsKeyName())}}
	}
	return console.Detail{
		Summary: []console.Property{{Label: "Database engine", Value: dmsEngine(pr)}, {Label: "Status", Value: pr.GetState().String()}},
		Sections: []console.Section{{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{
			{Heading: "Connection profile", Properties: props}, {Heading: "Connection", Properties: conn}}}},
	}, nil
}

func (p dmsProfilesProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if len(path) != 1 {
		return nil
	}
	_, pr, err := p.profile(ctx, project, path[0])
	if err != nil {
		return nil
	}
	out := []console.Action{}
	if bucket, prefix, _, ok := datamigration.SQLServerProfile(pr); ok && bucket != "" {
		out = append(out, console.Action{ID: "edit", Label: "Edit", Fields: []console.Field{
			{Name: "displayName", Label: "Connection profile name", Type: "text", Default: pr.GetDisplayName()},
			{Name: "gcsBucket", Label: "Cloud Storage bucket", Type: "text", Default: bucket},
			{Name: "gcsPrefix", Label: "Folder prefix", Type: "text", Default: prefix}}})
	} else if dmsIsSource(pr) {
		host, port, user := pr.GetPostgresql().GetHost(), pr.GetPostgresql().GetPort(), pr.GetPostgresql().GetUsername()
		if m := pr.GetMysql(); m != nil {
			host, port, user = m.GetHost(), m.GetPort(), m.GetUsername()
		}
		out = append(out, console.Action{ID: "edit", Label: "Edit", Fields: []console.Field{
			{Name: "displayName", Label: "Connection profile name", Type: "text", Default: pr.GetDisplayName()},
			{Name: "host", Label: "Hostname or IP address", Type: "text", Default: host},
			{Name: "port", Label: "Port", Type: "number", Default: strconv.Itoa(int(port))},
			{Name: "username", Label: "Username", Type: "text", Default: user},
			{Name: "password", Label: "Password", Type: "password", Help: "Leave empty to keep the password."}}})
	} else {
		out = append(out, console.Action{ID: "edit", Label: "Edit", Fields: []console.Field{
			{Name: "displayName", Label: "Connection profile name", Type: "text", Default: pr.GetDisplayName()}}})
	}
	return append(out, console.Action{ID: "delete", Label: "Delete", Destructive: true, Leaves: true,
		Confirm: "A profile a migration job uses cannot be deleted."})
}

func (p dmsProfilesProvider) ActAt(ctx context.Context, project string, path []string, action string, v map[string]string) error {
	if len(path) != 1 {
		return fmt.Errorf("no connection profile")
	}
	s, pr, err := p.profile(ctx, project, path[0])
	if err != nil {
		return err
	}
	switch action {
	case "edit":
		in := &dmspb.ConnectionProfile{Name: pr.GetName(), DisplayName: v["displayName"]}
		paths := []string{"display_name"}
		if bucket, _, _, ok := datamigration.SQLServerProfile(pr); ok && bucket != "" {
			if err := datamigration.SetSQLServerProfile(in, map[string]any{"backups": map[string]any{
				"gcsBucket": strings.TrimSpace(v["gcsBucket"]), "gcsPrefix": strings.TrimSpace(v["gcsPrefix"])}}); err != nil {
				return err
			}
			paths = append(paths, "sqlserver.backups.gcs_bucket", "sqlserver.backups.gcs_prefix")
		}
		if dmsIsSource(pr) {
			port, _ := strconv.Atoi(strings.TrimSpace(v["port"]))
			prefix := "postgresql."
			if pr.GetMysql() != nil {
				prefix = "mysql."
				in.ConnectionProfile = &dmspb.ConnectionProfile_Mysql{Mysql: &dmspb.MySqlConnectionProfile{Host: strings.TrimSpace(v["host"]), Port: int32(port),
					Username: v["username"], Password: v["password"]}}
			} else {
				in.ConnectionProfile = &dmspb.ConnectionProfile_Postgresql{Postgresql: &dmspb.PostgreSqlConnectionProfile{Host: strings.TrimSpace(v["host"]), Port: int32(port),
					Username: v["username"], Password: v["password"]}}
			}
			paths = append(paths, prefix+"host", prefix+"port", prefix+"username")
			if v["password"] != "" {
				paths = append(paths, prefix+"password")
			}
		}
		return dmsWait(s)(s.UpdateConnectionProfile(ctx, &dmspb.UpdateConnectionProfileRequest{ConnectionProfile: in, UpdateMask: &fieldmaskpb.FieldMask{Paths: paths}}))
	case "delete":
		return dmsWait(s)(s.DeleteConnectionProfile(ctx, &dmspb.DeleteConnectionProfileRequest{Name: pr.GetName()}))
	}
	return fmt.Errorf("unknown action %q", action)
}

// ---- Private connectivity configurations ----

type dmsPrivateProvider struct{ svc *dataMigrationService }

func (dmsPrivateProvider) ID() string    { return "datamigration-private" }
func (dmsPrivateProvider) Title() string { return "Private connectivity configurations" }

func (p dmsPrivateProvider) List(ctx context.Context, project string) (console.Listing, error) {
	s, err := dmsAPI(p.svc)
	if err != nil {
		return console.Listing{}, err
	}
	l := console.Listing{Columns: []string{"Display name", "Connectivity method", "VPC network", "IP range", "Region", "Status", "Created"},
		NameColumn: "Configuration ID", Noun: "private connectivity configurations"}
	if project == "" {
		l.Prompt = "Database Migration Service lists a project's private connectivity configurations. Choose one in the toolbar."
		return l, nil
	}
	for _, loc := range datamigration.Locations() {
		resp, err := s.ListPrivateConnections(ctx, &dmspb.ListPrivateConnectionsRequest{Parent: "projects/" + project + "/locations/" + loc, PageSize: 1000})
		if err != nil {
			return console.Listing{}, err
		}
		for _, pc := range resp.GetPrivateConnections() {
			method, vpc, rng := "VPC peering", pc.GetVpcPeeringConfig().GetVpcName(), pc.GetVpcPeeringConfig().GetSubnet()
			if att := datamigration.NetworkAttachmentOf(pc); att != "" {
				// #2257 round 6: a Private Service Connect interface's
				// network attachment.
				method, vpc, rng = "PSC interfaces", p.attachmentNetwork(att), att
			}
			l.Items = append(l.Items, console.Resource{Name: pc.GetName(), Status: pc.GetState().String(), Fields: map[string]string{
				"Display name": kmsOrDash(pc.GetDisplayName()), "Connectivity method": method, "VPC network": kmsOrDash(vpc), "IP range": kmsOrDash(rng),
				"Region": kmsLocation(pc.GetName()), "Status": pc.GetState().String(), "Created": kmsTime(pc.GetCreateTime())}})
		}
	}
	l.Total = len(l.Items)
	return l, nil
}

func (dmsPrivateProvider) CreateForm() (string, []console.Field) {
	return "Create configuration", dmsPrivateFields(nil)
}

// dmsPrivateFields are Create configuration's fields: the name, ID and
// region, and the Connectivity method, VPC peering (a VPC network and a
// free /29) or PSC interfaces (#2257 round 6: a network attachment of
// the region, attachments listing the project's as region/name).
func dmsPrivateFields(attachments []string) []console.Field {
	att := console.Field{Name: "networkAttachment", Label: "Network attachment", Type: "select", ShowWhen: "method=psc", Options: attachments,
		Help: "A network attachment in the configuration's region. Database Migration Service adds its tenant project to the attachment's accepted projects."}
	if attachments == nil {
		att.Type, att.Help = "text", "projects/PROJECT/regions/REGION/networkAttachments/NAME"
	}
	return []console.Field{
		{Name: "displayName", Label: "Configuration name", Type: "text"},
		{Name: "id", Label: "Configuration ID", Type: "text", Required: true, Pattern: `^[a-z]([a-z0-9\-]{0,61}[a-z0-9])?$`},
		{Name: "region", Label: "Region", Type: "select", Required: true, Options: datamigration.Locations(), Default: "us-central1"},
		{Name: "method", Label: "Connectivity method", Type: "radio", Options: []string{"peering", "psc"}, Default: "peering",
			OptionLabels: map[string]string{"peering": "VPC peering", "psc": "PSC interfaces"}},
		{Name: "vpc", Label: "VPC network", Type: "text", ShowWhen: "method=peering", Help: "projects/PROJECT/global/networks/NETWORK"},
		{Name: "subnet", Label: "Allocated IP range", Type: "text", ShowWhen: "method=peering", Help: "A free /29 range, such as 10.20.0.0/29."},
		att,
	}
}

// CreateFormFor lists the project's network attachments when Compute
// Engine is served.
func (p dmsPrivateProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	c := p.computeAPI()
	if c == nil || project == "" {
		return dmsPrivateFields(nil)
	}
	m, err := c.Call("GET", project, "aggregated/networkAttachments", nil, nil)
	if err != nil {
		return dmsPrivateFields(nil)
	}
	out := []string{}
	for _, a := range aggregatedItems(m, "networkAttachments") {
		out = append(out, pscRel(vpcStr(a, "selfLink")))
	}
	sort.Strings(out)
	return dmsPrivateFields(out)
}

func (p dmsPrivateProvider) computeAPI() *compute.Server {
	if p.svc == nil || p.svc.compute == nil {
		return nil
	}
	return p.svc.compute()
}

// attachmentNetwork is a network attachment's VPC network, "" when
// Compute Engine does not know it.
func (p dmsPrivateProvider) attachmentNetwork(link string) string {
	if c := p.computeAPI(); c != nil {
		if nw, ok := c.NetworkAttachmentExists(link); ok {
			return nw
		}
	}
	return ""
}

func (p dmsPrivateProvider) Create(ctx context.Context, project string, v map[string]string) (string, error) {
	s, err := dmsAPI(p.svc)
	if err != nil {
		return "", err
	}
	if project == "" {
		return "", fmt.Errorf("choose a project before creating a private connectivity configuration")
	}
	parent := "projects/" + project + "/locations/" + strings.TrimSpace(v["region"])
	id := strings.TrimSpace(v["id"])
	pc := &dmspb.PrivateConnection{DisplayName: v["displayName"], Connectivity: &dmspb.PrivateConnection_VpcPeeringConfig{
		VpcPeeringConfig: &dmspb.VpcPeeringConfig{VpcName: strings.TrimSpace(v["vpc"]), Subnet: strings.TrimSpace(v["subnet"])}}}
	if v["method"] == "psc" {
		att := strings.TrimSpace(v["networkAttachment"])
		if att == "" {
			return "", fmt.Errorf("Network attachment: choose a network attachment")
		}
		if err := datamigration.SetNetworkAttachment(pc, att); err != nil {
			return "", err
		}
	} else if strings.TrimSpace(v["vpc"]) == "" || strings.TrimSpace(v["subnet"]) == "" {
		return "", fmt.Errorf("VPC peering needs a VPC network and an allocated IP range")
	}
	if err := dmsWait(s)(s.CreatePrivateConnection(ctx, &dmspb.CreatePrivateConnectionRequest{Parent: parent, PrivateConnectionId: id, PrivateConnection: pc})); err != nil {
		return "", err
	}
	return parent + "/privateConnections/" + id, nil
}

func (p dmsPrivateProvider) Delete(ctx context.Context, project, name string) error {
	s, err := dmsAPI(p.svc)
	if err != nil {
		return err
	}
	if err := kmsOwned(project, name); err != nil {
		return err
	}
	return dmsWait(s)(s.DeletePrivateConnection(ctx, &dmspb.DeletePrivateConnectionRequest{Name: name}))
}

// ---- Conversion workspaces ----

// dmsConversionProvider is Google's Conversion workspaces page (#2257):
// a project's workspaces in every region; Create workspace with its
// source engine (Oracle or SQL Server) and PostgreSQL destination; a
// workspace's page with its details, its Source, Draft and Destination
// trees, Mapping rules, Background jobs and Revisions, and Seed from the
// destination, Seed from the source (a SQL Server source profile, #2257
// round 7), Convert, Apply to the destination, Commit, Roll back, Import
// rules, Add rule, Delete rule, Edit and Delete. An Oracle source cannot
// be seeded (its server needs a licence: docs/gaps.md), which the Source
// tab says.
type dmsConversionProvider struct{ svc *dataMigrationService }

func (dmsConversionProvider) ID() string    { return "datamigration-conversion" }
func (dmsConversionProvider) Title() string { return "Conversion workspaces" }

var dmsEngineNames = map[dmspb.DatabaseEngine]string{dmspb.DatabaseEngine_ORACLE: "Oracle", dmspb.DatabaseEngine(3): "SQL Server",
	dmspb.DatabaseEngine_POSTGRESQL: "PostgreSQL", dmspb.DatabaseEngine_MYSQL: "MySQL"}

func dmsEngineInfo(e *dmspb.DatabaseEngineInfo) string {
	n, ok := dmsEngineNames[e.GetEngine()]
	if !ok {
		n = e.GetEngine().String()
	}
	if e.GetVersion() != "" {
		n += " " + e.GetVersion()
	}
	return n
}

func (p dmsConversionProvider) List(ctx context.Context, project string) (console.Listing, error) {
	s, err := dmsAPI(p.svc)
	if err != nil {
		return console.Listing{}, err
	}
	l := console.Listing{Columns: []string{"Name", "Source", "Destination", "Region", "Uncommitted changes", "Last committed", "Created"},
		NameColumn: "Conversion workspace ID", Noun: "conversion workspaces"}
	if project == "" {
		l.Prompt = "Database Migration Service lists a project's conversion workspaces. Choose one in the toolbar."
		return l, nil
	}
	for _, loc := range datamigration.Locations() {
		resp, err := s.ListConversionWorkspaces(ctx, &dmspb.ListConversionWorkspacesRequest{Parent: "projects/" + project + "/locations/" + loc, PageSize: 1000})
		if err != nil {
			return console.Listing{}, err
		}
		for _, w := range resp.GetConversionWorkspaces() {
			l.Items = append(l.Items, console.Resource{Name: w.GetName(), Fields: map[string]string{
				"Name": kmsOrDash(w.GetDisplayName()), "Source": dmsEngineInfo(w.GetSource()), "Destination": dmsEngineInfo(w.GetDestination()),
				"Region": kmsLocation(w.GetName()), "Uncommitted changes": yesNo(w.GetHasUncommittedChanges()),
				"Last committed": kmsTime(w.GetLatestCommitTime()), "Created": kmsTime(w.GetCreateTime())}})
		}
	}
	l.Total, l.RowsOpenable = len(l.Items), true
	return l, nil
}

func (dmsConversionProvider) CreateTitle() string { return "Create a conversion workspace" }

func (dmsConversionProvider) CreateForm() (string, []console.Field) {
	return "Create workspace", []console.Field{
		{Name: "displayName", Label: "Conversion workspace name", Type: "text", Pattern: `^[A-Za-z][A-Za-z0-9 \-]{0,59}$`},
		{Name: "id", Label: "Conversion workspace ID", Type: "text", Required: true, Pattern: `^[a-z]([a-z0-9\-]{0,61}[a-z0-9])?$`},
		{Name: "region", Label: "Region", Type: "select", Required: true, Options: datamigration.Locations(), Default: "us-central1"},
		{Name: "sourceEngine", Label: "Source database engine", Type: "select", Required: true, Options: []string{"Oracle", "SQL Server"}, Default: "Oracle"},
		{Name: "sourceVersion", Label: "Source database version", Type: "text", Required: true, Default: "19"},
		{Name: "destination", Label: "Destination database engine", Type: "select", Required: true,
			Options: []string{"Cloud SQL for PostgreSQL", "AlloyDB for PostgreSQL"}, Default: "Cloud SQL for PostgreSQL"},
		{Name: "destinationVersion", Label: "Destination database version", Type: "text", Required: true, Default: "16"},
	}
}

func (p dmsConversionProvider) Create(ctx context.Context, project string, v map[string]string) (string, error) {
	s, err := dmsAPI(p.svc)
	if err != nil {
		return "", err
	}
	if project == "" {
		return "", fmt.Errorf("choose a project before creating a conversion workspace")
	}
	parent := "projects/" + project + "/locations/" + strings.TrimSpace(v["region"])
	id := strings.TrimSpace(v["id"])
	src := dmspb.DatabaseEngine_ORACLE
	if v["sourceEngine"] == "SQL Server" {
		src = dmspb.DatabaseEngine(3)
	}
	ws := &dmspb.ConversionWorkspace{DisplayName: v["displayName"],
		Source:      &dmspb.DatabaseEngineInfo{Engine: src, Version: strings.TrimSpace(v["sourceVersion"])},
		Destination: &dmspb.DatabaseEngineInfo{Engine: dmspb.DatabaseEngine_POSTGRESQL, Version: strings.TrimSpace(v["destinationVersion"])}}
	if v["destination"] == "AlloyDB for PostgreSQL" {
		datamigration.SetDestinationProvider(ws, dmspb.DatabaseProvider_ALLOYDB)
	}
	if err := dmsWait(s)(s.CreateConversionWorkspace(ctx, &dmspb.CreateConversionWorkspaceRequest{Parent: parent, ConversionWorkspaceId: id, ConversionWorkspace: ws})); err != nil {
		return "", err
	}
	return parent + "/conversionWorkspaces/" + id, nil
}

func (p dmsConversionProvider) workspace(ctx context.Context, project, name string) (*datamigration.Server, *dmspb.ConversionWorkspace, error) {
	s, err := dmsAPI(p.svc)
	if err != nil {
		return nil, nil, err
	}
	if err := kmsOwned(project, name); err != nil {
		return nil, nil, err
	}
	w, err := s.GetConversionWorkspace(ctx, &dmspb.GetConversionWorkspaceRequest{Name: name})
	return s, w, err
}

// dmsEntityListing is one of a workspace's trees, uncommitted.
func dmsEntityListing(ctx context.Context, s *datamigration.Server, ws string, tree dmspb.DescribeDatabaseEntitiesRequest_DBTreeType, noun string) console.Listing {
	l := console.Listing{Columns: []string{"Schema", "Type", "Details"}, NameColumn: "Object", Noun: noun}
	resp, err := s.DescribeDatabaseEntities(ctx, &dmspb.DescribeDatabaseEntitiesRequest{ConversionWorkspace: ws, Tree: tree, Uncommitted: true, PageSize: 1000})
	if err != nil {
		l.Unavailable = consoleErr(err)
		return l
	}
	for _, e := range resp.GetDatabaseEntities() {
		detail := ""
		if t := e.GetTable(); t != nil {
			var cols []string
			for _, c := range t.GetColumns() {
				cols = append(cols, c.GetName()+" "+c.GetDataType())
			}
			detail = strings.Join(cols, ", ")
		}
		l.Items = append(l.Items, console.Resource{Name: e.GetShortName(), Fields: map[string]string{
			"Schema": kmsOrDash(e.GetParentEntity()), "Type": dmsEntityType(e.GetEntityType()), "Details": kmsOrDash(detail)}})
	}
	l.Total = len(l.Items)
	return l
}

func dmsEntityType(t dmspb.DatabaseEntityType) string {
	n := strings.ReplaceAll(strings.TrimPrefix(t.String(), "DATABASE_ENTITY_TYPE_"), "_", " ")
	if n == "" {
		return "-"
	}
	return strings.ToUpper(n[:1]) + strings.ToLower(n[1:])
}

func dmsRuleKind(m *dmspb.MappingRule) string {
	switch {
	case m.GetSingleEntityRename() != nil:
		return "Rename to " + m.GetSingleEntityRename().GetNewName()
	case m.GetMultiEntityRename() != nil:
		return "Rename (" + strings.ToLower(strings.TrimPrefix(m.GetMultiEntityRename().GetSourceNameTransformation().String(), "ENTITY_NAME_TRANSFORMATION_")) + ")"
	case m.GetEntityMove() != nil:
		return "Move to " + m.GetEntityMove().GetNewSchema()
	case m.GetSingleColumnChange() != nil:
		return "Change column to " + m.GetSingleColumnChange().GetDataType()
	case m.GetMultiColumnDataTypeChange() != nil:
		c := m.GetMultiColumnDataTypeChange()
		return "Change " + c.GetSourceDataTypeFilter() + " columns to " + c.GetNewDataType()
	case m.GetConvertRowidColumn() != nil:
		return "Convert ROWID column"
	case m.GetSetTablePrimaryKey() != nil:
		return "Set primary key " + strings.Join(m.GetSetTablePrimaryKey().GetPrimaryKeyColumns(), ", ")
	case m.GetFilterTableColumns() != nil:
		return "Filter columns"
	case m.GetSourceSqlChange() != nil:
		return "Change source SQL"
	case m.GetConditionalColumnSetValue() != nil:
		return "Set column value"
	case m.GetSinglePackageChange() != nil:
		return "Change package"
	}
	return "-"
}

func (p dmsConversionProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	s, w, err := p.workspace(ctx, project, path[0])
	if err != nil {
		return console.Detail{Unavailable: "cannot read the conversion workspace: " + consoleErr(err)}, nil
	}
	var settings []string
	for k, v := range w.GetGlobalSettings() {
		settings = append(settings, k+"="+v)
	}
	sort.Strings(settings)
	source := dmsEntityListing(ctx, s, w.GetName(), dmspb.DescribeDatabaseEntitiesRequest_SOURCE_TREE, "source objects")
	if source.Total == 0 && source.Unavailable == "" {
		source.Prompt = "Seed from the source reads a SQL Server source's objects (a SQL Server source connection profile). An Oracle source is not seeded: CloudBurrow runs no Oracle server (docs/gaps.md)."
	}
	rules := console.Listing{Columns: []string{"Name", "Scope", "Rule", "Order", "State", "Revision"}, NameColumn: "Rule ID", Noun: "mapping rules"}
	if rr, err := s.ListMappingRules(ctx, &dmspb.ListMappingRulesRequest{Parent: w.GetName(), PageSize: 1000}); err == nil {
		for _, m := range rr.GetMappingRules() {
			rules.Items = append(rules.Items, console.Resource{Name: lastSegment(m.GetName()), Fields: map[string]string{
				"Name": kmsOrDash(m.GetDisplayName()), "Scope": dmsEntityType(m.GetRuleScope()), "Rule": dmsRuleKind(m),
				"Order": strconv.FormatInt(m.GetRuleOrder(), 10), "State": m.GetState().String(), "Revision": m.GetRevisionId()}})
		}
	}
	rules.Total = len(rules.Items)
	jobs := console.Listing{Columns: []string{"Type", "Status", "Started", "Finished", "Comment"}, NameColumn: "Job ID", Noun: "background jobs"}
	if jr, err := s.SearchBackgroundJobs(ctx, &dmspb.SearchBackgroundJobsRequest{ConversionWorkspace: w.GetName()}); err == nil {
		for _, j := range jr.GetJobs() {
			st := j.GetCompletionState().String()
			if j.GetFinishTime() == nil {
				st = "RUNNING"
			}
			jobs.Items = append(jobs.Items, console.Resource{Name: j.GetId(), Fields: map[string]string{
				"Type": strings.TrimPrefix(j.GetJobType().String(), "BACKGROUND_JOB_TYPE_"), "Status": st,
				"Started": kmsTime(j.GetStartTime()), "Finished": kmsTime(j.GetFinishTime()), "Comment": kmsOrDash(j.GetCompletionComment())}})
		}
	}
	jobs.Total = len(jobs.Items)
	revs := console.Listing{Columns: []string{"Committed"}, NameColumn: "Commit ID", Noun: "revisions"}
	if rv, err := s.DescribeConversionWorkspaceRevisions(ctx, &dmspb.DescribeConversionWorkspaceRevisionsRequest{ConversionWorkspace: w.GetName()}); err == nil {
		for _, r := range rv.GetRevisions() {
			revs.Items = append(revs.Items, console.Resource{Name: r.GetLatestCommitId(), Fields: map[string]string{"Committed": kmsTime(r.GetLatestCommitTime())}})
		}
	}
	revs.Total = len(revs.Items)
	return console.Detail{
		Summary: []console.Property{{Label: "Source", Value: dmsEngineInfo(w.GetSource())}, {Label: "Destination", Value: dmsEngineInfo(w.GetDestination())},
			{Label: "Region", Value: kmsLocation(w.GetName())}},
		Sections: []console.Section{
			{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Conversion workspace", Properties: []console.Property{
				{Label: "Conversion workspace ID", Value: lastSegment(w.GetName())}, {Label: "Conversion workspace name", Value: kmsOrDash(w.GetDisplayName())},
				{Label: "Source", Value: dmsEngineInfo(w.GetSource())}, {Label: "Destination", Value: dmsEngineInfo(w.GetDestination())},
				{Label: "Destination provider", Value: datamigration.DestinationProvider(w).String()},
				{Label: "Global settings", Value: kmsOrDash(strings.Join(settings, ", "))},
				{Label: "Uncommitted changes", Value: yesNo(w.GetHasUncommittedChanges())}, {Label: "Latest commit", Value: kmsOrDash(w.GetLatestCommitId())},
				{Label: "Last committed", Value: kmsTime(w.GetLatestCommitTime())}, {Label: "Created", Value: kmsTime(w.GetCreateTime())},
				{Label: "Last updated", Value: kmsTime(w.GetUpdateTime())}}}}},
			{ID: "source", Label: "Source", Listing: source},
			{ID: "draft", Label: "Draft", Listing: dmsEntityListing(ctx, s, w.GetName(), dmspb.DescribeDatabaseEntitiesRequest_DRAFT_TREE, "converted objects (Convert makes them from the source)")},
			{ID: "destination", Label: "Destination", Listing: dmsEntityListing(ctx, s, w.GetName(), dmspb.DescribeDatabaseEntitiesRequest_DESTINATION_TREE, "destination objects (Seed from the destination reads them)")},
			{ID: "rules", Label: "Mapping rules", Listing: rules},
			{ID: "jobs", Label: "Background jobs", Listing: jobs},
			{ID: "revisions", Label: "Revisions", Listing: revs},
		},
	}, nil
}

// dmsDestinationProfiles are a project's PostgreSQL destination profiles
// in the workspace's region.
func dmsDestinationProfiles(ctx context.Context, s *datamigration.Server, ws string) []string {
	resp, err := s.ListConnectionProfiles(ctx, &dmspb.ListConnectionProfilesRequest{Parent: parentOfName(ws, 2), PageSize: 1000})
	if err != nil {
		return nil
	}
	var out []string
	for _, pr := range resp.GetConnectionProfiles() {
		if e := dmsEngine(pr); !dmsIsSource(pr) && strings.HasSuffix(e, "for PostgreSQL") {
			out = append(out, pr.GetName())
		}
	}
	return out
}

func (p dmsConversionProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if len(path) != 1 {
		return nil
	}
	s, w, err := p.workspace(ctx, project, path[0])
	if err != nil {
		return nil
	}
	dsts := dmsDestinationProfiles(ctx, s, w.GetName())
	def := ""
	if len(dsts) > 0 {
		def = dsts[0]
	}
	scopes := []string{"Table", "Column", "Schema", "View", "Sequence", "Index", "Constraint", "Function", "Stored procedure", "Materialized view"}
	var srcs []string
	if w.GetSource().GetEngine() == dmspb.DatabaseEngine(3) {
		for _, pr := range dmsProfiles(ctx, s, strings.Split(w.GetName(), "/")[1]) {
			if _, _, _, _, ok := datamigration.HeteroSource(pr); ok && kmsLocation(pr.GetName()) == kmsLocation(w.GetName()) {
				srcs = append(srcs, pr.GetName())
			}
		}
	}
	srcDef := ""
	if len(srcs) > 0 {
		srcDef = srcs[0]
	}
	return []console.Action{
		{ID: "seedSource", Label: "Seed from the source", Unavailable: map[bool]string{true: "", false: "Only a SQL Server workspace with a SQL Server source connection profile is seeded from its source."}[len(srcs) > 0],
			Fields: []console.Field{
				{Name: "profile", Label: "Source connection profile", Type: "select", Required: true, Options: srcs, Default: srcDef},
				{Name: "autoCommit", Label: "Commit after the seed", Type: "checkbox", Default: "true"}}},
		{ID: "seed", Label: "Seed from the destination", Fields: []console.Field{
			{Name: "profile", Label: "Destination connection profile", Type: "select", Required: true, Options: dsts, Default: def},
			{Name: "autoCommit", Label: "Commit after the seed", Type: "checkbox", Default: "true"}}},
		{ID: "convert", Label: "Convert", Fields: []console.Field{
			{Name: "filter", Label: "Filter", Type: "text", Help: "An AIP-160 filter of the source's objects; empty converts every object."},
			{Name: "autoCommit", Label: "Commit after the conversion", Type: "checkbox", Default: "true"}}},
		{ID: "apply", Label: "Apply to destination", Fields: []console.Field{
			{Name: "profile", Label: "Destination connection profile", Type: "select", Required: true, Options: dsts, Default: def},
			{Name: "dryRun", Label: "Test only (dry run)", Type: "checkbox"}}},
		{ID: "commit", Label: "Commit", Fields: []console.Field{{Name: "name", Label: "Commit name", Type: "text"}}},
		{ID: "rollback", Label: "Roll back", Confirm: "Uncommitted changes since the last commit are discarded."},
		{ID: "import", Label: "Import rules", Fields: []console.Field{
			{Name: "filename", Label: "File name", Type: "text", Required: true, Default: "mapping.conf"},
			{Name: "content", Label: "Conversion mapping file", Type: "textarea", Required: true, Help: "Directives such as EXPORT_SCHEMA 1, SCHEMA, RENAME_TABLES, MOVE_TABLES, DATA_TYPE."},
			{Name: "autoCommit", Label: "Commit after the import", Type: "checkbox", Default: "true"}}},
		{ID: "addRule", Label: "Add rule", Fields: []console.Field{
			{Name: "id", Label: "Rule ID", Type: "text", Required: true},
			{Name: "kind", Label: "Rule", Type: "select", Required: true, Options: []string{"Rename", "Move to schema", "Change data type"}, Default: "Rename"},
			{Name: "scope", Label: "Applies to", Type: "select", Required: true, Options: scopes, Default: "Table"},
			{Name: "entity", Label: "Object", Type: "text", Required: true, Help: "Its fully qualified name: SCHEMA.TABLE, or SCHEMA.TABLE.COLUMN for a column."},
			{Name: "value", Label: "New name, schema or data type", Type: "text", Required: true},
			{Name: "order", Label: "Rule order", Type: "number", Required: true, Default: "1000"}}},
		{ID: "deleteRule", Label: "Delete rule", Fields: []console.Field{{Name: "id", Label: "Rule ID", Type: "text", Required: true}}},
		{ID: "edit", Label: "Edit", Fields: []console.Field{{Name: "displayName", Label: "Conversion workspace name", Type: "text", Default: w.GetDisplayName()}}},
		{ID: "delete", Label: "Delete", Destructive: true, Leaves: true, Confirm: "The workspace, its rules and its revisions are deleted."},
	}
}

var dmsScopes = map[string]dmspb.DatabaseEntityType{"Table": dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TABLE,
	"Column": dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_COLUMN, "Schema": dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SCHEMA,
	"View": dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_VIEW, "Sequence": dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SEQUENCE,
	"Index": dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_INDEX, "Constraint": dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_CONSTRAINT,
	"Function": dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_FUNCTION, "Stored procedure": dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_STORED_PROCEDURE,
	"Materialized view": dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_MATERIALIZED_VIEW}

func (p dmsConversionProvider) ActAt(ctx context.Context, project string, path []string, action string, v map[string]string) error {
	if len(path) != 1 {
		return fmt.Errorf("no conversion workspace")
	}
	s, w, err := p.workspace(ctx, project, path[0])
	if err != nil {
		return err
	}
	name := w.GetName()
	auto := v["autoCommit"] == "true" || v["autoCommit"] == "on"
	switch action {
	case "seed":
		return dmsWait(s)(s.SeedConversionWorkspace(ctx, &dmspb.SeedConversionWorkspaceRequest{Name: name, AutoCommit: auto,
			SeedFrom: &dmspb.SeedConversionWorkspaceRequest_DestinationConnectionProfile{DestinationConnectionProfile: v["profile"]}}))
	case "seedSource":
		return dmsWait(s)(s.SeedConversionWorkspace(ctx, &dmspb.SeedConversionWorkspaceRequest{Name: name, AutoCommit: auto,
			SeedFrom: &dmspb.SeedConversionWorkspaceRequest_SourceConnectionProfile{SourceConnectionProfile: v["profile"]}}))
	case "convert":
		return dmsWait(s)(s.ConvertConversionWorkspace(ctx, &dmspb.ConvertConversionWorkspaceRequest{Name: name, AutoCommit: auto, Filter: v["filter"]}))
	case "apply":
		return dmsWait(s)(s.ApplyConversionWorkspace(ctx, &dmspb.ApplyConversionWorkspaceRequest{Name: name, DryRun: v["dryRun"] == "true" || v["dryRun"] == "on",
			Destination: &dmspb.ApplyConversionWorkspaceRequest_ConnectionProfile{ConnectionProfile: v["profile"]}}))
	case "commit":
		return dmsWait(s)(s.CommitConversionWorkspace(ctx, &dmspb.CommitConversionWorkspaceRequest{Name: name, CommitName: v["name"]}))
	case "rollback":
		return dmsWait(s)(s.RollbackConversionWorkspace(ctx, &dmspb.RollbackConversionWorkspaceRequest{Name: name}))
	case "import":
		return dmsWait(s)(s.ImportMappingRules(ctx, &dmspb.ImportMappingRulesRequest{Parent: name, AutoCommit: auto,
			RulesFormat: dmspb.ImportRulesFileFormat_IMPORT_RULES_FILE_FORMAT_ORATOPG_CONFIG_FILE,
			RulesFiles:  []*dmspb.ImportMappingRulesRequest_RulesFile{{RulesSourceFilename: v["filename"], RulesContent: v["content"]}}}))
	case "addRule":
		order, err := strconv.ParseInt(strings.TrimSpace(v["order"]), 10, 64)
		if err != nil {
			return fmt.Errorf("rule order %q is not a number", v["order"])
		}
		m := &dmspb.MappingRule{RuleScope: dmsScopes[v["scope"]], RuleOrder: order,
			Filter: &dmspb.MappingRuleFilter{Entities: []string{strings.TrimSpace(v["entity"])}}}
		val := strings.TrimSpace(v["value"])
		switch v["kind"] {
		case "Move to schema":
			m.Details = &dmspb.MappingRule_EntityMove{EntityMove: &dmspb.EntityMove{NewSchema: val}}
		case "Change data type":
			m.Details = &dmspb.MappingRule_SingleColumnChange{SingleColumnChange: &dmspb.SingleColumnChange{DataType: val}}
		default:
			m.Details = &dmspb.MappingRule_SingleEntityRename{SingleEntityRename: &dmspb.SingleEntityRename{NewName: val}}
		}
		_, err = s.CreateMappingRule(ctx, &dmspb.CreateMappingRuleRequest{Parent: name, MappingRuleId: strings.TrimSpace(v["id"]), MappingRule: m})
		return err
	case "deleteRule":
		_, err := s.DeleteMappingRule(ctx, &dmspb.DeleteMappingRuleRequest{Name: name + "/mappingRules/" + strings.TrimSpace(v["id"])})
		return err
	case "edit":
		return dmsWait(s)(s.UpdateConversionWorkspace(ctx, &dmspb.UpdateConversionWorkspaceRequest{
			ConversionWorkspace: &dmspb.ConversionWorkspace{Name: name, DisplayName: v["displayName"]},
			UpdateMask:          &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}}))
	case "delete":
		return dmsWait(s)(s.DeleteConversionWorkspace(ctx, &dmspb.DeleteConversionWorkspaceRequest{Name: name}))
	}
	return fmt.Errorf("unknown action %q", action)
}

// dmsAvailability is a Cloud SQL destination's zonal availability (#2257),
// in Google's words, with its zones.
func dmsAvailability(st *dmspb.CloudSqlSettings) string {
	if st.GetAvailabilityType() != dmspb.CloudSqlSettings_REGIONAL {
		return "Single zone"
	}
	out := "Multiple zones (Highly available)"
	if z := st.GetZone(); z != "" {
		out += ": primary " + z
		if sz := st.GetSecondaryZone(); sz != "" {
			out += ", secondary " + sz
		}
	}
	return out
}

// dmsActSSHScript is a migration job's View script (generateSshScript).
const dmsActSSHScript = "sshScript"

// ActAtResult implements console.ResultActor: View script answers the
// script as the result's text, which the page shows to copy and run.
func (p dmsJobsProvider) ActAtResult(ctx context.Context, project string, path []string, action string, v map[string]string) (*console.Listing, error) {
	if action != dmsActSSHScript {
		return nil, p.ActAt(ctx, project, path, action, v)
	}
	if len(path) != 1 {
		return nil, fmt.Errorf("no migration job")
	}
	s, j, err := p.job(ctx, project, path[0])
	if err != nil {
		return nil, err
	}
	port, _ := strconv.Atoi(strings.TrimSpace(v["vmPort"]))
	req := &dmspb.GenerateSshScriptRequest{MigrationJob: j.GetName(), Vm: strings.TrimSpace(v["vm"]), VmPort: int32(port)}
	if v["vmMode"] == "existing" {
		req.VmConfig = &dmspb.GenerateSshScriptRequest_VmSelectionConfig{VmSelectionConfig: &dmspb.VmSelectionConfig{VmZone: strings.TrimSpace(v["vmZone"])}}
	} else {
		req.VmConfig = &dmspb.GenerateSshScriptRequest_VmCreationConfig{VmCreationConfig: &dmspb.VmCreationConfig{
			VmMachineType: strings.TrimSpace(v["vmMachineType"]), VmZone: strings.TrimSpace(v["vmZone"]), Subnet: strings.TrimSpace(v["subnet"])}}
	}
	out, err := s.GenerateSshScript(ctx, req)
	if err != nil {
		return nil, err
	}
	// "Copy the generated script and run it in bash from a machine that
	// has ... access to your source database" (gcloud
	// generate-ssh-script, read 2026-12-01).
	return &console.Listing{Noun: "lines", Text: out.GetScript(),
		Note: "Run this script in bash on a machine that reaches the source database; then enter the VM server IP it prints in the job's VM IP address."}, nil
}
