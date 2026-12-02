package sqladmin

// Read replicas (#1330): a replica is a created instance whose server
// replicates from its primary, by the engine's own replication: streaming
// replication from a pg_basebackup for PostgreSQL, GTID replication for
// MySQL. The replication itself is set up by the server's manifest and
// the provisioner (internal/components.CloudSQLReplicaBackend); here are
// the primary's side, promotion, and pausing.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// ReplicaUser is the replication user a replica connects as.
const ReplicaUser = "cloudsqlreplica"

// replicator is an Engine that can be a replication source and a replica.
type replicator interface {
	// PrepareReplicationSource makes the server a source a replica can
	// replicate from as ReplicaUser with password.
	PrepareReplicationSource(ctx context.Context, password string) error
	// Promote makes a replica a standalone, writable primary.
	Promote(ctx context.Context) error
	// PauseReplication stops (pause) or starts applying the primary's changes.
	PauseReplication(ctx context.Context, pause bool) error
}

func newReplicationPassword() string {
	b := make([]byte, 12) // MySQL takes at most 32 characters
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// PrepareReplicationSource creates the replication role and lets it
// connect for replication; wal_level is already replica, PostgreSQL's
// default.
func (p *Postgres) PrepareReplicationSource(ctx context.Context, password string) error {
	ctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	c, err := p.conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close(context.Background())
	var exists bool
	if err := c.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)", ReplicaUser).Scan(&exists); err != nil {
		return pgError(err)
	}
	verb := "CREATE"
	if exists {
		verb = "ALTER"
	}
	if _, err := c.Exec(ctx, verb+" ROLE "+ReplicaUser+" WITH REPLICATION LOGIN PASSWORD "+quotePGString(password)); err != nil {
		return pgError(err)
	}
	var hbaFile, hba string
	if err := c.QueryRow(ctx, "SHOW hba_file").Scan(&hbaFile); err != nil {
		return pgError(err)
	}
	if err := c.QueryRow(ctx, "SELECT pg_read_file($1)", hbaFile).Scan(&hba); err != nil {
		return pgError(err)
	}
	const line = "host replication " + ReplicaUser + " all trust"
	if !strings.Contains(hba, line) {
		// The server trusts every connection (docs/cloudsql.md); a
		// replication connection is matched only by a "replication" line.
		if _, err := c.Exec(ctx, "COPY (SELECT "+quotePGString(line)+") TO PROGRAM "+
			quotePGString("cat >> "+hbaFile)); err != nil {
			return pgError(err)
		}
		if _, err := c.Exec(ctx, "SELECT pg_reload_conf()"); err != nil {
			return pgError(err)
		}
	}
	return nil
}

// Promote ends recovery: the standby becomes a primary.
func (p *Postgres) Promote(ctx context.Context) error {
	if p.Logical {
		return p.promoteLogical(ctx)
	}
	if pgBefore12(p.Version) {
		return p.promoteBefore12(ctx)
	}
	return p.exec(ctx, "SELECT pg_promote(true, 60)")
}

// promoteBefore12 ends recovery on a PostgreSQL before 12 (#1524), which
// has no pg_promote(): pg_ctl promote, run by the server itself, as the
// recovery.conf pg_basebackup -R wrote names no trigger file; then it
// waits, as pg_promote(true, 60) does, for recovery to end (9.6's pg_ctl
// promote does not wait).
func (p *Postgres) promoteBefore12(ctx context.Context) error {
	dir, err := p.queryText(ctx, "SELECT current_setting('data_directory')")
	if err != nil {
		return err
	}
	// COPY's program is a literal: the directory is quoted for the shell,
	// then the command for SQL.
	cmd := "pg_ctl promote -D '" + strings.ReplaceAll(dir, "'", `'\''`) + "'"
	if err := p.exec(ctx, "COPY (SELECT 1) TO PROGRAM "+quotePGString(cmd)); err != nil {
		return err
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		rec, err := p.queryText(ctx, "SELECT pg_is_in_recovery()::text")
		if err == nil && rec == "false" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the server is still in recovery 60s after pg_ctl promote (%v)", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// PauseReplication pauses or resumes replay of the primary's WAL.
func (p *Postgres) PauseReplication(ctx context.Context, pause bool) error {
	if p.Logical {
		return p.pauseLogical(ctx, pause)
	}
	if pause {
		return p.exec(ctx, "SELECT pg_"+p.walWord()+"_replay_pause()")
	}
	return p.exec(ctx, "SELECT pg_"+p.walWord()+"_replay_resume()")
}

// replicaPrivileges are the replication user's.
const replicaPrivileges = "REPLICATION SLAVE, REPLICATION CLIENT, SELECT, RELOAD, SHOW VIEW, TRIGGER, EVENT, PROCESS"

// PrepareReplicationSource turns GTIDs on, by MySQL's online procedure,
// as every Cloud SQL for MySQL instance has them, and creates the
// replication user.
func (m *MySQL) PrepareReplicationSource(ctx context.Context, password string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	db, err := m.db()
	if err != nil {
		return err
	}
	defer db.Close()
	var mode string
	if err := db.QueryRowContext(ctx, "SELECT @@GLOBAL.gtid_mode").Scan(&mode); err != nil {
		return myError(err)
	}
	if mode != "ON" {
		steps := []string{"SET PERSIST enforce_gtid_consistency = ON"}
		order := []string{"OFF", "OFF_PERMISSIVE", "ON_PERMISSIVE", "ON"}
		at := 0
		for i, o := range order {
			if o == mode {
				at = i
			}
		}
		for _, o := range order[at+1:] {
			steps = append(steps, "SET PERSIST gtid_mode = "+o)
		}
		for _, st := range steps {
			if strings.HasSuffix(st, "= ON") && strings.Contains(st, "gtid_mode") {
				// Every anonymous transaction must have ended first.
				for {
					var n int
					if err := db.QueryRowContext(ctx, "SELECT VARIABLE_VALUE FROM performance_schema.global_status "+
						"WHERE VARIABLE_NAME = 'ONGOING_ANONYMOUS_TRANSACTION_COUNT'").Scan(&n); err != nil || n == 0 {
						break
					}
					select {
					case <-ctx.Done():
						return Errorf(http.StatusConflict, "transactions without GTIDs are still running on the primary")
					case <-time.After(200 * time.Millisecond):
					}
				}
			}
			if _, err := db.ExecContext(ctx, st); err != nil {
				return myError(err)
			}
		}
	}
	for _, st := range mysqlUpsertUser(m.Version, ReplicaUser, password, replicaPrivileges) {
		if _, err := db.ExecContext(ctx, st); err != nil {
			return myError(err)
		}
	}
	return nil
}

// Promote stops replication, forgets the source, and makes the server
// writable, across restarts.
func (m *MySQL) Promote(ctx context.Context) error {
	if err := m.exec(ctx, "STOP REPLICA", "RESET REPLICA ALL", "SET PERSIST super_read_only = OFF", "SET PERSIST read_only = OFF"); err != nil {
		return err
	}
	// The stored procedures demoteMaster with skipReplicationSetup
	// installed are removed, as Cloud SQL removes them (#1614), outside the
	// binary log: Cloud SQL's own housekeeping gives the instance no GTIDs,
	// which a later demoteMaster's consistency check would count against it.
	return m.execUnlogged(ctx, dropDemoteProceduresStmts()...)
}

// PauseReplication stops or starts the replica's threads.
func (m *MySQL) PauseReplication(ctx context.Context, pause bool) error {
	if pause {
		return m.exec(ctx, "STOP REPLICA")
	}
	return m.exec(ctx, "START REPLICA")
}

// masterName is name of a masterInstanceName, which may be "project:name".
func masterName(project, v string) (string, error) {
	_, n := masterRef(project, v)
	return n, nil
}

// masterRef is the project and name of a masterInstanceName: "project:name",
// or a name of project. A replica's primary may be in another project
// (#1524): the replica is created in the request's project, and replicates
// from the instance masterInstanceName names. Google documents neither the
// form nor cross-project replicas (re-read 2026-12-01: create-replica,
// replication); the API answers masterInstanceName as "project:name".
func masterRef(project, v string) (string, string) {
	if p, n, ok := strings.Cut(v, ":"); ok {
		return p, n
	}
	return project, v
}

// masterProject is the project of spec's primary.
func (s Spec) masterProject() string {
	if s.MasterProject != "" {
		return s.MasterProject
	}
	return s.Project
}

// prepareReplica checks a replica insert against its primary and fills
// spec from it: the replica runs the primary's version, with its root.
func (s *Server) prepareReplica(ctx context.Context, project string, b instanceBody, spec *Spec) error {
	if b.FailoverReplica != nil {
		return legacyFailoverErr()
	}
	if m, err := masterName(project, b.MasterInstanceName); err == nil && s.sqlServerReplica(project, m) {
		return s.prepareMSReplica(ctx, project, m, b, spec)
	}
	if b.ReplicaConfiguration != nil {
		var rc struct {
			FailoverTarget bool            `json:"failoverTarget"`
			Mysql          json.RawMessage `json:"mysqlReplicaConfiguration"`
			Cascadable     bool            `json:"cascadableReplica"`
		}
		_ = json.Unmarshal(*b.ReplicaConfiguration, &rc)
		if rc.FailoverTarget {
			return legacyFailoverErr()
		}
		if rc.Cascadable {
			return unimplemented("cascadableReplica", "it is SQL Server's setting; a MySQL or PostgreSQL replica of a replica "+
				"is created with masterInstanceName naming the replica")
		}
	}
	if mp, master := masterRef(project, b.MasterInstanceName); s.sourceNamed(mp, master) != nil {
		return s.prepareExternalReplica(b, s.sourceNamed(mp, master), spec)
	}
	if b.ReplicaConfiguration != nil {
		var rc struct {
			Mysql json.RawMessage `json:"mysqlReplicaConfiguration"`
		}
		_ = json.Unmarshal(*b.ReplicaConfiguration, &rc)
		if len(rc.Mysql) > 0 {
			return Errorf(http.StatusBadRequest, "Invalid request: mysqlReplicaConfiguration is for a replica of a source representation instance "+
				"(ON_PREMISES_INSTANCE); %s is not one.", b.MasterInstanceName)
		}
	}
	if b.InstanceType != "" && b.InstanceType != "READ_REPLICA_INSTANCE" && b.InstanceType != readPoolType {
		return Errorf(http.StatusBadRequest, "Invalid request: an instance with masterInstanceName must have instanceType READ_REPLICA_INSTANCE or READ_POOL_INSTANCE.")
	}
	mproj, master := masterRef(project, b.MasterInstanceName)
	s.emu.RLock()
	pe := s.engineLocked(master)
	pc := s.writes.byName[master]
	s.emu.RUnlock()
	if pe == nil || (pc != nil && pc.spec.Project != mproj) {
		return Errorf(http.StatusNotFound, "The Cloud SQL instance does not exist.")
	}
	if pc != nil && pc.state != "RUNNABLE" {
		return Errorf(http.StatusConflict, "Operation failed because the primary instance is %s.", pc.state)
	}
	// A read pool replicates to no other instance (#1524): "This
	// includes cascading replicas or other read pools" (about-read-pools).
	if pc != nil && pc.spec.ReadPool() {
		return poolErr("%s is a read pool, which can't replicate to another instance: a read replica or a read pool replicates from a primary instance.", master)
	}
	if pc != nil {
		if err := checkEnforcementReplica(pc.spec); err != nil {
			return err
		}
	}
	// A cascading replica (#1381): its primary is itself a replica, and
	// it replicates from that replica, as Cloud SQL's do.
	cascading := pc != nil && pc.spec.MasterInstanceName != ""
	if cascading && b.InstanceType == readPoolType {
		return poolErr("%s is a read replica; a read pool replicates directly from the primary instance and can't be a cascading replica.", master)
	}
	if cascading {
		if d := s.replicaDepthLocked(mproj, master); d >= maxReplicaDepth {
			return Errorf(http.StatusBadRequest, "Invalid request: %s is already at level %d of its replication chain; "+
				"Cloud SQL allows at most %d levels of cascading replicas.", master, d, maxReplicaDepth)
		}
	}
	if spec.DatabaseVersion == "" {
		spec.DatabaseVersion = pe.DatabaseVersion()
	}
	if spec.DatabaseVersion != pe.DatabaseVersion() {
		return Errorf(http.StatusBadRequest, "Invalid request: a read replica runs its primary's databaseVersion, %s.", pe.DatabaseVersion())
	}
	r, ok := pe.(replicator)
	if !ok {
		return unimplemented("a replica of "+master, "its server cannot be a replication source")
	}
	spec.MasterInstanceName = master
	spec.MasterUp = pc == nil
	// A replica of a replica of `up`'s server (#1524) has that server's
	// data and users, as its primary does.
	spec.UpData = pc != nil && pc.spec.UpUsers()
	spec.MasterProject = ""
	if pc != nil && mproj != project {
		spec.MasterProject = mproj
	}
	if b.Region == "" && pc != nil {
		// A replica is in its primary's region unless it is given one.
		spec.Region = pc.spec.Region
	}
	if spec.Tier == "" {
		spec.Tier = "db-custom-1-3840"
		if pc != nil {
			spec.Tier = pc.spec.Tier
		}
	}
	if m, ok := pe.(*MySQL); ok {
		// The replica's data, users included, are the primary's.
		spec.RootPassword = m.RootPassword
	}
	// The replication user is one per source: a source that already has
	// replicas keeps its password, so a replica (or a read pool node)
	// that reconnects, or one started later, still signs in.
	spec.ReplicationPassword = s.sourcePassword(mproj, master)
	if spec.ReplicationPassword == "" {
		spec.ReplicationPassword = newReplicationPassword()
	}
	var err error
	if cascading {
		if c, ok := pe.(cascader); ok {
			err = c.PrepareCascadingSource(ctx, spec.ReplicationPassword)
		} else {
			err = unimplemented("a replica of "+master, "its server cannot be a cascading replication source")
		}
	} else {
		err = r.PrepareReplicationSource(ctx, spec.ReplicationPassword)
	}
	if err != nil {
		return fmt.Errorf("prepare %s as a replication source: %w", master, err)
	}
	return nil
}

// maxReplicaDepth is how many levels of replicas Cloud SQL allows under a
// primary: "up to four levels of replicas" (cascading replicas,
// docs.cloud.google.com/sql/docs/mysql/replication/create-replica).
const maxReplicaDepth = 4

// replicaDepthLocked is name's level in its replication chain: 0 for a
// primary, 1 for its replica, and so on. Called with emu held.
func (s *Server) replicaDepthLocked(project, name string) int {
	d := 0
	for i := 0; i < 16; i++ {
		c := s.writes.byName[name]
		if c == nil || c.spec.Project != project || c.spec.MasterInstanceName == "" {
			return d
		}
		d++
		name, project = c.spec.MasterInstanceName, c.spec.masterProject()
	}
	return d
}

// cascader is an Engine that, while a replica, can be the source of a
// replica of its own.
type cascader interface {
	// PrepareCascadingSource lets a replica of this replica connect as
	// ReplicaUser with password, writing nothing to the replication
	// stream: the replica's data stays its primary's.
	PrepareCascadingSource(ctx context.Context, password string) error
}

// PrepareCascadingSource checks a standby can be a source. Its
// replication role and pg_hba.conf line are its primary's, copied by
// pg_basebackup; a standby cannot write its own, and needs none, since a
// replication connection is trusted.
func (p *Postgres) PrepareCascadingSource(ctx context.Context, _ string) error {
	ctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	c, err := p.conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close(context.Background())
	var exists bool
	if err := c.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1 AND rolreplication)", ReplicaUser).Scan(&exists); err != nil {
		return pgError(err)
	}
	if !exists {
		return Errorf(http.StatusConflict, "the replica has no replication role %s yet", ReplicaUser)
	}
	return nil
}

// PrepareCascadingSource creates the replication user on a MySQL replica
// with its binary log off for the session, so the account is the
// replica's alone and adds no GTID of its own to the stream its replicas
// apply (an errant transaction, in MySQL's words). A replica logs the
// transactions it applies (log_replica_updates, on by default since 8.0),
// which is what its replicas replicate.
func (m *MySQL) PrepareCascadingSource(ctx context.Context, password string) error {
	ctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	db, err := m.db()
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return myError(err)
	}
	defer conn.Close()
	stmts := append([]string{"SET SESSION sql_log_bin = 0", "SET GLOBAL super_read_only = OFF"},
		mysqlUpsertUser(m.Version, ReplicaUser, password, replicaPrivileges)...)
	for _, st := range append(stmts, "SET GLOBAL super_read_only = ON") {
		if _, err := conn.ExecContext(ctx, MySQLDialect(m.Version, st)); err != nil {
			_, _ = conn.ExecContext(ctx, MySQLDialect(m.Version, "SET GLOBAL super_read_only = ON"))
			return myError(err)
		}
	}
	return nil
}

// replicaNames are the created replicas of name. Called with emu held.
func (s *Server) replicaNamesLocked(project, name string) []string {
	var out []string
	if s.writes == nil {
		return nil
	}
	for n, c := range s.writes.byName {
		if c.spec.masterProject() == project && c.spec.MasterInstanceName == name {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// replicaVerb is promoteReplica, stopReplica and startReplica.
func (s *Server) replicaVerb(base, project, name, verb string) (any, error) {
	c, err := s.createdFor(project, name, "instances."+verb)
	if err != nil {
		return nil, err
	}
	s.emu.Lock()
	if c.spec.MasterInstanceName == "" {
		s.emu.Unlock()
		return nil, Errorf(http.StatusBadRequest, "The instance is not a read replica.")
	}
	if c.state != "RUNNABLE" {
		st := c.state
		s.emu.Unlock()
		return nil, Errorf(http.StatusConflict, "Operation failed because another operation was already in progress (the instance is %s).", st)
	}
	if c.spec.AwaitingPrimary {
		why := awaitingWhy(c.spec)
		s.emu.Unlock()
		return nil, unimplemented("instances."+verb+" on a replica waiting for its primary's major version upgrade", why)
	}
	s.emu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var opType string
	if IsSQLServer(c.spec.DatabaseVersion) {
		// A SQL Server replica restores its primary's log backups (#1916):
		// stopping it stops the restores, and promoting it recovers its
		// databases.
		switch verb {
		case "promoteReplica":
			opType = "PROMOTE_REPLICA"
			s.mslog.mu.Lock()
			err = s.msPromote(ctx, name)
			s.mslog.mu.Unlock()
		case "stopReplica":
			opType = "STOP_REPLICA"
		case "startReplica":
			opType = "START_REPLICA"
		}
		if err != nil {
			return nil, err
		}
		s.emu.Lock()
		switch verb {
		case "promoteReplica":
			c.spec.MasterInstanceName, c.spec.ReplicationStopped, c.spec.MSCascadable = "", false, false
			// "Promoted replicas are automatically configured with backups"
			// (SQL Server's replication/manage-replicas, read 2026-11-28).
			c.spec.BackupEnabled = true
		case "stopReplica":
			c.spec.ReplicationStopped = true
		case "startReplica":
			c.spec.ReplicationStopped = false
		}
		err = s.saveLocked()
		s.emu.Unlock()
		if err != nil {
			return nil, err
		}
		return s.done(base, project, c.engine, opType, name), nil
	}
	r, ok := c.engine.(replicator)
	if !ok {
		return nil, unimplemented("instances."+verb, "this server cannot be a replica")
	}
	switch verb {
	case "promoteReplica":
		opType = "PROMOTE_REPLICA"
		err = r.Promote(ctx)
		if pg, ok := r.(*Postgres); ok && err == nil {
			s.emu.RLock()
			regional := c.spec.Regional()
			s.emu.RUnlock()
			err = clearInheritedSyncStandby(ctx, pg, regional)
		}
	case "stopReplica":
		opType = "STOP_REPLICA"
		err = r.PauseReplication(ctx, true)
	case "startReplica":
		opType = "START_REPLICA"
		err = r.PauseReplication(ctx, false)
	}
	if err != nil {
		return nil, err
	}
	s.emu.Lock()
	switch verb {
	case "promoteReplica":
		// A promoted DR replica is no longer one (#1614).
		s.dropDRLocked(c.spec)
		c.spec.Seeded = false
		// MasterUp stays: it says whose users the data has.
		c.spec.MasterInstanceName, c.spec.ReplicationPassword, c.spec.ReplicationStopped = "", "", false
		c.spec.External, c.spec.ExternalSyncStarted = nil, false
	case "stopReplica":
		c.spec.ReplicationStopped = true
	case "startReplica":
		c.spec.ReplicationStopped = false
	}
	err = s.saveLocked()
	s.emu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.done(base, project, c.engine, opType, name), nil
}

// walWord is what the server's WAL functions are named after: xlog before
// PostgreSQL 10 (pg_xlog_replay_pause), wal since.
func (p *Postgres) walWord() string {
	if p.Version == "POSTGRES_9_6" {
		return "xlog"
	}
	return "wal"
}

// sourcePassword is the replication password master's replicas already
// sign in with, or "" when it has none.
func (s *Server) sourcePassword(project, master string) string {
	s.emu.RLock()
	defer s.emu.RUnlock()
	for _, c := range s.writes.byName {
		if c.spec.Project == project && c.spec.MasterInstanceName == master && c.spec.ReplicationPassword != "" {
			return c.spec.ReplicationPassword
		}
	}
	return ""
}
