package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// A physical backup's restore into a created instance's lone server
// (#2445, sqladmin.PhysicalSwapper): the server's data directory is
// swapped for the copy, as a physical restore does, rather than the
// copy's databases being loaded from a scratch server (PhysicalLoad):
//
//  1. the copy is unpacked beside the server's data directory, on its
//     volume, through its running server's pod, and given the server's
//     own configuration files and identity: PostgreSQL's postgresql.conf,
//     postgresql.auto.conf, pg_hba.conf and pg_ident.conf; MySQL's
//     auto.cnf (the server UUID), mysqld-auto.cnf (SET PERSIST) and the
//     server's TLS files. The data and the accounts are the copy's;
//  2. the server stops: its Deployment is scaled to none, so nothing
//     writes the volume;
//  3. a Job of the server's own image, with the volume, removes the data
//     directory and moves the copy in its place;
//  4. the server starts again on the copy, which replays the log it holds
//     (pg_basebackup's backup_label and WAL; the clone's redo log), and
//     its start sets CloudBurrow's management account again (PostgreSQL's
//     pgAuthPrelude; MySQL's mysqlSystemAccountsScript, run here).
//
// The Deployment is scaled back up whether or not the swap went through,
// so a failed restore leaves the server running on its own data.
//
// A high-availability instance's standby replicates its primary's data
// directory, which the swap replaces: before step 1 the primary's
// synchronous replication is turned off (so the configuration the copy
// keeps does not make its commits wait on a standby that is gone), and the
// standby's Deployment and volume are removed. sqladmin then makes the
// standby again from the restored primary (Provisioner.Start, as when the
// instance was created), which turns synchronous replication on again.

const (
	// physicalSwapDir is the copy, beside the data directory on the
	// server's volume, until it replaces it.
	physicalSwapDir = "cloudsql-physical-swap"
	// physicalSwapJobPrefix names the Job that swaps it in.
	physicalSwapJobPrefix = "sqlswap-"
	// pgVolume and mysqlVolume are where the servers' volumes are mounted,
	// and pgDataDir and mysqlDataDir their data directories on them.
	pgVolume     = "/var/lib/postgresql/data"
	pgDataDir    = "pgdata"
	mysqlVolume  = "/var/lib/mysql"
	mysqlDataDir = "data"
)

var _ sqladmin.PhysicalSwapper = (*sqlDumper)(nil)

// pgSwapStage unpacks the copy (stdin) beside PGDATA, with the server's
// own configuration files.
const pgSwapStage = `set -e
S=` + pgVolume + `/` + physicalSwapDir + `
rm -rf "$S"; mkdir -p "$S"; tar -x -C "$S" -f -
[ -s "$S/PG_VERSION" ] || { echo "the physical copy has no PG_VERSION" >&2; exit 1; }
rm -f "$S/postmaster.pid" "$S/postmaster.opts" "$S/recovery.signal" "$S/standby.signal" "$S/recovery.conf"
for f in postgresql.conf postgresql.auto.conf pg_hba.conf pg_ident.conf; do
  if [ -f "$PGDATA/$f" ]; then cp -p "$PGDATA/$f" "$S/$f"; fi
done
chown -R postgres:postgres "$S"; chmod 700 "$S"
`

// mysqlSwapStage unpacks the copy (stdin) beside the data directory, with
// the server's own identity, persisted variables and TLS files.
const mysqlSwapStage = `set -e
M=` + mysqlVolume + `; D="$M/` + mysqlDataDir + `"; S="$M/` + physicalSwapDir + `"
rm -rf "$S"; mkdir -p "$S"; tar -x -C "$S" -f -
[ -d "$S/mysql" ] || [ -f "$S/mysql.ibd" ] || { echo "the physical copy has no mysql schema" >&2; exit 1; }
rm -f "$S/auto.cnf" "$S/mysqld-auto.cnf" "$S"/*.pem
for f in "$D/auto.cnf" "$D/mysqld-auto.cnf" "$D"/*.pem; do
  if [ -f "$f" ]; then cp -p "$f" "$S/"; fi
done
chown -R mysql:mysql "$S" 2>/dev/null || chown -R 999:999 "$S"
`

// physicalSwapScript is the Job's: the volume is at /volume, $1 is the
// data directory's name on it.
const physicalSwapScript = `set -e
cd /volume
[ -d ` + physicalSwapDir + ` ] || { echo "no physical copy to swap in" >&2; exit 1; }
rm -rf "./$1"
mv ` + physicalSwapDir + ` "./$1"
echo "swapped the physical copy in as the data directory"
`

// pgSyncOff and mysqlSyncOff turn a high-availability primary's
// synchronous replication off before its standby is removed (sqlha.go's
// standby and mysqlStandby turn it on again).
const (
	pgSyncOff    = `psql -v ON_ERROR_STOP=1 -X -qtA -U postgres -d postgres -c 'ALTER SYSTEM RESET synchronous_standby_names' -c 'SELECT pg_reload_conf()' >/dev/null`
	mysqlSyncOff = mysqlRootEnv + `[ "$(mysql $MYSQL_LOCAL -N -e "SELECT COUNT(*) FROM information_schema.plugins WHERE plugin_name = 'rpl_semi_sync_source'")" = 0 ] || ` +
		`mysql $MYSQL_LOCAL -e 'SET PERSIST rpl_semi_sync_source_enabled = OFF'`
)

// standbyOf is the Deployment of the other server of a high-availability
// instance whose primary's Deployment is primary.
func standbyOf(primary string) string {
	if server, ok := strings.CutPrefix(primary, components.SQLStandbyPrefix); ok {
		return components.SQLInstancePrefix + server
	}
	return components.SQLStandbyPrefix + strings.TrimPrefix(primary, components.SQLInstancePrefix)
}

// removeStandby turns the primary's synchronous replication off and
// removes its standby's Deployment and volume (the standby's Service, a
// stable name, stays).
func (d *sqlDumper) removeStandby(ctx context.Context, inst *components.Installer, t sqladmin.DumpTarget, primary string) error {
	off := pgSyncOff
	if t.MySQL {
		off = mysqlSyncOff
	}
	var out bytes.Buffer
	if err := nodeExec(d.cfg, primary)(ctx, nil, &out, "sh", "-c", off); err != nil {
		return fmt.Errorf("turn synchronous replication off on %s: %w %s", primary, err, strings.TrimSpace(out.String()))
	}
	sb := standbyOf(primary)
	if _, err := inst.Kubectl(ctx, "-n", inst.Namespace, "delete", "deployment/"+sb, "persistentvolumeclaim/"+sb+"-data",
		"--ignore-not-found", "--wait=true"); err != nil {
		return fmt.Errorf("remove the standby %s: %w", sb, err)
	}
	return nil
}

// pgSwapReady and mysqlSwapReady exit 0 once the restarted server
// accepts connections.
const (
	pgSwapReady    = `pg_isready -q -d template1`
	mysqlSwapReady = mysqlRootEnv + `mysql $MYSQL_LOCAL --connect-timeout=2 -N -B -e 'SELECT 1' >/dev/null 2>&1`
)

// physicalSwapTimeout bounds the server's restart on the copy.
const physicalSwapTimeout = 10 * time.Minute

func (d *sqlDumper) installer() *components.Installer {
	return &components.Installer{Kubeconfig: d.cfg.KubeconfigPath(), Namespace: d.cfg.Cluster.Namespace, Instance: d.cfg.Name}
}

func (d *sqlDumper) PhysicalSwap(ctx context.Context, t sqladmin.DumpTarget, dir string) error {
	if why := d.PhysicalUnsupported(t); why != "" {
		return errors.New(why)
	}
	if !t.Created {
		return fmt.Errorf("%s is not a created instance's server", t.Instance)
	}
	inst := d.installer()
	ns := inst.Namespace
	deploy := d.deployment(t)
	// The instance's Service selects its server's Deployment.
	if app, err := inst.Kubectl(ctx, "-n", ns, "get", "service", deploy, "-o", "jsonpath={.spec.selector.app}"); err == nil && strings.TrimSpace(app) != "" {
		deploy = strings.TrimSpace(app)
	}
	spec, err := inst.Kubectl(ctx, "-n", ns, "get", "deployment", deploy, "-o",
		`jsonpath={.spec.template.spec.containers[0].image}|{.spec.template.spec.volumes[?(@.name=="data")].persistentVolumeClaim.claimName}`)
	if err != nil {
		return fmt.Errorf("the server's Deployment %s: %w", deploy, err)
	}
	image, claim, _ := strings.Cut(strings.TrimSpace(spec), "|")
	if image == "" || claim == "" {
		return fmt.Errorf("the server's Deployment %s has no image or no data volume (%q)", deploy, spec)
	}
	defer pitrLock(deploy)()

	if t.HA {
		if err := d.removeStandby(ctx, inst, t, deploy); err != nil {
			return err
		}
	}
	f, err := os.Open(filepath.Join(dir, physicalTar))
	if err != nil {
		return fmt.Errorf("the physical copy: %w", err)
	}
	defer f.Close()
	stage, data, ready := pgSwapStage, pgDataDir, pgSwapReady
	if t.MySQL {
		stage, data, ready = mysqlSwapStage, mysqlDataDir, mysqlSwapReady
	}
	exec := nodeExec(d.cfg, deploy)
	var out bytes.Buffer
	if err := exec(ctx, f, &out, "sh", "-c", stage); err != nil {
		return fmt.Errorf("unpack the physical copy on the server's volume: %w %s", err, strings.TrimSpace(tail(out.String(), 2000)))
	}

	// The server stops, so the Job has its volume to itself; it is started
	// again whatever happens.
	if _, err := inst.Kubectl(ctx, "-n", ns, "scale", "deployment/"+deploy, "--replicas=0"); err != nil {
		return err
	}
	err = d.swapWhileStopped(ctx, inst, deploy, claim, image, data)
	if _, serr := inst.Kubectl(context.WithoutCancel(ctx), "-n", ns, "scale", "deployment/"+deploy, "--replicas=1"); err == nil {
		err = serr
	}
	if err != nil {
		return err
	}

	wctx, cancel := context.WithTimeout(ctx, physicalSwapTimeout)
	defer cancel()
	for {
		out.Reset()
		if err := exec(wctx, nil, &out, "sh", "-c", ready); err == nil {
			break
		}
		select {
		case <-wctx.Done():
			logs, _ := inst.Kubectl(context.WithoutCancel(ctx), "-n", ns, "logs", "deployment/"+deploy, "--tail=30")
			return fmt.Errorf("the server did not start on the physical copy within %s: %w\n%s", physicalSwapTimeout, wctx.Err(), strings.TrimSpace(logs))
		case <-time.After(2 * time.Second):
		}
	}
	if t.MySQL {
		// CloudBurrow's account, as every start of the server gives it.
		out.Reset()
		sql := sqladmin.MySQLSystemAccountsSQL(t.Version, postgresAdminPassword(d.cfg))
		if err := exec(ctx, strings.NewReader(sql), &out, "sh", "-c", mysqlSystemAccountsScript); err != nil {
			return fmt.Errorf("create CloudBurrow's account on the restored copy: %w %s", err, strings.TrimSpace(out.String()))
		}
	}
	return nil
}

// swapWhileStopped waits for deploy's pod to go and runs the Job that
// swaps the copy in on claim.
func (d *sqlDumper) swapWhileStopped(ctx context.Context, inst *components.Installer, deploy, claim, image, data string) error {
	ns := inst.Namespace
	if _, err := inst.Kubectl(ctx, "-n", ns, "wait", "--for=delete", "pod", "-l", "app="+deploy, "--timeout=180s"); err != nil {
		return fmt.Errorf("stop the server: %w", err)
	}
	job := physicalSwapJobPrefix + strings.TrimPrefix(strings.TrimPrefix(deploy, components.SQLInstancePrefix), components.SQLStandbyPrefix)
	if len(job) > 63 {
		job = job[:63]
	}
	_, _ = inst.Kubectl(ctx, "-n", ns, "delete", "job/"+job, "--ignore-not-found", "--wait=true")
	if err := inst.Apply(ctx, physicalSwapJob(ns, inst.Instance, job, image, claim, data)); err != nil {
		return err
	}
	defer func() {
		_, _ = inst.Kubectl(context.WithoutCancel(ctx), "-n", ns, "delete", "job/"+job, "--ignore-not-found", "--wait=false")
	}()
	for {
		out, err := inst.Kubectl(ctx, "-n", ns, "get", "job/"+job, "-o", "jsonpath={.status.succeeded},{.status.failed}")
		if err == nil {
			ok, failed, _ := strings.Cut(strings.TrimSpace(out), ",")
			if ok != "" && ok != "0" {
				return nil
			}
			if failed != "" && failed != "0" {
				logs, _ := inst.Kubectl(ctx, "-n", ns, "logs", "job/"+job, "--tail=15")
				return fmt.Errorf("the swap of the data directory failed: %s", strings.TrimSpace(logs))
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the swap of the data directory did not finish: %w", ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// physicalSwapJob is the swap Job's manifest: the server's own image, as
// root, with the server's volume at /volume.
func physicalSwapJob(namespace, instance, job, image, claim, data string) string {
	return fmt.Sprintf(`apiVersion: batch/v1
kind: Job
metadata:
  name: %s
  namespace: %s
  labels:
    cloudburrow.dev/owned: "true"
    cloudburrow.dev/instance: %q
spec:
  backoffLimit: 0
  template:
    metadata:
      labels:
        cloudburrow.dev/owned: "true"
    spec:
      restartPolicy: Never
      securityContext:
        runAsUser: 0
      containers:
        - name: swap
          image: %s
          imagePullPolicy: IfNotPresent
          command: ["sh", "-c", %q, "sh", %q]
          volumeMounts:
            - name: volume
              mountPath: /volume
      volumes:
        - name: volume
          persistentVolumeClaim:
            claimName: %s
`, job, namespace, instance, image, physicalSwapScript, data, claim)
}

var _ sqladmin.PITRResetter = (*sqlDumper)(nil)

// ResetPITR drops t's recovery bases and archived log from its volume
// (sqladmin's resetPITR, after a restore): PostgreSQL's whole archive,
// MySQL's bases. A MySQL server's binary log is in its data directory,
// whose files before the new base Prune purges.
func (d *sqlDumper) ResetPITR(ctx context.Context, t sqladmin.DumpTarget) error {
	defer pitrLock(d.deployment(t))()
	script := pgPITRPrelude + `rm -rf "$R"`
	if t.MySQL {
		script = mysqlPITRPrelude + `rm -rf "$R"`
	}
	return d.sh(ctx, t, nil, io.Discard, script)
}
