package datamigration

// Heterogeneous SQL Server to PostgreSQL migrations (#2257 round 7), as
// Google's sqlserver-to-csql-pgsql and sqlserver-to-alloydb guides
// describe them (read 2026-12-02): a SQL Server source profile at a host
// (sqlserver.host, port, username, password and database; static IP,
// forward SSH or private connectivity), a conversion workspace seeded
// from it, converted and applied to an existing Cloud SQL for PostgreSQL
// instance or AlloyDB cluster, and a migration job of that workspace
// (conversionWorkspace, filter, sqlserverToPostgresConfig) that copies
// the selected tables ("Full dump: Copy the data from the selected source
// tables to the destination") and, continuous, replicates "from dedicated
// change tables" (SQL Server's change data capture) until it is promoted.
// "Database Migration Service migrates only tables that have primary
// keys", one database a job.
//
// The source is the user's SQL Server: CloudBurrow runs none and accepts
// no licence. A job reads it from this server through the backend
// (SQLServerSourceBackend) and writes the destination through its
// PostgreSQL server. Nothing here ran against a real SQL Server for this
// round (UNVERIFIED, re-read 2026-12-02): TestDataMigrationSQLServerToPostgres
// runs only with CLOUDBURROW_ACCEPT_MSSQL_EULA=Y, its source a Cloud SQL
// for SQL Server instance.

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"

	"github.com/cloudburrow/cloudburrow/internal/aipfilter"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// SQLServerSourceBackend reaches heterogeneous migrations' SQL Server
// sources. A Backend without it refuses them FAILED_PRECONDITION.
type SQLServerSourceBackend interface {
	// OpenSQLServer connects to src's database.
	OpenSQLServer(ctx context.Context, src Source) (MSSource, error)
}

// TargetExecer runs a script of statements in a target's database, its
// text on the server's input rather than its command line. A Backend
// without it runs each batch through QueryTarget.
type TargetExecer interface {
	ExecTarget(ctx context.Context, t Target, database, script string) error
}

// MSSource is a connection to a SQL Server source database.
type MSSource interface {
	// Catalog reads the database's user objects.
	Catalog(ctx context.Context) (*MSCatalog, error)
	// Prerequisites reads what a verification checks.
	Prerequisites(ctx context.Context) (MSPrerequisites, error)
	// MaxLSN is the database's current change data capture position
	// (sys.fn_cdc_get_max_lsn), hex.
	MaxLSN(ctx context.Context) (string, error)
	// ReadTable reads a table's columns under snapshot isolation, each
	// value as PostgreSQL's text input of it (nil NULL).
	ReadTable(ctx context.Context, schema, table string, columns []MSRead, row func([]*string) error) error
	// Changes are a capture instance's changes after LSN after, up to
	// upTo, in commit order, their values as ReadTable's.
	Changes(ctx context.Context, captureInstance string, columns []MSRead, after, upTo string) ([]MSChange, error)
	Close() error
}

// MSRead is a column a migration reads: its SQL Server name and type;
// Skip reads NULL (a type that is not replicated).
type MSRead struct {
	Name, Type string
	Skip       bool
}

// MSChange is one change data capture row: Op is SQL Server's __$operation
// (1 delete, 2 insert, 3 update's old values, 4 update's new values).
type MSChange struct {
	Op     int
	Values []*string
}

// MSPrerequisites are a source's settings a verification checks.
type MSPrerequisites struct {
	// Version is SERVERPROPERTY('ProductVersion'), Edition its edition.
	Version, Edition string
	// CDCEnabled is sys.databases.is_cdc_enabled; SnapshotIsolation
	// snapshot_isolation_state ON.
	CDCEnabled, SnapshotIsolation bool
	// AgentRunning is SQL Server Agent's service state; unknown when the
	// source does not say.
	AgentRunning, AgentKnown bool
	// DelayedDurability and AcceleratedRecovery are settings Google's
	// known-limitations does not support.
	DelayedDurability, AcceleratedRecovery bool
}

// hsSource is a sqlserver profile of a heterogeneous migration's source:
// a host, not backups.
func hsSource(p *dmspb.ConnectionProfile) (ssProfile, bool) {
	v, ok := sqlServerOf(p)
	if !ok || v.Backups != nil || v.Host == "" && (v.CloudSQLID == "" || str(p, "role") != "SOURCE") {
		return ssProfile{}, false
	}
	return v, true
}

// hsSourceOf is a heterogeneous source's connection.
func hsSourceOf(p *dmspb.ConnectionProfile, v ssProfile) Source {
	out := Source{Name: p.GetName(), Engine: sqlServerEngine, Host: v.Host, Port: v.Port, User: v.Username, Password: v.Password, Database: v.Database}
	if v.CloudSQLID != "" {
		project := v.CloudSQLProjectID
		if m := profileRE.FindStringSubmatch(p.GetName()); project == "" && m != nil {
			project = m[1]
		}
		out.CloudSQLInstance = project + ":" + v.CloudSQLID
	}
	if len(v.SSL) > 0 {
		var ssl dmspb.SslConfig
		if overlay.Unmarshal(v.SSL, &ssl) == nil {
			switch sslType(&ssl) {
			case SSLRequired:
				out.RequireSSL = true
			case int32(dmspb.SslConfig_SERVER_ONLY), int32(dmspb.SslConfig_SERVER_CLIENT):
				out.RequireSSL, out.CACert = true, ssl.GetCaCertificate()
			}
		}
	}
	if len(v.SSH) > 0 {
		var f forwardSSH
		if json.Unmarshal(v.SSH, &f) == nil && f.Hostname != "" {
			port := f.Port
			if port == 0 {
				port = 22
			}
			out.SSH = &SSHTunnel{Host: f.Hostname, Port: port, User: f.Username, Password: f.Password, PrivateKey: f.PrivateKey}
		}
	}
	return out
}

// checkSQLServerSource validates a heterogeneous source profile; the
// caller holds mu.
func (s *Server) checkSQLServerSource(p *dmspb.ConnectionProfile, v ssProfile) error {
	var ssl *dmspb.SslConfig
	if len(v.SSL) > 0 {
		ssl = &dmspb.SslConfig{}
		if err := overlay.Unmarshal(v.SSL, ssl); err != nil {
			return apierror.InvalidArgument("connection_profile.sqlserver.ssl: %v", err)
		}
		if sslType(ssl) == int32(dmspb.SslConfig_SERVER_CLIENT) {
			// gcloud's --ssl-type takes SERVER_ONLY, REQUIRED or NONE.
			return apierror.InvalidArgument("connection_profile.sqlserver.ssl.type SERVER_CLIENT is not supported for SQL Server sources: use SERVER_ONLY, REQUIRED or NONE")
		}
	}
	host, port := v.Host, v.Port
	if v.CloudSQLID != "" && host == "" {
		// A Cloud SQL for SQL Server source is reached through its
		// instance (gcloud's --cloudsql-instance).
		host = v.CloudSQLID
		if port == 0 {
			port = 1433
		}
	}
	if err := checkEndpoint("sqlserver", host, int32(port), v.Username, v.Password, ssl, false); err != nil {
		return err
	}
	if v.Database == "" {
		// "Required. The name of the specific database within the host."
		return apierror.InvalidArgument("connection_profile.sqlserver.database is required for a SQL Server source")
	}
	if str(p, "role") == "DESTINATION" {
		return apierror.InvalidArgument("connection_profile.sqlserver.host is a source's: the role must be SOURCE")
	}
	if len(v.PSC) > 0 {
		return unimplemented("a SQL Server source through Private Service Connect",
			"Google's guide reaches it through a producer's service attachment in front of a bastion VM, which is not run here (docs/gaps.md)")
	}
	n := 0
	for _, c := range []json.RawMessage{v.Static, v.Private, v.SSH} {
		if len(c) > 0 {
			n++
		}
	}
	if n > 1 {
		return apierror.InvalidArgument("connection_profile.sqlserver: set only one of static_ip_connectivity, private_connectivity and forward_ssh_connectivity")
	}
	if len(v.SSH) > 0 {
		var f forwardSSH
		if err := json.Unmarshal(v.SSH, &f); err != nil {
			return apierror.InvalidArgument("connection_profile.sqlserver.forward_ssh_connectivity: %v", err)
		}
		field := "connection_profile.sqlserver.forward_ssh_connectivity"
		switch {
		case f.Hostname == "":
			return apierror.InvalidArgument("%s.hostname is required", field)
		case f.Username == "":
			return apierror.InvalidArgument("%s.username is required", field)
		case (f.Password == "") == (f.PrivateKey == ""):
			return apierror.InvalidArgument("%s: set exactly one of password and private_key", field)
		}
	}
	if len(v.Private) > 0 {
		var pc struct {
			PrivateConnection string `json:"privateConnection"`
		}
		if err := json.Unmarshal(v.Private, &pc); err != nil || pc.PrivateConnection == "" {
			return apierror.InvalidArgument("connection_profile.sqlserver.private_connectivity.private_connection is required")
		}
		m := profileRE.FindStringSubmatch(p.GetName())
		if m != nil {
			pcn := pc.PrivateConnection
			if !strings.Contains(pcn, "/") {
				pcn = "projects/" + m[1] + "/locations/" + m[2] + "/privateConnections/" + pcn
			}
			if c, ok := s.privates[pcn]; !ok {
				return apierror.NotFound("private connection %s was not found", pcn)
			} else if c.GetState() != dmspb.PrivateConnection_CREATED {
				return failedPrecondition("private connection %s is %s, not CREATED", pcn, c.GetState())
			}
		}
	}
	if v.DbmPort != 0 {
		// The Database Mirroring port is a distributed availability
		// group migration's (homogeneous, not served).
		return unimplemented("connection_profile.sqlserver.dbm_port",
			"it is a distributed availability group migration's, which is not run here (docs/gaps.md)")
	}
	return nil
}

// ---- conversion workspaces ----

func (s *Server) sqlServerSourceBackend() (SQLServerSourceBackend, error) {
	if b, ok := s.opts.Backend.(SQLServerSourceBackend); ok {
		return b, nil
	}
	return nil, failedPrecondition("this server reaches no SQL Server source")
}

// seedFromSQLServer reads a heterogeneous source's catalog as a SOURCE
// tree.
func (s *Server) seedFromSQLServer(ctx context.Context, src Source) ([]*dmspb.DatabaseEntity, error) {
	b, err := s.sqlServerSourceBackend()
	if err != nil {
		return nil, err
	}
	conn, err := b.OpenSQLServer(ctx, src)
	if err != nil {
		return nil, apierror.FailedPrecondition("the source %s cannot be reached: %v", src.Name, err)
	}
	defer conn.Close()
	cat, err := conn.Catalog(ctx)
	if err != nil {
		return nil, apierror.FailedPrecondition("read the source's catalog: %v", err)
	}
	return msSourceTree(cat), nil
}

// convertWorkspace converts r's SOURCE tree into its DRAFT tree with its
// rules: every entity, or those filter selects (the others' DRAFT
// entities kept); the caller holds mu.
func convertWorkspace(r *cwRecord, filter string) error {
	if r.WS.GetSource().GetEngine() != sqlServerEngine || len(r.Trees.Source) == 0 {
		if len(r.Trees.Source) == 0 {
			r.Trees.Draft = nil
		}
		return nil
	}
	draft := convertSQLServer(r.Trees.Source, r.rules())
	if filter == "" {
		r.Trees.Draft = draft
		return nil
	}
	sel, err := aipfilter.List(filter, "", cloneAll(r.Trees.Source))
	if err != nil {
		return apierror.InvalidArgument("filter: %v", err)
	}
	picked := map[string]bool{}
	for _, e := range sel {
		picked[strings.ToLower(fullName(e))] = true
	}
	converted := map[string]*dmspb.DatabaseEntity{}
	for _, d := range draft {
		for _, m := range d.GetMappings() {
			if picked[strings.ToLower(m.GetSourceEntity())] {
				converted[fullName(d)] = d
			}
		}
	}
	var out []*dmspb.DatabaseEntity
	for _, d := range r.Trees.Draft {
		if _, ok := converted[fullName(d)]; !ok {
			out = append(out, d)
		}
	}
	for _, d := range converted {
		out = append(out, d)
	}
	sortEntities(out)
	r.Trees.Draft = out
	return nil
}

// applyOrder is the order an apply creates entities in: schemas,
// sequences, tables, then their foreign keys and indexes, then views.
func applyOrder(t dmspb.DatabaseEntityType) int {
	switch t {
	case dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SCHEMA:
		return 0
	case dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SEQUENCE:
		return 1
	case dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TABLE:
		return 2
	case dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_VIEW:
		return 4
	}
	return 5
}

// applyDraft runs the DRAFT tree's DDL (those filter selects) on the
// destination, as applyOrder orders it: an entity with an ERROR issue
// (T-SQL code) is skipped, and a statement the destination refuses
// becomes an ISSUE_TYPE_APPLY issue of its entity (UNVERIFIED, re-read 2026-12-02: Google
// documents only that the converted schema is applied). It answers the
// entities' new issues by full name.
func (s *Server) applyDraft(ctx context.Context, t Target, db string, draft []*dmspb.DatabaseEntity, filter string) (map[string][]*dmspb.EntityIssue, error) {
	sel := draft
	if filter != "" {
		var err error
		if sel, err = aipfilter.List(filter, "", cloneAll(draft)); err != nil {
			return nil, apierror.InvalidArgument("filter: %v", err)
		}
	}
	type stmt struct {
		order  int
		entity string
		ddl    string
	}
	var stmts []stmt
	for _, e := range sel {
		skip := false
		for _, i := range e.GetIssues() {
			skip = skip || i.GetSeverity() == dmspb.EntityIssue_ISSUE_SEVERITY_ERROR && i.GetType() == dmspb.EntityIssue_ISSUE_TYPE_CONVERT &&
				e.GetEntityType() != dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TABLE
		}
		if skip {
			continue
		}
		base := applyOrder(e.GetEntityType())
		for _, d := range e.GetEntityDdl() {
			o := base
			if d.GetDdlType() == "ALTER TABLE" || d.GetDdlType() == "CREATE INDEX" {
				o = 3
			}
			stmts = append(stmts, stmt{o, fullName(e), d.GetDdl()})
		}
	}
	sort.SliceStable(stmts, func(i, j int) bool { return stmts[i].order < stmts[j].order })
	out := map[string][]*dmspb.EntityIssue{}
	for i, st := range stmts {
		if _, err := s.opts.Backend.QueryTarget(ctx, t, db, st.ddl); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			out[st.entity] = append(out[st.entity], &dmspb.EntityIssue{Id: fmt.Sprintf("apply-%d", i), Type: dmspb.EntityIssue_ISSUE_TYPE_APPLY,
				Severity: dmspb.EntityIssue_ISSUE_SEVERITY_ERROR, Message: err.Error(), Code: "CB-APPLY-1", Ddl: &st.ddl})
		}
	}
	return out, nil
}

// ---- migration jobs ----

// hsConfig is a job's sqlserverToPostgresConfig.
type hsConfig struct {
	Source *struct {
		SkipFullDump                     bool   `json:"skipFullDump,omitempty"`
		CdcStartPosition                 string `json:"cdcStartPosition,omitempty"`
		MaxConcurrentCdcConnections      int    `json:"maxConcurrentCdcConnections,omitempty"`
		MaxConcurrentFullDumpConnections int    `json:"maxConcurrentFullDumpConnections,omitempty"`
	} `json:"sqlserverSourceConfig,omitempty"`
	Destination *struct {
		MaxConcurrentConnections int    `json:"maxConcurrentConnections,omitempty"`
		TransactionTimeout       string `json:"transactionTimeout,omitempty"`
	} `json:"postgresDestinationConfig,omitempty"`
}

func hsConfigOf(j *dmspb.MigrationJob) (hsConfig, bool) {
	var c hsConfig
	if j == nil || !has(j, "sqlserver_to_postgres_config") || !decodeField(j, "sqlserverToPostgresConfig", &c) {
		return hsConfig{}, false
	}
	return c, true
}

// isHeteroJob is a job of a conversion workspace from a SQL Server source.
func (s *Server) isHeteroJob(j *dmspb.MigrationJob) bool {
	if j == nil {
		return false
	}
	_, ok := hsSource(s.profiles[j.GetSource()])
	return ok
}

// lsnRE is a SQL Server log sequence number as a CDC start position:
// 0x and 20 hex digits, or three colon-separated hex parts (UNVERIFIED, re-read 2026-12-02:
// gcloud's --sqlserver-cdc-start-position says only "SQL Server LSN").
var lsnRE = regexp.MustCompile(`^(?:0[xX][0-9A-Fa-f]{20}|[0-9A-Fa-f]{8}:[0-9A-Fa-f]{8}:[0-9A-Fa-f]{4})$`)

// normalLSN is an LSN as 20 hex digits.
func normalLSN(s string) string {
	s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
	return strings.ToUpper(strings.ReplaceAll(s, ":", ""))
}

// checkHeteroJob validates a heterogeneous job; the caller holds mu.
func (s *Server) checkHeteroJob(project, location string, j *dmspb.MigrationJob, src, dst *dmspb.ConnectionProfile) error {
	// The request's own fields first (INVALID_ARGUMENT), then the
	// resources it names (UNVERIFIED, re-read 2026-12-02: Google's order).
	if j.GetFilter() != "" {
		if _, err := aipfilter.List(j.GetFilter(), "", []*dmspb.DatabaseEntity(nil)); err != nil {
			return apierror.InvalidArgument("migration_job.filter: %v", err)
		}
	}
	if j.GetDumpPath() != "" || j.GetDumpFlags() != nil || str(j, "dump_type") != "" || has(j, "objects_config") {
		return apierror.InvalidArgument("migration_job: dump_path, dump_flags, dump_type and objects_config are homogeneous migrations'; a heterogeneous job selects its objects with filter")
	}
	switch j.GetConnectivity().(type) {
	case nil, *dmspb.MigrationJob_StaticIpConnectivity:
	default:
		return apierror.InvalidArgument("migration_job: a heterogeneous job's connectivity is its source profile's")
	}
	if k := j.GetCmekKeyName(); k != "" && !kmsKeyRE.MatchString(k) {
		return apierror.InvalidArgument("migration_job.cmek_key_name %q must be projects/{project}/locations/{location}/keyRings/{key_ring}/cryptoKeys/{key}", k)
	}
	c, _ := hsConfigOf(j)
	if c.Source != nil {
		sc := c.Source
		if sc.MaxConcurrentFullDumpConnections != 0 && (sc.MaxConcurrentFullDumpConnections < 1 || sc.MaxConcurrentFullDumpConnections > 50) {
			return apierror.InvalidArgument("migration_job.sqlserver_to_postgres_config.sqlserver_source_config.max_concurrent_full_dump_connections must be between 1 and 50")
		}
		if sc.MaxConcurrentCdcConnections != 0 && (sc.MaxConcurrentCdcConnections < 1 || sc.MaxConcurrentCdcConnections > 50) {
			return apierror.InvalidArgument("migration_job.sqlserver_to_postgres_config.sqlserver_source_config.max_concurrent_cdc_connections must be between 1 and 50")
		}
		if sc.SkipFullDump || sc.CdcStartPosition != "" {
			if j.GetType() != dmspb.MigrationJob_CONTINUOUS {
				return apierror.InvalidArgument("migration_job.sqlserver_to_postgres_config.sqlserver_source_config: skip_full_dump and cdc_start_position are a continuous job's (Customer-managed full dump)")
			}
			if sc.CdcStartPosition != "" && !lsnRE.MatchString(sc.CdcStartPosition) {
				return apierror.InvalidArgument("migration_job.sqlserver_to_postgres_config.sqlserver_source_config.cdc_start_position %q is not a SQL Server LSN", sc.CdcStartPosition)
			}
			if sc.SkipFullDump && sc.CdcStartPosition == "" {
				// "Customer-managed ... you must provide a CDC start
				// position (LSN)" (create-migration-job).
				return apierror.InvalidArgument("migration_job.sqlserver_to_postgres_config.sqlserver_source_config.cdc_start_position is required with skip_full_dump")
			}
		}
	}
	if d := c.Destination; d != nil {
		if d.MaxConcurrentConnections != 0 && (d.MaxConcurrentConnections < 2 || d.MaxConcurrentConnections > 256) {
			return apierror.InvalidArgument("migration_job.sqlserver_to_postgres_config.postgres_destination_config.max_concurrent_connections must be between 2 and 256")
		}
		if d.TransactionTimeout != "" {
			dur, err := time.ParseDuration(d.TransactionTimeout)
			if err != nil || dur < 30*time.Second || dur > 300*time.Second {
				return apierror.InvalidArgument("migration_job.sqlserver_to_postgres_config.postgres_destination_config.transaction_timeout %q must be between 30s and 300s", d.TransactionTimeout)
			}
		}
	}
	if _, ok := hsSource(src); !ok {
		return apierror.InvalidArgument("migration_job.source %s is not a SQL Server source at a host: a conversion workspace's job migrates from one", j.GetSource())
	}
	if !existingDestination(dst) || dst.GetPostgresql() == nil {
		return apierror.InvalidArgument("migration_job.destination %s is not a PostgreSQL destination profile of a Cloud SQL for PostgreSQL instance or AlloyDB cluster", j.GetDestination())
	}
	ws := j.GetConversionWorkspace().GetName()
	if ws == "" {
		return apierror.InvalidArgument("migration_job.conversion_workspace is required for a heterogeneous migration")
	}
	if m := cwRE.FindStringSubmatch(ws); m == nil || m[1] != project || m[2] != location {
		return apierror.InvalidArgument("migration_job.conversion_workspace.name %q must be projects/%s/locations/%s/conversionWorkspaces/{id}", ws, project, location)
	}
	r, err := s.workspaceLocked(ws)
	if err != nil {
		return err
	}
	if r.WS.GetSource().GetEngine() != sqlServerEngine || r.WS.GetDestination().GetEngine() != dmspb.DatabaseEngine_POSTGRESQL {
		return apierror.InvalidArgument("conversion workspace %s converts %s to %s, not SQL Server to PostgreSQL", ws,
			r.WS.GetSource().GetEngine(), r.WS.GetDestination().GetEngine())
	}
	commit := j.GetConversionWorkspace().GetCommitId()
	switch {
	case commit == "" && len(r.Commits) == 0:
		return failedPrecondition("conversion workspace %s has no commit: commit it before its migration job is created", ws)
	case commit == "":
		// "Defaults to the latest commit" (gcloud's --commit-id).
		j.ConversionWorkspace.CommitId = r.Commits[len(r.Commits)-1].ID
	default:
		found := false
		for _, c := range r.Commits {
			found = found || c.ID == commit
		}
		if !found {
			return apierror.InvalidArgument("migration_job.conversion_workspace.commit_id %q is not a commit of %s", commit, ws)
		}
	}
	return nil
}

var kmsKeyRE = regexp.MustCompile(`^projects/[^/]+/locations/[^/]+/keyRings/[^/]+/cryptoKeys/[^/]+$`)

// hsTable is a table a heterogeneous job migrates: its DRAFT entity and
// SOURCE table, each DRAFT column with the SOURCE column it reads.
type hsTable struct {
	Draft    string // schema.table on the destination
	Schema   string // the source's
	Table    string
	Columns  []string // the destination's
	Reads    []MSRead
	Key      []int // the primary key's column indexes
	Capture  string
	Identity []string // columns whose sequences follow the data
}

// hsPlan is the tables a job migrates: the DRAFT tree's tables of its
// commit that its filter selects and that have a primary key, each with
// its SOURCE table; the caller holds mu.
func (s *Server) hsPlan(j *dmspb.MigrationJob) ([]hsTable, []string, error) {
	r, err := s.workspaceLocked(j.GetConversionWorkspace().GetName())
	if err != nil {
		return nil, nil, err
	}
	var trees *cwTrees
	for _, c := range r.Commits {
		if c.ID == j.GetConversionWorkspace().GetCommitId() {
			trees = &c.Trees
		}
	}
	if trees == nil {
		return nil, nil, failedPrecondition("commit %s of conversion workspace %s no longer exists", j.GetConversionWorkspace().GetCommitId(), r.WS.GetName())
	}
	draft := cloneAll(trees.Draft)
	if f := j.GetFilter(); f != "" {
		if draft, err = aipfilter.List(f, "", draft); err != nil {
			return nil, nil, apierror.InvalidArgument("migration_job.filter: %v", err)
		}
	}
	source := map[string]*dmspb.DatabaseEntity{}
	for _, e := range trees.Source {
		source[strings.ToLower(fullName(e))] = e
	}
	var out []hsTable
	var skipped []string
	for _, d := range draft {
		t := d.GetTable()
		if t == nil {
			continue
		}
		var se *dmspb.DatabaseEntity
		colSrc := map[string]string{}
		for _, m := range d.GetMappings() {
			switch m.GetDraftType() {
			case dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TABLE:
				se = source[strings.ToLower(m.GetSourceEntity())]
			case dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_COLUMN:
				colSrc[m.GetDraftEntity()] = m.GetSourceEntity()
			}
		}
		if se == nil || se.GetTable() == nil {
			continue
		}
		var key []string
		for _, k := range t.GetConstraints() {
			if k.GetType() == "PRIMARY_KEY" {
				key = k.GetTableColumns()
			}
		}
		if len(key) == 0 {
			skipped = append(skipped, fullName(d))
			continue
		}
		srcCols := map[string]*dmspb.ColumnEntity{}
		for _, c := range se.GetTable().GetColumns() {
			srcCols[strings.ToLower(fullName(se)+"."+c.GetName())] = c
		}
		ht := hsTable{Draft: fullName(d), Schema: se.GetParentEntity(), Table: se.GetShortName(), Capture: captureOf(se)}
		for _, c := range t.GetColumns() {
			sc := srcCols[strings.ToLower(colSrc[fullName(d)+"."+c.GetName()])]
			if sc == nil {
				continue
			}
			_, why := pgType(sc)
			ht.Columns = append(ht.Columns, c.GetName())
			ht.Reads = append(ht.Reads, MSRead{Name: sc.GetName(), Type: sc.GetDataType(), Skip: strings.Contains(why, "aren't replicated")})
			if c.GetAutoGenerated() {
				ht.Identity = append(ht.Identity, c.GetName())
			}
		}
		for _, k := range key {
			for i, c := range ht.Columns {
				if c == k {
					ht.Key = append(ht.Key, i)
				}
			}
		}
		if len(ht.Key) != len(key) {
			skipped = append(skipped, fullName(d))
			continue
		}
		out = append(out, ht)
	}
	return out, skipped, nil
}

// captureOf is a SOURCE table's change data capture instance.
func captureOf(e *dmspb.DatabaseEntity) string {
	v, _ := e.GetTable().GetCustomFeatures().AsMap()["captureInstance"].(string)
	return v
}

// hsObject is a heterogeneous job's progress, kept with its database's
// JobObject: the LSN its CDC replicated up to.
type HeteroObject struct {
	LSN string `json:"lsn,omitempty"`
	// Tables are the tables the job migrates, and Skipped those it does
	// not (no primary key).
	Tables  []string `json:"tables,omitempty"`
	Skipped []string `json:"skipped,omitempty"`
	// Rows are the rows the full dump copied.
	Rows int64 `json:"rows,omitempty"`
}

// hsObjectLocked is j's database object; the caller holds mu.
func (s *Server) hsObjectLocked(j *dmspb.MigrationJob) *JobObject {
	v, _ := hsSource(s.profiles[j.GetSource()])
	for _, o := range s.objects[j.GetName()] {
		if o.Hetero != nil {
			return o
		}
	}
	now := s.now()
	o := &JobObject{ID: objectID(j.GetName(), v.Database), Database: v.Database, CreateTime: now, UpdateTime: now, Hetero: &HeteroObject{}}
	s.objects[j.GetName()] = append(s.objects[j.GetName()], o)
	return o
}

// hsVerify runs a heterogeneous job's checks: the source answers, has
// what Google's configure-source-database asks for (snapshot isolation;
// for a continuous job change data capture on the database and on each
// table migrated, and SQL Server Agent running), and the destination
// has the converted tables (applied from the workspace).
func (s *Server) hsVerify(ctx context.Context, jc jobContext) []*dmspb.MigrationJobVerificationError {
	unspecified := dmspb.MigrationJobVerificationError_ERROR_CODE_UNSPECIFIED
	b, err := s.sqlServerSourceBackend()
	if err != nil {
		return []*dmspb.MigrationJobVerificationError{verificationError(unspecified, err.Error(), "")}
	}
	s.mu.Lock()
	tables, _, err := s.hsPlan(jc.job)
	s.mu.Unlock()
	if err != nil {
		return []*dmspb.MigrationJobVerificationError{verificationError(unspecified, err.Error(), "")}
	}
	conn, err := b.OpenSQLServer(ctx, jc.src)
	if err != nil {
		return []*dmspb.MigrationJobVerificationError{connFailure("SQL Server", err)}
	}
	defer conn.Close()
	var out []*dmspb.MigrationJobVerificationError
	pre, err := conn.Prerequisites(ctx)
	if err != nil {
		return []*dmspb.MigrationJobVerificationError{connFailure("its settings", err)}
	}
	continuous := jc.job.GetType() == dmspb.MigrationJob_CONTINUOUS
	if len(tables) == 0 {
		out = append(out, verificationError(unspecified, "The migration job selects no table with a primary key",
			"Database Migration Service migrates only tables that have primary keys: check the job's filter and the workspace's converted tables."))
	}
	if !pre.SnapshotIsolation {
		out = append(out, verificationError(errRDBMS, "Snapshot isolation is not enabled on the source database",
			"ALTER DATABASE "+jc.src.Database+" SET ALLOW_SNAPSHOT_ISOLATION ON;"))
	}
	if pre.DelayedDurability || pre.AcceleratedRecovery {
		out = append(out, verificationError(errRDBMS, "Databases with delayed durability or accelerated database recovery (ADR) enabled aren't supported", ""))
	}
	if continuous {
		if !pre.CDCEnabled {
			out = append(out, verificationError(errRDBMS, "Change data capture is not enabled on the source database",
				"EXEC sys.sp_cdc_enable_db (msdb.dbo.gcloudsql_cdc_enable_db on Cloud SQL for SQL Server)"))
		}
		if pre.AgentKnown && !pre.AgentRunning {
			out = append(out, verificationError(errRDBMS, "SQL Server Agent is not running on the source", "Start SQL Server Agent and make sure it's running at all times."))
		}
		cat, err := conn.Catalog(ctx)
		if err == nil {
			capture := map[string]string{}
			for _, t := range cat.Tables {
				capture[strings.ToLower(msName(t.Schema, t.Name))] = t.CaptureInstance
			}
			var missing []string
			for _, t := range tables {
				if capture[strings.ToLower(msName(t.Schema, t.Table))] == "" {
					missing = append(missing, msName(t.Schema, t.Table))
				}
			}
			if len(missing) > 0 {
				out = append(out, verificationError(errTableDef, "Change data capture is not enabled on tables the job migrates: "+strings.Join(missing, ", "),
					"EXEC sys.sp_cdc_enable_table @source_schema = N'SCHEMA_NAME', @source_name = N'TABLE_NAME', @role_name = NULL"))
			}
		}
	}
	var absent []string
	for _, t := range tables {
		rows, err := s.opts.Backend.QueryTarget(ctx, jc.target, hsDatabase(jc), "SELECT to_regclass("+quoteLiteral(qualifiedName(t.Draft))+") IS NOT NULL")
		if err != nil {
			out = append(out, verificationError(errConnection, "The destination "+jc.target.ID+" cannot be reached", err.Error()))
			break
		}
		if len(rows) == 0 || len(rows[0]) == 0 || rows[0][0] != "t" {
			absent = append(absent, t.Draft)
		}
	}
	if len(absent) > 0 {
		out = append(out, verificationError(unspecified, "The destination does not have the converted tables "+strings.Join(absent, ", "),
			"Apply the conversion workspace to the destination connection profile first."))
	}
	return out
}

// hsDatabase is the destination database a job writes: its destination
// profile's, postgres by default.
func hsDatabase(jc jobContext) string {
	if db := str(jc.dst.GetPostgresql(), "database"); db != "" {
		return db
	}
	return "postgres"
}

func (s *Server) hsBegin(ctx context.Context, jc jobContext, skip bool) (dmspb.MigrationJob_State, dmspb.MigrationJob_Phase, error) {
	if !skip {
		if errs := s.hsVerify(ctx, jc); len(errs) > 0 {
			return dmspb.MigrationJob_STATE_UNSPECIFIED, 0, verificationFailed(errs)
		}
	}
	phase := dmspb.MigrationJob_FULL_DUMP
	s.mu.Lock()
	s.started[jc.name] = s.now()
	if j := s.jobs[jc.name]; j != nil {
		j.Error, j.EndTime = nil, nil
		o := s.hsObjectLocked(j)
		o.Hetero.LSN, o.Hetero.Rows = "", 0
		if c, _ := hsConfigOf(j); c.Source != nil && c.Source.SkipFullDump {
			// Customer-managed: "pulls only new changes", from the CDC
			// start position.
			o.Hetero.LSN, phase = normalLSN(c.Source.CdcStartPosition), dmspb.MigrationJob_CDC
		}
	}
	s.mu.Unlock()
	s.hsRun(jc, phase == dmspb.MigrationJob_FULL_DUMP)
	return dmspb.MigrationJob_RUNNING, phase, nil
}

// hsRun runs a heterogeneous job beside the request: its full dump
// (unless dump is false), then for a continuous job its CDC phase until
// it is stopped.
func (s *Server) hsRun(jc jobContext, dump bool) {
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	if c := s.cancel[jc.name]; c != nil {
		c()
	}
	s.cancel[jc.name] = cancel
	s.mu.Unlock()
	s.background(func() {
		defer cancel()
		err := s.hsMigrate(ctx, jc, dump)
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		cur := s.jobs[jc.name]
		if cur == nil {
			return
		}
		cur.UpdateTime = ts(s.now())
		if err != nil {
			cur.State, cur.Error = dmspb.MigrationJob_FAILED, statusOf(err)
		} else if jc.job.GetType() == dmspb.MigrationJob_ONE_TIME {
			cur.State, cur.Phase, cur.EndTime = dmspb.MigrationJob_COMPLETED, dmspb.MigrationJob_PHASE_UNSPECIFIED, ts(s.now())
		}
		delete(s.cancel, jc.name)
		_ = s.save()
	})
}

// hsWaitRunning waits while a start, resume or restart still holds the
// job (transition sets RUNNING once its step returns).
func (s *Server) hsWaitRunning(ctx context.Context, name string) bool {
	for {
		s.mu.Lock()
		cur := s.jobs[name]
		state := dmspb.MigrationJob_STATE_UNSPECIFIED
		if cur != nil {
			state = cur.State
		}
		s.mu.Unlock()
		switch {
		case state == dmspb.MigrationJob_RUNNING:
			return true
		case !ssStarting(state):
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (s *Server) hsMigrate(ctx context.Context, jc jobContext, dump bool) error {
	b, err := s.sqlServerSourceBackend()
	if err != nil {
		return err
	}
	s.mu.Lock()
	tables, skipped, err := s.hsPlan(jc.job)
	if err == nil {
		if j := s.jobs[jc.name]; j != nil {
			o := s.hsObjectLocked(j)
			o.Hetero.Tables, o.Hetero.Skipped = nil, skipped
			for _, t := range tables {
				o.Hetero.Tables = append(o.Hetero.Tables, t.Draft)
			}
		}
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	conn, err := b.OpenSQLServer(ctx, jc.src)
	if err != nil {
		return fmt.Errorf("the source %s cannot be reached: %w", jc.src.Name, err)
	}
	defer conn.Close()
	db := hsDatabase(jc)
	w := &pgWriter{s: s, ctx: ctx, t: jc.target, db: db}
	if dump {
		lsn, err := conn.MaxLSN(ctx)
		if err != nil {
			return fmt.Errorf("read the source's change data capture position: %w", err)
		}
		var rows int64
		for _, t := range tables {
			if err := w.exec("TRUNCATE " + qualifiedName(t.Draft) + " CASCADE"); err != nil {
				return fmt.Errorf("the full dump of %s: %w", t.Draft, err)
			}
			head := "INSERT INTO " + qualifiedName(t.Draft) + " (" + quoteAll(t.Columns) + ") VALUES "
			err := conn.ReadTable(ctx, t.Schema, t.Table, t.Reads, func(v []*string) error {
				rows++
				return w.add(head, "("+pgValues(v)+")")
			})
			if err == nil {
				err = w.flush()
			}
			if err != nil {
				return fmt.Errorf("the full dump of %s.%s: %w", t.Schema, t.Table, err)
			}
		}
		if err := s.hsSequences(w, tables); err != nil {
			return err
		}
		s.mu.Lock()
		if j := s.jobs[jc.name]; j != nil {
			o := s.hsObjectLocked(j)
			o.Hetero.LSN, o.Hetero.Rows, o.UpdateTime = lsn, rows, s.now()
			if jc.job.GetType() == dmspb.MigrationJob_CONTINUOUS && j.State == dmspb.MigrationJob_RUNNING {
				j.Phase, j.UpdateTime = dmspb.MigrationJob_CDC, ts(s.now())
			}
		}
		_ = s.save()
		s.mu.Unlock()
	}
	if jc.job.GetType() != dmspb.MigrationJob_CONTINUOUS {
		return nil
	}
	if !s.hsWaitRunning(ctx, jc.name) {
		return ctx.Err()
	}
	s.mu.Lock()
	if j := s.jobs[jc.name]; j != nil && j.Phase != dmspb.MigrationJob_CDC && j.State == dmspb.MigrationJob_RUNNING {
		j.Phase = dmspb.MigrationJob_CDC
	}
	s.mu.Unlock()
	for {
		if err := s.hsCDCStep(ctx, conn, w, jc, tables); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.poll()):
		}
	}
}

// hsCDCStep replicates the changes since the job's LSN.
func (s *Server) hsCDCStep(ctx context.Context, conn MSSource, w *pgWriter, jc jobContext, tables []hsTable) error {
	s.mu.Lock()
	var after string
	if j := s.jobs[jc.name]; j != nil {
		after = s.hsObjectLocked(j).Hetero.LSN
	}
	s.mu.Unlock()
	upTo, err := conn.MaxLSN(ctx)
	if err != nil {
		return fmt.Errorf("read the source's change data capture position: %w", err)
	}
	if upTo == "" || normalLSN(upTo) <= normalLSN(after) {
		return nil
	}
	for _, t := range tables {
		if t.Capture == "" {
			continue
		}
		changes, err := conn.Changes(ctx, t.Capture, t.Reads, after, upTo)
		if err != nil {
			return fmt.Errorf("read the changes of %s.%s: %w", t.Schema, t.Table, err)
		}
		var before []*string
		for _, c := range changes {
			switch c.Op {
			case 1:
				err = w.exec("DELETE FROM " + qualifiedName(t.Draft) + " WHERE " + keyMatch(t, c.Values))
			case 2:
				err = w.exec(upsert(t, c.Values))
			case 3:
				before = c.Values
			case 4:
				key := c.Values
				if before != nil {
					key = before
				}
				var sets []string
				for i, col := range t.Columns {
					sets = append(sets, quotePGName(col)+" = "+pgValue(c.Values[i]))
				}
				err = w.exec("UPDATE " + qualifiedName(t.Draft) + " SET " + strings.Join(sets, ", ") + " WHERE " + keyMatch(t, key))
				before = nil
			}
			if err != nil {
				return fmt.Errorf("replicate a change of %s.%s: %w", t.Schema, t.Table, err)
			}
		}
	}
	if err := w.flush(); err != nil {
		return err
	}
	s.mu.Lock()
	if j := s.jobs[jc.name]; j != nil {
		o := s.hsObjectLocked(j)
		o.Hetero.LSN, o.UpdateTime = normalLSN(upTo), s.now()
	}
	_ = s.save()
	s.mu.Unlock()
	return nil
}

// hsSequences moves each identity column's sequence past the column's
// largest value, so the destination's own inserts follow the data.
func (s *Server) hsSequences(w *pgWriter, tables []hsTable) error {
	for _, t := range tables {
		for _, c := range t.Identity {
			q := qualifiedName(t.Draft)
			if err := w.exec("SELECT setval(pg_get_serial_sequence(" + quoteLiteral(q) + ", " + quoteLiteral(c) + "), coalesce((SELECT max(" +
				quotePGName(c) + ") FROM " + q + "), 0) + 1, false)"); err != nil {
				return fmt.Errorf("the identity of %s.%s: %w", t.Draft, c, err)
			}
		}
	}
	return w.flush()
}

func keyMatch(t hsTable, v []*string) string {
	var parts []string
	for _, i := range t.Key {
		parts = append(parts, quotePGName(t.Columns[i])+" = "+pgValue(v[i]))
	}
	return strings.Join(parts, " AND ")
}

func upsert(t hsTable, v []*string) string {
	var keys, sets []string
	for _, i := range t.Key {
		keys = append(keys, quotePGName(t.Columns[i]))
	}
	for _, c := range t.Columns {
		sets = append(sets, quotePGName(c)+" = EXCLUDED."+quotePGName(c))
	}
	return "INSERT INTO " + qualifiedName(t.Draft) + " (" + quoteAll(t.Columns) + ") VALUES (" + pgValues(v) + ") ON CONFLICT (" +
		strings.Join(keys, ", ") + ") DO UPDATE SET " + strings.Join(sets, ", ")
}

func pgValue(v *string) string {
	if v == nil {
		return "NULL"
	}
	return quoteLiteral(*v)
}

func pgValues(v []*string) string {
	out := make([]string, len(v))
	for i, x := range v {
		out[i] = pgValue(x)
	}
	return strings.Join(out, ", ")
}

// pgWriter batches statements into a destination database.
type pgWriter struct {
	s     *Server
	ctx   context.Context
	t     Target
	db    string
	buf   strings.Builder
	head  string
	rows  int
	stmts []string
}

// batchBytes is a batch's size before it is sent.
const batchBytes = 256 << 10

// add adds a row to a multi-row INSERT of head.
func (w *pgWriter) add(head, row string) error {
	if w.head != head || w.buf.Len() > batchBytes {
		if err := w.flushRows(); err != nil {
			return err
		}
		w.head = head
	}
	if w.rows > 0 {
		w.buf.WriteString(",\n")
	}
	w.buf.WriteString(row)
	w.rows++
	return nil
}

func (w *pgWriter) flushRows() error {
	if w.rows == 0 {
		return nil
	}
	stmt := w.head + w.buf.String()
	w.buf.Reset()
	w.rows = 0
	w.stmts = append(w.stmts, stmt)
	return w.send(false)
}

// exec queues one statement.
func (w *pgWriter) exec(stmt string) error {
	if err := w.flushRows(); err != nil {
		return err
	}
	w.stmts = append(w.stmts, stmt)
	return w.send(false)
}

func (w *pgWriter) flush() error {
	if err := w.flushRows(); err != nil {
		return err
	}
	return w.send(true)
}

// send runs the queued statements, in one transaction, once they are
// large enough or when all is true.
func (w *pgWriter) send(all bool) error {
	n := 0
	for _, s := range w.stmts {
		n += len(s)
	}
	if len(w.stmts) == 0 || !all && n < batchBytes {
		return nil
	}
	script := "BEGIN;\n" + strings.Join(w.stmts, ";\n") + ";\nCOMMIT;\n"
	w.stmts = nil
	if x, ok := w.s.opts.Backend.(TargetExecer); ok {
		return x.ExecTarget(w.ctx, w.t, w.db, script)
	}
	_, err := w.s.opts.Backend.QueryTarget(w.ctx, w.t, w.db, script)
	return err
}

// hsPromote ends a heterogeneous job's replication: its runner stops and
// the destination's identity sequences follow the data.
func (s *Server) hsPromote(ctx context.Context, jc jobContext) error {
	s.stopRunner(jc.name)
	s.mu.Lock()
	tables, _, err := s.hsPlan(jc.job)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	w := &pgWriter{s: s, ctx: ctx, t: jc.target, db: hsDatabase(jc)}
	return s.hsSequences(w, tables)
}

// HeteroJob is a heterogeneous job's progress as the console shows it.
type HeteroJob struct {
	Workspace, Commit, Filter, Database string
	LSN                                 string
	Tables, Skipped                     []string
	Rows                                int64
}

// HeteroJobOf is job's heterogeneous progress; ok is false for other jobs.
func (s *Server) HeteroJobOf(job string) (HeteroJob, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[job]
	if j == nil || !s.isHeteroJob(j) {
		return HeteroJob{}, false
	}
	v, _ := hsSource(s.profiles[j.GetSource()])
	out := HeteroJob{Workspace: j.GetConversionWorkspace().GetName(), Commit: j.GetConversionWorkspace().GetCommitId(), Filter: j.GetFilter(), Database: v.Database}
	for _, o := range s.objects[job] {
		if o.Hetero != nil {
			out.LSN, out.Tables, out.Skipped, out.Rows = o.Hetero.LSN, o.Hetero.Tables, o.Hetero.Skipped, o.Hetero.Rows
		}
	}
	return out, true
}

// SetHeteroConfig sets a job's sqlserverToPostgresConfig from its JSON
// form (the console's Create migration job).
func SetHeteroConfig(j *dmspb.MigrationJob, v map[string]any) error {
	return setOverlayField(j, "sqlserverToPostgresConfig", v)
}

// HeteroSource is a SQL Server profile of a heterogeneous migration's
// source: at a host, or a Cloud SQL for SQL Server instance.
func HeteroSource(p *dmspb.ConnectionProfile) (host string, port int, database, instance string, ok bool) {
	v, ok := hsSource(p)
	if !ok {
		return "", 0, "", "", false
	}
	return v.Host, v.Port, v.Database, v.CloudSQLID, true
}

// HeteroConfig is a job's sqlserverToPostgresConfig as the console shows
// it, its defaults filled in (the REST reference's).
func HeteroConfig(j *dmspb.MigrationJob) (skipFullDump bool, cdcStart string, fullDumpConns, cdcConns, destConns int, timeout string) {
	c, _ := hsConfigOf(j)
	fullDumpConns, cdcConns, destConns, timeout = 50, 5, 128, "30s"
	if sc := c.Source; sc != nil {
		skipFullDump, cdcStart = sc.SkipFullDump, sc.CdcStartPosition
		if sc.MaxConcurrentFullDumpConnections != 0 {
			fullDumpConns = sc.MaxConcurrentFullDumpConnections
		}
		if sc.MaxConcurrentCdcConnections != 0 {
			cdcConns = sc.MaxConcurrentCdcConnections
		}
	}
	if d := c.Destination; d != nil {
		if d.MaxConcurrentConnections != 0 {
			destConns = d.MaxConcurrentConnections
		}
		if d.TransactionTimeout != "" {
			timeout = d.TransactionTimeout
		}
	}
	return
}
