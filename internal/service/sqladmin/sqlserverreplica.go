package sqladmin

// SQL Server's read replicas, high availability and major version
// upgrades (#1916). A replica's databases are restored from its primary's
// log chain (sqlserverlog.go); here are the API's checks, seeding,
// promotion, and the upgrade.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
)

var _ msServer = (*SQLServer)(nil)

// msMaxReplicas is how many read replicas a SQL Server primary may have:
// "You can create up to 8 read replicas for a single primary instance"
// (replication, read 2026-11-28; create-replica says 7, and the overview
// and the replication page say 8).
const msMaxReplicas = 8

// msReplicaVersion is whether version can have read replicas: "SQL Server
// 2017 Enterprise, SQL Server 2019 Enterprise, SQL Server 2022 Enterprise"
// (replication, read 2026-11-28).
func msReplicaVersion(version string) bool {
	switch version {
	case "SQLSERVER_2017_ENTERPRISE", "SQLSERVER_2019_ENTERPRISE", "SQLSERVER_2022_ENTERPRISE":
		return true
	}
	return false
}

// prepareMSReplica checks the insert of a read replica of master, a SQL
// Server instance, and fills spec from it.
func (s *Server) prepareMSReplica(ctx context.Context, project, master string, b instanceBody, spec *Spec) error {
	var rc struct {
		FailoverTarget bool            `json:"failoverTarget"`
		Cascadable     bool            `json:"cascadableReplica"`
		Mysql          json.RawMessage `json:"mysqlReplicaConfiguration"`
	}
	if b.ReplicaConfiguration != nil {
		_ = json.Unmarshal(*b.ReplicaConfiguration, &rc)
	}
	if rc.FailoverTarget {
		return legacyFailoverErr()
	}
	if len(rc.Mysql) > 0 {
		return Errorf(http.StatusBadRequest, "Invalid request: mysqlReplicaConfiguration is for a MySQL replica; %s runs SQL Server.", master)
	}
	// A read pool's nodes are read replicas too (#2345, readpool.go).
	pool := b.InstanceType == readPoolType
	if b.InstanceType != "" && b.InstanceType != readReplicaType && !pool {
		return Errorf(http.StatusBadRequest, "Invalid request: an instance with masterInstanceName must have instanceType READ_REPLICA_INSTANCE or READ_POOL_INSTANCE.")
	}
	if pool && rc.Cascadable {
		return poolErr("a read pool can't be a cascadable replica: it replicates directly from its primary and has no replicas.")
	}
	s.emu.RLock()
	pc := s.writes.byName[master]
	var pspec Spec
	var pstate string
	depth := 0
	siblings := 0
	var poolLimit error
	if pc != nil {
		pspec, pstate = pc.spec, pc.state
		depth = s.replicaDepthLocked(project, master)
		siblings = len(s.replicaNamesLocked(project, master))
		if !pool {
			poolLimit = s.msPoolReplicaLocked(project, master, rc.Cascadable)
		}
	}
	s.emu.RUnlock()
	if pc == nil || pspec.Project != project {
		return Errorf(http.StatusNotFound, "The Cloud SQL instance does not exist.")
	}
	if pstate != "RUNNABLE" {
		return Errorf(http.StatusConflict, "Operation failed because the primary instance is %s.", pstate)
	}
	if !msReplicaVersion(pspec.DatabaseVersion) {
		return Errorf(http.StatusBadRequest, "Invalid request: read replicas are supported for SQL Server 2017 Enterprise, SQL Server 2019 "+
			"Enterprise and SQL Server 2022 Enterprise; %s is %s.", master, pspec.DatabaseVersion)
	}
	if spec.DatabaseVersion == "" {
		spec.DatabaseVersion = pspec.DatabaseVersion
	}
	if spec.DatabaseVersion != pspec.DatabaseVersion {
		return Errorf(http.StatusBadRequest, "Invalid request: a read replica runs its primary's databaseVersion, %s.", pspec.DatabaseVersion)
	}
	if poolLimit != nil {
		return poolLimit
	}
	// A pool's nodes are counted with the primary's replicas
	// (checkMSReadPoolLocked).
	if siblings >= msMaxReplicas && !pool {
		return Errorf(http.StatusBadRequest, "Invalid request: %s already has %d read replicas, the most a primary instance can have.", master, siblings)
	}
	region := b.Region
	if region == "" {
		region = pspec.region()
	}
	if pspec.MasterInstanceName != "" {
		// A cascading replica: "A cascadable replica is a SQL Server cross
		// region replica that supports replica(s) under it", on the Cloud SQL
		// Enterprise Plus edition (replication/create-replica, read
		// 2026-11-28), up to four levels including the primary.
		if !pspec.MSCascadable {
			return Errorf(http.StatusBadRequest, "Invalid request: %s is a read replica that is not cascadable "+
				"(replicaConfiguration.cascadableReplica); only a cascadable replica can have replicas.", master)
		}
		if depth >= maxReplicaDepth-1 {
			return Errorf(http.StatusBadRequest, "Invalid request: %s is already at level %d of its replication chain; "+
				"Cloud SQL allows up to four levels of replicas, including the primary.", master, depth+1)
		}
	}
	if rc.Cascadable {
		if !isEnterprisePlus(pspec.Settings) {
			return Errorf(http.StatusBadRequest, "Invalid request: a cascadable replica needs a primary on the Cloud SQL Enterprise Plus edition; "+
				"%s is not.", master)
		}
		if region == pspec.region() {
			return Errorf(http.StatusBadRequest, "Invalid request: a cascadable replica is a cross-region replica: its region must "+
				"differ from its primary's (%s).", pspec.region())
		}
		spec.MSCascadable = true
	}
	m, _, _, _, err := s.msOf(master)
	if err != nil {
		return err
	}
	if bad, err := m.ReplicaIneligible(ctx); err != nil {
		return err
	} else if len(bad) > 0 {
		return Errorf(http.StatusBadRequest, "Instance is not eligible for replica creation. Its databases may not be single-user, offline, "+
			"read-only, auto-close, a distribution database, published by transactional replication or a database snapshot: %s.",
			strings.Join(bad, "; "))
	}
	spec.MasterInstanceName = master
	if b.Region == "" {
		spec.Region = pspec.Region
	}
	if spec.Tier == "" {
		spec.Tier = pspec.Tier
	}
	// The replica's logins, the sqlserver user's included, are the
	// primary's, copied as it is seeded; its own sa password is new.
	spec.RootPassword = ""
	spec.SAPassword = NewSAPassword()
	return nil
}

// msSeedReplica gives a new SQL Server replica its primary's databases:
// a cycle of the root primary's chain with a new copy-only base of each
// database, which the replica is restored from.
func (s *Server) msSeedReplica(ctx context.Context, name string) error {
	s.emu.Lock()
	root := s.msRootLocked(name)
	if s.mslog.seeding == nil {
		s.mslog.seeding = map[string]bool{}
	}
	s.mslog.seeding[name] = true
	s.emu.Unlock()
	err := s.msLogCycle(ctx, root, true)
	s.emu.Lock()
	delete(s.mslog.seeding, name)
	s.emu.Unlock()
	if err != nil {
		return err
	}
	s.mslog.mu.Lock()
	c, err := s.loadMSChain(root)
	s.mslog.mu.Unlock()
	if err != nil {
		return err
	}
	if c == nil || c.ReplicaLogins == nil {
		return fmt.Errorf("the replica was not seeded from %s", root)
	}
	s.emu.RLock()
	targets := s.msTargetsLocked(name)
	s.emu.RUnlock()
	for _, t := range targets {
		// Each of a read pool's nodes (#2345).
		if _, ok := c.ReplicaLogins[t]; !ok {
			return fmt.Errorf("%s was not seeded from %s", t, root)
		}
	}
	return nil
}

// msPromote makes a SQL Server replica a primary: each database it
// restored is recovered, and writable.
func (s *Server) msPromote(ctx context.Context, name string) error {
	m, _, _, spec, err := s.msOf(name)
	if err != nil {
		return err
	}
	dbs, err := m.ListDatabases(ctx)
	if err != nil {
		return err
	}
	for _, d := range dbs {
		if err := m.RestoreDatabase(ctx, d.Name, "", BAKRestore{RecoveryOnly: true, KillSessions: true}); err != nil {
			return fmt.Errorf("recover %s: %w", d.Name, err)
		}
	}
	return m.Setup(ctx, "", spec.Flags)
}

// msEditionRank orders SQL Server's editions, as an upgrade may only go
// up: Express, Web, Standard, Enterprise.
var msEditionRank = map[string]int{"EXPRESS": 0, "WEB": 1, "STANDARD": 2, "ENTERPRISE": 3}

// msUpgradable is the upgradableDatabaseVersions of a SQL Server instance
// of version: "The database version must be later than the current
// version" (upgrade-major-db-version-inplace, read 2026-11-28), and Cloud
// SQL upgrades a SQL Server instance's "major version or edition" (release
// notes, 2022-04). UNVERIFIED (Google publishes no matrix): a target is a
// later release of the same or a higher edition, or the same release of a
// higher edition; no edition goes down.
// Docs re-read 2026-11-28, still unanswered: https://docs.cloud.google.com/sql/docs/sqlserver/upgrade-major-db-version-inplace
func msUpgradable(version string) []string {
	year, ed := SQLServerYear(version), SQLServerEdition(version)
	var out []string
	for _, v := range sqlServerVersions {
		y, e := SQLServerYear(v), SQLServerEdition(v)
		if v == version || msEditionRank[e] < msEditionRank[ed] || y < year {
			continue
		}
		out = append(out, v)
	}
	return out
}

// sqlServerVersionName is the displayName of a SQL Server version.
func sqlServerVersionName(v string) string {
	ed := SQLServerEdition(v)
	return "SQL Server " + SQLServerYear(v) + " " + ed[:1] + strings.ToLower(ed[1:])
}

// checkMSUpgrade is whether the SQL Server instance c can be upgraded to
// version. Called with emu held.
func (s *Server) checkMSUpgrade(c *created, version string, includeReplicas bool) error {
	cur := c.spec.DatabaseVersion
	if !IsSQLServer(version) {
		if strings.HasPrefix(version, "POSTGRES_") || strings.HasPrefix(version, "MYSQL_") {
			return Errorf(http.StatusBadRequest, "Invalid request: an instance's database engine cannot be changed (%s to %s).", cur, version)
		}
		return Errorf(http.StatusBadRequest, "Invalid request: Invalid value for databaseVersion: %s.", version)
	}
	ok := false
	for _, v := range msUpgradable(cur) {
		ok = ok || v == version
	}
	if !ok {
		return Errorf(http.StatusBadRequest, "Invalid request: %s cannot be upgraded to %s: the database version must be later than the "+
			"current version, and its edition the same or higher.", cur, version)
	}
	if served, why := s.sqlServerServed(version); !served {
		return unimplemented("upgrading to databaseVersion "+version, why)
	}
	if s.backups == nil {
		return unimplemented("a SQL Server major version upgrade", "this server was started without a backup store, which holds "+
			"the pre-upgrade backup (docs/cloudsql.md)")
	}
	if c.spec.MasterInstanceName != "" {
		// A replica restores its primary's log backups, which a newer
		// server's database cannot take: it is upgraded with its primary.
		return Errorf(http.StatusBadRequest, "Invalid request: %s is a read replica of %s; upgrade the primary with "+
			"includeReplicasForMajorVersionUpgrade, which upgrades its replicas after it.", c.spec.Name, c.spec.MasterInstanceName)
	}
	if rs := s.replicaNamesLocked(c.spec.Project, c.spec.Name); len(rs) > 0 && !includeReplicas {
		return Errorf(http.StatusBadRequest, "Invalid request: %s has read replicas (%s); upgrade it with "+
			"includeReplicasForMajorVersionUpgrade, which upgrades all its replicas after it.", c.spec.Name, strings.Join(rs, ", "))
	}
	return nil
}

// msUpgrade is a SQL Server instance's upgrade: a backup of each database
// and the logins (the pre-upgrade backup), the server replaced by one of
// to's version, and the backup restored into it. RESTORE upgrades each
// database to the new release, and "compatibility levels of existing
// databases are preserved" (upgrade-major-db-version-inplace, read
// 2026-11-28). If the new server cannot be started or loaded, the old one
// is started again from the same backup: "If your upgrade fails, Cloud
// SQL automatically recovers your instance to the previous version."
func (s *Server) msUpgrade(ctx context.Context, from, to Spec) error {
	dir, err := os.MkdirTemp(s.backups.dir, "upgrade-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := s.msDump(ctx, from.Name, dir, nil); err != nil {
		return fmt.Errorf("back up %s before its upgrade: %w", from.Name, err)
	}
	load := func(spec Spec) error {
		s.emu.Lock()
		if c := s.writes.byName[spec.Name]; c != nil {
			c.spec = spec
			c.engine = s.writes.prov.Engine(spec)
		}
		s.emu.Unlock()
		if err := s.writes.prov.Remove(ctx, spec.ServerName()); err != nil {
			return err
		}
		if err := s.writes.prov.Start(ctx, spec); err != nil {
			return err
		}
		return s.msLoad(ctx, spec.Name, dir)
	}
	if err := load(to); err != nil {
		if rerr := load(from); rerr != nil {
			return fmt.Errorf("upgrade to %s: %w; and restoring %s failed: %v", to.DatabaseVersion, err, from.DatabaseVersion, rerr)
		}
		return fmt.Errorf("upgrade to %s: %w", to.DatabaseVersion, err)
	}
	// The log chain goes on: the restored databases' log sequence numbers
	// follow the pre-upgrade backup's, after the last log backup, so the
	// next cycle finds the chain broken and takes new bases. The older
	// files stay, so the instance is recoverable to before its upgrade.
	return nil
}

// msForgetReplica drops what name, a replica under root, has applied of
// root's chain: it is seeded afresh, its logins copied again.
func (s *Server) msForgetReplica(root, name string) error {
	s.mslog.mu.Lock()
	defer s.mslog.mu.Unlock()
	c, err := s.loadMSChain(root)
	if err != nil || c == nil {
		return err
	}
	delete(c.Replicas, name)
	delete(c.ReplicaLogins, name)
	s.msForgetShipFailures(name)
	return s.saveMSChain(c)
}

// msUpgradeReplica rebuilds the SQL Server replica name on version, from
// its upgraded primary.
func (s *Server) msUpgradeReplica(ctx context.Context, name, version string) error {
	s.emu.Lock()
	c := s.writes.byName[name]
	if c == nil {
		s.emu.Unlock()
		return fmt.Errorf("it was deleted")
	}
	spec := c.spec
	spec.DatabaseVersion = version
	spec.SettingsVersion++
	c.spec = spec
	c.engine = s.writes.prov.Engine(spec)
	_ = s.saveLocked()
	s.emu.Unlock()
	if err := s.writes.prov.Remove(ctx, spec.ServerName()); err != nil {
		return err
	}
	if err := s.writes.prov.Start(ctx, spec); err != nil {
		return err
	}
	s.emu.Lock()
	c.state = "RUNNABLE"
	root := s.msRootLocked(name)
	s.emu.Unlock()
	if err := s.msForgetReplica(root, name); err != nil {
		return err
	}
	return s.msSeedReplica(ctx, name)
}

// sqlServerReplica is whether master names a created SQL Server instance
// of project: an insert with it is a SQL Server read replica.
func (s *Server) sqlServerReplica(project, master string) bool {
	if m, err := masterName(project, master); err == nil {
		master = m
	}
	s.emu.RLock()
	defer s.emu.RUnlock()
	if s.writes == nil {
		return false
	}
	c := s.writes.byName[master]
	return c != nil && c.spec.Project == project && IsSQLServer(c.spec.DatabaseVersion)
}
