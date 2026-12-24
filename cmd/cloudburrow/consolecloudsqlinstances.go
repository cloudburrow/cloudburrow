package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	sqladminapi "google.golang.org/api/sqladmin/v1"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// cloudSQLInstancesProvider is Cloud SQL's Instances page (#1330): every
// instance the Admin API serves, the servers `up` runs and the ones created
// through instances.insert, with Create instance and Delete; each
// instance's page has Edit instance (instances.patch) on a created one, and
// a Backups tab with Create backup, Restore and Delete. It reads and
// writes through the Admin API itself, so the page shows what the API and
// gcloud and Terraform see.
type cloudSQLInstancesProvider struct {
	// token is the instance's own access token, which sslCerts.insert
	// needs (#3386); nil sends none.
	token func() string
	// migrate is whether Database Migration Service is served (#2252):
	// the Instances page then has Google's Migrate button.
	migrate bool
	// endpoint is the Admin API's host:port.
	endpoint string
	// versions are the databaseVersion values the instance's images provide.
	versions []string
	// srv is the Admin API in this process, whose servers Query insights
	// and System insights read (#2141); nil leaves them unavailable.
	srv *sqladmin.Server
	// metrics is the instance's Cloud Monitoring, whose cloudsql.googleapis.com
	// series the Overview and System insights chart (#2141).
	metrics monitoringAdmin
	// compute is Compute Engine's API, whose VPC networks the private IP
	// fields offer (#2141); nil without it.
	compute func() *compute.Server
	// savedQueries is Cloud SQL Studio's saved queries record, and
	// iamPrincipal the principal its IAM sign-in is made as (#2208).
	savedQueries string
	iamPrincipal string
}

func (cloudSQLInstancesProvider) ID() string    { return "cloudsql-instances" }
func (cloudSQLInstancesProvider) Title() string { return "Cloud SQL instances" }

const cloudSQLInstancesNote = "Each created instance is a server of its own, from the official image of its " +
	"database version (PostgreSQL 13 to 18, MySQL 8.0, 8.4 or 9.7), reached through the connectors on port 3307. The instances `up` runs " +
	"(postgres, mysql) cannot be edited or deleted here. A backup is a dump of the server's databases, kept on the host; " +
	"an instance with REGIONAL availability has a synchronous standby, and Failover makes it the primary under the same connection name. " +
	"Cloud SQL Studio signs in with a built-in user's password or by IAM database authentication (on SQL Server, with a built-in user's password only)."

func (p cloudSQLInstancesProvider) api(ctx context.Context) (*sqladminapi.Service, error) {
	return sqladminapi.NewService(ctx, option.WithEndpoint("http://"+p.endpoint+"/"), option.WithoutAuthentication(),
		option.WithHTTPClient(ownerHTTPWith(consoleHTTPClient(p.token))))
}

func (p cloudSQLInstancesProvider) List(ctx context.Context, project string) (console.Listing, error) {
	l := console.Listing{
		// Google's Instances list (#1860): Instance ID with its status, then
		// these.
		Columns: []string{"Cloud SQL edition", "Type", "Public IP address", "Private IP address", "Instance connection name",
			"High availability", "Location", "Storage used", "Labels"},
		NameColumn: "Instance ID",
		Noun:       "instances",
		Note:       cloudSQLInstancesNote,
	}
	svc, err := p.api(ctx)
	if err != nil {
		l.Unavailable = err.Error()
		return l, nil
	}
	resp, err := svc.Instances.List(project).Context(ctx).Do()
	if err != nil {
		l.Unavailable = "cannot reach the Cloud SQL Admin API: " + err.Error()
		return l, nil
	}
	for _, in := range resp.Items {
		public, private := "", ""
		for _, ip := range in.IpAddresses {
			if ip.Type == "PRIVATE" && private == "" {
				private = ip.IpAddress
			} else if ip.Type != "PRIVATE" && ip.Type != "OUTGOING" && public == "" {
				public = ip.IpAddress
			}
		}
		edition, avail, labels, storage := "", "", "", ""
		if st := in.Settings; st != nil {
			edition, avail, labels = sqlEditionLabel(st.Edition), st.AvailabilityType, formatPairs(st.UserLabels)
			if st.DataDiskSizeGb > 0 {
				storage = strconv.FormatInt(st.DataDiskSizeGb, 10) + " GB"
			}
		}
		if in.CurrentDiskSize > 0 {
			storage = fmt.Sprintf("%.1f GB", float64(in.CurrentDiskSize)/(1<<30))
		}
		ha := "—"
		if avail == "REGIONAL" {
			ha = "ADDED"
		}
		location := in.GceZone
		if location == "" {
			location = in.Region
		}
		l.Items = append(l.Items, console.Resource{Name: in.Name, Status: sqlStateLabel(in), Fields: map[string]string{
			"Cloud SQL edition": orDash(edition), "Type": sqlVersionLabel(in.DatabaseVersion),
			"Public IP address": orDash(public), "Private IP address": orDash(private), "Instance connection name": in.ConnectionName,
			"High availability": ha, "Location": orDash(location), "Storage used": orDash(storage), "Labels": orDash(labels),
		}})
	}
	l.Total = len(l.Items)
	return l, nil
}

// CreateForm implements console.Creator: Google's create page (#1860),
// sqlCreateForm.
// CreateSubmit implements console.CreateSubmitter: Google's Instances page
// has Create instance, and its create page ends in Create Instance, as
// docs.cloud.google.com/sql/docs/mysql/create-instance words both (#1933).
func (cloudSQLInstancesProvider) CreateSubmit() string { return "Create Instance" }

// ListActions is the Instances page's Migrate button (#2252), which opens
// Database Migration Service's migration jobs.
func (p cloudSQLInstancesProvider) ListActions(context.Context, string) []console.Action {
	if !p.migrate {
		return nil
	}
	return []console.Action{dmsMigrateAction()}
}

func (p cloudSQLInstancesProvider) CreateForm() (string, []console.Field) {
	return "Create instance", p.sqlCreateForm()
}

// availabilityHelp explains the Zonal availability choice (#1408).
const availabilityHelp = "ZONAL is a single zone. REGIONAL (highly available) adds a standby in a second zone, " +
	"replicated synchronously, so a commit returns once the standby has it and a failover loses no committed transaction."

// pitrConfig sets bc's point-in-time recovery switch, which Cloud SQL
// names by engine: pointInTimeRecoveryEnabled for PostgreSQL,
// binaryLogEnabled for MySQL.
func pitrConfig(bc *sqladminapi.BackupConfiguration, version string, on bool) {
	if strings.HasPrefix(version, "MYSQL_") {
		bc.BinaryLogEnabled = on
		bc.ForceSendFields = append(bc.ForceSendFields, "BinaryLogEnabled")
		return
	}
	bc.PointInTimeRecoveryEnabled = on
	bc.ForceSendFields = append(bc.ForceSendFields, "PointInTimeRecoveryEnabled")
}

// retentionConfig sets bc's retained backups and transaction log days
// from the Edit form; an empty field leaves the setting out.
func retentionConfig(bc *sqladminapi.BackupConfiguration, retained, days string) error {
	if retained = strings.TrimSpace(retained); retained != "" {
		n, err := strconv.ParseInt(retained, 10, 64)
		if err != nil {
			return fmt.Errorf("retained automated backups: %q is not a number", retained)
		}
		bc.BackupRetentionSettings = &sqladminapi.BackupRetentionSettings{RetentionUnit: "COUNT", RetainedBackups: n}
	}
	if days = strings.TrimSpace(days); days != "" {
		n, err := strconv.ParseInt(days, 10, 64)
		if err != nil {
			return fmt.Errorf("transaction log retention: %q is not a number", days)
		}
		bc.TransactionLogRetentionDays = n
	}
	return nil
}

func pitrOn(st *sqladminapi.Settings) bool {
	return st != nil && st.BackupConfiguration != nil &&
		(st.BackupConfiguration.PointInTimeRecoveryEnabled || st.BackupConfiguration.BinaryLogEnabled)
}

// Create implements console.Creator. It returns once the API has accepted
// the instance; the page shows it PENDING_CREATE until its server serves.
func (p cloudSQLInstancesProvider) Create(ctx context.Context, project string, v map[string]string) (string, error) {
	svc, err := p.api(ctx)
	if err != nil {
		return "", err
	}
	if v, err = sqlCreateValues(v); err != nil {
		return "", err
	}
	name := strings.TrimSpace(v["name"])
	if hp := strings.TrimSpace(v["sourceHostPort"]); hp != "" {
		// A source representation instance (#1501): a record, no server.
		_, err = svc.Instances.Insert(project, &sqladminapi.DatabaseInstance{Name: name, DatabaseVersion: v["databaseVersion"],
			InstanceType: "ON_PREMISES_INSTANCE", Region: regionOr(v["region"]),
			OnPremisesConfiguration: &sqladminapi.OnPremisesConfiguration{HostPort: hp, Username: strings.TrimSpace(v["sourceUser"]),
				Password: v["sourcePassword"], SelectedObjects: selectedObjects(v["sourceDatabases"])}}).Context(ctx).Do()
		if err != nil {
			return "", sqlAPIError(err)
		}
		return name, nil
	}
	st := &sqladminapi.Settings{Tier: strings.TrimSpace(v["tier"]), DeletionProtectionEnabled: v["deletionProtection"] == "true",
		AvailabilityType: v["availabilityType"]}
	if v["pitr"] == "true" || v["backupsEnabled"] == "true" {
		// Point-in-time recovery needs automated backups.
		st.BackupConfiguration = &sqladminapi.BackupConfiguration{Enabled: true, Location: strings.TrimSpace(v["backupLocation"])}
		pitrConfig(st.BackupConfiguration, v["databaseVersion"], v["pitr"] == "true")
		days := v["logRetentionDays"]
		if v["pitr"] != "true" {
			days = ""
		}
		if err := retentionConfig(st.BackupConfiguration, v["retainedBackups"], days); err != nil {
			return "", err
		}
	}
	if strings.HasPrefix(v["databaseVersion"], "MYSQL_") && v["rootPassword"] == "" && v["noPassword"] != "true" {
		return "", fmt.Errorf("set a password for root, or check No password")
	}
	if err := sqlCreateSettings(st, v); err != nil {
		return "", err
	}
	in := &sqladminapi.DatabaseInstance{
		Name: name, DatabaseVersion: v["databaseVersion"], RootPassword: v["rootPassword"], Region: regionOr(v["region"]), Settings: st,
	}
	sqlDBCenterCreate(in, v)
	withServerCAMode(st, nil, v)
	sqlZonesConfig(st, v)
	if err := sqlCreateConnections(st, v); err != nil {
		return "", err
	}
	if (v["engine"] == sqlEnginePostgres || v["engine"] == sqlEngineMySQL) && v["edition"] == "ENTERPRISE_PLUS" {
		if pc := sqlPoolConfig(v); pc != nil && pc.ConnectionPoolingEnabled {
			st.ConnectionPoolConfig = pc
		}
	}
	if v["encryption"] == sqlEncryptionCMEK && strings.TrimSpace(v["kmsKeyName"]) == "" {
		return "", fmt.Errorf("choose the customer-managed encryption key")
	}
	if st.PasswordValidationPolicy, err = passwordPolicyOf(v, false); err != nil {
		return "", fmt.Errorf("password policy: %w", err)
	}
	if v["dataCache"] == "on" {
		return "", fmt.Errorf("data cache is not available locally")
	}
	if k := strings.TrimSpace(v["kmsKeyName"]); k != "" {
		in.DiskEncryptionConfiguration = &sqladminapi.DiskEncryptionConfiguration{KmsKeyName: k}
	}
	if in.Tags, err = console.ParseMap(v["tags"]); err != nil {
		return "", fmt.Errorf("tags: %w", err)
	}
	call := svc.Instances.Insert(project, in).Context(ctx)
	if sqladmin.IsSQLServer(in.DatabaseVersion) && v["mssqlEula"] == "true" {
		// The user's own acceptance of Microsoft's licence for this
		// instance, the checkbox they checked (#1916); never sent otherwise.
		call.Header().Set(sqladmin.EULAHeader, "Y")
	}
	if _, err = call.Do(); err != nil {
		return "", sqlAPIError(err)
	}
	return name, nil
}

// Delete implements console.Deleter: deletion protection and the instances
// `up` runs refuse it with the API's own words.
func (p cloudSQLInstancesProvider) Delete(ctx context.Context, project, name string) error {
	svc, err := p.api(ctx)
	if err != nil {
		return err
	}
	if _, err := svc.Instances.Delete(project, name).Context(ctx).Do(); err != nil {
		return sqlAPIError(err)
	}
	return nil
}

// sqlAPIError is the Admin API's own message for a failure.
func sqlAPIError(err error) error {
	var ge *googleapi.Error
	if errors.As(err, &ge) && ge.Message != "" {
		return fmt.Errorf("%s", ge.Message)
	}
	return err
}

// Actions implements console.Actor: Restart, on a created instance.
func (p cloudSQLInstancesProvider) Actions(r console.Resource) []console.Action {
	if r.Name == sqlAdminPostgresInstance || r.Name == sqlAdminMySQLInstance {
		return nil
	}
	// The row's More actions, as Google's (https://docs.cloud.google.com/sql/docs/postgres/replication/create-replica,
	// https://docs.cloud.google.com/sql/docs/postgres/clone-instance, read
	// 2026-11-22): Create read replica and Create clone open them on the
	// instance's page.
	page := "/cloudsql-instances/" + url.PathEscape(r.Name)
	return []console.Action{
		{ID: "row-create-replica", Label: "Create read replica", Href: page + "?tab=replicas&action=create-replica"},
		{ID: "row-clone", Label: "Create clone", Href: page + "?tab=backups&action=clone"},
		{ID: "restart", Label: "Restart", ConfirmTitle: "Restart database instance?", ConfirmStyle: console.DeleteConfirmClick,
			Confirm: "Restarting the instance closes every connection to it."}}
}

// Act implements console.Actor.
func (p cloudSQLInstancesProvider) Act(ctx context.Context, project, name, action string) error {
	if action != "restart" {
		return fmt.Errorf("unknown action %q", action)
	}
	svc, err := p.api(ctx)
	if err != nil {
		return err
	}
	if _, err := svc.Instances.Restart(project, name).Context(ctx).Do(); err != nil {
		return sqlAPIError(err)
	}
	return nil
}

func upSQLInstance(name string) bool {
	return name == sqlAdminPostgresInstance || name == sqlAdminMySQLInstance
}

// Detail implements console.Driller: an instance's page in Google's layout
// (#1860), googleLayout, over detailAll.
func (p cloudSQLInstancesProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	d, in, svc, err := p.detailAll(ctx, project, path)
	if err != nil || in == nil || in.InstanceType == "ON_PREMISES_INSTANCE" {
		return d, err
	}
	return p.sqlChartsOnOverview(ctx, project, in, p.sqlInsightsLayout(ctx, project, in, googleLayout(ctx, svc, project, in, d))), nil
}

// detailAll is an instance's settings, its tabs, Edit instance on a created
// one, and every action of its page, in d.Actions.
func (p cloudSQLInstancesProvider) detailAll(ctx context.Context, project string, path []string) (console.Detail, *sqladminapi.DatabaseInstance, *sqladminapi.Service, error) {
	d, in, svc, err := p.detailAllOf(ctx, project, path)
	if err == nil && in != nil && in.InstanceType != "ON_PREMISES_INSTANCE" {
		d.Actions = append(instanceOps(in), d.Actions...)
	}
	if err == nil && in != nil && sqlIsReadPool(in) {
		d.Actions = withoutPoolRefused(d.Actions)
	}
	return d, in, svc, err
}

func (p cloudSQLInstancesProvider) detailAllOf(ctx context.Context, project string, path []string) (console.Detail, *sqladminapi.DatabaseInstance, *sqladminapi.Service, error) {
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil, nil, nil
	}
	name := path[0]
	svc, err := p.api(ctx)
	if err != nil {
		return console.Detail{}, nil, nil, err
	}
	in, err := svc.Instances.Get(project, name).Context(ctx).Do()
	if err != nil {
		return console.Detail{}, nil, nil, sqlAPIError(err)
	}
	if in.InstanceType == "ON_PREMISES_INSTANCE" {
		return sourceRepDetail(in), in, svc, nil
	}
	st := in.Settings
	if st == nil {
		st = &sqladminapi.Settings{}
	}
	protect, backups, start := "Off", "Off", ""
	logDays, retained, backupLoc, logStorage := "", "", "", ""
	if st.DeletionProtectionEnabled {
		protect = "On"
	}
	if bc := st.BackupConfiguration; bc != nil {
		if bc.Enabled {
			backups = "On"
		}
		start, backupLoc = bc.StartTime, bc.Location
		logStorage = bc.TransactionalLogStorageState
		if bc.TransactionLogRetentionDays > 0 {
			logDays = strconv.FormatInt(bc.TransactionLogRetentionDays, 10)
		}
		if rs := bc.BackupRetentionSettings; rs != nil && rs.RetainedBackups > 0 {
			retained = strconv.FormatInt(rs.RetainedBackups, 10)
		}
	}
	pitr, earliest, latest := "Off", "", ""
	if pitrOn(st) {
		pitr = "On"
		if r, err := svc.Projects.Instances.GetLatestRecoveryTime(project, name).Context(ctx).Do(); err == nil {
			earliest, latest = r.EarliestRecoveryTime, r.LatestRecoveryTime
		}
	}
	d := console.Detail{Title: name}
	// Database Center integration (#2566, consolecloudsqldbcenter.go).
	dbCenter := p.dbCenterOf(ctx, project, name).on()
	// A setting the instance does not have is left out, not shown blank.
	for _, pr := range []console.Property{
		{Label: "State", Value: sqlStateLabel(in)}, {Label: "Connection name", Value: in.ConnectionName},
		{Label: "Version", Value: in.DatabaseVersion}, {Label: "Tier", Value: st.Tier},
		{Label: "Zonal availability", Value: st.AvailabilityType}, {Label: "Zone", Value: in.GceZone},
		{Label: "Secondary zone", Value: in.SecondaryGceZone},
		{Label: "Labels", Value: formatPairs(st.UserLabels)}, {Label: "Database flags", Value: formatFlags(st.DatabaseFlags)},
		{Label: "Deletion protection", Value: protect}, {Label: "Automated backups", Value: backups},
		{Label: "Backup start time (UTC)", Value: start}, {Label: "Retained automated backups", Value: retained},
		{Label: "Backup location", Value: sqlBackupLocationLabel(backupLoc)},
		{Label: "Point-in-time recovery", Value: pitr}, {Label: "Transaction log retention (days)", Value: logDays},
		{Label: "Transaction log storage", Value: logStorage},
		{Label: "Earliest recovery time", Value: earliest}, {Label: "Latest recovery time", Value: latest},
		{Label: "Instance type", Value: in.InstanceType}, {Label: "Primary instance", Value: in.MasterInstanceName},
		{Label: "Read replicas", Value: strings.Join(in.ReplicaNames, ", ")},
		{Label: "DR replica", Value: drReplicaOf(in)}, {Label: "Disaster recovery role", Value: drRole(in)},
		{Label: "Encryption key (CMEK)", Value: cmekKey(in)}, {Label: "Encryption key version", Value: cmekVersion(in)},
		{Label: "Suspension reason", Value: strings.Join(in.SuspensionReason, ", ")},
		{Label: "Server CA mode", Value: serverCAMode(in)}, {Label: "Server CA pool", Value: serverCAPool(in)},
		{Label: "DNS name", Value: in.DnsName},
		{Label: "Blue-green deployment", Value: blueGreenRole(in)},
		{Label: "Blue-green deployment state", Value: blueGreenState(ctx, svc, project, in)},
		{Label: "Database Center integration", Value: sqlDBCenterLabel(dbCenter)},
	} {
		if pr.Value != "" {
			d.Summary = append(d.Summary, pr)
		}
	}
	runs := console.Listing{Columns: []string{"Type", "Description", "Location", "Encryption key version", "Enqueued", "Finished"},
		NameColumn: "Backup ID", Noun: "backups",
		Note: "Each backup is the server's databases dumped with pg_dump or mysqldump. An automated backup is taken at its start time only while CloudBurrow runs."}
	var ids []string
	if list, err := svc.BackupRuns.List(project, name).Context(ctx).Do(); err != nil {
		runs.Unavailable = sqlAPIError(err).Error()
	} else {
		for _, r := range list.Items {
			id := strconv.FormatInt(r.Id, 10)
			keyVersion := ""
			if r.DiskEncryptionStatus != nil {
				keyVersion = r.DiskEncryptionStatus.KmsKeyVersionName
			}
			runs.Items = append(runs.Items, console.Resource{Name: id, Status: r.Status, Fields: map[string]string{
				"Type": r.Type, "Description": r.Description, "Location": sqlBackupLocationLabel(r.Location),
				"Encryption key version": keyVersion, "Enqueued": r.EnqueuedTime, "Finished": r.EndTime}})
			if r.Status == "SUCCESSFUL" {
				ids = append(ids, id)
			}
		}
		runs.Total = len(runs.Items)
	}
	certs := console.Listing{Columns: []string{"SHA-1 fingerprint", "Expires"}, NameColumn: "Common name", Noun: "client certificates",
		Note: "Client certificates signed by the instance's server CA (sslCerts). The private key is shown once, when the certificate is created."}
	var fps []string
	if list, err := svc.SslCerts.List(project, name).Context(ctx).Do(); err != nil {
		certs.Unavailable = sqlAPIError(err).Error()
	} else {
		for _, c := range list.Items {
			certs.Items = append(certs.Items, console.Resource{Name: c.CommonName, Fields: map[string]string{
				"SHA-1 fingerprint": c.Sha1Fingerprint, "Expires": c.ExpirationTime}})
			fps = append(fps, c.Sha1Fingerprint)
		}
		certs.Total = len(certs.Items)
	}
	if cas, err := svc.Instances.ListServerCas(project, name).Context(ctx).Do(); err == nil {
		var fps []string
		for _, c := range cas.Certs {
			if c.Sha1Fingerprint == cas.ActiveVersion {
				fps = append(fps, c.Sha1Fingerprint+" (active)")
			} else {
				fps = append(fps, c.Sha1Fingerprint)
			}
		}
		d.Summary = append(d.Summary, console.Property{Label: "Server CAs", Value: strings.Join(fps, ", ")})
	}
	otherServerCerts := serverCertSummary(ctx, svc, project, in, &d)
	d.Sections = []console.Section{{ID: "backups", Label: "Backups", Kind: console.KindListing, Listing: runs},
		{ID: "project-backups", Label: "Project backups", Kind: console.KindListing, Listing: projectBackupsListing(ctx, svc, project, name)},
		{ID: "client-certificates", Label: "Client certificates", Kind: console.KindListing, Listing: certs}}
	if nodes, ok := readPoolNodesSection(in); ok {
		d.Sections = append(d.Sections, nodes)
	}
	var dbUserActs []console.Action
	if in.State == "RUNNABLE" {
		secs, dbNames, userRefs := instanceDatabasesAndUsers(ctx, svc, project, in)
		d.Sections = append(secs, d.Sections...)
		dbUserActs = databaseUserActions(in, dbNames, userRefs)
	}
	backupActs, transferActs := p.backupActions(ids, sqlOtherInstances(ctx, svc, project, in)), transferActions()
	replicaActs := append(replicaActions(in), readPoolActions(in)...)
	if sqladmin.IsSQLServer(in.DatabaseVersion) {
		backupActs, transferActs = sqlServerBackupActions(backupActs), sqlServerTransferActions()
		replicaActs = sqlServerReplicaActions(in, replicaActs)
	}
	d.Actions = append(append(append(backupActs, replicaActs...), transferActs...), certActions(fps, casSigned(in))...)
	d.Actions = append(d.Actions, serverCertActions(in, otherServerCerts)...)
	d.Actions = append(d.Actions, upgradeActions(in)...)
	if !upSQLInstance(name) {
		d.Actions = append(d.Actions, backupSettingsAction(backups == "On", start, retained, backupLoc))
		if in.InstanceType != "ON_PREMISES_INSTANCE" {
			d.Actions = append(d.Actions, p.networkingAction(project, in))
		}
	}
	d.Actions = append(d.Actions, failoverActions(in)...)
	d.Actions = append(d.Actions, drActions(in)...)
	d.Actions = append(d.Actions, reencryptActions(in)...)
	d.Actions = append(d.Actions, blueGreenActions(in)...)
	d.Actions = append(d.Actions, externalSyncActions(in, externalReplica(ctx, svc, project, in))...)
	d.Actions = append(d.Actions, demoteActions(in)...)
	d.Actions = append(d.Actions, enableQueryInsights(in)...)
	d.Actions = append(d.Actions, dataAPIActions(ctx, svc, project, in)...)
	d.Actions = append(d.Actions, storageActions(in)...)
	d.Actions = append(d.Actions, maintenanceActions(in)...)
	d.Summary = append(d.Summary, maintenanceSummary(in)...)
	if pitr == "On" && strings.HasPrefix(in.DatabaseVersion, "MYSQL_") {
		d.Actions = append(d.Actions, console.Action{ID: "binlog-clone", Label: "Clone to binary log position", Fields: []console.Field{
			{Name: "destination", Label: "New instance ID", Type: "text", Required: true, Pattern: "^[a-z][a-z0-9\\-]{0,53}[a-z0-9]$",
				Help: "A new instance with this instance's databases as they were at the binary log position below."},
			{Name: "binLogFileName", Label: "Binary log file", Type: "text", Required: true, Help: "As SHOW BINARY LOG STATUS names it, such as binlog.000002."},
			{Name: "binLogPosition", Label: "Position", Type: "number", Required: true, Help: "Every transaction that starts before it is cloned."}}})
	}
	if pitr == "On" {
		d.Actions = append(d.Actions, console.Action{ID: "pitr-restore", Label: "Point-in-time restore", Fields: []console.Field{
			{Name: "destination", Label: "New instance ID", Type: "text", Required: true, Pattern: "^[a-z][a-z0-9\\-]{0,53}[a-z0-9]$",
				Help: "A new instance with this instance's settings and its databases as they were at the time below."},
			{Name: "pointInTime", Label: "Point in time (UTC, RFC 3339)", Type: "text", Required: true, Default: latest,
				Help: "Between the earliest recovery time, " + earliest + ", and now, to the microsecond."}}})
	}
	if logStorage == "DISK" && in.MasterInstanceName == "" {
		// gcloud sql instances patch --switch-transaction-logs-to-cloud-storage
		// (#2422, #2478): the point-in-time recovery log moves into the
		// backup store, which a recovery then replays.
		d.Actions = append(d.Actions, console.Action{ID: "switch-log-storage", Label: "Switch transaction logs to Cloud Storage",
			ConfirmTitle: "Switch transaction log storage to Cloud Storage?",
			Confirm: "Transaction logs used for point-in-time recovery start accruing in Cloud Storage at once, with no downtime; " +
				"the switch completes after the transaction log retention period. It can't be undone."})
	}
	if !upSQLInstance(name) && in.MasterInstanceName == "" && !sqladmin.IsSQLServer(in.DatabaseVersion) && sqlEditionOf(in) == "ENTERPRISE" {
		// Edit's "Choose a Cloud SQL edition" Upgrade (#2550,
		// upgrade-cloud-sql-instance-to-enterprise-plus-in-place): the
		// panel's machine and data cache, the instance ID typed back, then
		// Upgrade edition. A log on disk moves to Cloud Storage with it.
		d.Actions = append(d.Actions, console.Action{ID: "upgrade-edition", Label: "Upgrade edition",
			Title: "Upgrade to Cloud SQL Enterprise Plus edition", ConfirmTitle: "Upgrade to Cloud SQL Enterprise Plus edition?",
			Destructive: true,
			Confirm: "The instance moves to the Enterprise Plus edition. If it stores its point-in-time recovery transaction logs on disk, " +
				"the upgrade switches them to Cloud Storage, which takes about the transaction log retention period to complete.",
			Fields: []console.Field{
				{Name: "tier", Label: "Machine type", Type: "select", Required: true, Default: "db-perf-optimized-N-2",
					Options: []string{"db-perf-optimized-N-2", "db-perf-optimized-N-4", "db-perf-optimized-N-8", "db-perf-optimized-N-16"},
					Help:    "An Enterprise Plus machine type: recorded and reported; the server is not sized by it."},
				{Name: "dataCache", Label: "Enable data cache", Type: "checkbox", Default: "true"}}})
	}
	if !upSQLInstance(name) {
		d.Edit = &console.EditForm{Label: "Edit", Fields: []console.Field{
			{Name: "tier", Label: "Machine type (tier)", Type: "text", Required: true, Default: st.Tier,
				Help: "Recorded and reported; the server is not sized by it."},
			{Name: "labels", Label: "Labels", Type: "text", Default: formatPairs(st.UserLabels),
				Help: "key=value pairs, separated by commas. Empty removes every label."},
			{Name: "flags", Label: "Database flags", Type: "text", Default: formatFlags(st.DatabaseFlags),
				Help: "name=value pairs, separated by commas, passed to the server, which restarts with them."},
			{Name: "deletionProtection", Label: "Deletion protection", Type: "checkbox", Default: strconv.FormatBool(st.DeletionProtectionEnabled)},
			sqlVertexAIField("", st.EnableGoogleMlIntegration),
			sqlDBCenterFormField("", dbCenter),
			// Connector enforcement (#1524), settings.connectorEnforcement.
			{Name: "connectorEnforcement", Label: "Allow only Cloud SQL connectors", Type: "checkbox",
				Default: strconv.FormatBool(st.ConnectorEnforcement == "REQUIRED"),
				Help: "Refuses every direct connection (the host tunnel, the private IP, Private Service Connect); the Cloud SQL connectors, " +
					"the Auth Proxy and gcloud sql connect still connect. An instance with no private IP cannot then have read replicas."},
			serverCAModeField(serverCAMode(in)),
			serverCAPoolFields(in)[0], serverCAPoolFields(in)[1],
			{Name: "availabilityType", Label: "Zonal availability", Type: "select", Required: true,
				Options: []string{"ZONAL", "REGIONAL"}, Default: availabilityOr(st.AvailabilityType),
				Help: availabilityHelp + " Changing it adds or removes the standby."},
			sqlZoneFields("", in.Region, sqlPreferredZone(st, false), sqlPreferredZone(st, true), st.AvailabilityType == "REGIONAL")[0],
			sqlZoneFields("", in.Region, sqlPreferredZone(st, false), sqlPreferredZone(st, true), st.AvailabilityType == "REGIONAL")[1],
			{Name: "backupsEnabled", Label: "Automated backups", Type: "checkbox", Default: strconv.FormatBool(backups == "On")},
			{Name: "backupStartTime", Label: "Backup start time (UTC, HH:MM)", Type: "text", Default: start, Pattern: "^([01][0-9]|2[0-3]):[0-5][0-9]$"},
			{Name: "pitr", Label: "Point-in-time recovery", Type: "checkbox", Default: strconv.FormatBool(pitr == "On"),
				Help: "PostgreSQL's server restarts to archive its WAL; recovery reaches back to the first base taken after it is on."},
			{Name: "retainedBackups", Label: "Retained automated backups", Type: "number", Default: retained,
				Help: "1 to 365; older automated backups are deleted."},
			sqlBackupLocationField(backupLoc),
			{Name: "logRetentionDays", Label: "Transaction log retention (days)", Type: "number", Default: logDays,
				Help: "1 to 7 (35 on Enterprise Plus); older log and bases are dropped, and the earliest recovery time moves with them."},
		}, Note: "The database version and the instance ID cannot be changed."}
		if in.MasterInstanceName == "" {
			// A replica's policy is its primary's (built-in-authentication).
			d.Edit.Fields = append(d.Edit.Fields, passwordPolicyFields("", st.PasswordValidationPolicy, in.DatabaseVersion)...)
		}
	}
	d.Actions = append(d.Actions, dbUserActs...)
	return d, in, svc, nil
}

func formatPairs(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return strings.Join(out, ",")
}

func formatFlags(fs []*sqladminapi.DatabaseFlags) string {
	var out []string
	for _, f := range fs {
		out = append(out, f.Name+"="+f.Value)
	}
	return strings.Join(out, ",")
}

func parsePairs(s string) ([][2]string, error) {
	var out [][2]string
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("%q is not name=value", part)
		}
		out = append(out, [2]string{strings.TrimSpace(k), strings.TrimSpace(v)})
	}
	return out, nil
}

// Edit implements console.Editor: one instances.patch with every setting
// the form holds.
func (p cloudSQLInstancesProvider) Edit(ctx context.Context, project string, path []string, v map[string]string) error {
	if len(path) != 1 {
		return fmt.Errorf("%s", console.DeeperThan(1, path).Unavailable)
	}
	labels, err := parsePairs(v["labels"])
	if err != nil {
		return fmt.Errorf("labels: %w", err)
	}
	flags, err := parsePairs(v["flags"])
	if err != nil {
		return fmt.Errorf("database flags: %w", err)
	}
	st := &sqladminapi.Settings{Tier: strings.TrimSpace(v["tier"]), UserLabels: map[string]string{},
		DatabaseFlags:             []*sqladminapi.DatabaseFlags{},
		DeletionProtectionEnabled: v["deletionProtection"] == "true",
		AvailabilityType:          v["availabilityType"],
		ConnectorEnforcement:      connectorEnforcementOf(v["connectorEnforcement"]),
		BackupConfiguration: &sqladminapi.BackupConfiguration{Enabled: v["backupsEnabled"] == "true",
			StartTime: strings.TrimSpace(v["backupStartTime"]), Location: strings.TrimSpace(v["backupLocation"]),
			ForceSendFields: []string{"Enabled"}},
		EnableGoogleMlIntegration: v["enableGoogleMlIntegration"] == "true",
		ForceSendFields:           []string{"DeletionProtectionEnabled", "UserLabels", "DatabaseFlags", "EnableGoogleMlIntegration"}}
	for _, l := range labels {
		st.UserLabels[l[0]] = l[1]
	}
	for _, f := range flags {
		st.DatabaseFlags = append(st.DatabaseFlags, &sqladminapi.DatabaseFlags{Name: f[0], Value: f[1]})
	}
	svc, err := p.api(ctx)
	if err != nil {
		return err
	}
	in, err := svc.Instances.Get(project, path[0]).Context(ctx).Do()
	if err != nil {
		return sqlAPIError(err)
	}
	pitrConfig(st.BackupConfiguration, in.DatabaseVersion, v["pitr"] == "true")
	sqlZonesConfig(st, v)
	withServerCAMode(st, in, v)
	if _, ok := v["enablePasswordPolicy"]; ok && in.MasterInstanceName == "" {
		had := in.Settings != nil && in.Settings.PasswordValidationPolicy != nil
		if strings.HasPrefix(in.DatabaseVersion, "MYSQL_") {
			v["engine"] = sqlEngineMySQL
		}
		if st.PasswordValidationPolicy, err = passwordPolicyOf(v, had); err != nil {
			return fmt.Errorf("password policy: %w", err)
		}
	}
	if err := retentionConfig(st.BackupConfiguration, v["retainedBackups"], v["logRetentionDays"]); err != nil {
		return err
	}
	patch := &sqladminapi.DatabaseInstance{Settings: st}
	sqlDBCenterEdit(patch, p.dbCenterOf(ctx, project, path[0]), v)
	if _, err := svc.Instances.Patch(project, path[0], patch).Context(ctx).Do(); err != nil {
		return sqlAPIError(err)
	}
	return nil
}

// sourceRepDetail is a source representation instance's page (#1501):
// what it records of the external server, and Create read replica.
func sourceRepDetail(in *sqladminapi.DatabaseInstance) console.Detail {
	d := console.Detail{Title: in.Name}
	op := in.OnPremisesConfiguration
	if op == nil {
		op = &sqladminapi.OnPremisesConfiguration{}
	}
	for _, pr := range []console.Property{
		{Label: "State", Value: in.State}, {Label: "Instance type", Value: in.InstanceType},
		{Label: "Version", Value: in.DatabaseVersion}, {Label: "Region", Value: in.Region},
		{Label: "External server", Value: op.HostPort}, {Label: "Replication user", Value: op.Username},
		{Label: "Read replicas", Value: strings.Join(in.ReplicaNames, ", ")},
		{Label: "Encryption key (CMEK)", Value: cmekKey(in)}, {Label: "Encryption key version", Value: cmekVersion(in)},
		{Label: "Suspension reason", Value: strings.Join(in.SuspensionReason, ", ")},
	} {
		if pr.Value != "" {
			d.Summary = append(d.Summary, pr)
		}
	}
	d.Actions = replicaActions(in)
	return d
}

// externalSyncActions are Verify external sync settings and Start external
// sync on a replica of a source representation instance (#1501), before
// its sync has started.
func externalSyncActions(in *sqladminapi.DatabaseInstance, external bool) []console.Action {
	if !external {
		return nil
	}
	mode := console.Field{Name: "syncMode", Label: "Sync mode", Type: "select", Options: []string{"ONLINE", "OFFLINE"},
		Help: "ONLINE copies the external server's databases and goes on replicating; OFFLINE only copies them (#1524)."}
	fields := []console.Field{mode}
	if strings.HasPrefix(in.DatabaseVersion, "MYSQL_") {
		// A MySQL replica's migration type (#1570).
		fields = append(fields, console.Field{Name: "migrationType", Label: "Migration type", Type: "select",
			Options: []string{"LOGICAL", "PHYSICAL"},
			Help:    "LOGICAL dumps the external server's databases; PHYSICAL restores a Percona XtraBackup backup of it, from the dumpFilePath folder or taken by the sync."})
	}
	return []console.Action{{ID: "verify-external-sync", Label: "Verify external sync settings", Fields: append(fields, console.Field{
		Name: "verifyConnectionOnly", Label: "Check the connection only", Type: "checkbox",
		Help: "Only whether the replica's replication user can connect to the external server."})},
		{ID: "start-external-sync", Label: "Start external sync", Fields: append(append([]console.Field{}, fields...), console.Field{Name: "skipVerification",
			Label: "Skip verification", Type: "checkbox"}),
			Confirm: "The external server's databases are copied into this replica, which then replicates from it unless the sync is OFFLINE."}}
}

// demoteActions is Demote on a standalone MySQL instance (#1524): through
// instances.demoteMaster, which keeps its data and replicates from the
// external server, or instances.demote, after which Start external sync
// copies the server's databases.
func demoteActions(in *sqladminapi.DatabaseInstance) []console.Action {
	if in.MasterInstanceName != "" || (in.InstanceType != "" && in.InstanceType != "CLOUD_SQL_INSTANCE") || len(in.ReplicaNames) > 0 {
		return nil
	}
	if !strings.HasPrefix(in.DatabaseVersion, "MYSQL_") {
		// A PostgreSQL instance is demoted only by demote (#1614).
		return []console.Action{{ID: "demote", Label: "Demote", Destructive: true, Fields: []console.Field{
			{Name: "source", Label: "Source representation instance", Type: "text", Required: true, Pattern: "^[a-z][a-z0-9\\-]{0,93}[a-z0-9]$",
				Help: "An ON_PREMISES_INSTANCE recording the external PostgreSQL server this instance becomes a replica of."},
			{Name: "method", Label: "Method", Type: "select", Options: []string{"demote"}, Default: "demote",
				Help: "demote leaves the instance waiting for Start external sync, which copies the server's databases into it, " +
					"dropping first this instance's databases of the same names, and goes on replicating."}},
			Confirm: "This instance becomes a read replica of the external server; Start external sync replaces its databases named as the migrated ones."}}
	}
	return []console.Action{{ID: "demote", Label: "Demote", Destructive: true, Fields: []console.Field{
		{Name: "source", Label: "Source representation instance", Type: "text", Required: true, Pattern: "^[a-z][a-z0-9\\-]{0,93}[a-z0-9]$",
			Help: "An ON_PREMISES_INSTANCE recording the external server this instance becomes a replica of."},
		{Name: "method", Label: "Method", Type: "select", Options: []string{"demoteMaster", "demote"},
			Help: "demoteMaster keeps this instance's data and replicates from the server by GTID; demote leaves it waiting for Start external sync, which copies the server's databases."},
		{Name: "username", Label: "Replication user", Type: "text", Help: "demoteMaster: the user on the external server; empty takes the source representation instance's."},
		{Name: "password", Label: "Replication password", Type: "password"},
		{Name: "skipGtidCheck", Label: "Skip the GTID consistency check", Type: "checkbox",
			Help: "demoteMaster: demote even if this instance has transactions the external server has not."},
		{Name: "skipReplicationSetup", Label: "Skip replication setup", Type: "checkbox",
			Help: "demoteMaster: install Cloud SQL's mysql.* stored procedures instead of setting up the replication; set it up with " +
				"CALL mysql.setupExternalSourceAutoPosition(...) and CALL mysql.startReplication() (Run SQL, or any client). promoteReplica removes them."}},
		Confirm: "This instance becomes a read replica of the external server and takes no more writes."}}
}

// externalReplica reports whether in is a replica of a source
// representation instance: a MySQL one says so in its
// mysqlReplicaConfiguration, a PostgreSQL one (#1524) by its primary.
func externalReplica(ctx context.Context, svc *sqladminapi.Service, project string, in *sqladminapi.DatabaseInstance) bool {
	if in.ReplicaConfiguration != nil && in.ReplicaConfiguration.MysqlReplicaConfiguration != nil {
		return true
	}
	if in.MasterInstanceName == "" || strings.HasPrefix(in.DatabaseVersion, "MYSQL_") {
		return false
	}
	_, master, _ := strings.Cut(in.MasterInstanceName, ":")
	if master == "" {
		master = in.MasterInstanceName
	}
	m, err := svc.Instances.Get(project, master).Context(ctx).Do()
	return err == nil && m.InstanceType == "ON_PREMISES_INSTANCE"
}

// migrationType is a sync action's migrationType: PHYSICAL, or "" for
// LOGICAL, the default.
func migrationType(v map[string]string) string {
	if v["migrationType"] == "PHYSICAL" {
		return "PHYSICAL"
	}
	return ""
}

// syncMode is a sync action's syncMode, ONLINE by default.
func syncMode(v map[string]string) string {
	if v["syncMode"] == "OFFLINE" {
		return "OFFLINE"
	}
	return "ONLINE"
}

// selectedObjects are a comma-separated list's databases.
func selectedObjects(v string) []*sqladminapi.SelectedObjects {
	var out []*sqladminapi.SelectedObjects
	for _, d := range strings.Split(v, ",") {
		if d = strings.TrimSpace(d); d != "" {
			out = append(out, &sqladminapi.SelectedObjects{Database: d})
		}
	}
	return out
}

// replicaActions are Create read replica on a primary, and Promote, Stop
// replication and Start replication on a read replica (#1330).
func replicaActions(in *sqladminapi.DatabaseInstance) []console.Action {
	if sqlIsReadPool(in) {
		// A read pool has no replicas and is not promoted, nor its
		// replication stopped (about-read-pools, #1524).
		return nil
	}
	create := console.Action{ID: "create-replica", Label: "Create read replica", Fields: []console.Field{{Name: "replica",
		Label: "Replica instance ID", Type: "text", Required: true, Pattern: "^[a-z][a-z0-9\\-]{0,53}[a-z0-9]$",
		Help: "A new instance replicating from this one by the engine's own replication; it takes no writes. " +
			"A replica of a replica is a cascading replica (#1381)."},
		{Name: "region", Label: "Region", Type: "text", Default: in.Region, Pattern: "^[a-z]+(-[a-z]+)+[0-9]+$",
			Help: "Another region makes a cross-region replica; the server runs in this cluster either way."},
		// A REGIONAL read replica (#1524), "done the same way as for a
		// primary instance" (manage-replicas, re-read 2026-12-01).
		{Name: "availabilityType", Label: "Zonal availability", Type: "radio", Default: "ZONAL",
			Options: []string{"ZONAL", "REGIONAL"}, OptionLabels: map[string]string{"ZONAL": "Single zone", "REGIONAL": "Multiple zones (Highly available)"},
			Help: availabilityHelp}}}
	if in.MasterInstanceName == "" {
		return []console.Action{create}
	}
	acts := []console.Action{create}
	if in.DatabaseVersion == "MYSQL_5_6" {
		// Cloud SQL logs a read replica's binary log on MySQL 5.7 and
		// later only, so a 5.6 replica has no cascading replicas (#1524).
		acts = nil
	}
	acts = append(acts, console.Action{ID: "promote-replica", Label: "Promote", Destructive: true,
		Confirm: "Promoting stops replication from the primary for good: the replica becomes a standalone primary that takes writes."})
	if st := in.Settings; st != nil && !st.DatabaseReplicationEnabled {
		return append(acts, console.Action{ID: "start-replica", Label: "Start replication"})
	}
	return append(acts, console.Action{ID: "stop-replica", Label: "Stop replication",
		Confirm: "The replica stops applying the primary's changes until replication is started again."})
}

// upgradeActions is Upgrade, a major version upgrade through
// instances.patch with a newer databaseVersion (#1381), offered with the
// instance's upgradableDatabaseVersions.
func upgradeActions(in *sqladminapi.DatabaseInstance) []console.Action {
	var opts []string
	for _, v := range in.UpgradableDatabaseVersions {
		opts = append(opts, v.MajorVersion)
	}
	if len(opts) == 0 {
		return nil
	}
	return []console.Action{{ID: "upgrade", Label: "Upgrade", Destructive: true,
		Confirm: "The server is replaced by one of the new major version and its data loaded into it; connections are closed meanwhile.",
		Fields: []console.Field{{Name: "databaseVersion", Label: "Database version", Type: "select", Required: true,
			Options: opts, Default: opts[len(opts)-1]},
			{Name: "includeReplicas", Label: "Include replicas", Type: "checkbox", Default: "false",
				Help: "Upgrade the read replicas too, after the primary (includeReplicasForMajorVersionUpgrade); an instance with replicas needs it."}}}}
}

// failoverActions is Failover on a REGIONAL instance (#1408): its standby
// becomes the primary behind the same connection name.
func failoverActions(in *sqladminapi.DatabaseInstance) []console.Action {
	if in.Settings == nil || in.Settings.AvailabilityType != "REGIONAL" {
		return nil
	}
	// Google's "Manually trigger a failover", the instance ID typed, ending
	// in Trigger Failover (https://docs.cloud.google.com/sql/docs/postgres/configure-ha,
	// read 2026-11-22).
	return []console.Action{{ID: "failover", Label: "Failover", Destructive: true, ConfirmTitle: "Manually trigger a failover",
		Submit: "Trigger Failover", Confirm: "The standby becomes the primary, under the same connection name; connections are closed, " +
			"and the old primary is rebuilt as the new standby."}}
}

// drReplicaOf is a primary's designated DR replica (#1614).
func drReplicaOf(in *sqladminapi.DatabaseInstance) string {
	if rc := in.ReplicationCluster; rc != nil {
		return rc.FailoverDrReplicaName
	}
	return ""
}

// drRole says a DR replica is one.
func drRole(in *sqladminapi.DatabaseInstance) string {
	if rc := in.ReplicationCluster; rc != nil && rc.DrReplica {
		return "DR replica of " + in.MasterInstanceName
	}
	return ""
}

// drActions are, on a MySQL (#1614) or PostgreSQL (#1524) primary with
// read replicas, Designate DR replica (and Remove DR replica once one is),
// and, on its DR replica, Switchover: the replica becomes the primary, and
// the primary its replica, with no data lost.
func drActions(in *sqladminapi.DatabaseInstance) []console.Action {
	if rc := in.ReplicationCluster; rc != nil && rc.DrReplica {
		_, primary, _ := strings.Cut(in.MasterInstanceName, ":")
		confirm := "This DR replica becomes the primary and " + primary + " its read replica: the primary stops taking writes " +
			"until this replica has applied every transaction it has."
		if strings.HasPrefix(in.DatabaseVersion, "POSTGRES_") {
			confirm = "This DR replica becomes the primary and " + primary + " its read replica: the primary stops taking writes, " +
				"its sessions are ended, this replica replays all of its WAL and is promoted, and " + primary +
				" is rebuilt from a base backup of this one; " + primary + "'s other read replicas stay its replicas, rebuilt from it."
		}
		return []console.Action{{ID: "switchover", Label: "Switchover", Destructive: true,
			Confirm: confirm,
			Fields: []console.Field{{Name: "primary", Label: "Primary instance ID", Type: "text", Required: true,
				Help: "Type the primary's instance ID, " + primary + ", to confirm."},
				{Name: "dbTimeout", Label: "Timeout (seconds)", Type: "text", Default: "600", Pattern: "^[0-9]+$",
					Help: "How long the replica may take to apply the primary's transactions (dbTimeout), at most 24 hours."}}}}
	}
	if in.MasterInstanceName != "" || len(in.ReplicaNames) == 0 {
		return nil
	}
	acts := []console.Action{{ID: "designate-dr-replica", Label: "Designate DR replica", Fields: []console.Field{{Name: "replica",
		Label: "Read replica", Type: "select", Required: true, Options: in.ReplicaNames,
		Help: "An Enterprise Plus replica in another region; Switchover on its page makes it the primary."}}}}
	if drReplicaOf(in) != "" {
		acts = append(acts, console.Action{ID: "clear-dr-replica", Label: "Remove DR replica",
			Confirm: "The replica stays a read replica; without a DR replica there is no switchover."})
	}
	return acts
}

// blueGreenName is the blue-green deployment in is part of, "" for none.
func blueGreenName(project string, in *sqladminapi.DatabaseInstance) string {
	if in.DeploymentInfo == nil || in.DeploymentInfo.DeploymentId == "" {
		return ""
	}
	return "projects/" + project + "/locations/" + in.Region + "/blueGreenDeployments/" + in.DeploymentInfo.DeploymentId
}

// blueGreenRole says which side of a blue-green deployment (#1614) the
// instance is.
func blueGreenRole(in *sqladminapi.DatabaseInstance) string {
	di := in.DeploymentInfo
	if di == nil {
		return ""
	}
	switch {
	case di.Source != nil && di.Source.TargetId != nil:
		return di.DeploymentId + ": blue (source), green " + di.Source.TargetId.Name + " (" + di.State + ")"
	case di.Target != nil && di.Target.SourceId != nil:
		return di.DeploymentId + ": green (target), blue " + di.Target.SourceId.Name + " (" + di.State + ")"
	}
	return di.DeploymentId + " (" + di.State + ")"
}

// blueGreenState is the deployment's state, with why it is not ready.
func blueGreenState(ctx context.Context, svc *sqladminapi.Service, project string, in *sqladminapi.DatabaseInstance) string {
	n := blueGreenName(project, in)
	if n == "" {
		return ""
	}
	d, err := svc.BlueGreenDeployments.Get(n).Context(ctx).Do()
	if err != nil {
		return ""
	}
	if d.ErrorDetail != "" {
		return d.State + ": " + d.ErrorDetail
	}
	return d.State
}

// blueGreenActions are, on a MySQL primary, Create blue-green deployment
// (#1614), and on either instance of one, Switch over (before the
// switchover) and Delete blue-green deployment.
func blueGreenActions(in *sqladminapi.DatabaseInstance) []console.Action {
	di := in.DeploymentInfo
	if di == nil {
		// Cloud SQL makes no blue-green deployment of a MySQL 5.6 instance
		// ("version 5.7, 8.0, or 8.4", #1524).
		if !strings.HasPrefix(in.DatabaseVersion, "MYSQL_") || in.MasterInstanceName != "" || in.DatabaseVersion == "MYSQL_5_6" {
			return nil
		}
		versions := []string{in.DatabaseVersion}
		if strings.HasPrefix(in.DatabaseVersion, "MYSQL_8_0") {
			versions = append(versions, "MYSQL_8_4")
		}
		green := "The green instance, " + in.Name + "-green-XXXXXXXX, replicates from this one."
		if in.Settings != nil && in.Settings.AvailabilityType == "REGIONAL" {
			green = "The green instance, " + in.Name + "-green-XXXXXXXX, replicates from this one, and is high-availability (REGIONAL) " +
				"as this one is: its standby replicates from it."
		}
		return []console.Action{{ID: "blue-green-create", Label: "Create blue-green deployment",
			Fields: []console.Field{
				{Name: "deploymentId", Label: "Deployment ID", Type: "text", Required: true, Pattern: "^[a-z]([a-z0-9\\-]{0,61}[a-z0-9])?$",
					Help: "Lowercase letters, digits and hyphens. " + green},
				{Name: "databaseVersion", Label: "Green database version", Type: "select", Options: versions, Default: versions[len(versions)-1],
					Help: "MySQL 8.0 can be upgraded to 8.4 on the green instance; the instance needs automated backups and binary logging."},
				{Name: "description", Label: "Description", Type: "text", Help: "Up to 255 characters."}}}}
	}
	var acts []console.Action
	if di.State != "POST_SWITCHOVER" {
		acts = append(acts, console.Action{ID: "blue-green-switchover", Label: "Switch over blue-green", Destructive: true,
			Confirm: "The blue instance stops taking writes until the green one has applied every transaction; the green server then " +
				"takes the blue instance's name and connection name, and the old blue server the green name."})
	}
	del := console.Action{ID: "blue-green-delete", Label: "Delete blue-green deployment", Destructive: true,
		Confirm: "Before a switchover this deletes the green instance; after one, the deployment's record."}
	if di.State == "POST_SWITCHOVER" {
		del.Fields = []console.Field{{Name: "deleteOldSource", Label: "Delete the old blue instance", Type: "checkbox", Default: "false",
			Help: "deleteOldSource: the old blue server, now under the green name, is deleted too."}}
	}
	return append(acts, del)
}

// blueGreenAct runs a blue-green deployment action on instance name.
func blueGreenAct(ctx context.Context, svc *sqladminapi.Service, project, name, action string, v map[string]string) error {
	in, err := svc.Instances.Get(project, name).Context(ctx).Do()
	if err != nil {
		return err
	}
	switch action {
	case "blue-green-create":
		d := &sqladminapi.BlueGreenDeployment{SourceInstance: "projects/" + project + "/instances/" + name,
			Description: strings.TrimSpace(v["description"])}
		if ver := v["databaseVersion"]; ver != "" && ver != in.DatabaseVersion {
			d.RequestedConfig = &sqladminapi.RequestedConfig{DatabaseVersion: ver}
		}
		_, err = svc.BlueGreenDeployments.Create("projects/"+project+"/locations/"+in.Region, d).
			BlueGreenDeploymentId(strings.TrimSpace(v["deploymentId"])).Context(ctx).Do()
		return err
	}
	n := blueGreenName(project, in)
	if n == "" {
		return fmt.Errorf("%s is not part of a blue-green deployment", name)
	}
	if action == "blue-green-switchover" {
		_, err = svc.BlueGreenDeployments.Switchover(n, &sqladminapi.SwitchoverBlueGreenDeploymentRequest{}).Context(ctx).Do()
		return err
	}
	_, err = svc.BlueGreenDeployments.Delete(n).DeleteOldSource(v["deleteOldSource"] == "true").Context(ctx).Do()
	return err
}

// reencryptActions is Re-encrypt on a CMEK instance (#1614): its data key
// is wrapped again by its key's primary version (instances.reencrypt).
func reencryptActions(in *sqladminapi.DatabaseInstance) []console.Action {
	if cmekKey(in) == "" {
		return nil
	}
	return []console.Action{{ID: "reencrypt", Label: "Re-encrypt",
		Confirm: "The instance is re-encrypted with the primary version of " + cmekKey(in) +
			"; afterwards the version that encrypted it before can be disabled."}}
}

func availabilityOr(a string) string {
	if a == "" {
		return "ZONAL"
	}
	return a
}

// transferActions are Export and Import (#1380), to and from the
// instance's Cloud Storage, through instances.export and instances.import.
func transferActions() []console.Action {
	uri := console.Field{Name: "uri", Label: "Cloud Storage file", Type: "text", Required: true, Pattern: "^gs://[^\\/]+/.+$",
		Help: "gs://bucket/file in this instance's Cloud Storage; a name ending in .gz is gzip (SQL only)."}
	fileType := console.Field{Name: "fileType", Label: "Format", Type: "select", Required: true, Options: []string{"SQL", "CSV"}, Default: "SQL"}
	db := console.Field{Name: "database", Label: "Database", Type: "text",
		Help: "Required on PostgreSQL, and for CSV; a MySQL SQL export without one exports every database."}
	parallel := console.Field{Name: "parallel", Label: "Parallel (SQL)", Type: "checkbox", Default: "false",
		Help: "A folder of files, pg_dump's directory format or MySQL Shell's dump, written or read with several threads; the file above is the folder."}
	threads := console.Field{Name: "threads", Label: "Threads (parallel)", Type: "number", Help: "Empty is 4."}
	return []console.Action{
		{ID: "export", Label: "Export", Fields: []console.Field{uri, fileType, db,
			{Name: "selectQuery", Label: "SQL query (CSV)", Type: "text", Help: "The SELECT whose rows a CSV export writes."},
			parallel, threads,
			{Name: "masterData", Label: "Binary log coordinates (MySQL SQL)", Type: "select", Options: []string{"0", "1", "2"}, Default: "0",
				Help: "masterData: 1 writes a CHANGE REPLICATION SOURCE TO statement, 2 the same as a comment."}}},
		{ID: "import", Label: "Import", Confirm: "The file's statements or rows are run in, or loaded into, the database.",
			Fields: []console.Field{uri, fileType, db,
				{Name: "table", Label: "Table (CSV)", Type: "text", Help: "The table a CSV import loads its rows into."},
				parallel, threads,
				{Name: "clean", Label: "Clean (PostgreSQL parallel)", Type: "checkbox", Default: "false", Help: "pg_restore --clean: drop each object before it is restored."},
				{Name: "ifExists", Label: "If exists (PostgreSQL parallel)", Type: "checkbox", Default: "false", Help: "pg_restore --if-exists, with Clean."}}},
	}
}

// consoleThreads is a parallel transfer's Threads field: empty is the
// server's default.
func consoleThreads(v string) (int64, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("threads %q is not a positive number", v)
	}
	return n, nil
}

// certActions are Create client certificate, Delete client certificate and
// Reset SSL configuration (#1380), through sslCerts.insert, sslCerts.delete
// and instances.resetSslConfig.
func certActions(fps []string, cas bool) []console.Action {
	acts := []console.Action{{ID: "create-client-cert", Label: "Create client certificate", Fields: []console.Field{{Name: "commonName",
		Label: "Common name", Type: "text", Required: true, Help: "A name no other client certificate of the instance has."}}}}
	if len(fps) > 0 {
		acts = append(acts, console.Action{ID: "delete-client-cert", Label: "Delete client certificate", Destructive: true,
			Confirm: "The certificate is deleted.", Fields: []console.Field{{Name: "fingerprint", Label: "SHA-1 fingerprint",
				Type: "select", Required: true, Options: fps, Default: fps[0]}}})
	}
	acts = append(acts, console.Action{ID: "reset-ssl", Label: "Reset SSL configuration", Destructive: true,
		Confirm: "Every client certificate of the instance is deleted, and the server's certificate is issued anew."})
	if cas {
		// A CAS instance's server CA is its region's (serverCertActions).
		return acts
	}
	return append(acts,
		console.Action{ID: "add-server-ca", Label: "Add server CA",
			Confirm: "A new upcoming server CA is made; one added before and never rotated in is replaced."},
		console.Action{ID: "rotate-server-ca", Label: "Rotate server CA",
			Confirm: "The upcoming server CA becomes the one the server's certificate is signed by; connectors fetch it on their next dial."})
}

// sqlOtherInstances are the project's other instances of in's engine that
// a backup of in can overwrite: primaries with a server, not the ones `up`
// runs.
func sqlOtherInstances(ctx context.Context, svc *sqladminapi.Service, project string, in *sqladminapi.DatabaseInstance) []string {
	list, err := svc.Instances.List(project).Context(ctx).Do()
	if err != nil {
		return nil
	}
	engine, _, _ := strings.Cut(in.DatabaseVersion, "_")
	var out []string
	for _, o := range list.Items {
		if o.Name == in.Name || upSQLInstance(o.Name) || o.InstanceType != "CLOUD_SQL_INSTANCE" || !strings.HasPrefix(o.DatabaseVersion, engine+"_") {
			continue
		}
		out = append(out, o.Name)
	}
	return out
}

func (p cloudSQLInstancesProvider) backupActions(ids, others []string) []console.Action {
	acts := []console.Action{{ID: "create-backup", Label: "Create backup", Submit: "Create",
		Fields: []console.Field{{Name: "description", Label: "Description", Type: "text"}}},
		// Google's Create a clone (https://docs.cloud.google.com/sql/docs/postgres/clone-instance,
		// read 2026-11-22): Instance ID, then Clone current state of
		// instance or Clone from an earlier point in time, ending in Create
		// clone.
		{ID: "clone", Label: "Clone", Title: "Create a clone", Submit: "Create clone", Fields: []console.Field{
			{Name: "destination", Label: "Instance ID", Type: "text", Required: true,
				Pattern: "^[a-z][a-z0-9\\-]{0,53}[a-z0-9]$", Help: "The clone, a new instance with this instance's settings and a copy of its databases."},
			{Name: "cloneFrom", Label: "Choose the state of the instance to clone", Type: "radio", Default: "current",
				Options: []string{"current", "earlier"}, OptionLabels: map[string]string{"current": "Clone current state of instance",
					"earlier": "Clone from an earlier point in time"}},
			{Name: "pointInTime", Label: "Point in time", Type: console.DateTimeFieldType, VisibleWhen: map[string]string{"cloneFrom": "earlier"},
				Help: "A time since point-in-time recovery was enabled, within the transaction logs the instance keeps."}}}}
	if len(ids) > 0 {
		acts = append(acts,
			// Google's Restore an instance from a backup (https://docs.cloud.google.com/sql/docs/postgres/backup-recovery/restoring,
			// read 2026-11-22): Choose restore destination, ending in
			// Restore.
			console.Action{ID: "restore-backup", Label: "Restore", Destructive: true, Title: "Restore an instance from a backup",
				Submit:  "Restore",
				Confirm: "Restoring replaces every database of the destination instance with the backup's; what was written there since is lost.",
				Fields:  restoreFields(ids, others)},
			// Google's Delete backup window asks for the word Delete.
			console.Action{ID: "delete-backup", Label: "Delete backup", Destructive: true, Confirm: "The backup's dump is deleted.",
				ConfirmTitle: "Delete backup", ConfirmStyle: console.DeleteConfirmWordTitle,
				Fields: []console.Field{{Name: "backup", Label: "Backup ID", Type: "select", Required: true, Options: ids, Default: ids[0]}}})
	}
	return acts
}

// restoreFields are Restore's Choose restore destination: Overwrite the
// source instance, Restore to a new instance (its Instance ID) or
// Overwrite an existing instance (Instance to be overwritten).
func restoreFields(ids, others []string) []console.Field {
	choices := []string{"source", "new", "existing"}
	var disabled []string
	if len(others) == 0 {
		disabled = []string{"existing"}
	}
	return []console.Field{{Name: "backup", Label: "Backup ID", Type: "select", Required: true, Options: ids, Default: ids[0]},
		{Name: "restoreTo", Label: "Choose restore destination", Type: "radio", Default: "source", Options: choices,
			OptionLabels: map[string]string{"source": "Overwrite the source instance", "new": "Restore to a new instance",
				"existing": "Overwrite an existing instance"}, DisabledOptions: disabled},
		{Name: "newInstance", Label: "Instance ID", Type: "text", VisibleWhen: map[string]string{"restoreTo": "new"},
			Pattern: "^[a-z][a-z0-9\\-]{0,53}[a-z0-9]$", Help: "A new instance with the source instance's settings, the backup loaded into it."},
		{Name: "targetInstance", Label: "Instance to be overwritten", Type: "select", Options: others,
			VisibleWhen: map[string]string{"restoreTo": "existing"}, Help: "Another instance of the same engine in this project."}}
}

// DetailActions implements console.PathActor.
func (p cloudSQLInstancesProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	d, _, _, err := p.detailAll(ctx, project, path)
	if err != nil {
		return nil
	}
	return d.Actions
}

// ActAt implements console.PathActor: the backup actions, through
// backupRuns.insert, instances.restoreBackup and backupRuns.delete, Clone,
// through instances.clone, Point-in-time restore, through instances.clone
// with cloneContext.pointInTime, the replica actions, through
// instances.insert, promoteReplica, stopReplica and startReplica, Failover,
// through instances.failover with the instance's settingsVersion, and
// Export and Import, through instances.export and instances.import.
func (p cloudSQLInstancesProvider) ActAt(ctx context.Context, project string, path []string, action string, v map[string]string) error {
	_, err := p.ActAtResult(ctx, project, path, action, v)
	return err
}

// ActAtResult implements console.ResultActor: Create client certificate
// answers with the certificate, its private key and the server CA, which
// sslCerts.insert returns once; every other action with nothing.
func (p cloudSQLInstancesProvider) ActAtResult(ctx context.Context, project string, path []string, action string, v map[string]string) (*console.Listing, error) {
	if action == "verify-external-sync" && len(path) == 1 {
		svc, err := p.api(ctx)
		if err != nil {
			return nil, err
		}
		res, err := svc.Projects.Instances.VerifyExternalSyncSettings(project, path[0],
			&sqladminapi.SqlInstancesVerifyExternalSyncSettingsRequest{SyncMode: syncMode(v), MigrationType: migrationType(v),
				VerifyConnectionOnly: v["verifyConnectionOnly"] == "true"}).Context(ctx).Do()
		if err != nil {
			return nil, sqlAPIError(err)
		}
		out := &console.Listing{Columns: []string{"Detail"}, NameColumn: "Problem", Noun: "problems",
			Note: "What the external server lacks for a managed import; none means Start external sync can run."}
		for _, e := range res.Errors {
			out.Items = append(out.Items, console.Resource{Name: e.Type, Fields: map[string]string{"Detail": e.Detail}})
		}
		out.Total = len(out.Items)
		return out, nil
	}
	if action == "storage-shrink-config" && len(path) == 1 {
		svc, err := p.api(ctx)
		if err != nil {
			return nil, err
		}
		out, _, err := storageResult(ctx, svc, project, path[0], action)
		return out, err
	}
	if action == "resolve-dns" && len(path) == 1 {
		svc, err := p.api(ctx)
		if err != nil {
			return nil, err
		}
		return resolveDNSResult(ctx, svc, v)
	}
	if (action == "run-sql" || action == "precheck-upgrade") && len(path) == 1 {
		svc, err := p.api(ctx)
		if err != nil {
			return nil, err
		}
		out, _, err := dataAPIResult(ctx, svc, project, path[0], action, v)
		return out, err
	}
	if action != "create-client-cert" || len(path) != 1 {
		return nil, p.actAt(ctx, project, path, action, v)
	}
	svc, err := p.api(ctx)
	if err != nil {
		return nil, err
	}
	res, err := svc.SslCerts.Insert(project, path[0], &sqladminapi.SslCertsInsertRequest{CommonName: strings.TrimSpace(v["commonName"])}).Context(ctx).Do()
	if err != nil {
		return nil, sqlAPIError(err)
	}
	out := &console.Listing{Columns: []string{"PEM"}, NameColumn: "File", Noun: "files"}
	add := func(name, pem string) {
		out.Items = append(out.Items, console.Resource{Name: name, Fields: map[string]string{"PEM": pem}})
	}
	if res.ClientCert != nil && res.ClientCert.CertInfo != nil {
		add("client-cert.pem", res.ClientCert.CertInfo.Cert)
		add("client-key.pem", res.ClientCert.CertPrivateKey)
	}
	if res.ServerCaCert != nil {
		add("server-ca.pem", res.ServerCaCert.Cert)
	}
	out.Total = len(out.Items)
	return out, nil
}

func (p cloudSQLInstancesProvider) actAt(ctx context.Context, project string, path []string, action string, v map[string]string) error {
	if len(path) != 1 {
		return fmt.Errorf("%s", console.DeeperThan(1, path).Unavailable)
	}
	name := path[0]
	svc, err := p.api(ctx)
	if err != nil {
		return err
	}
	// Read pools (#1524, consolecloudsqlreadpool.go).
	if ok, err := readPoolAct(ctx, svc, project, name, action, v); ok {
		return err
	}
	var id int64
	if action == "restore-backup" || action == "delete-backup" {
		if id, err = strconv.ParseInt(strings.TrimSpace(v["backup"]), 10, 64); err != nil {
			return fmt.Errorf("backup ID %q is not a number", v["backup"])
		}
	}
	switch action {
	case "stop", "start":
		_, err = stopStart(svc, project, name, action).Context(ctx).Do()
	case "restart":
		_, err = svc.Instances.Restart(project, name).Context(ctx).Do()
	case "enable-query-insights":
		var c *sqladminapi.InsightsConfig
		if c, err = sqlInsightsConfig(v); err != nil {
			return err
		}
		_, err = svc.Instances.Patch(project, name, &sqladminapi.DatabaseInstance{Settings: &sqladminapi.Settings{InsightsConfig: c}}).Context(ctx).Do()
	case "delete-instance":
		if v["finalBackup"] == "true" {
			_, err = dataAPIAct(ctx, svc, project, name, "delete-final-backup", v)
			return err
		}
		_, err = svc.Instances.Delete(project, name).Context(ctx).Do()
	case "edit-networking":
		st := &sqladminapi.Settings{}
		if err = editNetworking(st, v); err != nil {
			return err
		}
		_, err = svc.Instances.Patch(project, name, &sqladminapi.DatabaseInstance{Settings: st}).Context(ctx).Do()
	case "edit-backups":
		var bc *sqladminapi.BackupConfiguration
		if bc, err = backupSettingsOf(v); err != nil {
			return err
		}
		_, err = svc.Instances.Patch(project, name, &sqladminapi.DatabaseInstance{Settings: &sqladminapi.Settings{BackupConfiguration: bc}}).Context(ctx).Do()
	case "create-backup":
		_, err = svc.BackupRuns.Insert(project, name, &sqladminapi.BackupRun{Description: strings.TrimSpace(v["description"])}).Context(ctx).Do()
	case "restore-backup":
		switch v["restoreTo"] {
		case "new":
			target := strings.TrimSpace(v["newInstance"])
			if target == "" {
				return fmt.Errorf("give the new instance's ID")
			}
			call := svc.Instances.RestoreBackup(project, target, &sqladminapi.InstancesRestoreBackupRequest{
				Backup: "projects/" + project + "/backups/" + strconv.FormatInt(id, 10)}).Context(ctx)
			if v["mssqlEula"] == "true" {
				// The user's own acceptance of Microsoft's licence for the
				// new SQL Server instance (#1916); never sent otherwise.
				call.Header().Set(sqladmin.EULAHeader, "Y")
			}
			_, err = call.Do()
		case "existing":
			target := strings.TrimSpace(v["targetInstance"])
			if target == "" {
				return fmt.Errorf("choose the instance to be overwritten")
			}
			_, err = svc.Instances.RestoreBackup(project, target, &sqladminapi.InstancesRestoreBackupRequest{
				RestoreBackupContext: &sqladminapi.RestoreBackupContext{BackupRunId: id, InstanceId: name, Project: project}}).Context(ctx).Do()
		default:
			_, err = svc.Instances.RestoreBackup(project, name, &sqladminapi.InstancesRestoreBackupRequest{
				RestoreBackupContext: &sqladminapi.RestoreBackupContext{BackupRunId: id, InstanceId: name, Project: project}}).Context(ctx).Do()
		}
	case "clone":
		cc := &sqladminapi.CloneContext{DestinationInstanceName: strings.TrimSpace(v["destination"])}
		if v["cloneFrom"] == "earlier" {
			if cc.PointInTime = strings.TrimSpace(v["pointInTime"]); cc.PointInTime == "" {
				return fmt.Errorf("choose the point in time to clone from")
			}
		}
		cc.DatabaseNames = consoleDatabaseNames(v["databaseNames"])
		call := svc.Instances.Clone(project, name, &sqladminapi.InstancesCloneRequest{CloneContext: cc}).Context(ctx)
		if v["mssqlEula"] == "true" {
			// The user's own acceptance of Microsoft's licence for the
			// clone, a new SQL Server instance (#1916).
			call.Header().Set(sqladmin.EULAHeader, "Y")
		}
		_, err = call.Do()
	case "pitr-restore":
		_, err = svc.Instances.Clone(project, name, &sqladminapi.InstancesCloneRequest{
			CloneContext: &sqladminapi.CloneContext{DestinationInstanceName: strings.TrimSpace(v["destination"]),
				PointInTime: strings.TrimSpace(v["pointInTime"])}}).Context(ctx).Do()
	case "switch-log-storage":
		_, err = svc.Instances.Patch(project, name, &sqladminapi.DatabaseInstance{SwitchTransactionLogsToCloudStorageEnabled: true}).Context(ctx).Do()
	case "upgrade-edition":
		// gcloud sql instances patch --edition=enterprise-plus --tier=... (#2550).
		tier := strings.TrimSpace(v["tier"])
		if tier == "" {
			tier = "db-perf-optimized-N-2"
		}
		dc := &sqladminapi.DataCacheConfig{DataCacheEnabled: v["dataCache"] != "false", ForceSendFields: []string{"DataCacheEnabled"}}
		_, err = svc.Instances.Patch(project, name, &sqladminapi.DatabaseInstance{Settings: &sqladminapi.Settings{Edition: "ENTERPRISE_PLUS",
			Tier: tier, DataCacheConfig: dc}}).Context(ctx).Do()
	case "binlog-clone":
		var pos int64
		if pos, err = strconv.ParseInt(strings.TrimSpace(v["binLogPosition"]), 10, 64); err != nil {
			return fmt.Errorf("position %q is not a number", v["binLogPosition"])
		}
		_, err = svc.Instances.Clone(project, name, &sqladminapi.InstancesCloneRequest{
			CloneContext: &sqladminapi.CloneContext{DestinationInstanceName: strings.TrimSpace(v["destination"]),
				BinLogCoordinates: &sqladminapi.BinLogCoordinates{BinLogFileName: strings.TrimSpace(v["binLogFileName"]), BinLogPosition: pos}}}).Context(ctx).Do()
	case "delete-backup":
		_, err = svc.BackupRuns.Delete(project, name, id).Context(ctx).Do()
	case "create-replica":
		rep := &sqladminapi.DatabaseInstance{Name: strings.TrimSpace(v["replica"]),
			MasterInstanceName: name, InstanceType: "READ_REPLICA_INSTANCE", Region: strings.TrimSpace(v["region"])}
		if v["availabilityType"] == "REGIONAL" {
			rep.Settings = &sqladminapi.Settings{AvailabilityType: "REGIONAL"}
		}
		if v["cascadable"] == "true" {
			rep.ReplicaConfiguration = &sqladminapi.ReplicaConfiguration{CascadableReplica: true}
		}
		call := svc.Instances.Insert(project, rep).Context(ctx)
		if v["mssqlEula"] == "true" {
			// The user's own acceptance of Microsoft's licence for the new
			// SQL Server replica, the checkbox they checked (#1916).
			call.Header().Set(sqladmin.EULAHeader, "Y")
		}
		_, err = call.Do()
	case "upgrade":
		_, err = svc.Instances.Patch(project, name, &sqladminapi.DatabaseInstance{DatabaseVersion: v["databaseVersion"],
			IncludeReplicasForMajorVersionUpgrade: v["includeReplicas"] == "true"}).Context(ctx).Do()
	case "failover":
		var in *sqladminapi.DatabaseInstance
		if in, err = svc.Instances.Get(project, name).Context(ctx).Do(); err == nil {
			var sv int64
			if in.Settings != nil {
				sv = in.Settings.SettingsVersion
			}
			_, err = svc.Instances.Failover(project, name, &sqladminapi.InstancesFailoverRequest{
				FailoverContext: &sqladminapi.FailoverContext{SettingsVersion: sv}}).Context(ctx).Do()
		}
	case "start-external-sync":
		_, err = svc.Projects.Instances.StartExternalSync(project, name, &sqladminapi.SqlInstancesStartExternalSyncRequest{
			SyncMode: syncMode(v), MigrationType: migrationType(v), SkipVerification: v["skipVerification"] == "true"}).Context(ctx).Do()
	case "demote":
		src := strings.TrimSpace(v["source"])
		if v["method"] == "demote" {
			_, err = svc.Instances.Demote(project, name, &sqladminapi.InstancesDemoteRequest{
				DemoteContext: &sqladminapi.DemoteContext{SourceRepresentativeInstanceName: src}}).Context(ctx).Do()
			break
		}
		dc := &sqladminapi.DemoteMasterContext{MasterInstanceName: src, VerifyGtidConsistency: v["skipGtidCheck"] != "true",
			SkipReplicationSetup: v["skipReplicationSetup"] == "true", ForceSendFields: []string{"VerifyGtidConsistency"}}
		if u := strings.TrimSpace(v["username"]); u != "" {
			dc.ReplicaConfiguration = &sqladminapi.DemoteMasterConfiguration{MysqlReplicaConfiguration: &sqladminapi.DemoteMasterMySqlReplicaConfiguration{
				Username: u, Password: v["password"]}}
		}
		_, err = svc.Instances.DemoteMaster(project, name, &sqladminapi.InstancesDemoteMasterRequest{DemoteMasterContext: dc}).Context(ctx).Do()
	case "blue-green-create", "blue-green-switchover", "blue-green-delete":
		err = blueGreenAct(ctx, svc, project, name, action, v)
	case "reencrypt":
		_, err = svc.Instances.Reencrypt(project, name, &sqladminapi.InstancesReencryptRequest{}).Context(ctx).Do()
	case "designate-dr-replica", "clear-dr-replica":
		dr := ""
		if action == "designate-dr-replica" {
			dr = strings.TrimSpace(v["replica"])
		}
		_, err = svc.Instances.Patch(project, name, &sqladminapi.DatabaseInstance{ReplicationCluster: &sqladminapi.ReplicationCluster{
			FailoverDrReplicaName: dr, ForceSendFields: []string{"FailoverDrReplicaName"}}}).Context(ctx).Do()
	case "switchover":
		var in *sqladminapi.DatabaseInstance
		if in, err = svc.Instances.Get(project, name).Context(ctx).Do(); err != nil {
			break
		}
		if _, primary, _ := strings.Cut(in.MasterInstanceName, ":"); strings.TrimSpace(v["primary"]) != primary {
			return fmt.Errorf("type the primary's instance ID, %s, to confirm the switchover", primary)
		}
		call := svc.Instances.Switchover(project, name)
		if t := strings.TrimSpace(v["dbTimeout"]); t != "" {
			call = call.DbTimeout(t + "s")
		}
		_, err = call.Context(ctx).Do()
	case "promote-replica":
		_, err = svc.Instances.PromoteReplica(project, name).Context(ctx).Do()
	case "stop-replica":
		_, err = svc.Instances.StopReplica(project, name).Context(ctx).Do()
	case "start-replica":
		_, err = svc.Instances.StartReplica(project, name).Context(ctx).Do()
	case "export":
		x := &sqladminapi.ExportContext{Uri: strings.TrimSpace(v["uri"]), FileType: v["fileType"]}
		if d := strings.TrimSpace(v["database"]); d != "" {
			x.Databases = []string{d}
		}
		if x.FileType == "BAK" || x.FileType == "TDE" {
			sqlServerExport(x, v)
		} else if x.FileType == "CSV" {
			x.CsvExportOptions = &sqladminapi.ExportContextCsvExportOptions{SelectQuery: strings.TrimSpace(v["selectQuery"])}
		} else {
			o := &sqladminapi.ExportContextSqlExportOptions{Parallel: v["parallel"] == "true"}
			if o.Parallel {
				if o.Threads, err = consoleThreads(v["threads"]); err != nil {
					return err
				}
			}
			if md := strings.TrimSpace(v["masterData"]); md == "1" || md == "2" {
				o.MysqlExportOptions = &sqladminapi.ExportContextSqlExportOptionsMysqlExportOptions{MasterData: int64(md[0] - '0')}
			}
			if o.Parallel || o.MysqlExportOptions != nil {
				x.SqlExportOptions = o
			}
		}
		_, err = svc.Instances.Export(project, name, &sqladminapi.InstancesExportRequest{ExportContext: x}).Context(ctx).Do()
	case "import":
		x := &sqladminapi.ImportContext{Uri: strings.TrimSpace(v["uri"]), FileType: v["fileType"], Database: strings.TrimSpace(v["database"])}
		if x.FileType == "BAK" || x.FileType == "TDE" {
			sqlServerImport(x, v)
		} else if x.FileType == "CSV" {
			x.CsvImportOptions = &sqladminapi.ImportContextCsvImportOptions{Table: strings.TrimSpace(v["table"])}
		} else if v["parallel"] == "true" {
			o := &sqladminapi.ImportContextSqlImportOptions{Parallel: true}
			if o.Threads, err = consoleThreads(v["threads"]); err != nil {
				return err
			}
			if v["clean"] == "true" || v["ifExists"] == "true" {
				o.PostgresImportOptions = &sqladminapi.ImportContextSqlImportOptionsPostgresImportOptions{
					Clean: v["clean"] == "true", IfExists: v["ifExists"] == "true"}
			}
			x.SqlImportOptions = o
		}
		_, err = svc.Instances.Import(project, name, &sqladminapi.InstancesImportRequest{ImportContext: x}).Context(ctx).Do()
	case "delete-client-cert":
		_, err = svc.SslCerts.Delete(project, name, strings.TrimSpace(v["fingerprint"])).Context(ctx).Do()
	case "reset-ssl":
		_, err = svc.Instances.ResetSslConfig(project, name).Context(ctx).Do()
	case "add-server-ca":
		_, err = svc.Instances.AddServerCa(project, name).Context(ctx).Do()
	case "rotate-server-ca":
		_, err = svc.Instances.RotateServerCa(project, name, &sqladminapi.InstancesRotateServerCaRequest{}).Context(ctx).Do()
	default:
		if ok, err := databaseUserAct(ctx, svc, project, name, action, v); ok {
			return err
		}
		if ok, err := serverCertAct(ctx, svc, project, name, action, v); ok {
			return err
		}
		if ok, err := dataAPIAct(ctx, svc, project, name, action, v); ok {
			return err
		}
		if ok, err := storageAct(ctx, svc, project, name, action, v); ok {
			return err
		}
		if ok, err := p.maintenanceAct(ctx, svc, project, name, action, v); ok {
			return err
		}
		return fmt.Errorf("unknown action %q", action)
	}
	if err != nil {
		return sqlAPIError(err)
	}
	return nil
}

var (
	_ console.Driller     = cloudSQLInstancesProvider{}
	_ console.Editor      = cloudSQLInstancesProvider{}
	_ console.PathActor   = cloudSQLInstancesProvider{}
	_ console.ResultActor = cloudSQLInstancesProvider{}
	_ console.Actor       = cloudSQLInstancesProvider{}
	_ console.Creator     = cloudSQLInstancesProvider{}
	_ console.Deleter     = cloudSQLInstancesProvider{}
)

func regionOr(r string) string {
	if r = strings.TrimSpace(r); r != "" {
		return r
	}
	return "us-central1"
}

// cmekKey and cmekVersion are an instance's customer-managed encryption key
// and the version that wrapped its data key (#1538), "" for none.
func cmekKey(in *sqladminapi.DatabaseInstance) string {
	if in.DiskEncryptionConfiguration == nil {
		return ""
	}
	return in.DiskEncryptionConfiguration.KmsKeyName
}

func cmekVersion(in *sqladminapi.DatabaseInstance) string {
	if in.DiskEncryptionStatus == nil {
		return ""
	}
	return in.DiskEncryptionStatus.KmsKeyVersionName
}

// sqlBackupMultiRegions are Cloud SQL's backup multi-regions (#1956).
var sqlBackupMultiRegions = []string{"us", "eu", "asia"}

// sqlBackupLocationLabel is a backup location as Google's Backups page's
// Location column shows it: whether it is a multi-region or a region, and
// which.
func sqlBackupLocationLabel(loc string) string {
	if loc == "" {
		return ""
	}
	for _, m := range sqlBackupMultiRegions {
		if loc == m {
			return "Multi-region: " + loc
		}
	}
	return "Region: " + loc
}

// sqlBackupLocationField is the automated backups' location (#1956), as
// Google's Edit backup settings offers it under Advanced options:
// Multi-region (the default, the one nearest the instance), a chosen
// multi-region, or a region.
func sqlBackupLocationField(current string) console.Field {
	opts := []string{""}
	labels := map[string]string{"": "Multi-region nearest the instance (default)"}
	seen := map[string]bool{"": true}
	add := func(l, label string) {
		if !seen[l] {
			seen[l] = true
			opts = append(opts, l)
			labels[l] = label
		}
	}
	for _, m := range sqlBackupMultiRegions {
		add(m, "Multi-region: "+m)
	}
	for _, r := range bqRegionNames {
		if strings.Contains(r[0], "-") {
			add(r[0], "Region: "+r[0]+" ("+r[1]+")")
		}
	}
	add(current, sqlBackupLocationLabel(current))
	return console.Field{Name: "backupLocation", Label: "Backup location", Type: "select", Options: opts, OptionLabels: labels,
		Default: current, Help: "Where automated and on-demand backups are stored. Changing it does not move the backups already taken."}
}

// backupSettingsAction is the Backups page's Edit, next to Settings
// (https://docs.cloud.google.com/sql/docs/postgres/backup-recovery/backing-up,
// read 2026-11-22): a page with Automate backups and its backup window,
// and under Advanced options where the backups are stored (Multi-region,
// the default, or Region, then the Location) and the Number of backups,
// which "can't be less than the default (seven)", ending in Save (#2141).
func backupSettingsAction(enabled bool, start, retained, location string) console.Action {
	windows, labels := backupWindows(start)
	if start == "" {
		start = windows[0]
	}
	if retained == "" {
		retained = "7"
	}
	where, multi, region := "multi", location, "us-central1"
	if strings.Contains(location, "-") {
		where, multi, region = "region", "", location
	}
	multiOpts := append([]string{""}, sqlBackupMultiRegions...)
	multiLabels := map[string]string{"": "Multi-region nearest the instance (default)"}
	var regions []string
	regionLabels := map[string]string{}
	for _, r := range bqRegionNames {
		if strings.Contains(r[0], "-") {
			regions = append(regions, r[0])
			regionLabels[r[0]] = r[0] + " (" + r[1] + ")"
		}
	}
	if !pmHas(regions, region) {
		regions = append(regions, region)
	}
	return console.Action{ID: "edit-backups", Label: "Edit", Title: "Manage automated backups", Submit: "Save", Page: true, Fields: []console.Field{
		{Name: "backupsEnabled", Label: "Automate backups", Type: "checkbox", Section: "Automated backups", Default: strconv.FormatBool(enabled),
			Help: "Cleared, no automated backup is taken; on-demand backups can still be created."},
		{Name: "backupStartTime", Label: "Choose a window for automated backups", Type: "select", Section: "Automated backups",
			Options: windows, OptionLabels: labels, Default: start, VisibleWhen: map[string]string{"backupsEnabled": "true"},
			Help: "In UTC: the backup can start any time in the 4-hour window."},
		{Name: "locationType", Label: "Choose where to store your backups", Type: "radio", Section: "Advanced options", Default: where,
			Options: []string{"multi", "region"}, OptionLabels: map[string]string{"multi": "Multi-region (default)", "region": "Region"},
			Help: "Existing backups stay where they are."},
		{Name: "multiRegion", Label: "Location", Type: "select", Section: "Advanced options", Options: multiOpts, OptionLabels: multiLabels,
			Default: multi, VisibleWhen: map[string]string{"locationType": "multi"}},
		{Name: "region", Label: "Location", Type: "select", Section: "Advanced options", Options: regions, OptionLabels: regionLabels,
			Default: region, VisibleWhen: map[string]string{"locationType": "region"}},
		{Name: "retainedBackups", Label: "Number of backups", Type: "number", Section: "Advanced options", Default: retained,
			Help: "How many automated backups to store, 7 to 365; older ones are deleted."},
	}}
}

// backupWindows are the 4-hour backup windows, each starting on the hour
// (UTC), with the instance's own start time kept when it is not.
func backupWindows(current string) ([]string, map[string]string) {
	var opts []string
	labels := map[string]string{}
	for h := 0; h < 24; h++ {
		o := fmt.Sprintf("%02d:00", h)
		opts = append(opts, o)
		labels[o] = fmt.Sprintf("%02d:00 – %02d:00", h, (h+4)%24)
	}
	if current != "" && labels[current] == "" {
		opts = append(opts, current)
		h, m := 0, 0
		fmt.Sscanf(current, "%d:%d", &h, &m)
		labels[current] = fmt.Sprintf("%s – %02d:%02d", current, (h+4)%24, m)
	}
	return opts, labels
}

// backupSettingsOf is the backup configuration the page saves.
func backupSettingsOf(v map[string]string) (*sqladminapi.BackupConfiguration, error) {
	bc := &sqladminapi.BackupConfiguration{Enabled: v["backupsEnabled"] == "true", ForceSendFields: []string{"Enabled"}}
	if bc.Enabled {
		bc.StartTime = strings.TrimSpace(v["backupStartTime"])
	}
	switch v["locationType"] {
	case "region":
		if bc.Location = strings.TrimSpace(v["region"]); bc.Location == "" {
			return nil, fmt.Errorf("choose the region the backups are stored in")
		}
	default:
		bc.Location = strings.TrimSpace(v["multiRegion"])
		bc.ForceSendFields = append(bc.ForceSendFields, "Location")
	}
	if r := strings.TrimSpace(v["retainedBackups"]); r != "" {
		n, err := strconv.ParseInt(r, 10, 64)
		if err != nil || n < 7 || n > 365 {
			return nil, fmt.Errorf("Number of backups must be from 7 to 365")
		}
	}
	if err := retentionConfig(bc, v["retainedBackups"], ""); err != nil {
		return nil, err
	}
	return bc, nil
}

// sqlPreferredZone is settings.locationPreference's zone, or its
// secondaryZone.
func sqlPreferredZone(st *sqladminapi.Settings, secondary bool) string {
	if st == nil || st.LocationPreference == nil {
		return ""
	}
	if secondary {
		return st.LocationPreference.SecondaryZone
	}
	return st.LocationPreference.Zone
}

// connectorEnforcementOf is the Edit form's "Allow only Cloud SQL
// connectors" as settings.connectorEnforcement (#1524).
func connectorEnforcementOf(v string) string {
	if v == "true" {
		return "REQUIRED"
	}
	return "NOT_REQUIRED"
}
