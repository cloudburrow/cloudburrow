package main

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// Physical backups (#2418, internal/service/sqladmin/physicalbackup.go): a
// copy of the server's data directory, taken inside its pod by the
// engine's own tool and kept on the host as one tar file:
//
//   - PostgreSQL: pg_basebackup in tar format with the WAL the copy needs
//     (-X fetch), streamed out; CloudBurrow's own folders in the data
//     directory (the point-in-time recovery archive, the restore scratch)
//     are dropped from the stream.
//   - MySQL 8.0 and later: the clone plugin's CLONE LOCAL DATA DIRECTORY,
//     beside the data directory on the server's volume, tarred out and
//     removed. The plugin is installed for the clone and uninstalled after
//     when the server did not have it.
//   - MySQL 5.6 and 5.7, which have no clone plugin: Percona XtraBackup
//     2.4, prepared (#2667, sqlphysicallegacy.go).
//
// A restore unpacks the copy beside the target's data directory, starts it
// as a scratch server (socket only) with the target's own binaries, which
// is why the database versions must match, dumps its databases (and, on
// MySQL, its accounts), and loads them into the target, as every other
// restore loads a backup.

var _ sqladmin.PhysicalDumper = (*sqlDumper)(nil)

const (
	// physicalTar is the copy's file in a backup's directory.
	physicalTar = "physical.tar"
	// pgPhysicalDir is a PostgreSQL restore's scratch data directory, and
	// pgPhysicalPort its server's port (on its own socket directory).
	pgPhysicalDir  = "/var/lib/postgresql/data/cloudsql-physical"
	pgPhysicalPort = "5498"
	// mysqlPhysicalClone is where a MySQL clone is taken, and
	// mysqlPhysicalDir a MySQL restore's scratch server's folder: both on
	// the server's volume, beside its data directory.
	mysqlPhysicalClone = "/var/lib/mysql/cloudsql-physical-clone"
	mysqlPhysicalDir   = "/var/lib/mysql/cloudsql-physical-restore"
)

// pgPhysicalSkip are the data directory's folders a physical copy leaves
// out: CloudBurrow's, not the server's.
var pgPhysicalSkip = []string{path.Base(pgPITRDir), path.Base(pgPhysicalDir)}

func (d *sqlDumper) PhysicalUnsupported(t sqladmin.DumpTarget) string {
	if legacyPhysical(t) {
		return legacyPhysicalUnsupported(t)
	}
	return ""
}

func (d *sqlDumper) pgSuperuser(t sqladmin.DumpTarget) string {
	if t.Created {
		return "postgres"
	}
	return components.CloudSQLUser
}

// pgPhysicalBackup streams pg_basebackup's tar to stdout. PostgreSQL 9.6's
// initdb leaves local replication connections out of pg_hba.conf (as
// PITRBase notes).
const pgPhysicalBackup = pgPITRPrelude + `hba=$(psql -U "$1" -d template1 -XtAc 'SHOW hba_file')
if ! grep -Eq '^local[[:space:]]+replication' "$hba"; then
  echo 'local replication all trust' >> "$hba" && psql -U "$1" -d template1 -XtAqc 'SELECT pg_reload_conf()' >/dev/null && sleep 1
fi
exec "$asuser" postgres pg_basebackup -U "$1" -D - -F t -X fetch -c fast`

// mysqlPhysicalBackup clones the server's data directory and tars it to
// stdout.
const mysqlPhysicalBackup = mysqlRootEnv + `set -e
C=` + mysqlPhysicalClone + `
q() { mysql $MYSQL_LOCAL -N -B -e "$1"; }
rm -rf "$C"
had=$(q "SELECT COUNT(*) FROM information_schema.plugins WHERE plugin_name = 'clone' AND plugin_status = 'ACTIVE'")
[ "$had" = 1 ] || q "INSTALL PLUGIN clone SONAME 'mysql_clone.so'" >&2
q "CLONE LOCAL DATA DIRECTORY = '$C'" >&2
[ "$had" = 1 ] || q "UNINSTALL PLUGIN clone" >&2
tar -C "$C" -cf - .
rm -rf "$C"`

func (d *sqlDumper) PhysicalDump(ctx context.Context, t sqladmin.DumpTarget, dir string) error {
	if why := d.PhysicalUnsupported(t); why != "" {
		return errors.New(why)
	}
	f, err := os.OpenFile(filepath.Join(dir, physicalTar), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	switch {
	case legacyPhysical(t):
		err = d.legacyPhysicalDump(ctx, t, f)
	case t.MySQL:
		err = d.exec(d.deployment(t))(ctx, nil, f, "sh", "-c", mysqlPhysicalBackup)
	default:
		pr, pw := io.Pipe()
		done := make(chan error, 1)
		go func() {
			err := d.sh(ctx, t, nil, pw, pgPhysicalBackup, d.pgSuperuser(t))
			pw.CloseWithError(err)
			done <- err
		}()
		ferr := filterTar(pr, f, pgPhysicalSkip)
		_, _ = io.Copy(io.Discard, pr)
		pr.Close()
		if err = <-done; err == nil {
			err = ferr
		}
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("take the physical copy: %w", err)
	}
	return nil
}

// filterTar copies the tar stream r to w without the entries under the
// top-level folders skip.
func filterTar(r io.Reader, w io.Writer, skip []string) error {
	tr, tw := tar.NewReader(r), tar.NewWriter(w)
	n := 0
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(h.Name, "./")
		top, _, _ := strings.Cut(name, "/")
		if skipped(top, skip) {
			continue
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return err
		}
		n++
	}
	if n == 0 {
		return errors.New("the copy holds no files")
	}
	return tw.Close()
}

func skipped(top string, skip []string) bool {
	for _, s := range skip {
		if top == s {
			return true
		}
	}
	return false
}

// pgPhysicalStart unpacks the copy (stdin) into pgPhysicalDir and starts
// it as a scratch server, with the target's settings that a copy must not
// start below (as pgRecoverTo does). The copy holds a backup_label, so the
// server replays the copy's WAL first, refusing connections meanwhile
// ("the database system is not accepting connections ... Hot standby mode
// is disabled", main run 47605371460): pg_ctl -w can come back before the
// replay ends, so the script then waits, up to its deadline, until
// pg_isready says the server accepts connections, and fails at once,
// with the server's log, if the server stopped instead.
const pgPhysicalStart = pgPITRPrelude + `W=` + pgPhysicalDir + `
[ -d "$W" ] && "$asuser" postgres pg_ctl -D "$W" -m fast -w stop >/dev/null 2>&1 || true
rm -rf "$W"; mkdir -p "$W"; tar -x -C "$W" -f -
rm -f "$W/postmaster.pid" "$W/postmaster.opts" "$W/recovery.signal" "$W/standby.signal"
chown -R postgres "$W"; chmod 700 "$W"
x=""
for s in wal_level max_connections max_worker_processes max_wal_senders max_prepared_transactions max_locks_per_transaction; do
  v=$(psql -U "$1" -d template1 -AtX -c "SHOW $s") && x="$x -c $s=$v"
done
"$asuser" postgres pg_ctl -D "$W" -l "$W/physical.log" -w -t 280 -o "-c port=` + pgPhysicalPort + ` -c listen_addresses='' -c unix_socket_directories=$W -c archive_mode=off -c ssl=off -c hot_standby=off$x" start >/dev/null || { tail -20 "$W/physical.log" >&2; exit 1; }
i=0
until "$asuser" postgres pg_isready -q -h "$W" -p ` + pgPhysicalPort + ` -d template1; do
  "$asuser" postgres pg_ctl -D "$W" status >/dev/null 2>&1 || { echo "the physical copy's server stopped:" >&2; tail -20 "$W/physical.log" >&2; exit 1; }
  i=$((i+1)); [ $i -lt 280 ] || { echo "the physical copy's server did not accept connections in 280 s:" >&2; tail -20 "$W/physical.log" >&2; exit 1; }
  sleep 1
done`

const pgPhysicalStop = pgPITRPrelude + `W=` + pgPhysicalDir + `; [ -d "$W" ] && "$asuser" postgres pg_ctl -D "$W" -m fast -w stop >/dev/null 2>&1; rm -rf "$W"`

// mysqlPhysicalStart unpacks the copy (stdin) and starts it as a scratch
// mysqld on its own socket, with an --init-file that gives CloudBurrow's
// administrative account ($1, password $2) on localhost; the target's
// lower_case_table_names, which a data directory is created with, is the
// copy's too (same database version, same flags). It is ready when that
// account runs a query: mysqladmin ping exits 0 even on "Access denied",
// so it does not say the server took the --init-file and accepts the
// account; a server that stopped fails at once, with its log. $3, when "legacy",
// starts MySQL 5.6 or 5.7's mysqld (#2667): without --mysqlx, which they
// do not have, and with GRANT ... IDENTIFIED BY, which creates the account
// on both (5.6 has no CREATE USER IF NOT EXISTS).
const mysqlPhysicalStart = mysqlRootEnv + `set -e
W=` + mysqlPhysicalDir + `
if [ -f "$W/mysqld.pid" ]; then kill "$(cat "$W/mysqld.pid")" 2>/dev/null || true; sleep 2; fi
lc=$(mysql $MYSQL_LOCAL -N -B -e 'SELECT @@lower_case_table_names')
rm -rf "$W"; mkdir -p "$W/data"; tar -x -C "$W/data" -f -
rm -f "$W/data/auto.cnf" "$W/data/mysqld-auto.cnf"
x=--mysqlx=OFF
if [ "${3:-}" = legacy ]; then
x=
cat > "$W/init.sql" <<EOF
GRANT ALL PRIVILEGES ON *.* TO '$1'@'localhost' IDENTIFIED BY '$2' WITH GRANT OPTION;
EOF
else
cat > "$W/init.sql" <<EOF
CREATE USER IF NOT EXISTS '$1'@'localhost' IDENTIFIED BY '$2';
ALTER USER '$1'@'localhost' IDENTIFIED BY '$2';
GRANT ALL PRIVILEGES ON *.* TO '$1'@'localhost' WITH GRANT OPTION;
EOF
fi
chown -R mysql:mysql "$W" 2>/dev/null || chown -R 999:999 "$W"
nohup mysqld --no-defaults --user=mysql --datadir="$W/data" --socket="$W/mysqld.sock" --pid-file="$W/mysqld.pid" \
  --port=0 --skip-networking $x --skip-log-bin --server-id=1 --innodb-buffer-pool-size=67108864 \
  --lower-case-table-names="$lc" --init-file="$W/init.sql" --log-error="$W/error.log" >/dev/null 2>&1 &
i=0
until MYSQL_PWD="$2" mysql -u"$1" -S "$W/mysqld.sock" --protocol=SOCKET --connect-timeout=2 -N -B -e 'SELECT 1' >/dev/null 2>&1; do
  if [ $i -ge 30 ] && ! { [ -f "$W/mysqld.pid" ] && kill -0 "$(cat "$W/mysqld.pid")" 2>/dev/null; }; then
    echo "the physical copy's server stopped:" >&2; tail -20 "$W/error.log" >&2; exit 1
  fi
  i=$((i+1)); [ $i -lt 240 ] || { tail -20 "$W/error.log" >&2; exit 1; }; sleep 1
done`

const mysqlPhysicalStop = `W=` + mysqlPhysicalDir + `
if [ -S "$W/mysqld.sock" ]; then MYSQL_PWD="$2" mysqladmin -u"$1" -S "$W/mysqld.sock" shutdown >/dev/null 2>&1 || true; fi
i=0; while [ -f "$W/mysqld.pid" ] && [ $i -lt 60 ]; do i=$((i+1)); sleep 1; done
rm -rf "$W"`

func (d *sqlDumper) PhysicalLoad(ctx context.Context, t sqladmin.DumpTarget, dir string) error {
	if why := d.PhysicalUnsupported(t); why != "" {
		return errors.New(why)
	}
	scratch, err := os.MkdirTemp(filepath.Dir(dir), "physical-load-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	if err := d.physicalExport(ctx, t, filepath.Join(dir, physicalTar), dirEntries(scratch)); err != nil {
		return err
	}
	return d.Load(ctx, t, scratch)
}

// physicalExport starts the copy in tarPath as a scratch server in t's
// pod and dumps it into w.
func (d *sqlDumper) physicalExport(ctx context.Context, t sqladmin.DumpTarget, tarPath string, w dirEntries) error {
	f, err := os.Open(tarPath)
	if err != nil {
		return fmt.Errorf("the physical copy: %w", err)
	}
	defer f.Close()
	exec := d.exec(d.deployment(t))
	if t.MySQL {
		pw := randomHex(16)
		user := sqladmin.MySQLAdminUser
		defer func() {
			_ = exec(context.WithoutCancel(ctx), nil, io.Discard, "sh", "-c", mysqlPhysicalStop, "sh", user, pw)
		}()
		legacy := ""
		if legacyPhysical(t) {
			legacy = "legacy"
		}
		if err := exec(ctx, f, io.Discard, "sh", "-c", mysqlPhysicalStart, "sh", user, pw, legacy); err != nil {
			return fmt.Errorf("start the physical copy: %w", err)
		}
		m := &mysqlArchiver{exec: exec, bare: t.Created, env: `export MYSQL_PWD='` + pw + `'; MYSQL_LOCAL_USER=` + user +
			`; MYSQL_LOCAL="-u` + user + ` -S ` + mysqlPhysicalDir + `/mysqld.sock --protocol=SOCKET"; `}
		if err := m.Export(ctx, w); err != nil {
			return fmt.Errorf("dump the physical copy: %w", err)
		}
		return nil
	}
	defer pitrLock(d.deployment(t))()
	su := d.pgSuperuser(t)
	defer func() { _ = d.sh(context.WithoutCancel(ctx), t, nil, io.Discard, pgPhysicalStop) }()
	if err := d.sh(ctx, t, f, io.Discard, pgPhysicalStart, su); err != nil {
		return fmt.Errorf("start the physical copy: %w", err)
	}
	p := &postgresSnapshotter{superuser: su, bare: t.Created,
		exec: func(ctx context.Context, stdin io.Reader, stdout io.Writer, argv ...string) error {
			return exec(ctx, stdin, stdout, append([]string{"env", "PGHOST=" + pgPhysicalDir, "PGPORT=" + pgPhysicalPort}, argv...)...)
		}}
	if err := p.Export(ctx, w); err != nil {
		return fmt.Errorf("dump the physical copy: %w", err)
	}
	return nil
}
