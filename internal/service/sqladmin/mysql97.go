package sqladmin

// Cloud SQL for MySQL 9.7 (#2829): the MYSQL_9_7 database version, as
// docs.cloud.google.com/sql/docs/mysql/db-versions ("MySQL 9.7 | 9.7.4"),
// the 9.7 release note (2026-08-13), editions-intro, the flags page and
// upgrade-major-db-version-inplace give it (all re-read 2026-12-16). Its
// server is the official mysql:9.7.4 (components.CloudSQLMySQL97Image);
// Enterprise Plus is its default edition (editionOf); it is upgraded to
// from MySQL 8.4 only (mysqlUpgradeOrder); and its flags are the 8.0 and
// 8.4 ones less those 9.7 removed, with those it added (flagsdata.go).

import (
	"context"
	"net/http"
	"slices"
	"strings"
)

// mysqlFlagVersions are, by name, the MySQL versions each MySQL flag of
// flagsdata.go applies to.
var mysqlFlagVersions = func() map[string][]string {
	m := map[string][]string{}
	for _, f := range documentedFlags {
		for _, v := range f.AppliesTo {
			if strings.HasPrefix(v, "MYSQL_") {
				m[f.Name] = append(m[f.Name], v)
			}
		}
	}
	return m
}()

// mysqlFlagVersionRefusal refuses, on a MySQL 8.0, 8.4 or 9.7 instance, a
// database flag Cloud SQL lists for MySQL but not for the instance's
// version: a flag MySQL 9.7 removed (innodb_log_file_size,
// replica_parallel_type, replica_parallel_workers) on 9.7, or one it
// added (activate_mandatory_roles, ...) before it. mysqld would not
// start with a flag its version lacks. UNVERIFIED (re-read 2026-12-16,
// which documents no error): the code and wording, which are those a
// Cloud SQL user reported for a flag Cloud SQL does not support
// ("HTTPError 404: The requested flag is either misspelled or unsupported
// by Cloud SQL.").
func mysqlFlagVersionRefusal(spec Spec) error {
	v := spec.DatabaseVersion
	if !slices.Contains(mysqlAll, v) {
		return nil
	}
	for _, f := range spec.Flags {
		vs, ok := mysqlFlagVersions[f.Name]
		if !ok {
			continue
		}
		if !slices.Contains(vs, v) {
			return Errorf(http.StatusNotFound, "The requested flag is either misspelled or unsupported by Cloud SQL: %s is not a flag of %s "+
				"(it applies to %s).", f.Name, v, strings.Join(vs, ", "))
		}
		if v == "MYSQL_9_7" && f.Name == "skip_character_set_client_handshake" {
			return unimplemented("flag skip_character_set_client_handshake on MYSQL_9_7", "Cloud SQL lists it for MySQL 9.7, "+
				"but MySQL 9.7's own server (mysqld 9.7.4) has no such option, and it is not emulated yet (#3027)")
		}
	}
	return nil
}

// mysql97UpgradeRefusal is what refuses a major version upgrade to MySQL
// 9.7 of an instance whose flags 9.7 does not have: the precheck lists it
// as an ERROR (preCheckMajorVersionUpgrade), as Cloud SQL's precheck does
// a blocker. UNVERIFIED (re-read 2026-12-16): the wording.
func mysql97UpgradeRefusal(c *created, version string) error {
	if version != "MYSQL_9_7" {
		return nil
	}
	var removed []string
	for _, f := range c.spec.Flags {
		if vs, ok := mysqlFlagVersions[f.Name]; ok && !slices.Contains(vs, version) {
			removed = append(removed, f.Name)
		}
	}
	if len(removed) > 0 {
		return Errorf(http.StatusBadRequest, "Invalid request: %s has the database flags %s, which MySQL 9.7 removed; "+
			"clear them before upgrading to MYSQL_9_7.", c.spec.Name, strings.Join(removed, ", "))
	}
	return nil
}

// NativePasswordAccounts are the accounts of the server that sign in with
// mysql_native_password, as 'user'@'host', but CloudBurrow's own: MySQL
// 9.7 has no such plugin ("The plugin is removed completely from Cloud
// SQL for MySQL 9.7. If any user accounts use the mysql_native_password
// plugin, then those accounts aren't able to connect to your database",
// upgrade-major-db-version-inplace, re-read 2026-12-16).
func (m *MySQL) NativePasswordAccounts(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	db, err := m.db()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT User, Host FROM mysql.user WHERE plugin = 'mysql_native_password' ORDER BY User, Host`)
	if err != nil {
		return nil, myError(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var u, h string
		if err := rows.Scan(&u, &h); err != nil {
			return nil, err
		}
		if !mysqlHidden(u, h) {
			out = append(out, "'"+u+"'@'"+h+"'")
		}
	}
	return out, rows.Err()
}

// mysql97PrecheckFindings are what the precheck of an upgrade to MySQL 9.7
// reports of the server (#2829): each account that still signs in with
// mysql_native_password, which Cloud SQL lists among the precheck's
// common issues ("You have remaining built-in database user accounts that
// use the mysql_native_password plugin"), as an ERROR, with the action
// the page gives ("You must change any remaining accounts to use the
// caching_sha2_password plugin ... before you upgrade to Cloud SQL for
// MySQL 9.7"). The upgrade itself goes ahead, and those accounts cannot
// sign in after it, as the page says. UNVERIFIED (re-read 2026-12-16): the
// finding's wording.
func mysql97PrecheckFindings(ctx context.Context, e Engine, target string) []any {
	m, ok := e.(*MySQL)
	if !ok || target != "MYSQL_9_7" {
		return nil
	}
	accts, err := m.NativePasswordAccounts(ctx)
	if err != nil {
		return []any{map[string]any{"messageType": "WARNING", "message": "The accounts' authentication plugins could not be read: " + err.Error(),
			"actionsRequired": []any{"Run the precheck again."}}}
	}
	if len(accts) == 0 {
		return nil
	}
	return []any{map[string]any{"messageType": "ERROR",
		"message": "The accounts " + strings.Join(accts, ", ") + " use the mysql_native_password authentication plugin, which is removed in " +
			"MySQL 9.7: they aren't able to connect after the upgrade.",
		"actionsRequired": []any{"Change the accounts to the caching_sha2_password plugin (ALTER USER ... IDENTIFIED WITH caching_sha2_password BY " +
			"'password') before you upgrade to MySQL 9.7."}}}
}
