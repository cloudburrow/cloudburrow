package main

// The servers of a Cloud SQL high-availability instance (#1408). A
// REGIONAL instance is two Deployments: sqlinst-NAME, the server it was
// created with, and sqlha-NAME, its second. One is the primary, which the
// instance's Service, sqlinst-NAME, selects, so the host tunnel, the
// connector and the instance's read replicas reach it; the other is a
// standby streaming from that Service as cloudsqlstandby, which the
// primary's synchronous_standby_names names with synchronous_commit on: a
// commit returns once the standby has flushed it, Cloud SQL's guarantee
// that a failover loses no committed transaction. Read replicas stream as
// walreceiver, so they never stand in for the standby.
//
// A failover selects the standby in the Service, stops the primary's
// server, promotes the standby, and rebuilds the old primary from it as the
// new standby. The promoted server's Deployment is not changed, so it does
// not restart: its epoch is the one its volume records, and it keeps its
// data across later restarts.

import (
	"context"
	"fmt"
	"hash/crc32"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// nodeName is the Deployment of server node (0 or 1) of instance name.
func nodeName(name string, node int) string {
	if node == 1 {
		return components.SQLStandbyPrefix + name
	}
	return components.SQLInstancePrefix + name
}

// nodeBackend is server node of spec: its own name and, for node 0, the
// instance's Service, which selects the primary's server; a server that
// has been a standby keeps the standby's start, at its epoch.
func (p *sqlProvisioner) nodeBackend(spec sqladmin.Spec, node int) components.Backend {
	b := p.serverNodeBackend(spec, node)
	// Every server's pod is a peer the connector policy lets in (#1524),
	// beside a read pool node's pool label (backend).
	labels := map[string]string{sqlServerPodLabel: "true"}
	for k, v := range b.PodLabels {
		labels[k] = v
	}
	b.PodLabels = labels
	return b
}

func (p *sqlProvisioner) serverNodeBackend(spec sqladmin.Spec, node int) components.Backend {
	if sqladmin.IsSQLServer(spec.DatabaseVersion) {
		return sqlServerNodeBackend(spec, node)
	}
	base := spec
	if spec.HAEpochs[node] > 0 {
		// A standby replicates from its own instance's primary, whatever
		// that instance replicates from: a REGIONAL read replica's standby
		// (a blue-green deployment's green instance, #1614) is not a replica
		// of its master, so its server is the same before and after a
		// switchover makes the instance a primary, and is not restarted.
		base.MasterInstanceName, base.External = "", nil
	}
	b := p.backend(base)
	b.Name = nodeName(spec.ServerName(), node)
	if node == 0 {
		b.Selects = nodeName(spec.ServerName(), spec.PrimaryNode())
	}
	if e := spec.HAEpochs[node]; e > 0 {
		if spec.MySQL() {
			b = components.CloudSQLMySQLStandbyBackend(b, components.SQLInstancePrefix+spec.ServerName(), e,
				2+crc32.ChecksumIEEE([]byte(b.Name))%1000000)
			b.Env["CLOUDSQL_STANDBY_PASSWORD"] = spec.HAPassword
		} else {
			b = components.CloudSQLStandbyBackend(b, components.SQLInstancePrefix+spec.ServerName(), e)
		}
	}
	return b
}

// applyService applies the instance's Service alone, selecting the
// primary's server.
func (p *sqlProvisioner) applyService(ctx context.Context, spec sqladmin.Spec) error {
	m := p.nodeBackend(spec, 0).Manifest(p.inst.Namespace, p.inst.Instance)
	const sep = "---\napiVersion: v1\nkind: Service\n"
	i := strings.Index(m, sep)
	if i < 0 {
		return fmt.Errorf("instance %s: no Service in its manifest", spec.Name)
	}
	return p.inst.Apply(ctx, m[i+4:])
}

// psql runs a script in deployment's server as postgres.
func (p *sqlProvisioner) psql(ctx context.Context, deployment, script string) (string, error) {
	var out strings.Builder
	err := nodeExec(p.cfg, deployment)(ctx, strings.NewReader(script), &out,
		"psql", "-v", "ON_ERROR_STOP=1", "-X", "-qtA", "-U", "postgres", "-d", "postgres")
	if err != nil {
		return "", fmt.Errorf("%s: %w %s", deployment, err, strings.TrimSpace(out.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// pgStandbySource lets the standby connect to the primary for
// replication: the replication role and its pg_hba.conf line, as a read
// replica's primary has. The role's commit is local: no standby may be
// streaming yet to acknowledge it.
const pgStandbySource = `SET synchronous_commit TO local;
DO $$BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '` + components.SQLReplicaUser + `') THEN
    CREATE ROLE ` + components.SQLReplicaUser + ` WITH REPLICATION LOGIN;
  END IF;
END$$;
`

// pgKeepWAL keeps the last WAL on the primary, so a standby or a read
// replica that reconnects after a failover, or while the standby is
// rebuilt, finds what it has not received (no replication slot is used,
// so a replica that is gone holds none back).
// Before PostgreSQL 13 the setting is a count of 16 MB segments,
// wal_keep_segments (#1524).
func pgKeepWAL(version string) string {
	if pgBefore13(version) {
		return "ALTER SYSTEM SET wal_keep_segments = 16;\nSELECT pg_reload_conf();\n"
	}
	return "ALTER SYSTEM SET wal_keep_size = '256MB';\nSELECT pg_reload_conf();\n"
}

// pgBefore13 is whether version is a PostgreSQL before 13.
func pgBefore13(version string) bool {
	switch version {
	case "POSTGRES_9_6", "POSTGRES_10", "POSTGRES_11", "POSTGRES_12":
		return true
	}
	return false
}

// pgBefore12 is whether version is a PostgreSQL before 12, which has no
// pg_promote() (#1524).
func pgBefore12(version string) bool { return pgBefore13(version) && version != "POSTGRES_12" }

// pgPromoteStandby ends recovery on deployment's server: pg_promote(true,
// 60), or before PostgreSQL 12, which has none, pg_ctl promote as postgres
// and a wait, as pg_promote's, for recovery to end (#1524).
func (p *sqlProvisioner) pgPromoteStandby(ctx context.Context, deployment, version string) error {
	if !pgBefore12(version) {
		if out, err := p.psql(ctx, deployment, "SELECT pg_promote(true, 60);\n"); err != nil || out != "t" {
			return fmt.Errorf("promote the standby %s: %v %s", deployment, err, out)
		}
		return nil
	}
	var o strings.Builder
	if err := nodeExec(p.cfg, deployment)(ctx, nil, &o, "sh", "-c",
		`asuser=$(command -v su-exec || command -v gosu); "$asuser" postgres pg_ctl promote -D "$PGDATA"`); err != nil {
		return fmt.Errorf("promote the standby %s: %w %s", deployment, err, o.String())
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		out, err := p.psql(ctx, deployment, "SELECT pg_is_in_recovery();\n")
		if err == nil && out == "f" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("promote the standby %s: still in recovery after 60s (%v %s)", deployment, err, out)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// standby makes spec's standby, for a REGIONAL instance, or removes it,
// for a ZONAL one, and sets the primary's synchronous replication to
// match.
func (p *sqlProvisioner) standby(ctx context.Context, spec sqladmin.Spec) error {
	if sqladmin.IsSQLServer(spec.DatabaseVersion) {
		return p.sqlServerStandby(ctx, spec)
	}
	if spec.MySQL() {
		return p.mysqlStandby(ctx, spec)
	}
	primary := nodeName(spec.ServerName(), spec.PrimaryNode())
	sb := nodeName(spec.ServerName(), 1-spec.PrimaryNode())
	if !spec.Regional() {
		if spec.HAEpochs == [2]int{} {
			return nil // never had a standby
		}
		if _, err := p.psql(ctx, primary, "ALTER SYSTEM RESET synchronous_standby_names;\nSELECT pg_reload_conf();\n"); err != nil {
			return err
		}
		obj := []string{"deployment/" + sb, "persistentvolumeclaim/" + sb + "-data"}
		if spec.PrimaryNode() == 0 {
			obj = append(obj, "service/"+sb)
		}
		_, err := p.inst.Kubectl(ctx, append(append([]string{"-n", p.inst.Namespace, "delete"}, obj...), "--ignore-not-found", "--wait=true")...)
		return err
	}
	if _, err := p.psql(ctx, primary, pgKeepWAL(spec.DatabaseVersion)); err != nil {
		return err
	}
	// A REGIONAL read replica's primary server is itself a hot standby,
	// of its master (#1524): its replication role and pg_hba.conf line are
	// the master's, and it cannot commit synchronously to a standby of its
	// own, since PostgreSQL's cascading replication is asynchronous. Its
	// standby streams from it as soon as it can; the master is where the
	// replica's data comes from either way.
	cascading := false
	if spec.MasterInstanceName != "" {
		rec, err := p.psql(ctx, primary, "SELECT pg_is_in_recovery();\n")
		if err != nil {
			return err
		}
		cascading = rec == "t"
	}
	if cascading {
		return p.pgCascadingStandby(ctx, spec, primary, sb)
	}
	if _, err := p.psql(ctx, primary, pgStandbySource); err != nil {
		return fmt.Errorf("prepare %s as the standby's source: %w", primary, err)
	}
	{
		const line = "host replication " + components.SQLReplicaUser + " all trust"
		const add = `hba=$(psql -U postgres -XtAc 'SHOW hba_file') && { grep -qxF '` + line + `' "$hba" || ` +
			`{ echo '` + line + `' >> "$hba" && psql -U postgres -XtAc 'SELECT pg_reload_conf()'; }; }`
		var o strings.Builder
		if err := nodeExec(p.cfg, primary)(ctx, nil, &o, "sh", "-c", add); err != nil {
			return fmt.Errorf("let the standby connect to %s: %w %s", primary, err, o.String())
		}
	}
	b := p.nodeBackend(spec, 1-spec.PrimaryNode())
	if err := p.inst.Apply(ctx, b.Manifest(p.inst.Namespace, p.inst.Instance)); err != nil {
		return err
	}
	if err := p.rolloutDeployment(ctx, sb); err != nil {
		return err
	}
	if _, err := p.psql(ctx, primary, "ALTER SYSTEM SET synchronous_standby_names = '"+components.SQLStandbyApplicationName+
		"';\nALTER SYSTEM SET synchronous_commit = 'on';\nSELECT pg_reload_conf();\n"); err != nil {
		return err
	}
	// Done once the standby streams synchronously.
	for {
		st, err := p.psql(ctx, primary, "SELECT sync_state FROM pg_stat_replication WHERE application_name = '"+
			components.SQLStandbyApplicationName+"' AND state = 'streaming';\n")
		if err == nil && strings.Contains(st, "sync") && !strings.Contains(st, "async") {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the standby of %s does not stream synchronously (%q): %w", spec.Name, st, ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// pgCascadingStandby makes the standby of a REGIONAL read replica whose
// primary server, sb's source, is in recovery (#1524), and waits for it
// to stream.
func (p *sqlProvisioner) pgCascadingStandby(ctx context.Context, spec sqladmin.Spec, primary, sb string) error {
	b := p.nodeBackend(spec, 1-spec.PrimaryNode())
	if err := p.inst.Apply(ctx, b.Manifest(p.inst.Namespace, p.inst.Instance)); err != nil {
		return err
	}
	if err := p.rolloutDeployment(ctx, sb); err != nil {
		return err
	}
	for {
		st, err := p.psql(ctx, primary, "SELECT state FROM pg_stat_replication WHERE application_name = '"+
			components.SQLStandbyApplicationName+"';\n")
		if err == nil && st == "streaming" {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the standby of %s does not stream (%q): %w", spec.Name, st, ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// Failover makes the standby the primary and rebuilds the old primary as
// the new standby (#1408).
func (p *sqlProvisioner) Failover(ctx context.Context, from, to sqladmin.Spec) error {
	if sqladmin.IsSQLServer(from.DatabaseVersion) {
		return p.sqlServerFailover(ctx, from, to)
	}
	// A PostgreSQL replica of an external server (#1524) is a server of
	// its own subscribing to the source, not a hot standby, and its
	// standby a synchronous one: promoted, it keeps the subscription and
	// goes on from the source where the old server left off.
	if to.MasterInstanceName != "" && (to.External == nil || to.MySQL()) {
		return p.replicaFailover(ctx, from, to)
	}
	oldPrimary := nodeName(from.ServerName(), from.PrimaryNode())
	newPrimary := nodeName(to.ServerName(), to.PrimaryNode())
	// The Service first: a client reconnecting once the old primary has
	// stopped reaches the new one.
	if err := p.applyService(ctx, to); err != nil {
		return err
	}
	pods, _ := p.inst.Kubectl(ctx, "-n", p.inst.Namespace, "get", "pods", "-l", "app="+oldPrimary, "-o", "name")
	if _, err := p.inst.Kubectl(ctx, "-n", p.inst.Namespace, "scale", "deployment/"+oldPrimary, "--replicas=0"); err != nil {
		return err
	}
	if !from.MySQL() {
		// A fast shutdown, whatever clients are connected: PostgreSQL then
		// sends every standby and replica the WAL up to its shutdown
		// checkpoint before it exits, so the replicas are never ahead of
		// the standby and follow its new timeline. The pod is being
		// deleted, so its server is not started again.
		for _, pod := range strings.Fields(pods) {
			_, _ = p.inst.Kubectl(ctx, "-n", p.inst.Namespace, "exec", pod, "-c", oldPrimary, "--", "sh", "-c", "kill -INT 1")
		}
	}
	if _, err := p.inst.Kubectl(ctx, "-n", p.inst.Namespace, "wait", "--for=delete", "pod", "-l", "app="+oldPrimary,
		"--timeout=120s"); err != nil {
		return fmt.Errorf("stop the primary %s: %w", oldPrimary, err)
	}
	// Every transaction the old primary committed, the standby had
	// flushed; promotion replays what it has and ends recovery.
	if to.MySQL() {
		if out, err := p.mysqlScript(ctx, to.DatabaseVersion, newPrimary, mysqlPromoteStandby); err != nil {
			return fmt.Errorf("promote the standby %s: %v %s", newPrimary, err, out)
		}
	} else {
		if err := p.pgPromoteStandby(ctx, newPrimary, to.DatabaseVersion); err != nil {
			return err
		}
		// Before the old primary is rebuilt, whose base backup checkpoints:
		// the read replicas still need the WAL from the promotion on.
		if _, err := p.psql(ctx, newPrimary, pgKeepWAL(to.DatabaseVersion)); err != nil {
			return err
		}
	}
	// Start applies the old primary's server again, at its new epoch: it
	// rebuilds from the new primary and streams as its standby.
	return p.Start(ctx, to)
}

// mysqlScript runs a shell script, after mysqlRootEnv, in deployment's
// server, which runs version: MySQL 8.0's statements are 5.7's or 5.6's
// on those (sqladmin.MySQLDialect, #1524).
func (p *sqlProvisioner) mysqlScript(ctx context.Context, version, deployment, script string) (string, error) {
	var out strings.Builder
	err := nodeExec(p.cfg, deployment)(ctx, nil, &out, "sh", "-c", "set -e\n"+mysqlRootEnv+sqladmin.MySQLDialect(version, script))
	return strings.TrimSpace(out.String()), err
}

// mysqlStandbySource makes the primary a source its standby can replicate
// from: GTIDs on, by MySQL's online procedure, the semi-synchronous source
// plugin, and the standby's user, created only when missing, so a primary
// with semi-synchronous replication on and no standby yet commits nothing
// it would wait on. A primary server that is itself a read replica (a
// high-availability blue-green deployment's green instance, #1614) is
// super_read_only: the setup lifts it while it runs, and creates the user
// with its binary log off, so the replica has no transaction of its own
// its source lacks (its standby copies the user when it is set up).
const mysqlStandbySource = `q() { mysql $MYSQL_LOCAL -N -e "$1"; }
sro=$(q 'SELECT @@GLOBAL.super_read_only')
nolog=
if [ "$sro" = 1 ]; then
  nolog='SET SESSION sql_log_bin = 0; '
  trap "mysql $MYSQL_LOCAL -e 'SET GLOBAL super_read_only = ON'" EXIT
  q 'SET GLOBAL super_read_only = OFF'
fi
mode=$(q 'SELECT @@GLOBAL.gtid_mode')
if [ "$mode" != ON ]; then
  q 'SET PERSIST enforce_gtid_consistency = ON'
  for m in OFF_PERMISSIVE ON_PERMISSIVE ON; do
    case "$mode:$m" in OFF_PERMISSIVE:OFF_PERMISSIVE|ON_PERMISSIVE:OFF_PERMISSIVE|ON_PERMISSIVE:ON_PERMISSIVE) continue ;; esac
    if [ "$m" = ON ]; then
      i=0; while [ "$(q "SELECT VARIABLE_VALUE FROM performance_schema.global_status WHERE VARIABLE_NAME = 'ONGOING_ANONYMOUS_TRANSACTION_COUNT'")" != 0 ]; do
        i=$((i+1)); [ $i -lt 120 ] || { echo "transactions without GTIDs are still running" >&2; exit 1; }; sleep 1; done
    fi
    q "SET PERSIST gtid_mode = $m"
  done
fi
[ "$(q "SELECT COUNT(*) FROM information_schema.plugins WHERE plugin_name = 'rpl_semi_sync_source'")" = 1 ] ||
  q "INSTALL PLUGIN rpl_semi_sync_source SONAME 'semisync_source.so'"
[ "$(q "SELECT COUNT(*) FROM information_schema.plugins WHERE plugin_name = 'rpl_semi_sync_replica'")" = 1 ] ||
  q "INSTALL PLUGIN rpl_semi_sync_replica SONAME 'semisync_replica.so'"
if [ "$(q "SELECT COUNT(*) FROM mysql.user WHERE user = '` + components.SQLStandbyUser + `'")" = 0 ]; then
  q "${nolog}CREATE USER '` + components.SQLStandbyUser + `'@'%' IDENTIFIED BY '$1'; GRANT REPLICATION SLAVE, REPLICATION CLIENT, SELECT, RELOAD, SHOW VIEW, TRIGGER, EVENT, PROCESS ON *.* TO '` + components.SQLStandbyUser + `'@'%'"
fi
`

// mysqlStandbySetup fills a new standby from its primary, once: the
// primary's databases with its GTIDs as purged, as a read replica's setup
// does, and its accounts, copied with the binary log off so they add no
// GTID of the standby's own; then it replicates semi-synchronously.
const mysqlStandbySetup = `if [ -n "$(mysql $MYSQL_LOCAL -N -e 'SHOW REPLICA STATUS')" ]; then exit 0; fi
src() { MYSQL_PWD="$CLOUDSQL_STANDBY_PASSWORD" "$@" -h "$CLOUDSQL_PRIMARY_HOST" -u ` + components.SQLStandbyUser + `; }
dbs=$(src mysql -N -e "SELECT schema_name FROM information_schema.schemata WHERE schema_name NOT IN ('mysql','sys','information_schema','performance_schema')")
mysql $MYSQL_LOCAL -e 'RESET BINARY LOGS AND GTIDS' 2>/dev/null || mysql $MYSQL_LOCAL -e 'RESET MASTER' # MySQL 8.0's name
if [ -n "$dbs" ]; then
  src mysqldump --single-transaction --set-gtid-purged=ON --routines --triggers --events --databases $dbs | mysql $MYSQL_LOCAL
else
  mysql $MYSQL_LOCAL -e "SET GLOBAL gtid_purged = '$(src mysql -N -e 'SELECT @@GLOBAL.gtid_executed')'"
fi
# Roles first (#1524): a user's grants and DEFAULT ROLE name them.
ord=; [ "$(src mysql -N -B -e "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'mysql' AND table_name = 'role_edges'")" != 1 ] || ord="ORDER BY CONCAT(user, '@', host) IN (SELECT CONCAT(FROM_USER, '@', FROM_HOST) FROM mysql.role_edges) DESC"
users=$(src mysql -N -e "SELECT CONCAT(QUOTE(user), '@', QUOTE(host)) FROM mysql.user WHERE user NOT IN ('root', '` + sqladmin.MySQLAdminUser + `', 'mysql.sys', 'mysql.session', 'mysql.infoschema') $ord")
v56=; case "$(mysql $MYSQL_LOCAL -N -e 'SELECT VERSION()')" in 5.6*) v56=1 ;; esac
{
  echo 'SET SESSION sql_log_bin = 0;'
  # A primary whose 'root'@'%' the user deleted (#1993) has a standby without one.
  if [ "$(src mysql -N -e "SELECT COUNT(*) FROM mysql.user WHERE user = 'root' AND host = '%'")" = 0 ]; then
    if [ -n "$v56" ]; then echo "DROP USER 'root'@'%';"; else echo "DROP USER IF EXISTS 'root'@'%';"; fi
  fi
  for u in $users; do
    if [ -n "$v56" ]; then
      # MySQL 5.6 has no SHOW CREATE USER (#1524): the account from its
      # password hash, then its grants without it (which 5.6 masks as
      # <secret> for a user without SUPER, as the standby's is).
      src mysql -N -r -e "SELECT CONCAT('CREATE USER ', QUOTE(user), '@', QUOTE(host), IF(password = '', '', CONCAT(' IDENTIFIED BY PASSWORD ', QUOTE(password))), ';') FROM mysql.user WHERE CONCAT(QUOTE(user), '@', QUOTE(host)) = \"$u\""
      src mysql -N -r -e "SHOW GRANTS FOR $u" | grep -v '^GRANT PROXY ON ' | sed -E "s/ IDENTIFIED BY PASSWORD ('[^']*'|<secret>)//; s/$/;/"
      continue
    fi
    { src mysql -N -r -e "SET SESSION print_identified_with_as_hex = ON; SHOW CREATE USER $u" 2>/dev/null ||
      src mysql -N -r -e "SHOW CREATE USER $u"; } | sed 's/^CREATE USER /CREATE USER IF NOT EXISTS /; s/$/;/'
    src mysql -N -e "SHOW GRANTS FOR $u" | sed 's/$/;/'
  done
} > /tmp/cloudsql-standby-accounts.sql
# On a failure, the statements' shape, with every quoted value masked.
mysql $MYSQL_LOCAL < /tmp/cloudsql-standby-accounts.sql || { sed "s/'[^']*'/'?'/g" /tmp/cloudsql-standby-accounts.sql >&2; rm -f /tmp/cloudsql-standby-accounts.sql; exit 1; }
rm -f /tmp/cloudsql-standby-accounts.sql
q() { mysql $MYSQL_LOCAL -N -e "$1"; }
[ "$(q "SELECT COUNT(*) FROM information_schema.plugins WHERE plugin_name = 'rpl_semi_sync_replica'")" = 1 ] ||
  q "INSTALL PLUGIN rpl_semi_sync_replica SONAME 'semisync_replica.so'"
[ "$(q "SELECT COUNT(*) FROM information_schema.plugins WHERE plugin_name = 'rpl_semi_sync_source'")" = 1 ] ||
  q "INSTALL PLUGIN rpl_semi_sync_source SONAME 'semisync_source.so'"
q "SET PERSIST rpl_semi_sync_source_enabled = OFF; SET PERSIST rpl_semi_sync_replica_enabled = ON"
q "CHANGE REPLICATION SOURCE TO SOURCE_HOST = '$CLOUDSQL_PRIMARY_HOST', SOURCE_PORT = 3306, SOURCE_USER = '` +
	components.SQLStandbyUser + `', SOURCE_PASSWORD = '$CLOUDSQL_STANDBY_PASSWORD', SOURCE_AUTO_POSITION = 1, SOURCE_SSL = 1, ` +
	`SOURCE_CONNECT_RETRY = 1; START REPLICA; SET PERSIST super_read_only = ON"
`

// mysqlSemiSync turns on lossless semi-synchronous replication on the
// primary: a commit is acknowledged by the standby after the primary's
// binary log is synced and before the commit is visible (AFTER_SYNC), and
// with no standby connected a commit waits (wait_no_replica) for the
// longest timeout MySQL takes, 4294967295 ms, about 49.7 days, before it
// would fall back to asynchronous replication.
const mysqlSemiSync = `mysql $MYSQL_LOCAL -e "SET PERSIST rpl_semi_sync_source_wait_point = 'AFTER_SYNC'; ` +
	`SET PERSIST rpl_semi_sync_source_wait_for_replica_count = 1; SET PERSIST rpl_semi_sync_source_wait_no_replica = ON; ` +
	`SET PERSIST rpl_semi_sync_source_timeout = 4294967295; SET PERSIST rpl_semi_sync_replica_enabled = OFF; ` +
	`SET PERSIST rpl_semi_sync_source_enabled = ON"
`

// mysqlPromoteStandby makes the standby a primary once it has applied
// every transaction it received, which includes every one its primary
// committed (AFTER_SYNC).
const mysqlPromoteStandby = `q() { mysql $MYSQL_LOCAL -N -e "$1"; }
q 'STOP REPLICA IO_THREAD'
case "$(q 'SELECT VERSION()')" in
5.6*) # no replication_connection_status, no WAIT_FOR_EXECUTED_GTID_SET (#1524)
  set=$(mysql $MYSQL_LOCAL -e 'SHOW REPLICA STATUS\G' | sed -n '/Retrieved_Gtid_Set:/,/Executed_Gtid_Set:/p' | sed 's/.*Retrieved_Gtid_Set://; /Executed_Gtid_Set:/d' | tr -d ' \n')
  [ -z "$set" ] || [ "$(q "SELECT WAIT_UNTIL_SQL_THREAD_AFTER_GTIDS('$set', 120)")" -ge 0 ] || { echo "the standby did not apply $set" >&2; exit 1; } ;;
*)
  set=$(q "SELECT RECEIVED_TRANSACTION_SET FROM performance_schema.replication_connection_status" | tr -d '\n')
  [ "$(q "SELECT WAIT_FOR_EXECUTED_GTID_SET('$set', 120)")" = 0 ] || { echo "the standby did not apply $set" >&2; exit 1; } ;;
esac
q "STOP REPLICA; RESET REPLICA ALL; SET PERSIST rpl_semi_sync_replica_enabled = OFF; SET PERSIST super_read_only = OFF; SET PERSIST read_only = OFF"
`

// mysqlStandby is standby for a MySQL instance.
func (p *sqlProvisioner) mysqlStandby(ctx context.Context, spec sqladmin.Spec) error {
	primary := nodeName(spec.ServerName(), spec.PrimaryNode())
	sb := nodeName(spec.ServerName(), 1-spec.PrimaryNode())
	if !spec.Regional() {
		if spec.HAEpochs == [2]int{} {
			return nil
		}
		if out, err := p.mysqlScript(ctx, spec.DatabaseVersion, primary, `[ "$(mysql $MYSQL_LOCAL -N -e "SELECT COUNT(*) FROM information_schema.plugins `+
			`WHERE plugin_name = 'rpl_semi_sync_source'")" = 0 ] || mysql $MYSQL_LOCAL -e 'SET PERSIST rpl_semi_sync_source_enabled = OFF'`); err != nil {
			return fmt.Errorf("turn semi-synchronous replication off on %s: %w %s", primary, err, out)
		}
		obj := []string{"deployment/" + sb, "persistentvolumeclaim/" + sb + "-data"}
		if spec.PrimaryNode() == 0 {
			obj = append(obj, "service/"+sb)
		}
		_, err := p.inst.Kubectl(ctx, append(append([]string{"-n", p.inst.Namespace, "delete"}, obj...), "--ignore-not-found", "--wait=true")...)
		return err
	}
	if out, err := p.mysqlScript(ctx, spec.DatabaseVersion, primary, "set -- '"+spec.HAPassword+"'\n"+mysqlStandbySource); err != nil {
		return fmt.Errorf("prepare %s as the standby's source: %w %s", primary, err, out)
	}
	if spec.External != nil {
		if err := p.mysqlStandbyDiverged(ctx, spec, primary, sb); err != nil {
			return err
		}
	}
	b := p.nodeBackend(spec, 1-spec.PrimaryNode())
	if err := p.inst.Apply(ctx, b.Manifest(p.inst.Namespace, p.inst.Instance)); err != nil {
		return err
	}
	if err := p.rolloutDeployment(ctx, sb); err != nil {
		return err
	}
	if err := p.mysqlSystemAccounts(ctx, sb, spec); err != nil {
		return err
	}
	if out, err := p.mysqlScript(ctx, spec.DatabaseVersion, sb, mysqlStandbySetup); err != nil {
		return fmt.Errorf("start the standby %s: %w %s", sb, err, out)
	}
	if out, err := p.mysqlScript(ctx, spec.DatabaseVersion, primary, mysqlSemiSync); err != nil {
		return fmt.Errorf("turn semi-synchronous replication on on %s: %w %s", primary, err, out)
	}
	// The standby negotiates semi-synchronous replication when it
	// connects: it reconnects, and the primary is done once it counts it.
	if out, err := p.mysqlScript(ctx, spec.DatabaseVersion, sb, `mysql $MYSQL_LOCAL -e 'STOP REPLICA IO_THREAD; START REPLICA IO_THREAD'`); err != nil {
		return fmt.Errorf("reconnect the standby %s: %w %s", sb, err, out)
	}
	for {
		out, err := p.mysqlScript(ctx, spec.DatabaseVersion, primary, `mysql $MYSQL_LOCAL -N -e "SELECT VARIABLE_VALUE FROM performance_schema.global_status `+
			`WHERE VARIABLE_NAME IN ('Rpl_semi_sync_source_status', 'Rpl_semi_sync_source_clients') ORDER BY VARIABLE_NAME"`)
		if f := strings.Fields(out); err == nil && len(f) == 2 && f[0] != "0" && f[1] == "ON" {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the standby of %s is not semi-synchronous (%q): %w", spec.Name, out, ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// mysqlStandbyDiverged removes the standby of a REGIONAL external replica
// (a Database Migration Service destination, #2257) whose GTIDs its
// primary no longer has: the replica's sync resets its binary log and
// GTIDs to the source's (RESET MASTER, GTID_PURGED) after the standby was
// made from it, so the standby can never follow it again. Removed with its
// volume, it is made again from the synced primary.
func (p *sqlProvisioner) mysqlStandbyDiverged(ctx context.Context, spec sqladmin.Spec, primary, sb string) error {
	got, err := p.mysqlScript(ctx, spec.DatabaseVersion, sb, `mysql $MYSQL_LOCAL -N -e 'SELECT @@GLOBAL.gtid_executed' | tr -d '\n'`)
	if err != nil || got == "" {
		return nil // no standby yet, or one with nothing applied
	}
	subset, err := p.mysqlScript(ctx, spec.DatabaseVersion, primary, `mysql $MYSQL_LOCAL -N -e "SELECT GTID_SUBSET('`+got+`', @@GLOBAL.gtid_executed)"`)
	if err != nil {
		return fmt.Errorf("compare the GTIDs of %s and its standby %s: %w %s", primary, sb, err, subset)
	}
	if subset == "1" {
		return nil
	}
	p.logf("the standby %s of Cloud SQL instance %s has GTIDs its primary lacks after the external sync: made again", sb, spec.Name)
	// With the standby gone, a semi-synchronous primary's commits (its
	// replication from the source, the new standby's dump) would wait on
	// it: semi-synchronous replication is off until the new one is set up.
	if out, err := p.mysqlScript(ctx, spec.DatabaseVersion, primary, `[ "$(mysql $MYSQL_LOCAL -N -e "SELECT COUNT(*) FROM information_schema.plugins `+
		`WHERE plugin_name = 'rpl_semi_sync_source'")" = 0 ] || mysql $MYSQL_LOCAL -e 'SET PERSIST rpl_semi_sync_source_enabled = OFF'`); err != nil {
		return fmt.Errorf("turn semi-synchronous replication off on %s: %w %s", primary, err, out)
	}
	_, err = p.inst.Kubectl(ctx, "-n", p.inst.Namespace, "delete", "deployment/"+sb, "persistentvolumeclaim/"+sb+"-data", "--ignore-not-found", "--wait=true")
	return err
}
