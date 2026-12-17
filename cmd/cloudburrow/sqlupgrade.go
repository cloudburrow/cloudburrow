package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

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
		var in io.Reader = f
		if spec.DatabaseVersion == "MYSQL_9_7" {
			r := mysql97Accounts(f)
			defer r.Close()
			// The vector data's migration (#3027), after the dump.
			in = io.MultiReader(r, strings.NewReader(mysql97VectorUpgradeSQL))
		}
		if err := exec(ctx, in, io.Discard, "sh", "-c", mysqlRootEnv+load); err != nil || spec.DatabaseVersion != "MYSQL_9_7" {
			return err
		}
		// The vector indexes' triggers (#3027), by a second client.
		return exec(ctx, strings.NewReader(mysql97VectorTriggersSQL), io.Discard, "sh", "-c",
			mysqlRootEnv+`mysql $MYSQL_LOCAL -N -B -r | mysql $MYSQL_LOCAL`)
	}
	// The new server's own postgres role and database exist already, so
	// pg_dumpall's CREATE ROLE postgres fails, which psql reports and goes
	// on from, as pg_dumpall's documentation says to expect; ALTER ROLE
	// then gives the role its old attributes.
	return exec(ctx, f, io.Discard, "psql", "-X", "-q", "-U", "postgres", "-d", "postgres", "-v", "ON_ERROR_STOP=0")
}

// myNativeAccountRE is a dumped account (mysqlAccounts' SHOW CREATE USER)
// that signs in with mysql_native_password: its user and host, between
// backquotes, its password hash, and the rest of the statement.
var myNativeAccountRE = regexp.MustCompile("^CREATE USER `((?:[^`]|``)*)`@`((?:[^`]|``)*)` IDENTIFIED WITH 'mysql_native_password'" +
	`(?: AS ('(?:[^'\\]|\\.|'')*'|0x[0-9A-Fa-f]+))?(.*)$`)

// mysql97Accounts is a dump of mysqlAccounts' made loadable by MySQL 9.7
// (#2829), which has no mysql_native_password plugin: each account that
// signs in with it is created with caching_sha2_password and no password,
// and then given back its plugin and hash in mysql.user, as MySQL's own
// in-place upgrade keeps them. "The plugin is removed completely from
// Cloud SQL for MySQL 9.7. If any user accounts use the
// mysql_native_password plugin, then those accounts aren't able to
// connect to your database" (upgrade-major-db-version-inplace, re-read
// 2026-12-16): such an account stays, with its grants, and cannot sign
// in until it is given a caching_sha2_password password.
func mysql97Accounts(dump io.Reader) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		br := bufio.NewReaderSize(dump, 1<<16)
		bw := bufio.NewWriterSize(pw, 1<<16)
		ended := true // the last line ended with its newline
		for {
			line, err := br.ReadString('\n')
			if line != "" {
				ended = strings.HasSuffix(line, "\n")
				if _, werr := bw.WriteString(mysql97Account(line)); werr != nil {
					pw.CloseWithError(werr)
					return
				}
			}
			if err == io.EOF {
				if !ended {
					_, _ = bw.WriteString("\n")
				}
				_, _ = bw.WriteString("FLUSH PRIVILEGES;\n")
				pw.CloseWithError(bw.Flush())
				return
			}
			if err != nil {
				pw.CloseWithError(err)
				return
			}
		}
	}()
	return pr
}

// mysql97Account is line, or, for a CREATE USER of a mysql_native_password
// account, that account made as mysql97Accounts makes it.
func mysql97Account(line string) string {
	body, nl := strings.CutSuffix(line, "\n")
	m := myNativeAccountRE.FindStringSubmatch(body)
	if m == nil {
		return line
	}
	user, host := strings.ReplaceAll(m[1], "``", "`"), strings.ReplaceAll(m[2], "``", "`")
	hash := m[3]
	if hash == "" {
		hash = "''"
	}
	out := "CREATE USER `" + m[1] + "`@`" + m[2] + "` IDENTIFIED WITH 'caching_sha2_password'" + m[4] + "\n" +
		"UPDATE mysql.user SET plugin = 'mysql_native_password', authentication_string = " + hash +
		" WHERE User = " + mySQLQuote(user) + " AND Host = " + mySQLQuote(host) + ";"
	if nl {
		out += "\n"
	}
	return out
}

// mySQLQuote is s as a MySQL string literal.
func mySQLQuote(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, "'", "''").Replace(s) + "'"
}
