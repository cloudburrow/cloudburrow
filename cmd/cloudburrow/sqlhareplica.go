package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// A failover of a REGIONAL read replica (#1524).
//
// The replica's standby replicates from the replica's primary server,
// not from the master: a PostgreSQL cascading standby, or a MySQL replica
// of the replica (semi-synchronous, as any REGIONAL instance's standby).
// A failover therefore does not promote it, which would end the replica's
// replication: once the old primary server has stopped, the standby is
// pointed at the master, from where it was, and goes on replicating as
// the read replica; the old primary server is then rebuilt as its
// standby, as a primary's is. The instance's Service, which the tunnel,
// the connectors and its own replicas reach, selects the new primary
// server first, as Failover does for a primary.

// replicaFailover is Failover for a REGIONAL read replica.
func (p *sqlProvisioner) replicaFailover(ctx context.Context, from, to sqladmin.Spec) error {
	oldPrimary := nodeName(from.ServerName(), from.PrimaryNode())
	newPrimary := nodeName(to.ServerName(), to.PrimaryNode())
	if err := p.applyService(ctx, to); err != nil {
		return err
	}
	if _, err := p.inst.Kubectl(ctx, "-n", p.inst.Namespace, "scale", "deployment/"+oldPrimary, "--replicas=0"); err != nil {
		return err
	}
	if _, err := p.inst.Kubectl(ctx, "-n", p.inst.Namespace, "wait", "--for=delete", "pod", "-l", "app="+oldPrimary,
		"--timeout=120s"); err != nil {
		return fmt.Errorf("stop the replica's primary server %s: %w", oldPrimary, err)
	}
	if to.MySQL() {
		script := "export CLOUDSQL_PRIMARY_HOST=" + shellQuote(primaryHost(to)) +
			" CLOUDSQL_REPLICATION_PASSWORD=" + shellQuote(to.ReplicationPassword) + "\n" + externalSourceEnv(to) + mysqlRepointStandby +
			"export CLOUDSQL_SEEDED=1\n" + mysqlReplicaSetup
		if out, err := p.mysqlScript(ctx, to.DatabaseVersion, newPrimary, script); err != nil {
			return fmt.Errorf("make the standby %s replicate from %s: %v %s", newPrimary, primaryHost(to), err, out)
		}
	} else if err := p.pgRepointStandby(ctx, newPrimary, to); err != nil {
		return err
	}
	// Start applies the old primary server again, at its new epoch: it
	// rebuilds from the new one and streams as its standby.
	return p.Start(ctx, to)
}

// mysqlRepointStandby ends a MySQL standby's replication from the
// replica's old primary server once it has applied what it received, and
// its semi-synchronous replica side: the master does not count it as its
// own standby. mysqlReplicaSetup, seeded, then points it at the master by
// GTID auto-positioning.
const mysqlRepointStandby = `q() { mysql $MYSQL_LOCAL -N -e "$1"; }
q 'STOP REPLICA IO_THREAD'
case "$(q 'SELECT VERSION()')" in
5.6*)
  set=$(mysql $MYSQL_LOCAL -e 'SHOW REPLICA STATUS\G' | sed -n '/Retrieved_Gtid_Set:/,/Executed_Gtid_Set:/p' | sed 's/.*Retrieved_Gtid_Set://; /Executed_Gtid_Set:/d' | tr -d ' \n')
  [ -z "$set" ] || [ "$(q "SELECT WAIT_UNTIL_SQL_THREAD_AFTER_GTIDS('$set', 120)")" -ge 0 ] || { echo "the standby did not apply $set" >&2; exit 1; } ;;
*)
  set=$(q "SELECT RECEIVED_TRANSACTION_SET FROM performance_schema.replication_connection_status" | tr -d '\n')
  [ "$(q "SELECT WAIT_FOR_EXECUTED_GTID_SET('$set', 120)")" = 0 ] || { echo "the standby did not apply $set" >&2; exit 1; } ;;
esac
q "STOP REPLICA; RESET REPLICA ALL; SET PERSIST rpl_semi_sync_replica_enabled = OFF"
`

// pgRepointStandby makes the PostgreSQL standby deployment, a hot standby
// of the replica's old primary server, stream from the replica's master,
// as a read replica, not as the master's synchronous standby: its
// application_name is no longer components.SQLStandbyApplicationName.
// PostgreSQL 13 and later reload primary_conninfo; before 13 the server
// is started again with it (its data is kept: its epoch is unchanged).
func (p *sqlProvisioner) pgRepointStandby(ctx context.Context, deployment string, to sqladmin.Spec) error {
	conninfo := fmt.Sprintf("host=%s port=%d user=%s application_name=%s", primaryHost(to), components.CloudSQLPort,
		components.SQLReplicaUser, to.ServerName())
	if !pgBefore13(to.DatabaseVersion) {
		_, err := p.psql(ctx, deployment, "ALTER SYSTEM SET primary_conninfo = '"+conninfo+"';\nSELECT pg_reload_conf();\n")
		if err != nil {
			return fmt.Errorf("make the standby %s replicate from %s: %w", deployment, primaryHost(to), err)
		}
		return p.pgAwaitStreaming(ctx, deployment)
	}
	script := `set -e
conf="$PGDATA/postgresql.auto.conf"
if [ -f "$PGDATA/recovery.conf" ]; then conf="$PGDATA/recovery.conf"; fi
sed -i '/^primary_conninfo/d' "$conf"
echo "primary_conninfo = '` + conninfo + `'" >> "$conf"
`
	var out strings.Builder
	if err := nodeExec(p.cfg, deployment)(ctx, nil, &out, "sh", "-c", script); err != nil {
		return fmt.Errorf("make the standby %s replicate from %s: %w %s", deployment, primaryHost(to), err, out.String())
	}
	if _, err := p.inst.Kubectl(ctx, "-n", p.inst.Namespace, "rollout", "restart", "deployment/"+deployment); err != nil {
		return err
	}
	if err := p.rolloutDeployment(ctx, deployment); err != nil {
		return err
	}
	return p.pgAwaitStreaming(ctx, deployment)
}

// pgAwaitStreaming waits for deployment's WAL receiver to stream.
func (p *sqlProvisioner) pgAwaitStreaming(ctx context.Context, deployment string) error {
	for {
		st, err := p.psql(ctx, deployment, "SELECT status FROM pg_stat_wal_receiver;\n")
		if err == nil && st == "streaming" {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s does not stream from its master (%q): %w", deployment, st, ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// externalSourceEnv exports, for a replica of an external MySQL server
// (#1524), the source's replication user, password, port and TLS files, as
// the replica's own server has them (sqlinstances.go): the new primary
// server replicates from the source as the old one did. Nothing for a
// replica of a Cloud SQL instance.
func externalSourceEnv(spec sqladmin.Spec) string {
	ext := spec.External
	if ext == nil {
		return ""
	}
	env := map[string]string{"CLOUDSQL_PRIMARY_USER": ext.User, "CLOUDSQL_REPLICATION_PASSWORD": ext.Password,
		"CLOUDSQL_PRIMARY_SSL_CA": ext.CACert, "CLOUDSQL_PRIMARY_SSL_CERT": ext.ClientCert, "CLOUDSQL_PRIMARY_SSL_KEY": ext.ClientKey}
	if ext.Instance == "" && ext.Port != 0 {
		env["CLOUDSQL_PRIMARY_PORT"] = fmt.Sprint(ext.Port)
	}
	var b strings.Builder
	for _, k := range sortedKeys(env) {
		if env[k] != "" {
			b.WriteString("export " + k + "=" + shellQuote(env[k]) + "\n")
		}
	}
	return b.String()
}
