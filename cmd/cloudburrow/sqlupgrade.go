package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// Upgrade is a created instance's major version upgrade (#1381): a dump
// of the old server, taken in its pod, kept on the host while the server
// is replaced by one of the new version's image on a fresh data
// directory, and loaded into it.
//
// PostgreSQL's dump is pg_dumpall's: every role with its password hash,
// and every database with its owners and privileges, which is what
// pg_upgrade carries over too. MySQL's is the accounts (SHOW CREATE USER,
// with the authentication string, and SHOW GRANTS) and mysqldump of every
// database but the system schemas, which the new server initialises as
// its own version's: the logical upgrade MySQL documents, which keeps no
// table of the old mysql schema.
//
// If the new server cannot be started or loaded, the old version is
// started again from the same dump, so the instance keeps its data.
func (p *sqlProvisioner) Upgrade(ctx context.Context, from, to sqladmin.Spec) error {
	dir, err := os.MkdirTemp(p.cfg.InstanceDir(), "cloudsql-upgrade-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	dump := dir + "/dump.sql"
	if err := p.dumpAll(ctx, from, dump); err != nil {
		return fmt.Errorf("dump %s before its upgrade: %w", from.Name, err)
	}
	if err := p.Remove(ctx, from.ServerName()); err != nil {
		return err
	}
	if err := p.startAndLoad(ctx, to, dump); err != nil {
		p.logf("upgrade of Cloud SQL instance %s to %s failed (%v); starting %s again", from.Name, to.DatabaseVersion, err, from.DatabaseVersion)
		_ = p.Remove(ctx, to.ServerName())
		if rerr := p.startAndLoad(ctx, from, dump); rerr != nil {
			return fmt.Errorf("upgrade to %s: %w; and restoring %s failed: %v", to.DatabaseVersion, err, from.DatabaseVersion, rerr)
		}
		return fmt.Errorf("upgrade to %s: %w", to.DatabaseVersion, err)
	}
	return nil
}

// mysqlAccounts prints the statements that recreate every account but
// root, the image's own, CloudBurrow's (the new server's Start made it)
// and the replication user, with its grants; and the drop of the new
// server's 'root'@'%' when the user deleted the old one's (#1993).
// MySQL 5.7 has no print_identified_with_as_hex, and its SHOW CREATE USER
// prints mysql_native_password's hash as it is; MySQL 5.6 has no SHOW
// CREATE USER, and its accounts are recreated from their password hashes
// and grants as mysql56Accounts recreates a backup's (#1524).
const mysqlAccounts = mysqlRootEnv + `set -e
[ "$(mysql $MYSQL_LOCAL -N -B -e "SELECT COUNT(*) FROM mysql.user WHERE user = 'root' AND host = '%'")" != 0 ] || echo "DROP USER IF EXISTS 'root'@'%';"
where="user NOT LIKE 'mysql.%' AND user NOT IN ('root', '` + sqladmin.MySQLAdminUser + `', '` + components.SQLReplicaUser + `')"
case "$(mysql $MYSQL_LOCAL -N -B -e 'SELECT VERSION()')" in 5.6*) v56=1 ;; *) v56= ;; esac
if [ -n "$v56" ]; then
  mysql $MYSQL_LOCAL -N -B -r -e "SELECT CONCAT('CREATE USER ', QUOTE(user), '@', QUOTE(host), IF(password = '', '', CONCAT(' IDENTIFIED BY PASSWORD ', QUOTE(password))), ';') FROM mysql.user WHERE $where"
fi
# Roles first (#1524): a user's grants and DEFAULT ROLE name them.
ord=; [ "$(mysql $MYSQL_LOCAL -N -B -e "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'mysql' AND table_name = 'role_edges'")" != 1 ] || ord="ORDER BY CONCAT(user, '@', host) IN (SELECT CONCAT(FROM_USER, '@', FROM_HOST) FROM mysql.role_edges) DESC"
for u in $(mysql $MYSQL_LOCAL -N -B -e "SELECT CONCAT(QUOTE(user), '@', QUOTE(host)) FROM mysql.user WHERE $where $ord"); do
  if [ -n "$v56" ]; then
    mysql $MYSQL_LOCAL -N -B -r -e "SHOW GRANTS FOR $u" | sed -E "s/ IDENTIFIED BY PASSWORD '[^']*'//" | sed 's/$/;/'
    continue
  fi
  { mysql $MYSQL_LOCAL -N -B -r -e "SET SESSION print_identified_with_as_hex = ON; SHOW CREATE USER $u" 2>/dev/null ||
    mysql $MYSQL_LOCAL -N -B -r -e "SHOW CREATE USER $u"; } | sed 's/$/;/'
  mysql $MYSQL_LOCAL -N -B -r -e "SHOW GRANTS FOR $u" | sed 's/$/;/'
done
dbs=$(mysql $MYSQL_LOCAL -N -B -e "SELECT schema_name FROM information_schema.schemata WHERE schema_name NOT IN ('mysql','sys','information_schema','performance_schema')")
if [ -n "$dbs" ]; then
  mysqldump $MYSQL_LOCAL --single-transaction --set-gtid-purged=OFF --routines --triggers --events --databases $dbs
fi
`

func (p *sqlProvisioner) dumpAll(ctx context.Context, spec sqladmin.Spec, path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	exec := podExec(p.cfg, components.SQLInstancePrefix+spec.ServerName())
	if spec.MySQL() {
		err = exec(ctx, nil, f, "sh", "-c", mysqlAccounts)
	} else {
		err = exec(ctx, nil, f, "pg_dumpall", "-U", p.superuser(spec))
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func (p *sqlProvisioner) superuser(spec sqladmin.Spec) string {
	if spec.UpUsers() {
		return components.CloudSQLUser
	}
	return "postgres"
}

// startAndLoad starts spec's server and loads the dump at path into it.
func (p *sqlProvisioner) startAndLoad(ctx context.Context, spec sqladmin.Spec, path string) error {
	if err := p.Start(ctx, spec); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	exec := podExec(p.cfg, components.SQLInstancePrefix+spec.ServerName())
	if spec.MySQL() {
		load := `exec mysql $MYSQL_LOCAL`
		if spec.DatabaseVersion != "MYSQL_8_0" {
			// MySQL 8.4 removed SET_USER_ID; its in-place upgrade grants
			// SET_ANY_DEFINER and ALLOW_NONEXISTENT_DEFINER in its place,
			// and so does this.
			load = `sed -E '/^GRANT /s/(^|[ ,])SET_USER_ID([ ,])/\1SET_ANY_DEFINER,ALLOW_NONEXISTENT_DEFINER\2/' | ` + load
		}
		return exec(ctx, f, io.Discard, "sh", "-c", mysqlRootEnv+load)
	}
	// The new server's own postgres role and database exist already, so
	// pg_dumpall's CREATE ROLE postgres fails, which psql reports and goes
	// on from, as pg_dumpall's documentation says to expect; ALTER ROLE
	// then gives the role its old attributes.
	return exec(ctx, f, io.Discard, "psql", "-X", "-q", "-U", "postgres", "-d", "postgres", "-v", "ON_ERROR_STOP=0")
}
